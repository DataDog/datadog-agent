// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

// Package securityprofile holds security profiles related files
package securityprofile

// This file holds the functional tests of the workload profile contract, the "Workload Profiles"
// specification, driven through the security profile manager: one profile per image name x image tag
// with its header, one security profile per image name holding every profile of the image, the
// eviction tick, the per tag anomaly cooldown, and the activity dumps sent to the backend, one per
// profile.

import (
	"encoding/json"
	"net"
	"path/filepath"
	"slices"
	"sort"
	"testing"
	"time"

	adproto "github.com/DataDog/agent-payload/v5/cws/dumpsv1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/atomic"
	"golang.org/x/sys/unix"

	"github.com/DataDog/datadog-agent/pkg/security/config"
	"github.com/DataDog/datadog-agent/pkg/security/resolvers/mount"
	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
	activity_tree "github.com/DataDog/datadog-agent/pkg/security/security_profile/activity_tree"
	"github.com/DataDog/datadog-agent/pkg/security/security_profile/profile"
	"github.com/DataDog/datadog-agent/pkg/security/security_profile/storage"
)

const (
	wpTag1 = "7.2"
	wpTag2 = "7.4"
	wpHost = "spec-host"
)

// wpDump is an activity dump the manager sent to the backend.
type wpDump struct {
	imageName string
	imageTag  string
	header    map[string]any
	dump      *adproto.SecDump
}

type wpDumpHandler struct {
	t     *testing.T
	dumps []wpDump
}

func (h *wpDumpHandler) HandleActivityDump(imageName string, imageTag string, header []byte, data []byte) error {
	dump := &adproto.SecDump{}
	require.NoError(h.t, dump.UnmarshalVT(data))
	var decodedHeader map[string]any
	require.NoError(h.t, json.Unmarshal(header, &decodedHeader))
	h.dumps = append(h.dumps, wpDump{imageName: imageName, imageTag: imageTag, header: decodedHeader, dump: dump})
	return nil
}

func (h *wpDumpHandler) byTag() map[string]wpDump {
	out := make(map[string]wpDump, len(h.dumps))
	for _, d := range h.dumps {
		out[d.imageTag] = d
	}
	return out
}

// newWPManager returns a manager tracking every event type of the specification, that sends its dumps to the
// returned handler.
func newWPManager(t *testing.T) (*ManagerV2, *wpDumpHandler, *[]*model.Event) {
	t.Helper()
	m, anomalies := newInsertionTestManagerV2(t)
	m.config.RuntimeSecurity.SecurityProfileV2EventTypes = []model.EventType{
		model.ExecEventType, model.FileOpenEventType, model.DNSEventType, model.BindEventType, model.ConnectEventType,
		model.SyscallsEventType, model.CapabilitiesEventType, model.FileMountEventType,
	}
	m.config.RuntimeSecurity.SecurityProfileNodeEvictionTimeout = time.Hour
	m.config.RuntimeSecurity.AnomalyDetectionEventCooldown = time.Minute
	m.config.RuntimeSecurity.SecurityProfileV2ProfileReportingDelayTimeBased = true
	m.config.RuntimeSecurity.SecurityProfileV2ProfileReportingDelayDuration = 0
	m.hostname = wpHost
	if m.evictionRuns == nil {
		m.evictionRuns = atomic.NewUint64(0)
	}
	if m.evictionNodesEvicted == nil {
		m.evictionNodesEvicted = atomic.NewUint64(0)
	}

	mr, err := mount.NewResolver(nil, nil, mount.ResolverOpts{})
	require.NoError(t, err)
	m.resolvers.MountResolver = mr

	handler := &wpDumpHandler{t: t}
	remote, err := storage.NewActivityDumpRemoteStorageForwarder(handler)
	require.NoError(t, err)
	m.remoteStorage = remote
	m.configuredStorageRequests = perFormatStorageRequests([]config.StorageRequest{
		config.NewStorageRequest(config.RemoteStorage, config.Protobuf, false, ""),
	})
	return m, handler, anomalies
}

// wpEvent returns an event of the test container running the image tag, at the provided time.
func wpEvent(eventType model.EventType, imageTag string, at time.Time, extraTags ...string) *model.Event {
	event := newTestEventV2(eventType, imageTag, "known")
	event.Timestamp = at
	event.TimestampRaw = uint64(at.UnixNano())
	event.ProcessCacheEntry.ContainerContext.Tags = append(event.ProcessCacheEntry.ContainerContext.Tags, extraTags...)
	event.ProcessCacheEntry.Process.ExecTime = at
	return event
}

