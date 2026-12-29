// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build kubelet

package cni

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	mocksender "github.com/DataDog/datadog-agent/pkg/aggregator/mocksender"
	"github.com/DataDog/datadog-agent/pkg/metrics/event"
	"github.com/DataDog/datadog-agent/pkg/util/cni/provider"
)

// testCNI is the CNI of the drops of the tests.
var testCNI = provider.Factory{Name: "cilium", DisplayName: "Cilium"}

// testDrop is a TCP drop from pod a-1 (10.0.0.1, Deployment a, identity
// 9730) to pod c-1 (10.0.0.3, Deployment c, identity 35303) on port 8080,
// which no policy allows, in the given direction.
func testDrop(direction provider.Direction) provider.Drop {
	return provider.Drop{
		Direction: direction,
		Protocol:  "tcp",
		DstPort:   8080,
		Source: provider.Endpoint{Namespace: "demo", PodName: "a-1", Workload: provider.Workload{Kind: "deployment", Name: "a"},
			ServiceAccount: "a-sa", IP: "10.0.0.1", Tags: []string{"cilium_identity:9730"}},
		Destination: provider.Endpoint{Namespace: "demo", PodName: "c-1", Workload: provider.Workload{Kind: "deployment", Name: "c"},
			ServiceAccount: "c-sa", IP: "10.0.0.3", Tags: []string{"cilium_identity:35303"}},
		Reason:     "policy_denied",
		ReasonTags: []string{"reason:Policy denied"},
		DenyKind:   provider.DenyKindImplicit,
	}
}

// fromPod returns an ingress testDrop from another pod of Deployment a.
func fromPod(i int) provider.Drop {
	d := testDrop(provider.DirectionIngress)
	d.Source.PodName = fmt.Sprintf("a-%d", i)
	d.Source.IP = fmt.Sprintf("10.0.1.%d", i)
	return d
}

// explicitDeny returns an ingress testDrop denied by the given policies.
func explicitDeny(policies ...provider.Policy) provider.Drop {
	d := testDrop(provider.DirectionIngress)
	d.Reason, d.ReasonTags = "policy_deny", []string{"reason:Policy denied by denylist"}
	d.DenyKind, d.DeniedBy = provider.DenyKindExplicit, policies
	return d
}

func TestWorkloadTags(t *testing.T) {
	for kind, alias := range map[string]string{
		"deployment":  "kube_deployment",
		"statefulset": "kube_stateful_set",
		"daemonset":   "kube_daemon_set",
		"cronjob":     "kube_cronjob",
		"rollout":     "kube_argo_rollout",
	} {
		assert.ElementsMatch(t, []string{"client_workload_kind:" + kind, "client_workload_name:web", "client_" + alias + ":web"},
			workloadTags("client_", provider.Workload{Kind: kind, Name: "web"}))
	}
	assert.ElementsMatch(t, []string{"workload_kind:clone", "workload_name:web"},
		workloadTags("", provider.Workload{Kind: "clone", Name: "web"}), "a kind without a tagger key has no alias")
	assert.Equal(t, []string{"workload_name:web"}, workloadTags("", provider.Workload{Name: "web"}), "no empty kind")
	assert.Empty(t, workloadTags("client_", provider.Workload{}))
}

func TestPolicyTags(t *testing.T) {
	policies := []provider.Policy{
		{Kind: "CiliumNetworkPolicy", Namespace: "demo", Name: "c-deny", UID: "b-uid"},
		{Kind: "CiliumClusterwideNetworkPolicy", Name: "deny-all", UID: "a-uid"},
		{Kind: "CiliumNetworkPolicy", Namespace: "demo", Name: "c-deny", UID: "b-uid"}, // duplicate
		{Namespace: "demo", Name: "no-kind", UID: "c-uid"},                             // would read as cluster-wide
		{Name: "built-in"}, // no Kubernetes object, no UID
	}
	want := []string{
		"netpol_policy:CiliumClusterwideNetworkPolicy/deny-all",
		"netpol_policy:CiliumNetworkPolicy/demo/c-deny",
		"netpol_policy_uid:a-uid", "netpol_policy_uid:b-uid", "netpol_policy_uid:c-uid",
	}
	assert.Equal(t, want, policyTags(policies), "sorted and deduplicated")
	slices.Reverse(policies)
	assert.Equal(t, want, policyTags(policies), "whatever the order the CNI names them in")
	assert.Equal(t, "CiliumClusterwideNetworkPolicy/deny-all,CiliumNetworkPolicy/demo/c-deny,built-in,demo/no-kind", policyRefs(policies))
	assert.Empty(t, policyTags(nil))
}

