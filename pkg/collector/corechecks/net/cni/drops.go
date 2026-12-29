// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build kubelet

package cni

import (
	"fmt"
	"hash/fnv"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/DataDog/datadog-agent/comp/core/tagger/tags"
	"github.com/DataDog/datadog-agent/comp/core/tagger/types"
	"github.com/DataDog/datadog-agent/pkg/aggregator/sender"
	"github.com/DataDog/datadog-agent/pkg/metrics/event"
	"github.com/DataDog/datadog-agent/pkg/util/cni/provider"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

// Drops are reported by the node that dropped the packet: for an ingress
// denial that is the server's node. They are reported twice:
//   - as events, one per group of similar drops per flush: drops between the
//     same ends, on the same port and protocol, in the same direction, for
//     the same reason and denying policies, since the previous flush, with
//     samples of the pods and IPs involved. Events are stored by volume
//     rather than by tag combination, so they carry the detail;
//   - as a count metric with low-cardinality tags only, for monitors: its
//     contexts multiply by every tag value, so it carries no port or remote
//     end. Of the local end it carries the namespace, the workload, the
//     ServiceAccount and the provider's tags, which add next to nothing: the pods of a workload
//     share them. It carries the node's host: every node reports drops, and
//     the backend does not add up the points several nodes write to one
//     series.
// See README.md.

// maxDropSamples bounds the distinct pod names and IPs an event names for
// each end of its drops.
const maxDropSamples = 5

// tagSeparator joins the tags of a key, keeping it comparable. Tags never
// contain it.
const tagSeparator = "\n"

func joinTags(tags []string) string {
	return strings.Join(tags, tagSeparator)
}

func splitTags(tags string) []string {
	if tags == "" {
		return nil
	}
	return strings.Split(tags, tagSeparator)
}

// groupEndpoint is one end of the drops of a group. A pod end is reduced to
// its namespace, workload, ServiceAccount and provider tags, which policies
// select pods by; any other end, e.g. the world, a host or a remote node, to its entity.
type groupEndpoint struct {
	Namespace string
	Workload  provider.Workload
	// ServiceAccount is the name of the ServiceAccount of a pod end, or "".
	ServiceAccount string
	Entity         string
	// Tags are the provider tags of the end, joined with tagSeparator.
	Tags string
}

func groupEndpointOf(e provider.Endpoint) groupEndpoint {
	if e.IsPod() {
		return groupEndpoint{Namespace: e.Namespace, Workload: e.Workload, ServiceAccount: e.ServiceAccount, Tags: joinTags(e.Tags)}
	}
	return groupEndpoint{Entity: e.Entity}
}

// dropGroupKey identifies the drops bundled into one event. The source port
// is left out: it is ephemeral.
type dropGroupKey struct {
	Src, Dst  groupEndpoint
	DstPort   uint32
	Protocol  string
	Direction provider.Direction
	Reason    string
	// ReasonTags are the provider tags of the reason, joined with
	// tagSeparator.
	ReasonTags string
	DenyKind   provider.DenyKind
	// DeniedBy are the policies whose deny rules matched, as sorted
	// "<kind>/<ns>/<name>" references joined with commas. They name the
	// policies in the event text, where a UID is not readable on its own.
	DeniedBy string
	// PolicyTags are the tags of those same policies, as in metricKey: the
	// join key between an event and the metric counting the same deny.
	PolicyTags string
}

// metricKey is what the drops metric is split by. It carries no remote end:
// a src x dst product multiplies contexts by the square of the workloads,
// and a remote end can be named differently by every node (a Cilium CIDR or
// FQDN identity is allocated per node). The remote end is on the events
// instead.
type metricKey struct {
	// Local is the local end. Its namespace and workload name the drops, and
	// its provider tags, e.g. its Cilium identity, are the join key to the
	// policies selecting it, which attribute the drops no policy denied.
	Local      groupEndpoint
	Direction  provider.Direction
	Reason     string
	ReasonTags string
	DenyKind   provider.DenyKind
	// PolicyTags are the tags of the policies the CNI names as denying the
	// packet (see policyTags), joined with tagSeparator. Only an explicit
	// deny has them.
	PolicyTags string
}

// podKey identifies a pod of this node.
type podKey struct {
	name      string
	namespace string
}

// samples is a set of at most maxDropSamples distinct values, which records
// that more were seen.
type samples struct {
	values    []string
	truncated bool
}

func (s *samples) add(v string) {
	if v == "" || slices.Contains(s.values, v) {
		return
	}
	if len(s.values) >= maxDropSamples {
		s.truncated = true
		return
	}
	s.values = append(s.values, v)
}

// String renders the samples, e.g. "a, b (and more)", or "-" if there are
// none.
func (s samples) String() string {
	if len(s.values) == 0 {
		return "-"
	}
	out := strings.Join(s.values, ", ")
	if s.truncated {
		out += " (and more)"
	}
	return out
}

// dropGroup accumulates the drops of a group between two flushes.
type dropGroup struct {
	// localPod is a pod of this node the drops are attributed to, which the
	// local tags are resolved from: pods of the same workload share them.
	localPod                         podKey
	srcPods, dstPods, srcIPs, dstIPs samples
	packets                          uint64
	firstSeen, lastSeen              time.Time
}

// dropTable tracks the drops of a CNI on this node. It is the sink its
// provider feeds, and is drained by the flush loop. The metric counts and
// the groups are kept apart, so that a full group table does not lose
// metric counts.
type dropTable struct {
	mu      sync.Mutex
	maxKeys int
	clock   func() time.Time
	// counts are the drops since the last flush, per metric key.
	counts map[metricKey]uint64
	// groups are the groups of drops since the last flush.
	groups map[dropGroupKey]*dropGroup
	// overflow counts the drops left out of the metric because the count
	// table was full, and eventOverflow those left out of the events
	// because the group table was.
	overflow      uint64
	eventOverflow uint64
}

func newDropTable(maxKeys int, clock func() time.Time) *dropTable {
	return &dropTable{
		maxKeys: maxKeys,
		clock:   clock,
		counts:  make(map[metricKey]uint64),
		groups:  make(map[dropGroupKey]*dropGroup),
	}
}

// Drop implements provider.Sink.
func (dt *dropTable) Drop(d provider.Drop) {
	dt.observe(d, dt.clock())
}

// observe records one drop. It reports whether the drop was counted in the
// metric: a drop with a new metric key while the count table is full is not.
func (dt *dropTable) observe(d provider.Drop, now time.Time) bool {
	local := d.Local()
	policies := joinTags(policyTags(d.DeniedBy))
	reasonTags := joinTags(d.ReasonTags)
	metric := metricKey{
		Local:      groupEndpointOf(*local),
		Direction:  d.Direction,
		Reason:     d.Reason,
		ReasonTags: reasonTags,
		DenyKind:   d.DenyKind,
		PolicyTags: policies,
	}
	group := dropGroupKey{
		Src:        groupEndpointOf(d.Source),
		Dst:        groupEndpointOf(d.Destination),
		DstPort:    d.DstPort,
		Protocol:   d.Protocol,
		Direction:  d.Direction,
		Reason:     d.Reason,
		ReasonTags: reasonTags,
		DenyKind:   d.DenyKind,
		DeniedBy:   policyRefs(d.DeniedBy),
		PolicyTags: policies,
	}

	dt.mu.Lock()
	defer dt.mu.Unlock()

	counted := true
	if _, tracked := dt.counts[metric]; !tracked && dt.full(len(dt.counts)) {
		dt.overflow++
		counted = false
	} else {
		dt.counts[metric]++
	}

	g, tracked := dt.groups[group]
	if !tracked {
		if dt.full(len(dt.groups)) {
			dt.eventOverflow++
			return counted
		}
		g = &dropGroup{localPod: podKey{name: local.PodName, namespace: local.Namespace}, firstSeen: now}
		dt.groups[group] = g
	}
	g.packets++
	g.lastSeen = now
	g.srcPods.add(podName(d.Source))
	g.dstPods.add(podName(d.Destination))
	g.srcIPs.add(d.Source.IP)
	g.dstIPs.add(d.Destination.IP)
	return counted
}

func (dt *dropTable) full(n int) bool {
	return dt.maxKeys > 0 && n >= dt.maxKeys
}

// metricCount is the count of a metric key to report at a flush.
type metricCount struct {
	key   metricKey
	count uint64
}

// drainCounts returns the drops of every metric key since the last flush,
// and resets them.
func (dt *dropTable) drainCounts() []metricCount {
	dt.mu.Lock()
	defer dt.mu.Unlock()

	out := make([]metricCount, 0, len(dt.counts))
	for key, n := range dt.counts {
		out = append(out, metricCount{key: key, count: n})
	}
	clear(dt.counts)
	return out
}

// groupReport is a group due as an event.
type groupReport struct {
	key   dropGroupKey
	group dropGroup
}

// drainGroups returns the groups of drops since the last flush, at most
// maxEvents of them, oldest first, and removes them. The groups left over by
// maxEvents are returned by the next drains, with the drops added meanwhile.
func (dt *dropTable) drainGroups(maxEvents int) []groupReport {
	dt.mu.Lock()
	defer dt.mu.Unlock()

	due := make([]groupReport, 0, len(dt.groups))
	for key, g := range dt.groups {
		due = append(due, groupReport{key: key, group: *g})
	}
	slices.SortFunc(due, func(a, b groupReport) int { return a.group.firstSeen.Compare(b.group.firstSeen) })
	if maxEvents > 0 && len(due) > maxEvents {
		due = due[:maxEvents]
	}
	for _, r := range due {
		delete(dt.groups, r.key)
	}
	return due
}

// Overflow returns the number of drops left out of the metric for want of
// room.
func (dt *dropTable) Overflow() uint64 {
	dt.mu.Lock()
	defer dt.mu.Unlock()
	return dt.overflow
}

// EventOverflow returns the number of drops left out of the events for want
// of room.
func (dt *dropTable) EventOverflow() uint64 {
	dt.mu.Lock()
	defer dt.mu.Unlock()
	return dt.eventOverflow
}

// podName returns the "<namespace>/<name>" of a pod end, or "".
func podName(e provider.Endpoint) string {
	if !e.IsPod() {
		return ""
	}
	return e.Namespace + "/" + e.PodName
}

// policyRefs returns the policies as sorted, deduplicated
// "<kind>/<namespace>/<name>" references, joined with commas.
func policyRefs(policies []provider.Policy) string {
	refs := make([]string, 0, len(policies))
	for _, p := range policies {
		if ref := p.Ref(); ref != "" {
			refs = append(refs, ref)
		}
	}
	slices.Sort(refs)
	return strings.Join(slices.Compact(refs), ",")
}

// splitList splits a comma-joined list.
func splitList(list string) []string {
	if list == "" {
		return nil
	}
	return strings.Split(list, ",")
}

// workloadTagKeys map a lowercased Kubernetes workload kind to the tag key the
// tagger, and therefore network monitoring, names it with.
var workloadTagKeys = map[string]string{
	"deployment":  tags.KubeDeployment,
	"statefulset": tags.KubeStatefulSet,
	"daemonset":   tags.KubeDaemonSet,
	"replicaset":  tags.KubeReplicaSet,
	"job":         tags.KubeJob,
	"cronjob":     tags.KubeCronjob,
	"rollout":     tags.KubeArgoRollout,
}

// workloadTags returns the tags of a workload under prefix:
// "<prefix>workload_kind" and "<prefix>workload_name", the same keys whatever
// the kind, and for a kind the tagger has a key for, its alias under that
// key, e.g. "client_kube_deployment:web".
func workloadTags(prefix string, w provider.Workload) []string {
	if w.Name == "" {
		return nil
	}
	out := []string{prefix + "workload_name:" + w.Name}
	if w.Kind != "" {
		out = append(out, prefix+"workload_kind:"+w.Kind)
	}
	if key, ok := workloadTagKeys[w.Kind]; ok {
		out = append(out, prefix+key+":"+w.Name)
	}
	return out
}

// endpointTags returns the tags of an end of a drop under prefix: the entity
// of an end that is not a pod, or the namespace, workload, ServiceAccount and
// provider tags of a pod.
func endpointTags(prefix string, e groupEndpoint) []string {
	if e.Entity != "" {
		return []string{prefix + "entity:" + e.Entity}
	}
	out := append([]string{prefix + tags.KubeNamespace + ":" + e.Namespace}, workloadTags(prefix, e.Workload)...)
	if e.ServiceAccount != "" {
		out = append(out, prefix+"kube_service_account:"+e.ServiceAccount)
	}
	return append(out, prefixed(prefix, splitTags(e.Tags))...)
}

// prefixed returns the tags under prefix.
func prefixed(prefix string, tags []string) []string {
	out := make([]string, 0, len(tags))
	for _, t := range tags {
		out = append(out, prefix+t)
	}
	return out
}

// reasonTags returns the tags of a drop reason, alike on every metric and
// event of the check: drop_reason, the CNI's name for it, and the provider's
// own tags of it.
func reasonTags(reason, providerTags string) []string {
	return append([]string{"drop_reason:" + reason}, splitTags(providerTags)...)
}

// policyTags returns the sorted, deduplicated tags identifying the policies
// the CNI reports as denying the packet, every one of which alone denies it,
// alike on the metric and the events:
//   - netpol_policy, its "<kind>/<namespace>/<name>", or "<kind>/<name>" for a
//     cluster-wide policy. A policy of unknown kind has none, as a namespaced
//     one would read as cluster-wide;
//   - netpol_policy_uid, the UID of its Kubernetes object, if it has one.
//
// A packet several policies denied carries the tags of each, so that every
// one of their counts is exact: each of them denied it. The metric still
// counts it once, as a single series holding all the values, but adding up a
// breakdown by policy therefore exceeds the total.
func policyTags(policies []provider.Policy) []string {
	var out []string
	for _, p := range policies {
		if ref := p.Ref(); ref != "" && p.Kind != "" {
			out = append(out, "netpol_policy:"+ref)
		}
		if p.UID != "" {
			out = append(out, "netpol_policy_uid:"+p.UID)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// dropMetricTags returns the tags of a series of the drops metric: what it
// takes to count drops per policy and per local workload and rank them, and
// no more. The remote end and the port are on the events.
func dropMetricTags(cniTag string, key metricKey) []string {
	out := []string{cniTag, "direction:" + string(key.Direction)}
	out = append(out, reasonTags(key.Reason, key.ReasonTags)...)
	out = append(out, endpointTags("", key.Local)...)
	if key.DenyKind != "" {
		out = append(out, "netpol_deny:"+string(key.DenyKind))
	}
	return append(out, splitTags(key.PolicyTags)...)
}

// localDropTagKeys are the tagger tags of the local pod reported with its
// drop events, under the prefix of its side and without one.
var localDropTagKeys = []string{
	tags.KubeService,
	tags.Env,
	tags.Service,
	tags.Version,
	tags.KubeAppName,
	tags.KubeAppInstance,
	tags.KubeAppComponent,
	tags.KubeAppPartOf,
}

// localPodTags returns the low-cardinality tagger tags of the given pod
// among localDropTagKeys, as "<key>:<value>".
func (c *Check) localPodTags(pk podKey) []string {
	pod, err := c.workloadmetaStore.GetKubernetesPodByName(pk.name, pk.namespace)
	if err != nil {
		log.Debugf("cannot resolve pod %s/%s for the %s check: %v", pk.namespace, pk.name, CheckName, err)
		return nil
	}

	tagList, err := c.tagger.Tag(types.NewEntityID(types.KubernetesPodUID, pod.EntityID.ID), types.LowCardinality)
	if err != nil {
		log.Debugf("no tags for pod %s/%s: %v", pk.namespace, pk.name, err)
		return nil
	}
	var out []string
	for _, t := range tagList {
		key, _, ok := strings.Cut(t, ":")
		if ok && slices.Contains(localDropTagKeys, key) {
			out = append(out, t)
		}
	}
	return out
}

// Tag prefixes of the ends of a drop, as in Cloud Network Monitoring: the
// client opened the connection. Replies are not reported as drops, so the
// source of a drop is always the client.
const (
	clientPrefix = "client_"
	serverPrefix = "server_"
)

// dropEventTags returns the tags of the event of a group of drops: what was
// dropped, why, the policies responsible, both ends, and the sampled pods
// and IPs.
func dropEventTags(cniTag string, key dropGroupKey, g dropGroup, localTags []string) []string {
	out := []string{
		cniTag,
		"direction:" + string(key.Direction),
		serverPrefix + "port:" + strconv.FormatUint(uint64(key.DstPort), 10),
		"protocol:" + key.Protocol,
	}
	out = append(out, reasonTags(key.Reason, key.ReasonTags)...)
	if key.DenyKind != "" {
		out = append(out, "netpol_deny:"+string(key.DenyKind))
	}
	out = append(out, splitTags(key.PolicyTags)...)

	// The tags of the local pod are on the events twice: under the prefix of
	// its side, and without a prefix as on the metric, so that one filter
	// selects the drops of a pod on both without knowing which side it is on.
	local, prefix := key.Src, clientPrefix
	if key.Direction == provider.DirectionIngress {
		local, prefix = key.Dst, serverPrefix
	}
	out = append(out, endpointTags("", local)...)
	out = append(out, localTags...)
	out = append(out, prefixed(prefix, localTags)...)

	for _, end := range []struct {
		prefix    string
		endpoint  groupEndpoint
		pods, ips samples
	}{
		{clientPrefix, key.Src, g.srcPods, g.srcIPs},
		{serverPrefix, key.Dst, g.dstPods, g.dstIPs},
	} {
		out = append(out, endpointTags(end.prefix, end.endpoint)...)
		for _, pod := range end.pods.values {
			if _, name, ok := strings.Cut(pod, "/"); ok {
				out = append(out, end.prefix+"pod_name:"+name)
			}
		}
		for _, ip := range end.ips.values {
			out = append(out, end.prefix+"ip:"+ip)
		}
	}
	return out
}

// describe names one end of a group of drops, e.g. "demo/web" for the pods
// of a workload, or "world".
func (e groupEndpoint) describe() string {
	switch {
	case e.Entity != "":
		return e.Entity
	case e.Workload.Name != "":
		return e.Namespace + "/" + e.Workload.Name
	default:
		return e.Namespace
	}
}

// aggregationKey is a stable hash of the key, grouping the events of a group
// across flushes.
func (k dropGroupKey) aggregationKey(cni string) string {
	h := fnv.New64a()
	for _, field := range []string{
		cni,
		k.Src.Namespace, k.Src.Workload.Kind, k.Src.Workload.Name, k.Src.ServiceAccount, k.Src.Tags, k.Src.Entity,
		k.Dst.Namespace, k.Dst.Workload.Kind, k.Dst.Workload.Name, k.Dst.ServiceAccount, k.Dst.Tags, k.Dst.Entity,
		strconv.FormatUint(uint64(k.DstPort), 10), k.Protocol, string(k.Direction), k.Reason, k.DeniedBy,
	} {
		_, _ = h.Write([]byte(field))
		_, _ = h.Write([]byte{0})
	}
	return fmt.Sprintf("%s:%x", CheckName, h.Sum64())
}

// dropEvent builds the event of a group of drops of the given CNI.
func dropEvent(cni provider.Factory, r groupReport, tags []string, host string) event.Event {
	key, g := r.key, r.group
	direction := "Outgoing"
	if key.Direction == provider.DirectionIngress {
		direction = "Incoming"
	}

	var policies string
	if refs := splitList(key.DeniedBy); len(refs) > 0 {
		policies = "\nDenied by: " + strings.Join(refs, ", ")
	} else if key.DenyKind == provider.DenyKindImplicit {
		policies = "\nNo rule allows it."
	}

	text := fmt.Sprintf("%s %s/%d: %d packets dropped (%s) from %s to %s between %s and %s.%s\n"+
		"Source pods: %s; IPs: %s\n"+
		"Destination pods: %s; IPs: %s",
		direction, strings.ToUpper(key.Protocol), key.DstPort, g.packets, key.Reason,
		key.Src.describe(), key.Dst.describe(),
		g.firstSeen.UTC().Format(time.RFC3339), g.lastSeen.UTC().Format(time.RFC3339),
		policies,
		g.srcPods, g.srcIPs, g.dstPods, g.dstIPs)

	return event.Event{
		Title: fmt.Sprintf("%s dropped %s/%d from %s to %s (%s)",
			cni.DisplayName, strings.ToUpper(key.Protocol), key.DstPort, key.Src.describe(), key.Dst.describe(), key.Reason),
		Text:           text,
		Ts:             g.lastSeen.Unix(),
		Host:           host,
		Priority:       event.PriorityNormal,
		Tags:           tags,
		AlertType:      event.AlertTypeWarning,
		AggregationKey: key.aggregationKey(cni.Name),
		SourceTypeName: CheckName,
		EventType:      CheckName,
	}
}

// flushDrops reports the drops of a CNI since the last flush: a count per
// metric key, on this node's host, and an event per group.
func (c *Check) flushDrops(s sender.Sender, cni *cniState) {
	cniTag := cni.cniTag()
	for _, mc := range cni.drops.drainCounts() {
		s.Count(metricDrops, float64(mc.count), c.hostname, dropMetricTags(cniTag, mc.key))
	}

	cache := make(map[podKey][]string)
	for _, r := range cni.drops.drainGroups(c.maxEventsPerFlush) {
		localTags, cached := cache[r.group.localPod]
		if !cached {
			localTags = c.localPodTags(r.group.localPod)
			cache[r.group.localPod] = localTags
		}
		s.Event(dropEvent(cni.factory, r, dropEventTags(cniTag, r.key, r.group, localTags), c.hostname))
	}

	checkTags := []string{cniTag}
	s.MonotonicCount(metricDropsOverflow, float64(cni.drops.Overflow()), c.hostname, checkTags)
	s.MonotonicCount(metricDropEventsOverflow, float64(cni.drops.EventOverflow()), c.hostname, checkTags)
}