func wpOpen(imageTag string, at time.Time, path string, extraTags ...string) *model.Event {
	event := wpEvent(model.FileOpenEventType, imageTag, at, extraTags...)
	event.Open.File.PathnameStr = path
	event.Open.File.BasenameStr = filepath.Base(path)
	return event
}

func wpDNS(imageTag string, at time.Time, qname string, qtype uint16) *model.Event {
	event := wpEvent(model.DNSEventType, imageTag, at)
	event.DNS.Question = model.DNSQuestion{Name: qname, Type: qtype, Class: 1, Size: 32, Count: 1}
	return event
}

func wpSyscalls(imageTag string, at time.Time, syscalls ...model.Syscall) *model.Event {
	event := wpEvent(model.SyscallsEventType, imageTag, at)
	event.Syscalls.Syscalls = syscalls
	return event
}

func wpConnect(imageTag string, at time.Time, ip string, port uint16) *model.Event {
	event := wpEvent(model.ConnectEventType, imageTag, at)
	event.Connect.AddrFamily = unix.AF_INET
	event.Connect.Addr = model.IPPortContext{IPNet: net.IPNet{IP: net.ParseIP(ip).To4(), Mask: net.CIDRMask(32, 32)}, Port: port}
	event.Connect.Protocol = unix.IPPROTO_TCP
	return event
}

func wpMount(imageTag string, at time.Time, mountPoint string) *model.Event {
	event := wpEvent(model.FileMountEventType, imageTag, at)
	event.Mount.Mount.Path = mountPoint
	event.Mount.Mount.RootStr = "/"
	event.Mount.Mount.FSType = "ext4"
	return event
}

func wpInsert(t *testing.T, m *ManagerV2, event *model.Event) *profile.Profile {
	t.Helper()
	p, _, _ := m.insertEventIntoProfile(event)
	require.NotNil(t, p, "the event should be inserted")
	return p
}

func wpHeader(t *testing.T, p *profile.Profile, tag string) *profile.VersionContext {
	t.Helper()
	ctx, ok := p.GetVersionContext(tag)
	require.True(t, ok, "the security profile should hold the header of %s", tag)
	return ctx
}

// wpWalkNodeBases calls fn with the node base of every node of the dump, with a label naming the node.
func wpWalkNodeBases(dump *adproto.SecDump, fn func(label string, base *adproto.NodeBase)) {
	var walkFile func(label string, file *adproto.FileActivityNode)
	walkFile = func(label string, file *adproto.FileActivityNode) {
		label += "/" + file.GetName()
		fn(label, file.GetNodeBase())
		for _, child := range file.GetChildren() {
			walkFile(label, child)
		}
	}
	var walkProcess func(node *adproto.ProcessActivityNode)
	walkProcess = func(node *adproto.ProcessActivityNode) {
		label := node.GetProcess().GetFile().GetPath()
		fn(label, node.GetNodeBase())
		for _, file := range node.GetFiles() {
			walkFile(label+" file ", file)
		}
		for _, dns := range node.GetDnsNames() {
			name := ""
			if len(dns.GetRequests()) > 0 {
				name = dns.GetRequests()[0].GetName()
			}
			fn(label+" dns "+name, dns.GetNodeBase())
		}
		for _, sock := range node.GetSockets() {
			for _, bind := range sock.GetBind() {
				fn(label+" bind", bind.GetNodeBase())
			}
			for _, connect := range sock.GetConnect() {
				fn(label+" connect", connect.GetNodeBase())
			}
		}
		for _, sc := range node.GetSyscallNodes() {
			fn(label+" syscall", sc.GetNodeBase())
		}
		for _, capability := range node.GetCapabilityNodes() {
			fn(label+" capability", capability.GetNodeBase())
		}
		for _, child := range node.GetChildren() {
			walkProcess(child)
		}
	}
	for _, root := range dump.GetTree() {
		walkProcess(root)
	}
	for _, mount := range dump.GetMounts() {
		fn("mount "+mount.GetMountPoint(), mount.GetNodeBase())
	}
}