func TestDropTable(t *testing.T) {
	t0 := time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC)

	t.Run("drops between the same ends are bundled, with pod and IP samples", func(t *testing.T) {
		dt := newDropTable(0, time.Now)
		require.True(t, dt.observe(fromPod(1), t0))
		require.True(t, dt.observe(fromPod(2), t0.Add(time.Second)))
		require.True(t, dt.observe(fromPod(2), t0.Add(2*time.Second)))

		reports := dt.drainGroups(0)
		require.Len(t, reports, 1)
		g := reports[0].group
		assert.Equal(t, uint64(3), g.packets)
		assert.Equal(t, []string{"demo/a-1", "demo/a-2"}, g.srcPods.values)
		assert.Equal(t, []string{"10.0.1.1", "10.0.1.2"}, g.srcIPs.values)
		assert.Equal(t, []string{"demo/c-1"}, g.dstPods.values)
		assert.Equal(t, podKey{name: "c-1", namespace: "demo"}, g.localPod, "an ingress drop is attributed to its destination")
		assert.Equal(t, t0, g.firstSeen)
		assert.Equal(t, t0.Add(2*time.Second), g.lastSeen)
	})

	t.Run("every drain emits the groups since the previous one, and resets them", func(t *testing.T) {
		dt := newDropTable(0, time.Now)
		dt.observe(fromPod(1), t0)
		require.Len(t, dt.drainGroups(0), 1, "a group is emitted at the first flush after its drops")
		assert.Empty(t, dt.groups, "an emitted group is removed")
		assert.Empty(t, dt.drainGroups(0), "nothing without new drops")

		dt.observe(fromPod(1), t0.Add(20*time.Second))
		reports := dt.drainGroups(0)
		require.Len(t, reports, 1)
		assert.Equal(t, uint64(1), reports[0].group.packets, "only the drops since the previous drain")
	})

	t.Run("samples are capped", func(t *testing.T) {
		dt := newDropTable(0, time.Now)
		for i := range maxDropSamples + 2 {
			dt.observe(fromPod(i), t0)
		}
		g := dt.drainGroups(0)[0].group
		assert.Len(t, g.srcPods.values, maxDropSamples)
		assert.True(t, g.srcPods.truncated)
		assert.False(t, g.dstPods.truncated)
		assert.Equal(t, uint64(maxDropSamples+2), g.packets, "every drop is counted")
		assert.Contains(t, g.srcPods.String(), "(and more)")
	})

	t.Run("events beyond the per-flush cap are deferred, oldest first", func(t *testing.T) {
		dt := newDropTable(0, time.Now)
		for i, port := range []uint32{1, 2, 3} {
			d := testDrop(provider.DirectionIngress)
			d.DstPort = port
			dt.observe(d, t0.Add(time.Duration(i)*time.Second))
		}
		ports := func(reports []groupReport) []uint32 {
			var out []uint32
			for _, r := range reports {
				out = append(out, r.key.DstPort)
			}
			return out
		}
		assert.Equal(t, []uint32{1, 2}, ports(dt.drainGroups(2)))
		assert.Equal(t, []uint32{3}, ports(dt.drainGroups(2)), "the deferred event goes out at the next flush")
		assert.Len(t, dt.drainCounts(), 1, "ports do not split the metric")
	})

	t.Run("new metric keys beyond the cap are refused and counted", func(t *testing.T) {
		dt := newDropTable(1, time.Now)
		require.True(t, dt.observe(testDrop(provider.DirectionIngress), t0))
		assert.False(t, dt.observe(testDrop(provider.DirectionEgress), t0))
		assert.True(t, dt.observe(testDrop(provider.DirectionIngress), t0), "a tracked key is still counted")
		assert.Equal(t, uint64(1), dt.Overflow())
	})

	t.Run("a full group table does not lose metric counts", func(t *testing.T) {
		dt := newDropTable(1, time.Now)
		other := testDrop(provider.DirectionIngress)
		other.DstPort = 9090
		require.True(t, dt.observe(testDrop(provider.DirectionIngress), t0))
		assert.True(t, dt.observe(other, t0), "same metric key, new group")
		assert.Equal(t, uint64(0), dt.Overflow())
		assert.Equal(t, uint64(1), dt.EventOverflow())

		counts := dt.drainCounts()
		require.Len(t, counts, 1)
		assert.Equal(t, uint64(2), counts[0].count)
	})

	t.Run("as a sink, drops are timed by the table's clock", func(t *testing.T) {
		dt := newDropTable(0, func() time.Time { return t0 })
		dt.Drop(testDrop(provider.DirectionIngress))
		assert.Equal(t, t0, dt.drainGroups(0)[0].group.firstSeen)
	})
}