func wpDumpFiles(dump *adproto.SecDump) []string {
	var out []string
	var walkFile func(prefix string, file *adproto.FileActivityNode)
	walkFile = func(prefix string, file *adproto.FileActivityNode) {
		path := prefix + "/" + file.GetName()
		if len(file.GetChildren()) == 0 {
			out = append(out, path)
		}
		for _, child := range file.GetChildren() {
			walkFile(path, child)
		}
	}
	var walkProcess func(node *adproto.ProcessActivityNode)
	walkProcess = func(node *adproto.ProcessActivityNode) {
		for _, file := range node.GetFiles() {
			walkFile("", file)
		}
		for _, child := range node.GetChildren() {
			walkProcess(child)
		}
	}
	for _, root := range dump.GetTree() {
		walkProcess(root)
	}
	sort.Strings(out)
	return out
}

func wpDumpSyscalls(dump *adproto.SecDump) []int32 {
	var out []int32
	var walkProcess func(node *adproto.ProcessActivityNode)
	walkProcess = func(node *adproto.ProcessActivityNode) {
		for _, sc := range node.GetSyscallNodes() {
			out = append(out, sc.GetSyscall())
		}
		for _, child := range node.GetChildren() {
			walkProcess(child)
		}
	}
	for _, root := range dump.GetTree() {
		walkProcess(root)
	}
	slices.Sort(out)
	return out
}

func wpDumpDNSRequestTypes(dump *adproto.SecDump, qname string) []uint32 {
	var out []uint32
	var walkProcess func(node *adproto.ProcessActivityNode)
	walkProcess = func(node *adproto.ProcessActivityNode) {
		for _, dns := range node.GetDnsNames() {
			for _, request := range dns.GetRequests() {
				if request.GetName() == qname {
					out = append(out, request.GetType())
				}
			}
		}
		for _, child := range node.GetChildren() {
			walkProcess(child)
		}
	}
	for _, root := range dump.GetTree() {
		walkProcess(root)
	}
	slices.Sort(out)
	return out
}

// --- One profile per image name x image tag, one security profile per image name ---

// The security profile is one per image name: it holds one header per image tag, and the profile of each tag.
func TestWorkloadProfileSpec_OneSecurityProfilePerImageName(t *testing.T) {
	m, _, _ := newWPManager(t)
	now := time.Now()
	p1 := wpInsert(t, m, wpEvent(model.ExecEventType, wpTag1, now))
	p2 := wpInsert(t, m, wpEvent(model.ExecEventType, wpTag2, now))
	require.Same(t, p1, p2, "the profiles of the tags of an image live in one security profile")
	assert.Len(t, m.profiles, 1)
	assert.ElementsMatch(t, []string{wpTag1, wpTag2}, p1.GetVersions(), "one header per image tag")
	imageName, _ := p1.GetImageNameTag()
	assert.Equal(t, testImageName, imageName)
}

// A workload image that carries no tag is stored under latest.
func TestWorkloadProfileSpec_HeaderImageTagDefaultsToLatest(t *testing.T) {
	m, _, _ := newWPManager(t)
	event := wpEvent(model.ExecEventType, wpTag1, time.Now())
	event.ProcessCacheEntry.ContainerContext.Tags = []string{"image_name:" + testImageName}
	p := wpInsert(t, m, event)
	assert.Equal(t, []string{"latest"}, p.GetVersions())
}