// callsOf returns the arguments of the calls made to a mock sender method.
func callsOf(s *mocksender.MockSender, method string) []mock.Arguments {
	var out []mock.Arguments
	for _, call := range s.Calls {
		if call.Method == method {
			out = append(out, call.Arguments)
		}
	}
	return out
}

// flushDropsOf observes the given drops at t0 in a new check, and flushes.
func flushDropsOf(t *testing.T, t0 time.Time, drops ...provider.Drop) *mocksender.MockSender {
	c := newTestCheck(t)
	cni := newTestCNIState(nil)
	for _, d := range drops {
		cni.drops.observe(d, t0)
	}
	s := mocksender.NewMockSender(t, "drops-test")
	s.SetupAcceptAll()
	c.flushDrops(s, cni)
	return s
}

func TestFlushDrops(t *testing.T) {
	t0 := time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC)

	t.Run("drops yield a low-cardinality count on the node's host and a bundled event", func(t *testing.T) {
		s := flushDropsOf(t, t0, fromPod(1), fromPod(2))

		counts := callsOf(s, "Count")
		require.Len(t, counts, 1)
		assert.Equal(t, "kubernetes.cni.packet_drops", counts[0].String(0))
		assert.Equal(t, 2.0, counts[0].Get(1))
		assert.Equal(t, "node-1", counts[0].String(2),
			"on the node's host: every node writes the series of a workload it runs pods of, and the backend would keep one of their points")
		assert.ElementsMatch(t, []string{
			"cni:cilium", "direction:ingress", "drop_reason:policy_denied", "reason:Policy denied",
			// The local end's provider tags, which the policies isolating
			// the pod are joined to, its namespace and workload, and the kind
			// of deny. No remote end: it would square the contexts.
			"cilium_identity:35303", "kube_namespace:demo",
			"workload_kind:deployment", "workload_name:c", "kube_deployment:c", "kube_service_account:c-sa", "netpol_deny:implicit",
		}, counts[0].Get(3), "no remote end or port tag; the host tags come with the host")

		events := callsOf(s, "Event")
		require.Len(t, events, 1)
		ev := events[0].Get(0).(event.Event)
		assert.Equal(t, "Cilium dropped TCP/8080 from demo/a to demo/c (policy_denied)", ev.Title)
		assert.Contains(t, ev.Text, "Incoming TCP/8080: 2 packets dropped (policy_denied) from demo/a to demo/c")
		assert.Contains(t, ev.Text, "No rule allows it.")
		assert.Contains(t, ev.Text, "Source pods: demo/a-1, demo/a-2; IPs: 10.0.1.1, 10.0.1.2")
		assert.Contains(t, ev.Text, "Destination pods: demo/c-1; IPs: 10.0.0.3")
		assert.Equal(t, "node-1", ev.Host)
		assert.Equal(t, event.AlertTypeWarning, ev.AlertType)
		assert.Equal(t, CheckName, ev.SourceTypeName)
		assert.Equal(t, CheckName, ev.EventType)
		assert.Equal(t, t0.Unix(), ev.Ts)
		assert.NotEmpty(t, ev.AggregationKey)
		assert.ElementsMatch(t, []string{
			"cni:cilium", "direction:ingress", "drop_reason:policy_denied", "reason:Policy denied", "server_port:8080", "protocol:tcp",
			"netpol_deny:implicit",
			// The local pod's tags, under the prefix of its side and
			// without one, as on the metric.
			"server_kube_service:c-svc", "server_env:prod",
			"kube_service:c-svc", "env:prod",
			"kube_namespace:demo", "workload_kind:deployment", "workload_name:c", "kube_deployment:c", "kube_service_account:c-sa", "cilium_identity:35303",
			"client_kube_namespace:demo", "client_cilium_identity:9730",
			"client_workload_kind:deployment", "client_workload_name:a", "client_kube_deployment:a", "client_kube_service_account:a-sa",
			"client_pod_name:a-1", "client_pod_name:a-2", "client_ip:10.0.1.1", "client_ip:10.0.1.2",
			"server_kube_namespace:demo", "server_cilium_identity:35303",
			"server_workload_kind:deployment", "server_workload_name:c", "server_kube_deployment:c", "server_kube_service_account:c-sa",
			"server_pod_name:c-1", "server_ip:10.0.0.3",
		}, ev.Tags)

		for _, args := range callsOf(s, "MonotonicCount") {
			assert.Equal(t, "node-1", args.String(2), "%s is reported per node", args.String(0))
			assert.Equal(t, []string{"cni:cilium"}, args.Get(3), "%s is tagged with its CNI", args.String(0))
		}
	})

	t.Run("the local end of an egress drop is the client", func(t *testing.T) {
		s := flushDropsOf(t, t0, testDrop(provider.DirectionEgress))

		metricTags := callsOf(s, "Count")[0].Get(3).([]string)
		assert.Contains(t, metricTags, "workload_name:a")
		ev := callsOf(s, "Event")[0].Get(0).(event.Event)
		assert.Subset(t, ev.Tags, metricTags, "a filter on the metric's tags selects its events")
		assert.Contains(t, ev.Tags, "client_workload_name:a")
		assert.Contains(t, ev.Tags, "server_workload_name:c")
		assert.NotContains(t, ev.Tags, "workload_name:c", "the remote end is only under its prefix")
	})

	t.Run("an explicit deny carries the name and UID of every policy that denied it", func(t *testing.T) {
		s := flushDropsOf(t, t0, explicitDeny(
			provider.Policy{Kind: "CiliumNetworkPolicy", Namespace: "demo", Name: "c-deny", UID: "c-deny-uid"},
			provider.Policy{Kind: "CiliumClusterwideNetworkPolicy", Name: "deny-a", UID: "deny-a-uid"},
		))

		counts := callsOf(s, "Count")
		require.Len(t, counts, 1, "a packet two policies denied is still one series, counted once")
		assert.Equal(t, 1.0, counts[0].Get(1))
		metricTags := counts[0].Get(3).([]string)
		// Both policies ride on the one series, so each one's own count is
		// exact. Adding up a breakdown by policy therefore exceeds the total,
		// which is what an ungrouped query reports.
		assert.Contains(t, metricTags, "netpol_policy:CiliumNetworkPolicy/demo/c-deny")
		assert.Contains(t, metricTags, "netpol_policy:CiliumClusterwideNetworkPolicy/deny-a", "cluster-wide: no namespace")
		assert.Contains(t, metricTags, "netpol_policy_uid:c-deny-uid")
		assert.Contains(t, metricTags, "netpol_policy_uid:deny-a-uid")
		assert.Contains(t, metricTags, "netpol_deny:explicit")

		// The event joins to those same series on the same tags.
		ev := callsOf(s, "Event")[0].Get(0).(event.Event)
		assert.Subset(t, ev.Tags, metricTags)
		assert.NotContains(t, ev.Text, "No rule allows it.")
		assert.Contains(t, ev.Text, "Denied by: CiliumClusterwideNetworkPolicy/deny-a, CiliumNetworkPolicy/demo/c-deny",
			"the text names them too")
	})

	t.Run("a policy without a UID is only tagged by name", func(t *testing.T) {
		s := flushDropsOf(t, t0, explicitDeny(provider.Policy{Kind: "CiliumNetworkPolicy", Namespace: "demo", Name: "c-deny"}))

		ev := callsOf(s, "Event")[0].Get(0).(event.Event)
		for _, tags := range [][]string{callsOf(s, "Count")[0].Get(3).([]string), ev.Tags} {
			assert.Contains(t, tags, "netpol_policy:CiliumNetworkPolicy/demo/c-deny")
			assert.NotContains(t, strings.Join(tags, ","), "netpol_policy_uid:")
		}
		assert.Contains(t, ev.Text, "Denied by: CiliumNetworkPolicy/demo/c-deny")
	})

	t.Run("an implicit deny carries no policy, only the local provider tags", func(t *testing.T) {
		s := flushDropsOf(t, t0, testDrop(provider.DirectionIngress))
		metricTags := strings.Join(callsOf(s, "Count")[0].Get(3).([]string), ",")
		assert.Contains(t, metricTags, "netpol_deny:implicit")
		assert.Contains(t, metricTags, "cilium_identity:35303",
			"no policy denied it, so it is attributed through the identity the policies select")
		assert.NotContains(t, metricTags, "netpol_policy", "no policy denied it")
	})

	t.Run("a drop that is not a policy verdict has no deny kind", func(t *testing.T) {
		d := testDrop(provider.DirectionIngress)
		d.Reason, d.ReasonTags, d.DenyKind = "missed_tail_call", nil, ""
		s := flushDropsOf(t, t0, d)
		metricTags := callsOf(s, "Count")[0].Get(3).([]string)
		assert.Contains(t, metricTags, "drop_reason:missed_tail_call")
		assert.NotContains(t, strings.Join(metricTags, ","), "netpol_deny:")
		assert.NotContains(t, strings.Join(metricTags, ","), "reason:Policy", "no provider reason tag")
	})

	t.Run("a local pod without a workload is still counted, with its namespace", func(t *testing.T) {
		d := testDrop(provider.DirectionIngress)
		d.Destination.Workload, d.Destination.ServiceAccount = provider.Workload{}, ""
		s := flushDropsOf(t, t0, d)
		counts := callsOf(s, "Count")
		require.Len(t, counts, 1)
		assert.Equal(t, 1.0, counts[0].Get(1))
		metricTags := strings.Join(counts[0].Get(3).([]string), ",")
		assert.Contains(t, metricTags, "cilium_identity:35303")
		assert.NotContains(t, metricTags, "kube_deployment:", "no workload, no workload tag")
		assert.NotContains(t, metricTags, "workload_", "no kind or name either")
		assert.NotContains(t, metricTags, "kube_service_account", "no ServiceAccount named, no tag")
		assert.Contains(t, metricTags, "kube_namespace:demo")
	})

	t.Run("a non-pod end is named by its entity", func(t *testing.T) {
		d := testDrop(provider.DirectionIngress)
		d.Source = provider.Endpoint{Entity: "world", IP: "93.184.216.34"}
		s := flushDropsOf(t, t0, d)

		metricTags := callsOf(s, "Count")[0].Get(3).([]string)
		assert.NotContains(t, strings.Join(metricTags, ","), "client_", "the remote end is on the events only")
		assert.NotContains(t, strings.Join(metricTags, ","), "_ip:", "no IP on the metric")

		ev := callsOf(s, "Event")[0].Get(0).(event.Event)
		assert.Contains(t, ev.Tags, "client_entity:world")
		assert.Contains(t, ev.Tags, "client_ip:93.184.216.34")
		assert.NotContains(t, strings.Join(ev.Tags, ","), "client_kube_namespace")
		assert.Equal(t, "Cilium dropped TCP/8080 from world to demo/c (policy_denied)", ev.Title)
	})

	t.Run("each flush sends the drops since the previous one, and nothing without new drops", func(t *testing.T) {
		c := newTestCheck(t)
		cni := newTestCNIState(nil)
		s := mocksender.NewMockSender(t, "drops-test-flushes")
		s.SetupAcceptAll()

		cni.drops.observe(testDrop(provider.DirectionIngress), t0)
		c.flushDrops(s, cni)
		c.flushDrops(s, cni)
		assert.Len(t, callsOf(s, "Count"), 1)
		assert.Len(t, callsOf(s, "Event"), 1)

		cni.drops.observe(testDrop(provider.DirectionIngress), t0.Add(20*time.Second))
		c.flushDrops(s, cni)
		assert.Len(t, callsOf(s, "Event"), 2)
	})
}

func TestAggregationKey(t *testing.T) {
	a, _ := groupKeyOf(testDrop(provider.DirectionIngress))
	other := testDrop(provider.DirectionIngress)
	other.DstPort = 9090
	b, _ := groupKeyOf(other)

	assert.Equal(t, a.aggregationKey("cilium"), a.aggregationKey("cilium"), "stable")
	assert.NotEqual(t, a.aggregationKey("cilium"), b.aggregationKey("cilium"), "per group")
	assert.NotEqual(t, a.aggregationKey("cilium"), a.aggregationKey("calico"), "per CNI")
}

// groupKeyOf returns the group key of a drop, through a table.
func groupKeyOf(d provider.Drop) (dropGroupKey, bool) {
	dt := newDropTable(0, time.Now)
	dt.Drop(d)
	reports := dt.drainGroups(0)
	if len(reports) != 1 {
		return dropGroupKey{}, false
	}
	return reports[0].key, true
}