// The first seen of a header is set once, to the timestamp of the first event that created the profile. Its last
// seen is the timestamp of the most recent event inserted into the profile, or that refreshed a node already in it.
func TestWorkloadProfileSpec_HeaderFirstAndLastSeen(t *testing.T) {
	m, _, _ := newWPManager(t)
	base := time.Now().Add(-time.Hour)
	p := wpInsert(t, m, wpEvent(model.ExecEventType, wpTag1, base))
	header := wpHeader(t, p, wpTag1)
	assert.Equal(t, uint64(base.UnixNano()), header.FirstSeenNano, "the first seen is the timestamp of the first event")
	assert.Equal(t, uint64(base.UnixNano()), header.LastSeenNano)

	wpInsert(t, m, wpOpen(wpTag1, base.Add(time.Minute), "/tmp/a"))
	wpInsert(t, m, wpEvent(model.ExecEventType, wpTag1, base.Add(2*time.Minute)))
	header = wpHeader(t, p, wpTag1)
	assert.Equal(t, uint64(base.UnixNano()), header.FirstSeenNano, "a later event does not move the first seen")
	assert.Equal(t, uint64(base.Add(2*time.Minute).UnixNano()), header.LastSeenNano, "refreshing a known node sets the last seen")

	// an event the profile doesn't track isn't inserted, and doesn't move the header
	untracked := wpEvent(model.IMDSEventType, wpTag1, base.Add(3*time.Minute))
	untracked.IMDS.Type = model.IMDSRequestType
	untracked.IMDS.URL = "http://169.254.169.254/latest/meta-data/"
	m.insertEventIntoProfile(untracked)
	header = wpHeader(t, p, wpTag1)
	assert.Equal(t, uint64(base.Add(2*time.Minute).UnixNano()), header.LastSeenNano, "an event that wasn't inserted doesn't move the last seen")

	// the header of a tag only follows the events of its tag
	wpInsert(t, m, wpEvent(model.ExecEventType, wpTag2, base.Add(4*time.Minute)))
	assert.Equal(t, uint64(base.Add(2*time.Minute).UnixNano()), wpHeader(t, p, wpTag1).LastSeenNano)
	assert.Equal(t, uint64(base.Add(4*time.Minute).UnixNano()), wpHeader(t, p, wpTag2).FirstSeenNano)
}

// The last seen of a header stays at least as recent as the last seen of every node of its profile.
func TestWorkloadProfileSpec_HeaderLastSeenCoversNodes(t *testing.T) {
	m, _, _ := newWPManager(t)
	base := time.Now().Add(-time.Hour)
	var p *profile.Profile
	for i, event := range []*model.Event{
		wpEvent(model.ExecEventType, wpTag1, base),
		wpOpen(wpTag1, base.Add(time.Second), "/tmp/a"),
		wpDNS(wpTag1, base.Add(2*time.Second), "replica.redis.local", 1),
		wpConnect(wpTag1, base.Add(3*time.Second), "10.0.1.8", 6379),
		wpSyscalls(wpTag1, base.Add(4*time.Second), model.SysOpenat),
		wpMount(wpTag1, base.Add(5*time.Second), "/data"),
		wpOpen(wpTag2, base.Add(6*time.Second), "/tmp/b"),
	} {
		p = wpInsert(t, m, event)
		_ = i
	}
	for _, tag := range []string{wpTag1, wpTag2} {
		header := wpHeader(t, p, tag)
		dumps := profileNodeBases(p)
		id := p.ActivityTree.GetImageTagID(tag)
		for _, node := range dumps {
			if _, lastSeen, ok := node.GetSeenTimes(id); ok {
				assert.GreaterOrEqual(t, int64(header.LastSeenNano), lastSeen, "the header of %s should be at least as recent as its nodes", tag)
			}
		}
	}
}

// profileNodeBases returns the node base of every node of the security profile.
func profileNodeBases(p *profile.Profile) []*activity_tree.NodeBase {
	var out []*activity_tree.NodeBase
	var walkFile func(fn *activity_tree.FileNode)
	walkFile = func(fn *activity_tree.FileNode) {
		out = append(out, &fn.NodeBase)
		for _, child := range fn.Children {
			walkFile(child)
		}
	}
	var walkProcess func(pn *activity_tree.ProcessNode)
	walkProcess = func(pn *activity_tree.ProcessNode) {
		out = append(out, &pn.NodeBase)
		for _, fn := range pn.Files {
			walkFile(fn)
		}
		for _, dns := range pn.DNSNames {
			out = append(out, &dns.NodeBase)
		}
		for _, sock := range pn.Sockets {
			out = append(out, &sock.NodeBase)
			for _, bind := range sock.Bind {
				out = append(out, &bind.NodeBase)
			}
			for _, connect := range sock.Connect {
				out = append(out, &connect.NodeBase)
			}
		}
		for _, sc := range pn.Syscalls {
			out = append(out, &sc.NodeBase)
		}
		for _, capability := range pn.Capabilities {
			out = append(out, &capability.NodeBase)
		}
		for _, child := range pn.Children {
			walkProcess(child)
		}
	}
	for _, root := range p.ActivityTree.ProcessNodes {
		walkProcess(root)
	}
	for _, mount := range p.ActivityTree.Mounts {
		out = append(out, &mount.NodeBase)
	}
	return out
}

// The tags of a header are the tags of the workloads that ran this profile. A string already present is not added
// again, two values of the same name are both kept, and short_image is one of these tags.
func TestWorkloadProfileSpec_HeaderTags(t *testing.T) {
	m, _, _ := newWPManager(t)
	now := time.Now()
	p := wpInsert(t, m, wpEvent(model.ExecEventType, wpTag1, now, "short_image:redis", "env:prod"))
	wpInsert(t, m, wpEvent(model.ExecEventType, wpTag1, now, "short_image:redis", "env:prod"))
	wpInsert(t, m, wpEvent(model.ExecEventType, wpTag1, now, "short_image:redis", "env:staging"))
	wpInsert(t, m, wpEvent(model.ExecEventType, wpTag2, now, "short_image:redis", "env:dev"))

	tags := wpHeader(t, p, wpTag1).Tags
	assert.ElementsMatch(t, []string{"image_name:" + testImageName, "image_tag:" + wpTag1, "short_image:redis", "env:prod", "env:staging"}, tags)
	assert.NotContains(t, tags, "env:dev", "a header only holds the tags of the workloads of its tag")
}

// The syscalls of a header hold one nr per syscall node of its profile, each nr once. The list only grows: the
// eviction of the syscall nodes does not remove their nr.
func TestWorkloadProfileSpec_HeaderSyscalls(t *testing.T) {
	m, _, _ := newWPManager(t)
	base := time.Now().Add(-2 * time.Hour)
	p := wpInsert(t, m, wpSyscalls(wpTag1, base, model.SysOpenat, model.SysWrite))
	wpInsert(t, m, wpSyscalls(wpTag1, base.Add(time.Second), model.SysOpenat))
	wpInsert(t, m, wpSyscalls(wpTag2, base.Add(time.Second), model.SysRead))

	expected := []uint32{uint32(model.SysWrite), uint32(model.SysOpenat)}
	slices.Sort(expected)
	assert.Equal(t, expected, wpHeader(t, p, wpTag1).Syscalls)
	assert.Equal(t, []uint32{uint32(model.SysRead)}, wpHeader(t, p, wpTag2).Syscalls)

	// the nodes are too old: the eviction removes them, the header keeps their nr
	m.evictUnusedNodes()
	for _, node := range profileNodeBases(p) {
		assert.False(t, node.HasImageTag(p.ActivityTree.GetImageTagID(wpTag1)), "the nodes of %s are evicted", wpTag1)
	}
	assert.Equal(t, expected, wpHeader(t, p, wpTag1).Syscalls, "the syscall list of a header only grows")

	// the header syscalls are the ones the local security profile format persists
	raw, err := p.Encode(config.Profile)
	require.NoError(t, err)
	decoded := &adproto.SecurityProfile{}
	require.NoError(t, decoded.UnmarshalVT(raw.Bytes()))
	require.Contains(t, decoded.GetProfileContexts(), wpTag1)
	assert.Equal(t, expected, decoded.GetProfileContexts()[wpTag1].GetSyscalls())
}

// A header stays for the life of its profile: the eviction of its nodes does not remove it.
func TestWorkloadProfileSpec_HeaderSurvivesNodeEviction(t *testing.T) {
	m, handler, _ := newWPManager(t)
	base := time.Now().Add(-2 * time.Hour)
	p := wpInsert(t, m, wpOpen(wpTag1, base, "/tmp/a", "env:prod"))
	wpInsert(t, m, wpOpen(wpTag2, time.Now(), "/tmp/b"))

	m.evictUnusedNodes()
	header := wpHeader(t, p, wpTag1)
	assert.Equal(t, uint64(base.UnixNano()), header.FirstSeenNano)
	assert.Contains(t, header.Tags, "env:prod")

	// its profile is still sent, even with no node left
	m.persistAllProfiles()
	dumps := handler.byTag()
	require.Contains(t, dumps, wpTag1, "a profile without nodes is still sent with its header")
	assert.Empty(t, dumps[wpTag1].dump.GetTree())
}

// Evicting an image tag from the security profile removes its header and every trace of it in the tree. The
// security profile stays while at least one of its profiles lives.
func TestWorkloadProfileSpec_ImageTagEviction(t *testing.T) {
	m, handler, _ := newWPManager(t)
	m.config.RuntimeSecurity.SecurityProfileMaxImageTags = 1
	base := time.Now().Add(-time.Minute)
	p := wpInsert(t, m, wpOpen(wpTag1, base, "/tmp/a"))
	wpInsert(t, m, wpOpen(wpTag2, base.Add(time.Second), "/tmp/b"))

	assert.Equal(t, []string{wpTag2}, p.GetVersions())
	assert.Equal(t, uint64(0), p.ActivityTree.GetImageTagID(wpTag1))
	m.persistAllProfiles()
	require.Len(t, handler.dumps, 1)
	assert.Equal(t, wpTag2, handler.dumps[0].imageTag)
}

// --- Eviction tick ---

// The eviction tick removes the nodes too old for a tag, keeps the others, and never evicts mount nodes.
func TestWorkloadProfileSpec_EvictionTick(t *testing.T) {
	m, _, _ := newWPManager(t)
	old := time.Now().Add(-2 * time.Hour)
	now := time.Now()
	p := wpInsert(t, m, wpOpen(wpTag1, old, "/tmp/old"))
	wpInsert(t, m, wpOpen(wpTag1, now, "/tmp/new"))
	wpInsert(t, m, wpOpen(wpTag2, old, "/tmp/new"))
	wpInsert(t, m, wpMount(wpTag1, old, "/data"))

	m.evictUnusedNodes()
	tag1, tag2 := p.ActivityTree.GetImageTagID(wpTag1), p.ActivityTree.GetImageTagID(wpTag2)
	var files []string
	for _, root := range p.ActivityTree.ProcessNodes {
		if tmp, ok := root.Files["tmp"]; ok {
			for name, file := range tmp.Children {
				files = append(files, name)
				if name == "new" {
					assert.True(t, file.HasImageTag(tag1), "/tmp/new is recent for %s", wpTag1)
					assert.False(t, file.HasImageTag(tag2), "/tmp/new is too old for %s", wpTag2)
				}
			}
		}
	}
	assert.Equal(t, []string{"new"}, files)
	require.Len(t, p.ActivityTree.Mounts, 1, "a mount node is never evicted by the tick")
	assert.True(t, p.ActivityTree.Mounts[0].HasImageTag(tag1))
}

// --- Last anomaly sent, per image tag ---

// last anomaly sent is stored per image tag: an anomaly sent for a tag doesn't start the cooldown of the others.
func TestWorkloadProfileSpec_AnomalyCooldownPerTag(t *testing.T) {
	m, _, anomalies := newWPManager(t)
	base := time.Now().Add(-time.Hour)
	p := wpInsert(t, m, wpEvent(model.ExecEventType, wpTag1, base))
	p.Metadata.Start = base.Add(-time.Hour)

	// a new activity under 7.2 is an anomaly, it starts the cooldown of 7.2
	m.onEventTagsResolved(wpOpen(wpTag1, base.Add(time.Second), "/tmp/a"))
	require.Len(t, *anomalies, 1)

	// the same activity, seen by 7.4 for the first time after the cooldown of 7.2: 7.4 never sent an anomaly for
	// this node, the cooldown of 7.2 doesn't apply to it
	m.onEventTagsResolved(wpOpen(wpTag2, base.Add(10*time.Minute), "/tmp/a"))
	assert.Len(t, *anomalies, 1, "the cooldown of %s isn't the cooldown of %s", wpTag1, wpTag2)

	// 7.2 sees it again after its cooldown: the anomaly is sent again
	m.onEventTagsResolved(wpOpen(wpTag1, base.Add(20*time.Minute), "/tmp/a"))
	assert.Len(t, *anomalies, 2, "the cooldown of %s expired", wpTag1)

	// the dumps carry the last anomaly sent of their own tag
	handler := &wpDumpHandler{t: t}
	remote, err := storage.NewActivityDumpRemoteStorageForwarder(handler)
	require.NoError(t, err)
	m.remoteStorage = remote
	m.persistAllProfiles()
	dumps := handler.byTag()
	require.Contains(t, dumps, wpTag1)
	require.Contains(t, dumps, wpTag2)
	var sent1, sent2 uint64
	wpWalkNodeBases(dumps[wpTag1].dump, func(label string, base *adproto.NodeBase) {
		if label == "/usr/bin/proc file /tmp/a" {
			sent1 = base.GetLastAnomalySent()
		}
	})
	wpWalkNodeBases(dumps[wpTag2].dump, func(label string, base *adproto.NodeBase) {
		if label == "/usr/bin/proc file /tmp/a" {
			sent2 = base.GetLastAnomalySent()
		}
	})
	assert.Equal(t, uint64(base.Add(20*time.Minute).UnixNano()), sent1)
	assert.Zero(t, sent2, "no anomaly was sent for %s", wpTag2)
}

// --- What we send to the backend ---

// At each tick, every profile is sent in its own activity dump: one dump per image tag, carrying the image name and
// the image tag of the profile.
func TestWorkloadProfileSpec_OneDumpPerProfile(t *testing.T) {
	m, handler, _ := newWPManager(t)
	now := time.Now()
	wpInsert(t, m, wpOpen(wpTag1, now, "/tmp/a"))
	wpInsert(t, m, wpOpen(wpTag2, now, "/tmp/b"))

	m.persistAllProfiles()
	require.Len(t, handler.dumps, 2, "one dump per image tag")
	dumps := handler.byTag()
	require.Contains(t, dumps, wpTag1)
	require.Contains(t, dumps, wpTag2)
	for _, d := range handler.dumps {
		assert.Equal(t, testImageName, d.imageName)
	}

	// the next tick sends them again
	m.persistAllProfiles()
	assert.Len(t, handler.dumps, 4)
}

// A dump is a snapshot of one profile: it holds the nodes of its image tag only, and each node holds the seen entry
// of that tag only.
func TestWorkloadProfileSpec_DumpHoldsOnlyItsTag(t *testing.T) {
	m, handler, _ := newWPManager(t)
	base := time.Now().Add(-time.Minute)
	wpInsert(t, m, wpOpen(wpTag1, base, "/tmp/shared"))
	wpInsert(t, m, wpOpen(wpTag2, base.Add(time.Second), "/tmp/shared"))
	wpInsert(t, m, wpOpen(wpTag1, base.Add(2*time.Second), "/tmp/only-7.2"))
	wpInsert(t, m, wpOpen(wpTag2, base.Add(3*time.Second), "/tmp/only-7.4"))
	wpInsert(t, m, wpDNS(wpTag1, base.Add(4*time.Second), "replica.redis.local", 1))
	wpInsert(t, m, wpDNS(wpTag2, base.Add(5*time.Second), "replica.redis.local", 28))
	wpInsert(t, m, wpSyscalls(wpTag1, base.Add(6*time.Second), model.SysOpenat))
	wpInsert(t, m, wpSyscalls(wpTag2, base.Add(7*time.Second), model.SysRead))
	wpInsert(t, m, wpConnect(wpTag2, base.Add(8*time.Second), "10.0.1.8", 6379))
	wpInsert(t, m, wpMount(wpTag1, base, "/data"))
	wpInsert(t, m, wpMount(wpTag2, base, "/cache"))

	m.persistAllProfiles()
	dumps := handler.byTag()
	require.Contains(t, dumps, wpTag1)
	require.Contains(t, dumps, wpTag2)

	assert.Equal(t, []string{"/tmp/only-7.2", "/tmp/shared"}, wpDumpFiles(dumps[wpTag1].dump))
	assert.Equal(t, []string{"/tmp/only-7.4", "/tmp/shared"}, wpDumpFiles(dumps[wpTag2].dump))
	assert.Equal(t, []uint32{1}, wpDumpDNSRequestTypes(dumps[wpTag1].dump, "replica.redis.local"))
	assert.Equal(t, []uint32{28}, wpDumpDNSRequestTypes(dumps[wpTag2].dump, "replica.redis.local"))
	assert.Equal(t, []int32{int32(model.SysOpenat)}, wpDumpSyscalls(dumps[wpTag1].dump))
	assert.Equal(t, []int32{int32(model.SysRead)}, wpDumpSyscalls(dumps[wpTag2].dump))

	for tag, d := range dumps {
		wpWalkNodeBases(d.dump, func(label string, base *adproto.NodeBase) {
			keys := make([]string, 0, len(base.GetSeen()))
			for key := range base.GetSeen() {
				keys = append(keys, key)
			}
			assert.Equal(t, []string{tag}, keys, "%s: the node of the dump of %s holds the seen entry of %s only", label, tag, tag)
		})
		var sockets int
		for _, root := range d.dump.GetTree() {
			sockets += len(root.GetSockets())
		}
		var mounts []string
		for _, mount := range d.dump.GetMounts() {
			mounts = append(mounts, mount.GetMountPoint())
		}
		if tag == wpTag1 {
			assert.Equal(t, []string{"/data"}, mounts)
			assert.Zero(t, sockets, "%s has no socket", tag)
		} else {
			assert.Equal(t, []string{"/cache"}, mounts)
			assert.Equal(t, 1, sockets)
		}
	}

	// the seen entry of a shared node keeps the times of the tag of the dump
	for tag, at := range map[string]time.Time{wpTag1: base, wpTag2: base.Add(time.Second)} {
		wpWalkNodeBases(dumps[tag].dump, func(label string, nodeBase *adproto.NodeBase) {
			if label == "/usr/bin/proc file /tmp/shared" {
				times := nodeBase.GetSeen()[tag]
				require.NotNil(t, times)
				assert.Equal(t, uint64(at.UnixNano()), times.GetFirstSeen())
				assert.Equal(t, uint64(at.UnixNano()), times.GetLastSeen())
			}
		})
	}
}

// The dump of a profile carries its header in the fields of the activity dump: the host, the service and the source,
// the tags of its header only, and the first seen and last seen of its header as the start and end of the dump.
func TestWorkloadProfileSpec_DumpCarriesHeader(t *testing.T) {
	m, handler, _ := newWPManager(t)
	base := time.Now().Add(-time.Hour)
	p := wpInsert(t, m, wpOpen(wpTag1, base, "/tmp/a", "service:redis", "env:prod"))
	wpInsert(t, m, wpOpen(wpTag1, base.Add(time.Minute), "/tmp/b", "service:redis", "env:prod"))
	wpInsert(t, m, wpOpen(wpTag2, base.Add(2*time.Minute), "/tmp/c", "service:redis-next", "env:dev"))

	m.persistAllProfiles()
	dumps := handler.byTag()
	require.Contains(t, dumps, wpTag1)
	require.Contains(t, dumps, wpTag2)

	for tag, service := range map[string]string{wpTag1: "redis", wpTag2: "redis-next"} {
		d := dumps[tag]
		header := wpHeader(t, p, tag)
		assert.Equal(t, wpHost, d.dump.GetHost(), "%s: the dump carries the host", tag)
		assert.Equal(t, ActivityDumpSource, d.dump.GetSource())
		assert.Equal(t, service, d.dump.GetService(), "%s: the service of the dump is the one of its header", tag)
		assert.ElementsMatch(t, header.Tags, d.dump.GetTags(), "%s: the dump carries the tags of its header only", tag)
		assert.Equal(t, header.FirstSeenNano, d.dump.GetMetadata().GetStart(), "%s: the start of the dump is the first seen of its header", tag)
		assert.Equal(t, header.LastSeenNano, d.dump.GetMetadata().GetEnd(), "%s: the end of the dump is the last seen of its header", tag)
		assert.Equal(t, wpHost, d.header["host"])
		assert.Equal(t, service, d.header["service"])
		ddtags, _ := d.header["ddtags"].(string)
		for _, tagValue := range header.Tags {
			assert.Contains(t, ddtags, tagValue)
		}
		assert.NotContains(t, ddtags, map[string]string{wpTag1: "env:dev", wpTag2: "env:prod"}[tag])
	}
}

// Splitting the security profile into dumps doesn't change it: the next tick sees the same tree.
func TestWorkloadProfileSpec_DumpDoesNotAlterTheSecurityProfile(t *testing.T) {
	m, handler, _ := newWPManager(t)
	now := time.Now()
	p := wpInsert(t, m, wpOpen(wpTag1, now, "/tmp/a"))
	wpInsert(t, m, wpOpen(wpTag2, now, "/tmp/a"))
	wpInsert(t, m, wpOpen(wpTag2, now, "/tmp/b"))
	before := len(profileNodeBases(p))

	m.persistAllProfiles()
	m.persistAllProfiles()
	assert.Equal(t, before, len(profileNodeBases(p)))
	assert.ElementsMatch(t, []string{wpTag1, wpTag2}, p.GetVersions())
	require.Len(t, handler.dumps, 4)
	assert.Equal(t, wpDumpFiles(handler.dumps[0].dump), wpDumpFiles(handler.dumps[2].dump))
	assert.Equal(t, wpDumpFiles(handler.dumps[1].dump), wpDumpFiles(handler.dumps[3].dump))
}
