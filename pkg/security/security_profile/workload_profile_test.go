// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

// Package securityprofile holds security profiles related files
package securityprofile

// This file holds the functional tests of the workload profiles, driven through the security profile manager.

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	adproto "github.com/DataDog/agent-payload/v5/cws/dumpsv1"
	"github.com/cilium/ebpf"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/atomic"
	"golang.org/x/sys/unix"

	"github.com/DataDog/datadog-agent/pkg/security/config"
	metricsPkg "github.com/DataDog/datadog-agent/pkg/security/metrics"
	pconfig "github.com/DataDog/datadog-agent/pkg/security/probe/config"
	cgroupModel "github.com/DataDog/datadog-agent/pkg/security/resolvers/cgroup/model"
	"github.com/DataDog/datadog-agent/pkg/security/resolvers/mount"
	"github.com/DataDog/datadog-agent/pkg/security/resolvers/path"
	"github.com/DataDog/datadog-agent/pkg/security/secl/containerutils"
	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
	activity_tree "github.com/DataDog/datadog-agent/pkg/security/security_profile/activity_tree"
	"github.com/DataDog/datadog-agent/pkg/security/security_profile/profile"
	"github.com/DataDog/datadog-agent/pkg/security/security_profile/storage"
	"github.com/DataDog/datadog-agent/pkg/security/security_profile/storage/backend"
)

const (
	wpTag1 = "7.2"
	wpTag2 = "7.4"
	wpHost = "wp-host"
)

// newWPManager returns a manager tracking every event type of a workload profile, and the anomalies it sends.
func newWPManager(t testing.TB) (*Manager, *[]*model.Event) {
	t.Helper()
	m, anomalies := newInsertionTestManager(t)
	m.config.RuntimeSecurity.SecurityProfileEventTypes = []model.EventType{
		model.ExecEventType, model.FileOpenEventType, model.DNSEventType, model.BindEventType, model.ConnectEventType,
		model.SyscallsEventType, model.CapabilitiesEventType, model.FileMountEventType,
	}
	m.config.RuntimeSecurity.SecurityProfileNodeEvictionTimeout = time.Hour
	m.config.RuntimeSecurity.AnomalyDetectionEventCooldown = time.Minute
	m.config.RuntimeSecurity.SecurityProfileProfileReportingDelayTimeBased = true
	m.config.RuntimeSecurity.SecurityProfileProfileReportingDelayDuration = 0
	m.hostname = wpHost
	if m.evictionRuns == nil {
		m.evictionRuns = atomic.NewUint64(0)
	}

	mr, err := mount.NewResolver(nil, nil, mount.ResolverOpts{})
	require.NoError(t, err)
	m.resolvers.MountResolver = mr

	return m, anomalies
}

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
	// rejected holds the image tags whose dumps the handler refuses
	rejected []string
}

func (h *wpDumpHandler) HandleActivityDump(imageName string, imageTag string, header []byte, data []byte) error {
	if slices.Contains(h.rejected, imageTag) {
		return errors.New("dump rejected")
	}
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

// newWPDumpManager returns a manager tracking every event type of a workload profile, that sends its dumps to the
// returned handler, and the anomalies it sends.
func newWPDumpManager(t *testing.T) (*Manager, *wpDumpHandler, *[]*model.Event) {
	t.Helper()
	m, anomalies := newWPManager(t)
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
	event := newTestEvent(eventType, imageTag, "known")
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

func wpInsert(t testing.TB, m *Manager, event *model.Event) *profile.Profile {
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

// wpWalkNodeBases calls fn with the node base of every node of the dump, with a label naming the node. The DNS and
// socket nodes only group their requests, bind and connect nodes, and have no node base of their own.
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
			for _, request := range dns.GetRequests() {
				fn(fmt.Sprintf("%s dns %s request %d", label, name, request.GetType()), request.GetNodeBase())
			}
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

// The comment at the start of a test draws the security profile it builds: its headers, one per image tag, and its tree, shared
// by the image tags, one node per line below its parent (* process, / file or directory, ? DNS name, & socket family,
// > bind, < connect, # syscall, ^ capability, ~ mount). The processes of the test container are /usr/bin/proc, or the
// binary of the variant of an exec, below the container shim.

// --- One profile per image name x image tag, one security profile per image name ---

// The security profile is one per image name: it holds one header per image tag, and the profile of each tag.
func TestWorkloadProfile_OneSecurityProfilePerImageName(t *testing.T) {
	//	security profile of the image
	//	├─ header 7.2
	//	├─ header 7.4
	//	└─ tree, shared by 7.2 and 7.4
	//	   └─ * /usr/bin/known      7.2 7.4

	m, _ := newWPManager(t)
	now := time.Now()
	p1 := wpInsert(t, m, wpEvent(model.ExecEventType, wpTag1, now))
	p2 := wpInsert(t, m, wpEvent(model.ExecEventType, wpTag2, now))
	require.Same(t, p1, p2, "the profiles of the tags of an image live in one security profile")
	assert.Len(t, m.profiles, 1)
	assert.ElementsMatch(t, []string{wpTag1, wpTag2}, p1.GetVersions(), "one header per image tag")
	assert.Equal(t, testImageName, p1.GetWorkloadSelector().Image)
}

// A workload image that carries no tag is stored under latest.
func TestWorkloadProfile_HeaderImageTagDefaultsToLatest(t *testing.T) {
	//	security profile of the image
	//	├─ header latest
	//	└─ tree
	//	   └─ * /usr/bin/known      latest

	m, _ := newWPManager(t)
	event := wpEvent(model.ExecEventType, wpTag1, time.Now())
	event.ProcessCacheEntry.ContainerContext.Tags = []string{"image_name:" + testImageName}
	p := wpInsert(t, m, event)
	assert.Equal(t, []string{"latest"}, p.GetVersions())
}

// The first seen of a header is the timestamp of the earliest event inserted into the profile: a later event doesn't
// move it, an event delivered out of order moves it back. Its last seen is the timestamp of the most recent event
// inserted into the profile, or that refreshed a node already in it.
func TestWorkloadProfile_HeaderFirstAndLastSeen(t *testing.T) {
	// Times are minutes after the first event (base):
	//
	//	security profile of the image
	//	├─ header 7.2     first seen 0m → -1m (late open)   last seen 2m
	//	├─ header 7.4     first seen 4m                      last seen 4m
	//	└─ tree
	//	   ├─ * /usr/bin/known      7.2[0m-2m] 7.4[4m-4m]    exec at 0m and 2m (7.2), 4m (7.4)
	//	   └─ * /usr/bin/proc       7.2[-1m-1m]              opens, and the IMDS at 3m: not tracked, moves nothing
	//	      └─ / tmp
	//	         ├─ / a              7.2[1m-1m]
	//	         └─ / early          7.2[-1m--1m]            delivered late

	m, _ := newWPManager(t)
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

	// an event delivered out of order moves the first seen back, never the last seen
	wpInsert(t, m, wpOpen(wpTag1, base.Add(-time.Minute), "/tmp/early"))
	header = wpHeader(t, p, wpTag1)
	assert.Equal(t, uint64(base.Add(-time.Minute).UnixNano()), header.FirstSeenNano, "the first seen is the earliest event")
	assert.Equal(t, uint64(base.Add(2*time.Minute).UnixNano()), header.LastSeenNano)

	// an unset time doesn't move the header
	require.True(t, p.RecordVersionSeen(wpTag1, time.Time{}))
	assert.Equal(t, uint64(base.Add(-time.Minute).UnixNano()), wpHeader(t, p, wpTag1).FirstSeenNano)
}

// A kernel sample refresh moves the last seen of the header with the nodes it refreshes, and doesn't move it when the
// cookie points at nodes that were evicted.
func TestWorkloadProfile_HeaderFollowsSampleRefresh(t *testing.T) {
	//	security profile of the image
	//	├─ header 7.2     last seen base → refresh time
	//	└─ tree
	//	   └─ * /usr/bin/proc       7.2
	//	      └─ / tmp
	//	         └─ / a              7.2[base-base]   cookie 1, refreshed by the kernel sampling
	//
	// Then 7.2 is evicted: cookie 2, on the same nodes, is orphaned and doesn't move the header.

	m, _ := newWPManager(t)
	base := time.Now().Add(-time.Hour)
	p := wpInsert(t, m, wpOpen(wpTag1, base, "/tmp/a"))
	pn, nodes := wpEventNodes(t, p, wpTag1, wpOpen(wpTag1, base, "/tmp/a"))

	m.sampleCookieMap.Add(1, sampleCookieEntry{profile: p, processNode: pn, eventNodeBase: nodes[0], imageTag: wpTag1})
	m.HandleSampleRefresh(1)
	refreshed := wpHeader(t, p, wpTag1).LastSeenNano
	assert.Greater(t, refreshed, uint64(base.UnixNano()), "a refresh moves the last seen of the header")

	p.ActivityTree.EvictImageTag(wpTag1)
	p.ActivityTree.GetOrInsertImageTag(wpTag1)
	m.sampleCookieMap.Add(2, sampleCookieEntry{profile: p, processNode: pn, eventNodeBase: nodes[0], imageTag: wpTag1})
	m.HandleSampleRefresh(2)
	assert.Equal(t, refreshed, wpHeader(t, p, wpTag1).LastSeenNano, "the refresh of an orphaned cookie doesn't move the header")
	_, ok := m.sampleCookieMap.Peek(2)
	assert.False(t, ok, "an orphaned cookie is removed")
}

// wpEventNodes returns the process node and the activity nodes of an event already in the profile.
func wpEventNodes(t *testing.T, p *profile.Profile, tag string, event *model.Event) (*activity_tree.ProcessNode, []*activity_tree.NodeBase) {
	t.Helper()
	p.Lock()
	defer p.Unlock()
	_, pn, nodes, err := p.ActivityTree.Insert(event, tag, activity_tree.Runtime, nil)
	require.NoError(t, err)
	require.NotEmpty(t, nodes)
	return pn, nodes
}

// The last seen of a header stays at least as recent as the last seen of every node of its profile.
func TestWorkloadProfile_HeaderLastSeenCoversNodes(t *testing.T) {
	// Times are seconds after base:
	//
	//	security profile of the image
	//	├─ header 7.2     last seen ≥ every 7.2 node
	//	├─ header 7.4     last seen ≥ every 7.4 node
	//	└─ tree
	//	   ├─ * /usr/bin/known            7.2[0s-0s]
	//	   ├─ * /usr/bin/proc             7.2 7.4
	//	   │  ├─ / tmp
	//	   │  │  ├─ / a                    7.2[1s-1s]
	//	   │  │  └─ / b                    7.4[6s-6s]
	//	   │  ├─ ? replica.redis.local     7.2[2s-2s]
	//	   │  │  └─ A                      7.2[2s-2s]
	//	   │  ├─ & AF_INET                 7.2[3s-3s]
	//	   │  │  └─ < 10.0.1.8:6379        7.2[3s-3s]
	//	   │  └─ # openat                  7.2[4s-4s]
	//	   └─ ~ /data                      7.2[5s-5s]

	m, _ := newWPManager(t)
	base := time.Now().Add(-time.Hour)
	var p *profile.Profile
	for _, event := range []*model.Event{
		wpEvent(model.ExecEventType, wpTag1, base),
		wpOpen(wpTag1, base.Add(time.Second), "/tmp/a"),
		wpDNS(wpTag1, base.Add(2*time.Second), "replica.redis.local", 1),
		wpConnect(wpTag1, base.Add(3*time.Second), "10.0.1.8", 6379),
		wpSyscalls(wpTag1, base.Add(4*time.Second), model.SysOpenat),
		wpMount(wpTag1, base.Add(5*time.Second), "/data"),
		wpOpen(wpTag2, base.Add(6*time.Second), "/tmp/b"),
	} {
		p = wpInsert(t, m, event)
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

// An event that can't be inserted leaves the tree as it is: the header, only updated on a successful insertion, stays
// at least as recent as every node.
func TestWorkloadProfile_HeaderCoversNodesOnFailedInsertion(t *testing.T) {
	// Times are seconds after base, the open at 10s fails to resolve its path:
	//
	//	security profile of the image
	//	├─ header 7.2     last seen 0s, the failed open doesn't move it
	//	└─ tree
	//	   ├─ * /usr/bin/known     7.2[0s-0s]
	//	   └─ (* /usr/bin/proc     not created by its failed open at 10s)

	m, _ := newWPManager(t)
	base := time.Now().Add(-time.Hour)
	p := wpInsert(t, m, wpEvent(model.ExecEventType, wpTag1, base))

	// the path fails to resolve when the fields of the event are resolved, as for a real open
	failed := wpOpen(wpTag1, base.Add(10*time.Second), "/tmp/unresolved")
	fake, ok := failed.FieldHandlers.(*model.FakeFieldHandlers)
	require.True(t, ok)
	failed.FieldHandlers = wpUnresolvedPathHandlers{fake}
	m.insertEventIntoProfile(failed)
	require.Error(t, failed.Error, "the open should fail to resolve its path")

	header := wpHeader(t, p, wpTag1)
	assert.Equal(t, uint64(base.UnixNano()), header.LastSeenNano, "a failed insertion doesn't move the header")
	id := p.ActivityTree.GetImageTagID(wpTag1)
	for _, node := range profileNodeBases(p) {
		if _, lastSeen, ok := node.GetSeenTimes(id); ok {
			assert.GreaterOrEqual(t, int64(header.LastSeenNano), lastSeen, "the header should be at least as recent as its nodes")
		}
	}
}

func TestWorkloadProfile_ProcessPathErrorKeepsDNS(t *testing.T) {
	// Times are seconds after base, the path of the process of the DNS request at 10s fails to resolve once its
	// process node exists. The request is still inserted, and the header follows it:
	//
	//	security profile of the image
	//	├─ header 7.2     last seen 10s
	//	└─ tree
	//	   ├─ * /usr/bin/known                 7.2[0s-0s]
	//	   └─ * /usr/bin/proc                  7.2[10s-10s]
	//	      └─ @ example.com                 7.2[10s-10s]
	//	         └─ A                          7.2[10s-10s]

	m, _ := newWPManager(t)
	base := time.Now().Add(-time.Hour)
	p := wpInsert(t, m, wpEvent(model.ExecEventType, wpTag1, base))

	dns := wpDNS(wpTag1, base.Add(10*time.Second), "example.com", 1)
	fake, ok := dns.FieldHandlers.(*model.FakeFieldHandlers)
	require.True(t, ok)
	dns.FieldHandlers = wpUnresolvedPathHandlers{fake}
	m.insertEventIntoProfile(dns)
	require.Error(t, dns.Error, "the path of the process should fail to resolve")

	assert.True(t, profileHasDNSName(p, "example.com"), "a path error on the process doesn't concern the DNS request, which should be inserted")
	header := wpHeader(t, p, wpTag1)
	assert.Equal(t, uint64(base.Add(10*time.Second).UnixNano()), header.LastSeenNano, "the header should follow the request")
	id := p.ActivityTree.GetImageTagID(wpTag1)
	for _, node := range profileNodeBases(p) {
		if _, lastSeen, ok := node.GetSeenTimes(id); ok {
			assert.GreaterOrEqual(t, int64(header.LastSeenNano), lastSeen, "the header should be at least as recent as its nodes")
		}
	}
}

func TestWorkloadProfile_UndecodedDNSLeavesTree(t *testing.T) {
	// The DNS request at 10s couldn't be decoded: it's rejected before it touches the tree, even when the path of
	// its process fails to resolve later and would hide the decoding error.
	//
	//	security profile of the image
	//	├─ header 7.2     last seen 0s
	//	└─ tree
	//	   ├─ * /usr/bin/known     7.2[0s-0s]
	//	   └─ (* /usr/bin/proc     not created by its undecoded DNS request at 10s)

	m, _ := newWPManager(t)
	base := time.Now().Add(-time.Hour)
	p := wpInsert(t, m, wpEvent(model.ExecEventType, wpTag1, base))
	before := len(profileNodeBases(p))

	dns := wpDNS(wpTag1, base.Add(10*time.Second), "example.com", 1)
	fake, ok := dns.FieldHandlers.(*model.FakeFieldHandlers)
	require.True(t, ok)
	dns.FieldHandlers = wpUnresolvedPathHandlers{fake}
	dns.Error = errors.New("dns packet couldn't be decoded")
	m.insertEventIntoProfile(dns)

	assert.Len(t, profileNodeBases(p), before, "an undecoded DNS request shouldn't add any node")
	header := wpHeader(t, p, wpTag1)
	assert.Equal(t, uint64(base.UnixNano()), header.LastSeenNano, "an undecoded DNS request doesn't move the header")
}

// profileHasDNSName returns true when a process of the security profile has a DNS node for the name.
func profileHasDNSName(p *profile.Profile, name string) bool {
	var walk func(nodes []*activity_tree.ProcessNode) bool
	walk = func(nodes []*activity_tree.ProcessNode) bool {
		for _, pn := range nodes {
			if _, ok := pn.DNSNames[name]; ok || walk(pn.Children) {
				return true
			}
		}
		return false
	}
	p.Lock()
	defer p.Unlock()
	return walk(p.ActivityTree.ProcessNodes)
}

// wpUnresolvedPathHandlers fails the resolution of every file path, as the path resolver does on a missing dentry.
type wpUnresolvedPathHandlers struct {
	*model.FakeFieldHandlers
}

func (h wpUnresolvedPathHandlers) ResolveFilePath(ev *model.Event, e *model.FileEvent) string {
	err := &path.ErrPathResolution{Err: errors.New("dentry not found")}
	e.PathResolutionError = err
	ev.Error = err
	return e.PathnameStr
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
			for _, req := range dns.Requests {
				out = append(out, &req.NodeBase)
			}
		}
		for _, sock := range pn.Sockets {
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
func TestWorkloadProfile_HeaderTags(t *testing.T) {
	//	security profile of the image
	//	├─ header 7.2               image_name, image_tag:7.2, short_image:redis, env:prod, env:staging
	//	├─ header 7.4               image_name, image_tag:7.4, short_image:redis, env:dev
	//	└─ tree
	//	   └─ * /usr/bin/known      7.2 7.4

	m, _ := newWPManager(t)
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
func TestWorkloadProfile_HeaderSyscalls(t *testing.T) {
	// 2 hours ago:
	//
	//	security profile of the image
	//	├─ header 7.2     syscalls openat, write   kept after the eviction of the nodes
	//	├─ header 7.4     syscalls read
	//	└─ tree
	//	   └─ * /usr/bin/proc
	//	      ├─ # openat                7.2       evicted
	//	      ├─ # write                 7.2       evicted
	//	      └─ # read                  7.4       evicted

	m, _ := newWPManager(t)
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
func TestWorkloadProfile_HeaderSurvivesNodeEviction(t *testing.T) {
	//	security profile of the image
	//	├─ header 7.2     tags env:prod        kept, and still sent without any node
	//	├─ header 7.4
	//	└─ tree
	//	   └─ * /usr/bin/proc
	//	      └─ / tmp
	//	         ├─ / a       7.2[2h ago]      evicted
	//	         └─ / b       7.4[now]

	m, handler, _ := newWPDumpManager(t)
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

// A tick only sends the profiles whose nodes changed since their last dump reached the backend: an event, an
// eviction, or a path-pattern merge. A change moves the last edit of the header of its image tag, and a dump the
// backend refused is sent again on the next tick.
func TestWorkloadProfile_DumpSentOnceEdited(t *testing.T) {
	//	* /usr/bin/proc
	//	└─ / tmp
	//	   ├─ / a       7.2[2h ago]     evicted: 7.2 is sent again, with an empty tree
	//	   ├─ / b       7.4[now]
	//	   └─ / c       7.4[now+1m]     refused once, then sent

	m, handler, _ := newWPDumpManager(t)
	now := time.Now()
	p := wpInsert(t, m, wpOpen(wpTag1, now.Add(-2*time.Hour), "/tmp/a"))
	wpInsert(t, m, wpOpen(wpTag2, now, "/tmp/b"))

	m.persistAllProfiles()
	require.Len(t, handler.dumps, 2, "the first tick sends both profiles")
	m.persistAllProfiles()
	require.Len(t, handler.dumps, 2, "no profile changed: nothing to send")

	evictedAt := time.Now()
	m.evictUnusedNodes()
	assert.GreaterOrEqual(t, wpHeader(t, p, wpTag1).LastEditNano, uint64(evictedAt.UnixNano()), "the eviction edits the profile of 7.2 now")
	assert.Less(t, wpHeader(t, p, wpTag2).LastEditNano, uint64(evictedAt.UnixNano()), "the profile of 7.4 lost no node")
	assert.Equal(t, uint64(now.Add(-2*time.Hour).UnixNano()), wpHeader(t, p, wpTag1).LastSeenNano, "an eviction doesn't move the last seen")

	m.persistAllProfiles()
	require.Len(t, handler.dumps, 3, "only the evicted profile is sent again")
	assert.Equal(t, wpTag1, handler.dumps[2].imageTag)
	assert.Empty(t, handler.dumps[2].dump.GetTree())
	m.persistAllProfiles()
	require.Len(t, handler.dumps, 3, "an empty profile isn't sent again")

	handler.rejected = []string{wpTag2}
	wpInsert(t, m, wpOpen(wpTag2, now.Add(time.Minute), "/tmp/c"))
	m.persistAllProfiles()
	require.Len(t, handler.dumps, 3, "the backend refused the dump of 7.4")
	handler.rejected = nil
	m.persistAllProfiles()
	require.Len(t, handler.dumps, 4, "a refused dump is sent again")
	assert.Equal(t, wpTag2, handler.dumps[3].imageTag)
	assert.Equal(t, []string{"/tmp/b", "/tmp/c"}, wpDumpFiles(handler.dumps[3].dump))
}

// A send marks the versions it carried, not the version created again for the same image tag after an eviction: the
// new version holds nodes that the send didn't carry.
func TestWorkloadProfile_SentMarksTheVersionItCarried(t *testing.T) {
	//	* /usr/bin/proc
	//	└─ / tmp
	//	   ├─ / a       7.2 (first version, sent)
	//	   └─ / b       7.2 (version created again after the eviction of 7.2: not sent)

	evictAndRecreate := func(t *testing.T, m *Manager, p *profile.Profile, at time.Time) {
		t.Helper()
		_, evicted := p.EnsureVersion(wpTag2, nil, 1)
		require.Contains(t, evicted, wpTag1, "7.4 evicts 7.2")
		require.Len(t, evicted, 1)
		wpInsert(t, m, wpOpen(wpTag1, at, "/tmp/b"))
	}

	t.Run("the dump of the version", func(t *testing.T) {
		m, _, _ := newWPDumpManager(t)
		now := time.Now()
		p := wpInsert(t, m, wpOpen(wpTag1, now, "/tmp/a"))
		dumps, err := p.EncodeImageTagDumps(config.Protobuf, true)
		require.NoError(t, err)
		require.Len(t, dumps, 1)

		evictAndRecreate(t, m, p, now.Add(time.Minute))
		p.MarkImageTagDumpSent(dumps[0])

		dumps, err = p.EncodeImageTagDumps(config.Protobuf, true)
		require.NoError(t, err)
		var imageTags []string
		for _, dump := range dumps {
			imageTags = append(imageTags, dump.ImageTag)
		}
		assert.Contains(t, imageTags, wpTag1, "the new version of 7.2 was never sent")
	})

	t.Run("the waiting period of the version", func(t *testing.T) {
		m, _, _ := newWPDumpManager(t)
		now := time.Now()
		p := wpInsert(t, m, wpOpen(wpTag1, now, "/tmp/a"))
		sent := p.VersionRefs(wpTag1)

		evictAndRecreate(t, m, p, now.Add(time.Minute))
		p.MarkVersionsSent(sent)
		assert.False(t, p.HasVersionBeenSent(wpTag1), "the new version of 7.2 is still in its waiting period")
	})
}

// A profile disabled between the check of the persistence and the encoding of its dumps has no dump to send: its tree
// is emptied, and its versions are kept.
func TestWorkloadProfile_DisabledProfileHasNoDump(t *testing.T) {
	m, _, _ := newWPDumpManager(t)
	p := wpInsert(t, m, wpOpen(wpTag1, time.Now(), "/tmp/a"))
	p.Disable()

	dumps, err := p.EncodeImageTagDumps(config.Protobuf, false)
	require.NoError(t, err)
	assert.Empty(t, dumps, "no empty dump is sent for a disabled profile")
}

// A change of a profile is sent whatever its time: an event delivered late, with a time older than the last dump, and
// an anomaly sent for a node, whose last anomaly sent is part of the dump.
func TestWorkloadProfile_DumpSentOnceEditedWhateverTheTime(t *testing.T) {
	//	* /usr/bin/proc
	//	└─ / tmp
	//	   ├─ / a       7.2[now]
	//	   └─ / late    7.2[1h ago]     inserted after the dump of 7.2 reached the backend

	m, handler, _ := newWPDumpManager(t)
	now := time.Now()
	p := wpInsert(t, m, wpOpen(wpTag1, now, "/tmp/a"))
	m.persistAllProfiles()
	require.Len(t, handler.dumps, 1)

	wpInsert(t, m, wpOpen(wpTag1, now.Add(-time.Hour), "/tmp/late"))
	m.persistAllProfiles()
	require.Len(t, handler.dumps, 2, "an event delivered late changes the profile of 7.2")
	assert.Equal(t, []string{"/tmp/a", "/tmp/late"}, wpDumpFiles(handler.dumps[1].dump))
	m.persistAllProfiles()
	require.Len(t, handler.dumps, 2, "nothing changed since")

	_, nodes := wpEventNodes(t, p, wpTag1, wpOpen(wpTag1, now, "/tmp/a"))
	require.True(t, m.claimAnomalyEmission(p, wpTag1, model.FileOpenEventType, true, nodes, now))
	m.persistAllProfiles()
	require.Len(t, handler.dumps, 3, "the anomaly sent for /tmp/a changes the profile of 7.2")
	var lastAnomalySent uint64
	wpWalkNodeBases(handler.dumps[2].dump, func(label string, base *adproto.NodeBase) {
		if label == "/usr/bin/proc file /tmp/a" {
			lastAnomalySent = base.GetSeen()[wpTag1].GetLastAnomalySent()
		}
	})
	assert.Equal(t, uint64(now.UnixNano()), lastAnomalySent, "the dump carries the last anomaly sent")
}

// The versions are evicted from the least recently seen: an eviction or a merge edits a version, it doesn't make it
// seen. Only the last edit decides which dumps are sent.
func TestWorkloadProfile_VersionEvictionIgnoresEdits(t *testing.T) {
	// With at most 2 image tags:
	//
	//	* /usr/bin/proc
	//	└─ / tmp
	//	   ├─ / a       7.2[2h ago]      evicted: 7.2 is edited now, but still seen 2h ago
	//	   ├─ / b       7.4[30m ago]
	//	   └─ / c       7.6[now]         7.2 makes room for it, not 7.4

	m, _, _ := newWPDumpManager(t)
	m.config.RuntimeSecurity.SecurityProfileMaxImageTags = 2
	now := time.Now()
	p := wpInsert(t, m, wpOpen(wpTag1, now.Add(-2*time.Hour), "/tmp/a"))
	wpInsert(t, m, wpOpen(wpTag2, now.Add(-30*time.Minute), "/tmp/b"))

	m.evictUnusedNodes()
	require.Greater(t, wpHeader(t, p, wpTag1).LastEditNano, wpHeader(t, p, wpTag2).LastEditNano, "the eviction edited 7.2 after 7.4")

	wpInsert(t, m, wpOpen("7.6", now, "/tmp/c"))
	assert.ElementsMatch(t, []string{wpTag2, "7.6"}, p.GetVersions(), "the least recently seen version is evicted, whatever its last edit")
}

// A path-pattern merge driven by the activity of one image tag changes the nodes of another one: both are sent
// again, the other one with the pattern.
func TestWorkloadProfile_DumpSentAgainAfterAPatternMerge(t *testing.T) {
	//	* /usr/bin/proc
	//	└─ / tmp
	//	   ├─ / sess-aaa / file     7.4          ┐
	//	   ├─ / sess-bbb / file     7.4          │ merged by the persistence into / sess-<alpha> / file
	//	   └─ / sess-ccc / file     7.2 (later)  ┘ once there are 3 of them

	m, handler, _ := newWPDumpManager(t)
	rs := m.config.RuntimeSecurity
	patterns := activity_tree.DefaultPathPatternConfig()
	rs.SecurityProfilePathPatternsEnabled = true
	rs.SecurityProfilePathPatternsMaxChildren = patterns.MaxChildren
	rs.SecurityProfilePathPatternsMinGroupSizeOnInsert = patterns.MinGroupSizeOnInsert
	rs.SecurityProfilePathPatternsMinGroupSize = patterns.MinGroupSize
	rs.SecurityProfilePathPatternsMinDateGroupSize = patterns.MinDateGroupSize

	now := time.Now()
	p := wpInsert(t, m, wpOpen(wpTag2, now, "/tmp/sess-aaa/file"))
	wpInsert(t, m, wpOpen(wpTag2, now, "/tmp/sess-bbb/file"))
	wpInsert(t, m, wpOpen(wpTag1, now, "/tmp/other"))
	m.persistAllProfiles()
	require.Len(t, handler.dumps, 2)
	lastEdit := wpHeader(t, p, wpTag2).LastEditNano

	wpInsert(t, m, wpOpen(wpTag1, now.Add(time.Minute), "/tmp/sess-ccc/file"))
	m.persistAllProfiles()
	require.Len(t, handler.dumps, 4, "the merge sends the profile of 7.4 again, with the one of 7.2")
	assert.Greater(t, wpHeader(t, p, wpTag2).LastEditNano, lastEdit, "the merge edits the profile of 7.4")
	dumps := handler.byTag()
	assert.Equal(t, []string{"/tmp/sess-<alpha>/file"}, wpDumpFiles(dumps[wpTag2].dump))
}

// Evicting an image tag from the security profile removes its header and every trace of it in the tree. The
// security profile stays while at least one of its profiles lives.
func TestWorkloadProfile_ImageTagEviction(t *testing.T) {
	// With at most 1 image tag:
	//
	//	security profile of the image
	//	├─ header 7.2     evicted when 7.4 comes
	//	├─ header 7.4
	//	└─ tree
	//	   └─ * /usr/bin/proc       7.4
	//	      └─ / tmp
	//	         ├─ / a              7.2      evicted with 7.2
	//	         └─ / b              7.4      the only dump sent

	m, handler, _ := newWPDumpManager(t)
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
func TestWorkloadProfile_EvictionTick(t *testing.T) {
	// The tick runs 2 hours after the old events:
	//
	//	* /usr/bin/proc
	//	└─ / tmp
	//	   ├─ / old                 7.2[old-old]                   evicted
	//	   └─ / new                 7.2[now-now] 7.4[old-old]      → 7.2[now-now]
	//	~ /data                     7.2[old-old]                   a mount is never evicted

	m, _ := newWPManager(t)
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

// The persisted profiles and the dumps are encoded from a tree that holds the invariants: the encoding syncs the
// last seen of the nodes, under the same lock.
func TestWorkloadProfile_EncodingSyncsLastSeen(t *testing.T) {
	// The file is refreshed alone at 100s, as the kernel sampling does:
	//
	//	* /usr/bin/proc             7.2[1s-1s]     → 7.2[1s-100s] once encoded
	//	└─ / tmp
	//	   └─ / known               7.2[1s-100s]

	for _, format := range []config.StorageFormat{config.Profile, config.Protobuf, config.JSON} {
		t.Run(format.String(), func(t *testing.T) {
			m, _ := newWPManager(t)
			p := wpInsert(t, m, wpEvent(model.FileOpenEventType, wpTag1, time.Unix(1, 0)))

			// the file is refreshed alone, as the kernel sampling does: its process lags behind until the next sync
			p.Lock()
			leaf := findTestEventNode(p, model.FileOpenEventType, "known")
			require.NotNil(t, leaf)
			tagID := p.ActivityTree.GetImageTagID(wpTag1)
			leaf.AppendImageTagID(tagID, time.Unix(100, 0))
			root := &p.ActivityTree.ProcessNodes[0].NodeBase
			_, lastSeen, _ := root.GetSeenTimes(tagID)
			p.Unlock()
			require.Less(t, lastSeen, time.Unix(100, 0).UnixNano())

			_, err := p.Encode(format)
			require.NoError(t, err)

			p.Lock()
			defer p.Unlock()
			_, lastSeen, _ = root.GetSeenTimes(tagID)
			assert.Equal(t, time.Unix(100, 0).UnixNano(), lastSeen, "the encoding should sync the last seen of the process")
		})
	}
}

// --- Last anomaly sent, per image tag ---

// The kernel lets the first event of a sample key through, and drops the next ones until the sample key is
// released, when the anomaly event cooldown of its node expires. A sample key is per process, hence per image tag:
// when the cooldown of an image tag expires, only the sample keys of that image tag are released. The cooldown of
// another image tag of the same node neither delays nor anticipates it.
func TestWorkloadProfile_AnomalyCooldownReleasesSampleKeysPerTag(t *testing.T) {
	// One file node, seen by a process of each tag, with one sample cookie per tag:
	//
	//	<file node>     7.2   anomaly at t0                 → cookie 72 released at t0 + cooldown
	//	                7.4   anomaly at t0 + cooldown/2    → cookie 74 released at t0 + cooldown/2 + cooldown

	m, _ := newWPManager(t)
	cooldown := m.config.RuntimeSecurity.AnomalyDetectionEventCooldown
	m.sampleMaps = map[model.EventType]*ebpf.Map{model.FileOpenEventType: nil}
	t0 := time.Now().Truncate(time.Second)

	// one file node, seen by a process of redis 7.2 and a process of redis 7.4: one sample key, so one cookie, each
	const tag1ID, tag2ID = 1, 2
	node := activity_tree.NewNodeBase()
	node.AppendImageTagID(tag1ID, t0)
	node.AppendImageTagID(tag2ID, t0)
	const cookie72, cookie74 = 72, 74
	m.sampleCookieMap.Add(cookie72, sampleCookieEntry{eventNodeBase: &node, imageTag: wpTag1})
	m.sampleCookieMap.Add(cookie74, sampleCookieEntry{eventNodeBase: &node, imageTag: wpTag2})

	// an anomaly of 7.2 at t0, then one of 7.4 on the same node, half a cooldown later
	node.RecordAnomalySentForImageTag(tag1ID, t0)
	m.scheduleCooldownExpiry(model.FileOpenEventType, wpTag1, tag1ID, []*activity_tree.NodeBase{&node}, t0)
	tag2Sent := t0.Add(cooldown / 2)
	node.RecordAnomalySentForImageTag(tag2ID, tag2Sent)
	m.scheduleCooldownExpiry(model.FileOpenEventType, wpTag2, tag2ID, []*activity_tree.NodeBase{&node}, tag2Sent)

	// the cooldown of 7.2 expires: its sample key is released, 7.4 is still in its cooldown
	m.expireCooldowns(t0.Add(cooldown + time.Second))
	assert.False(t, m.sampleCookieMap.Contains(cookie72), "the cooldown of 7.2 has expired: its sample key should be released")
	assert.True(t, m.sampleCookieMap.Contains(cookie74), "7.4 is still in its cooldown: its sample key should stay")

	// the cooldown of 7.4 expires
	m.expireCooldowns(tag2Sent.Add(cooldown + time.Second))
	assert.False(t, m.sampleCookieMap.Contains(cookie74), "the cooldown of 7.4 has expired: its sample key should be released")
}

// The waiting period of an image tag ends once its own dump reached the backend: the dump of another image tag
// doesn't end it.
func TestWorkloadProfile_WaitingPeriodEndsWithTheDumpOfTheTag(t *testing.T) {
	//	security profile of the image
	//	├─ header 7.2  →  dump 7.2 reaches the backend: 7.2 reports anomalies
	//	└─ header 7.4  →  dump 7.4 rejected: 7.4 is still waiting, then reports anomalies after its dump
	m, handler, anomalies := newWPDumpManager(t)
	m.config.RuntimeSecurity.SecurityProfileProfileReportingDelayTimeBased = false
	base := time.Now().Add(-time.Hour)
	wpInsert(t, m, wpEvent(model.ExecEventType, wpTag1, base))
	wpInsert(t, m, wpEvent(model.ExecEventType, wpTag2, base))

	handler.rejected = []string{wpTag2}
	m.persistAllProfiles()
	m.onEventTagsResolved(wpOpen(wpTag1, base.Add(time.Second), "/tmp/a"))
	assert.Len(t, *anomalies, 1, "the dump of %s reached the backend", wpTag1)
	m.onEventTagsResolved(wpOpen(wpTag2, base.Add(time.Second), "/tmp/b"))
	assert.Len(t, *anomalies, 1, "the dump of %s didn't reach the backend: it is still waiting", wpTag2)

	handler.rejected = nil
	m.persistAllProfiles()
	m.onEventTagsResolved(wpOpen(wpTag2, base.Add(2*time.Second), "/tmp/c"))
	assert.Len(t, *anomalies, 2, "the dump of %s reached the backend", wpTag2)
}

// DNS suffix suppression preserves anomaly cooldown re-emission across subdomains and survives eviction
// of earlier subdomains, while keeping warmup-learned suffixes silent.
func TestWorkloadProfile_DNSSuffixAnomalyCooldown(t *testing.T) {
	m, _, anomalies := newWPDumpManager(t)
	m.config.RuntimeSecurity.SecurityProfileDNSMatchMaxDepth = 3
	cooldown := m.config.RuntimeSecurity.AnomalyDetectionEventCooldown
	base := time.Now().Add(-2 * time.Hour)

	// Warmup: learn a.sub.good.com before the profile has been reported.
	p := wpInsert(t, m, wpEvent(model.ExecEventType, wpTag1, base))
	wpInsert(t, m, wpDNS(wpTag1, base.Add(time.Second), "a.sub.good.com", 1))
	p.Metadata.Start = base.Add(-time.Hour)
	m.persistAllProfiles()
	require.Empty(t, *anomalies)

	// Post-warmup: another subdomain of the learned suffix stays quiet even after cooldown.
	m.onEventTagsResolved(wpDNS(wpTag1, base.Add(2*cooldown), "b.sub.good.com", 1))
	assert.Empty(t, *anomalies, "warmup-learned DNS suffix must not emit anomalies")

	// Post-warmup: first query to a new anomalous suffix emits an anomaly.
	t0 := base.Add(3 * cooldown)
	m.onEventTagsResolved(wpDNS(wpTag1, t0, "chunk1.sub.evil.com", 1))
	require.Len(t, *anomalies, 1, "first subdomain under new suffix emits anomaly")

	// Different subdomain within cooldown is suppressed.
	m.onEventTagsResolved(wpDNS(wpTag1, t0.Add(cooldown/2), "chunk2.sub.evil.com", 1))
	assert.Len(t, *anomalies, 1, "different subdomain within cooldown is suppressed")

	// Different subdomain after cooldown re-emits the anomaly.
	t1 := t0.Add(cooldown + time.Second)
	m.onEventTagsResolved(wpDNS(wpTag1, t1, "chunk3.sub.evil.com", 1))
	require.Len(t, *anomalies, 2, "different subdomain after cooldown re-emits anomaly")

	// Another subdomain and the original exact domain within the new cooldown are both suppressed.
	m.onEventTagsResolved(wpDNS(wpTag1, t1.Add(cooldown/2), "chunk4.sub.evil.com", 1))
	m.onEventTagsResolved(wpDNS(wpTag1, t1.Add(cooldown/2+time.Second), "chunk1.sub.evil.com", 1))
	assert.Len(t, *anomalies, 2, "subdomains and exact domain within new cooldown are suppressed")

	// Evict chunk1 and chunk2 (keeping chunk3/chunk4), then send a new subdomain after cooldown:
	// eviction must not launder the anomalous suffix into a silent baseline.
	p.Lock()
	p.ActivityTree.EvictUnusedNodesAt(t1.Add(-time.Second), t1.Add(2*cooldown), nil, "redis")
	p.Unlock()
	m.onEventTagsResolved(wpDNS(wpTag1, t1.Add(cooldown+time.Second), "chunk5.sub.evil.com", 1))
	assert.Len(t, *anomalies, 3, "anomalous suffix still re-emits after cooldown even after initial subdomain eviction")
}

// last anomaly sent is stored per image tag: an anomaly sent for a tag doesn't start the cooldown of the others.
func TestWorkloadProfile_AnomalyCooldownPerTag(t *testing.T) {
	// Times are after base:
	//
	//	* /usr/bin/proc                 7.2 7.4
	//	└─ / tmp
	//	   └─ / a        7.2   anomaly at 1s, then again at 20m, after its cooldown
	//	                 7.4   new for it at 10m: anomaly, whatever the cooldown of 7.2; seen again at 10m30s, within
	//	                       its own cooldown: no anomaly
	//
	// The dump of 7.2 carries the last anomaly sent at 20m, the dump of 7.4 the one at 10m.

	m, handler, anomalies := newWPDumpManager(t)
	base := time.Now().Add(-time.Hour)
	p := wpInsert(t, m, wpEvent(model.ExecEventType, wpTag1, base))
	p.Metadata.Start = base.Add(-time.Hour)

	// a new activity under 7.2 is an anomaly, it starts the cooldown of 7.2
	m.onEventTagsResolved(wpOpen(wpTag1, base.Add(time.Second), "/tmp/a"))
	require.Len(t, *anomalies, 1)

	// the same activity, seen by 7.4 for the first time: it is new for 7.4, which reports its own anomaly
	m.onEventTagsResolved(wpOpen(wpTag2, base.Add(10*time.Minute), "/tmp/a"))
	assert.Len(t, *anomalies, 2, "the activity is new for %s", wpTag2)
	// 7.4 sees it again within its own cooldown
	m.onEventTagsResolved(wpOpen(wpTag2, base.Add(10*time.Minute+30*time.Second), "/tmp/a"))
	assert.Len(t, *anomalies, 2, "%s is within its cooldown", wpTag2)

	// 7.2 sees it again after its cooldown: the anomaly is sent again
	m.onEventTagsResolved(wpOpen(wpTag1, base.Add(20*time.Minute), "/tmp/a"))
	assert.Len(t, *anomalies, 3, "the cooldown of %s expired", wpTag1)

	// the dumps carry the last anomaly sent of their own tag
	m.persistAllProfiles()
	dumps := handler.byTag()
	require.Contains(t, dumps, wpTag1)
	require.Contains(t, dumps, wpTag2)
	var sent1, sent2, tagSent1, tagSent2 uint64
	wpWalkNodeBases(dumps[wpTag1].dump, func(label string, base *adproto.NodeBase) {
		if label == "/usr/bin/proc file /tmp/a" {
			sent1 = base.GetLastAnomalySent()
			tagSent1 = base.GetSeen()[wpTag1].GetLastAnomalySent()
		}
	})
	wpWalkNodeBases(dumps[wpTag2].dump, func(label string, base *adproto.NodeBase) {
		if label == "/usr/bin/proc file /tmp/a" {
			sent2 = base.GetLastAnomalySent()
			tagSent2 = base.GetSeen()[wpTag2].GetLastAnomalySent()
		}
	})
	assert.Equal(t, uint64(base.Add(20*time.Minute).UnixNano()), sent1)
	assert.Equal(t, uint64(base.Add(20*time.Minute).UnixNano()), tagSent1, "the seen entry of %s carries its last anomaly sent", wpTag1)
	assert.Equal(t, uint64(base.Add(10*time.Minute).UnixNano()), sent2, "the dump of %s carries its own last anomaly sent", wpTag2)
	assert.Equal(t, uint64(base.Add(10*time.Minute).UnixNano()), tagSent2, "the seen entry of %s carries its last anomaly sent", wpTag2)
}

// --- What we send to the backend ---

// At each tick, every profile is sent in its own activity dump: one dump per image tag, carrying the image name and
// the image tag of the profile.
func TestWorkloadProfile_OneDumpPerProfile(t *testing.T) {
	//	security profile of the image
	//	├─ header 7.2  →  dump 7.2
	//	├─ header 7.4  →  dump 7.4
	//	└─ tree
	//	   └─ * /usr/bin/proc
	//	      └─ / tmp
	//	         ├─ / a       7.2
	//	         └─ / b       7.4

	m, handler, _ := newWPDumpManager(t)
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

	// the next tick sends nothing: no version changed since its dump
	m.persistAllProfiles()
	assert.Len(t, handler.dumps, 2)

	// only the version that saw a new event is sent again
	wpInsert(t, m, wpOpen(wpTag2, now.Add(time.Minute), "/tmp/c"))
	m.persistAllProfiles()
	require.Len(t, handler.dumps, 3)
	assert.Equal(t, wpTag2, handler.dumps[2].imageTag)
}

// Each dump counts as one persisted profile in the persistence metrics of the remote storage, with its size.
func TestWorkloadProfile_DumpPersistenceMetrics(t *testing.T) {
	//	security profile of the image     → 2 dumps: 2 persisted profiles
	//	└─ * /usr/bin/proc
	//	   └─ / tmp
	//	      ├─ / a       7.2
	//	      └─ / b       7.4

	m, handler, _ := newWPDumpManager(t)
	key := persistenceMetricsKey{format: config.Protobuf, storageType: config.RemoteStorage}
	metrics := &persistenceMetrics{sizeInBytes: atomic.NewUint64(0), persistedProfiles: atomic.NewUint64(0)}
	m.persistenceMetrics = map[persistenceMetricsKey]*persistenceMetrics{key: metrics}
	now := time.Now()
	wpInsert(t, m, wpOpen(wpTag1, now, "/tmp/a"))
	wpInsert(t, m, wpOpen(wpTag2, now, "/tmp/b"))

	m.persistAllProfiles()
	require.Len(t, handler.dumps, 2)
	assert.Equal(t, uint64(2), metrics.persistedProfiles.Load(), "each dump is a persisted profile")
	assert.NotZero(t, metrics.sizeInBytes.Load())
	recorder := &gaugeRecorder{values: map[string][]float64{}, tags: map[string][][]string{}}
	m.statsdClient = recorder
	wpInsert(t, m, wpOpen(wpTag1, now.Add(time.Second), "/tmp/c"))
	m.persistAllProfiles()
	require.Len(t, handler.dumps, 3, "only 7.2 was edited")
	assert.Equal(t, [][]string{{
		"profile_image_name:" + testImageName,
		"profile_image_tag:" + wpTag1,
		"format:protobuf",
	}}, recorder.tags[metricsPkg.MetricWorkloadProfileDumpsSent], "one dump sent for the workload profile of 7.2")
}

type wpFailingDumpHandler struct{}

func (wpFailingDumpHandler) HandleActivityDump(string, string, []byte, []byte) error {
	return errors.New("backend unavailable")
}

// When the backend is configured, a security profile is marked as sent once one of its dumps reached it: persisting it
// locally isn't enough. Without any activity dump handler, nothing is forwarded, the backend isn't configured, and
// the local storage marks it as before.
func TestWorkloadProfile_SentOnceADumpReachedTheBackend(t *testing.T) {
	// The local storage always succeeds, only the backend changes:
	//
	//	security profile of the image     local storage ok
	//	├─ header 7.6                      no node seen yet: no dump
	//	└─ tree
	//	   └─ * /usr/bin/proc             (7.2 inserted, then evicted from the versions in the first case)

	withLocal := func(t *testing.T, m *Manager, handler backend.ActivityDumpHandler) *persistenceMetrics {
		local, err := storage.NewDirectory(t.TempDir(), 10)
		require.NoError(t, err)
		remote, err := storage.NewActivityDumpRemoteStorageForwarder(handler)
		require.NoError(t, err)
		m.localStorage, m.remoteStorage = local, remote
		m.configuredStorageRequests = perFormatStorageRequests([]config.StorageRequest{
			config.NewStorageRequest(config.LocalStorage, config.Protobuf, false, ""),
			config.NewStorageRequest(config.RemoteStorage, config.Protobuf, false, ""),
		})
		metrics := &persistenceMetrics{sizeInBytes: atomic.NewUint64(0), persistedProfiles: atomic.NewUint64(0)}
		m.persistenceMetrics = map[persistenceMetricsKey]*persistenceMetrics{
			{format: config.Protobuf, storageType: config.RemoteStorage}: metrics,
		}
		return metrics
	}

	t.Run("no dump to send", func(t *testing.T) {
		m, _ := newWPManager(t)
		handler := &wpDumpHandler{t: t}
		withLocal(t, m, handler)
		p := wpInsert(t, m, wpOpen(wpTag1, time.Now(), "/tmp/a"))
		p.EnsureVersion("7.6", nil, 1) // 7.6 is the only version left, no node was seen for it yet
		m.persistAllProfiles()
		assert.Empty(t, handler.dumps)
		assert.False(t, p.HasVersionBeenSent("7.6"), "persisting the profile locally isn't sending it")

		wpInsert(t, m, wpOpen("7.6", time.Now(), "/tmp/b"))
		m.persistAllProfiles()
		require.Len(t, handler.dumps, 1)
		assert.True(t, p.HasVersionBeenSent("7.6"))
	})

	t.Run("backend failing", func(t *testing.T) {
		m, _ := newWPManager(t)
		metrics := withLocal(t, m, wpFailingDumpHandler{})
		p := wpInsert(t, m, wpOpen(wpTag1, time.Now(), "/tmp/a"))
		m.persistAllProfiles()
		assert.False(t, p.HasVersionBeenSent(wpTag1), "no dump reached the backend")
		assert.Zero(t, metrics.persistedProfiles.Load())
	})

	t.Run("no activity dump handler", func(t *testing.T) {
		m, _ := newWPManager(t)
		metrics := withLocal(t, m, nil)
		p := wpInsert(t, m, wpOpen(wpTag1, time.Now(), "/tmp/a"))
		m.persistAllProfiles()
		assert.True(t, p.HasVersionBeenSent(wpTag1), "without any handler, the backend isn't configured")
		assert.Zero(t, metrics.persistedProfiles.Load(), "nothing was forwarded")
	})

	t.Run("no activity dump handler and no dump to send", func(t *testing.T) {
		m, _ := newWPManager(t)
		withLocal(t, m, nil)
		p := wpInsert(t, m, wpOpen(wpTag1, time.Now(), "/tmp/a"))
		p.EnsureVersion("7.6", nil, 1) // 7.6 is the only version left, no node was seen for it yet
		m.persistAllProfiles()
		assert.False(t, p.HasVersionBeenSent("7.6"), "an unseen version isn't marked sent even when the backend isn't configured")

		wpInsert(t, m, wpOpen("7.6", time.Now(), "/tmp/b"))
		m.persistAllProfiles()
		assert.True(t, p.HasVersionBeenSent("7.6"), "once seen, local persistence marks the version sent when the backend isn't configured")
	})
}

// A version that no node was seen for yet has no profile to send: it gets no dump, and a security profile without
// any dump sent isn't marked as sent.
func TestWorkloadProfile_DumpSkipsUnseenVersions(t *testing.T) {
	//	security profile of the image
	//	├─ header 7.2     → dump 7.2
	//	├─ header 7.6     no node seen yet: no dump
	//	└─ tree
	//	   └─ * /usr/bin/proc
	//	      └─ / tmp
	//	         └─ / a       7.2
	//
	// Then with 7.6 as the only version left: no dump, and the security profile isn't marked as sent.

	m, handler, _ := newWPDumpManager(t)
	p := wpInsert(t, m, wpOpen(wpTag1, time.Now(), "/tmp/a"))
	p.EnsureVersion("7.6", []string{"image_tag:7.6"}, 10)

	m.persistAllProfiles()
	require.Len(t, handler.dumps, 1)
	assert.Equal(t, wpTag1, handler.dumps[0].imageTag, "7.6 has no node yet")
	assert.True(t, p.HasVersionBeenSent(wpTag1))
	assert.False(t, p.HasVersionBeenSent("7.6"))

	m, handler, _ = newWPDumpManager(t)
	p = wpInsert(t, m, wpOpen(wpTag1, time.Now(), "/tmp/a"))
	p.EnsureVersion("7.6", nil, 1) // 7.6 is the only version left
	require.Equal(t, []string{"7.6"}, p.GetVersions())
	m.persistAllProfiles()
	assert.Empty(t, handler.dumps)
	assert.False(t, p.HasVersionBeenSent("7.6"), "no dump was sent")
}

// The dumps of the image tags are encoded from a tree that holds the invariants: a file refreshed alone, as the kernel
// sampling does, brings its process up to its last seen in the dump of its image tag.
func TestWorkloadProfile_DumpsSyncTheTree(t *testing.T) {
	// The file is refreshed alone 10 minutes later, as the kernel sampling does:
	//
	//	* /usr/bin/proc       7.2[base-base]     → 7.2[base-base+10m] in the dump of 7.2
	//	└─ / tmp              7.2[base-base]     → 7.2[base-base+10m]
	//	   └─ / a             7.2[base-base+10m] 7.4[base-base]

	m, handler, _ := newWPDumpManager(t)
	base := time.Now().Add(-time.Hour)
	p := wpInsert(t, m, wpOpen(wpTag1, base, "/tmp/a"))
	wpInsert(t, m, wpOpen(wpTag2, base, "/tmp/a"))

	refreshed := base.Add(10 * time.Minute)
	p.Lock()
	var leaf *activity_tree.NodeBase
	for _, root := range p.ActivityTree.ProcessNodes {
		if tmp, ok := root.Files["tmp"]; ok {
			leaf = &tmp.Children["a"].NodeBase
		}
	}
	require.NotNil(t, leaf)
	leaf.AppendImageTagID(p.ActivityTree.GetImageTagID(wpTag1), refreshed)
	p.Unlock()

	m.persistAllProfiles()
	dumps := handler.byTag()
	require.Contains(t, dumps, wpTag1)
	var checked int
	wpWalkNodeBases(dumps[wpTag1].dump, func(label string, base *adproto.NodeBase) {
		if strings.HasPrefix(label, "mount ") {
			return
		}
		checked++
		assert.Equal(t, uint64(refreshed.UnixNano()), base.GetSeen()[wpTag1].GetLastSeen(), "%s: the dump should hold the synced last seen", label)
	})
	assert.Positive(t, checked)
}

// A dump is a snapshot of one profile: it holds the nodes of its image tag only, and each node holds the seen entry
// of that tag only.
func TestWorkloadProfile_DumpHoldsOnlyItsTag(t *testing.T) {
	// Times are seconds after base:
	//
	//	security profile of the image
	//	└─ tree
	//	   ├─ * /usr/bin/proc                 7.2 7.4
	//	   │  ├─ / tmp
	//	   │  │  ├─ / shared                   7.2[0s-0s] 7.4[1s-1s]
	//	   │  │  ├─ / only-7.2                 7.2[2s-2s]
	//	   │  │  └─ / only-7.4                 7.4[3s-3s]
	//	   │  ├─ ? replica.redis.local         7.2 7.4
	//	   │  │  ├─ A                          7.2[4s-4s]
	//	   │  │  └─ AAAA                       7.4[5s-5s]
	//	   │  ├─ # openat                      7.2[6s-6s]
	//	   │  ├─ # read                        7.4[7s-7s]
	//	   │  └─ & AF_INET                     7.4
	//	   │     └─ < 10.0.1.8:6379            7.4[8s-8s]
	//	   ├─ ~ /data                          7.2
	//	   └─ ~ /cache                         7.4
	//
	//	dump 7.2: /tmp/shared 7.2[0s-0s], /tmp/only-7.2, A, # openat, ~ /data
	//	dump 7.4: /tmp/shared 7.4[1s-1s], /tmp/only-7.4, AAAA, # read, the socket, ~ /cache

	m, handler, _ := newWPDumpManager(t)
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
// the tags of its header only, the first seen and last seen of its header as the start and end of the dump, and the
// syscalls of its header.
func TestWorkloadProfile_DumpCarriesHeader(t *testing.T) {
	// Times are minutes after base:
	//
	//	security profile of the image
	//	├─ header 7.2     service:redis env:prod        first seen 0m   last seen 1m
	//	├─ header 7.4     service:redis-next env:dev    first seen 2m   last seen 2m
	//	└─ tree
	//	   └─ * /usr/bin/proc
	//	      └─ / tmp
	//	         ├─ / a       7.2[0m-0m]
	//	         ├─ / b       7.2[1m-1m]
	//	         └─ / c       7.4[2m-2m]
	//
	//	dump 7.2: host, service redis, tags of header 7.2, start 0m, end 1m, syscalls of header 7.2
	//	dump 7.4: host, service redis-next, tags of header 7.4, start 2m, end 2m, syscalls of header 7.4

	m, handler, _ := newWPDumpManager(t)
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
		assert.Equal(t, header.LastEditNano, d.dump.GetMetadata().GetEnd(), "%s: the end of the dump is the last edit of its header", tag)
		assert.Equal(t, header.Syscalls, d.dump.GetSyscalls(), "%s: the dump carries the syscalls of its header", tag)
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
func TestWorkloadProfile_DumpDoesNotAlterTheSecurityProfile(t *testing.T) {
	//	* /usr/bin/proc           7.2 7.4
	//	└─ / tmp
	//	   ├─ / a                 7.2 7.4
	//	   └─ / b                 7.4
	//
	// Two periodic dumps send the same two dumps, and the tree keeps all its nodes and both versions.

	m, handler, _ := newWPDumpManager(t)
	now := time.Now()
	p := wpInsert(t, m, wpOpen(wpTag1, now, "/tmp/a"))
	wpInsert(t, m, wpOpen(wpTag2, now, "/tmp/a"))
	wpInsert(t, m, wpOpen(wpTag2, now, "/tmp/b"))
	before := len(profileNodeBases(p))

	require.NoError(t, m.persistProfile(p))
	p.Lock()
	p.RecordVersionEditedLocked(wpTag1)
	p.RecordVersionEditedLocked(wpTag2)
	p.Unlock()
	require.NoError(t, m.persistProfile(p))
	assert.Equal(t, before, len(profileNodeBases(p)))
	assert.ElementsMatch(t, []string{wpTag1, wpTag2}, p.GetVersions())
	require.Len(t, handler.dumps, 4)
	assert.Equal(t, wpDumpFiles(handler.dumps[0].dump), wpDumpFiles(handler.dumps[2].dump))
	assert.Equal(t, wpDumpFiles(handler.dumps[1].dump), wpDumpFiles(handler.dumps[3].dump))
}

// --- Syscalls of the header come from the syscall nodes only ---

func wpBind(imageTag string, at time.Time, ip string, port uint16) *model.Event {
	event := wpEvent(model.BindEventType, imageTag, at)
	event.Bind.AddrFamily = unix.AF_INET
	event.Bind.Addr = model.IPPortContext{IPNet: net.IPNet{IP: net.ParseIP(ip).To4(), Mask: net.CIDRMask(32, 32)}, Port: port}
	event.Bind.Protocol = unix.IPPROTO_TCP
	return event
}

// The syscalls of a header only come from the syscall nodes: an activity (bind, connect, open, exec, DNS…) adds
// none, even when it stands for a syscall. The syscall monitor reports these syscalls as syscall nodes.
func TestWorkloadProfile_HeaderSyscallsOnlyFromSyscallNodes(t *testing.T) {
	//	security profile of the image
	//	├─ header 7.2     syscalls: none → bind, once the syscall node is inserted
	//	└─ tree
	//	   ├─ * /usr/bin/known            7.2, the exec adds no syscall
	//	   └─ * /usr/bin/proc             7.2
	//	      ├─ ? replica.redis.local     adds no syscall
	//	      ├─ & AF_INET
	//	      │  ├─ > 0.0.0.0:6379         adds no syscall
	//	      │  └─ < 10.0.1.8:6379        adds no syscall
	//	      ├─ / data
	//	      │  └─ / redis
	//	      │     └─ / dump.rdb          adds no syscall
	//	      └─ # bind                    adds bind, unless the syscalls event type is not collected

	base := time.Now().Add(-time.Minute)
	activities := func(t *testing.T, m *Manager) *profile.Profile {
		p := wpInsert(t, m, wpEvent(model.ExecEventType, wpTag1, base))
		wpInsert(t, m, wpDNS(wpTag1, base.Add(time.Second), "replica.redis.local", 1))
		wpInsert(t, m, wpBind(wpTag1, base.Add(2*time.Second), "0.0.0.0", 6379))
		wpInsert(t, m, wpConnect(wpTag1, base.Add(3*time.Second), "10.0.1.8", 6379))
		wpInsert(t, m, wpOpen(wpTag1, base.Add(4*time.Second), "/data/redis/dump.rdb"))
		return p
	}

	t.Run("activities add no syscall", func(t *testing.T) {
		m, _ := newWPManager(t)
		p := activities(t, m)
		assert.Empty(t, wpHeader(t, p, wpTag1).Syscalls, "exec, DNS, bind, connect and open add no syscall")

		wpInsert(t, m, wpSyscalls(wpTag1, base.Add(5*time.Second), model.SysBind))
		assert.Equal(t, []uint32{uint32(model.SysBind)}, wpHeader(t, p, wpTag1).Syscalls, "only the syscall node adds its syscall")
	})

	t.Run("syscalls not collected", func(t *testing.T) {
		m, _ := newWPManager(t)
		m.config.RuntimeSecurity.SecurityProfileEventTypes = slices.DeleteFunc(slices.Clone(m.config.RuntimeSecurity.SecurityProfileEventTypes), func(et model.EventType) bool {
			return et == model.SyscallsEventType
		})
		p := activities(t, m)
		m.insertEventIntoProfile(wpSyscalls(wpTag1, base.Add(5*time.Second), model.SysBind, model.SysOpenat))
		assert.Empty(t, wpHeader(t, p, wpTag1).Syscalls, "without the syscalls event type, the header has no syscall")
	})
}

// --- Example: redis 7.2 then redis 7.4 ---

// The example replays the life of the image redis in two versions, each one running in its own container, tN being
// N seconds after t0:
//
//   - redis 7.2, from t0 to t4: docker-entrypoint.sh starts and mounts /data (t0). redis-server binds 0.0.0.0:6379 and
//     uses CAP_NET_BIND_SERVICE (t1), reads /data/redis/dump.rdb and resolves replica.redis.local, type A (t2), reads
//     /data/redis/appendonly.aof, resolves replica.redis.local, type AAAA, and connects to 10.0.1.8:6379 (t3), then
//     resolves backup.redis.local, type A, connects to 10.0.2.4:6379 (in progress) and uses CAP_NET_ADMIN (t4).
//     redis-sentinel writes /var/log/sentinel.log (t4).
//   - redis 7.4, from t5 to t6: docker-entrypoint.sh mounts /data (t5) and only redis-sentinel runs: it binds
//     0.0.0.0:26379 and uses CAP_NET_BIND_SERVICE (t5), writes /var/log/sentinel.log, resolves sentinel.redis.local,
//     type A, and connects to 10.0.1.8:6379 (t6).
//
// The syscall monitor reports the syscalls behind these events: bind, openat, fstat, connect and write.
//
// The expected trees are drawn one node per line, below its parent, each node with the seen entry of each image tag it
// holds, as tag[first seen-last seen]:
//
//	* process          / file or directory   ? DNS name, with its request types below
//	& socket family    > bind                < connect
//	# syscall          ^ capability          ~ mount (a mount is not below a process)

// wpExampleEvent returns an event of the process at the end of the lineage, in the container of the image tag. The
// lineage goes from the entrypoint of the container to the process of the event, each path being one process.
func wpExampleEvent(eventType model.EventType, imageTag string, at time.Time, lineage ...string) *model.Event {
	event := wpEvent(eventType, imageTag, at)
	container := event.ProcessCacheEntry
	parent := container.Ancestor // the shim, outside of the container
	var entry *model.ProcessCacheEntry
	for i, path := range lineage {
		entry = model.NewPlaceholderProcessCacheEntry(uint32(100+i), uint32(100+i), false)
		entry.ContainerContext = container.ContainerContext
		entry.CGroup = container.CGroup
		entry.FileEvent.PathnameStr = path
		entry.FileEvent.BasenameStr = filepath.Base(path)
		entry.FileEvent.Inode = uint64(1000 + len(path))
		entry.FileEvent.MountID = 1
		entry.ExecTime = at
		entry.PPid = parent.Pid
		entry.Ancestor = parent
		parent = entry
	}
	event.ProcessCacheEntry = entry
	event.ProcessContext = &entry.ProcessContext
	if eventType == model.ExecEventType {
		event.Exec.Process = &entry.Process
	}
	return event
}

const (
	wpEntrypoint = "/usr/local/bin/docker-entrypoint.sh"
	wpServer     = "/usr/local/bin/redis-server"
	wpSentinel   = "/usr/local/bin/redis-sentinel"
)

// wpExampleEvents returns the events of the example: redis 7.2 runs from t0 to t4, redis 7.4 from t5 to t6.
func wpExampleEvents(t0 time.Time) []*model.Event {
	model.SECLConstants() // the names of the address families of the socket nodes
	at := func(n int) time.Time { return t0.Add(time.Duration(n) * time.Second) }
	server := []string{wpEntrypoint, wpServer}
	sentinel := []string{wpEntrypoint, wpSentinel}
	open := func(tag string, n int, path string, lineage []string) *model.Event {
		event := wpExampleEvent(model.FileOpenEventType, tag, at(n), lineage...)
		event.Open.File.PathnameStr = path
		event.Open.File.BasenameStr = filepath.Base(path)
		event.Open.Flags = unix.O_RDONLY
		return event
	}
	dns := func(tag string, n int, qname string, qtype uint16, lineage []string) *model.Event {
		event := wpExampleEvent(model.DNSEventType, tag, at(n), lineage...)
		event.DNS.Question = model.DNSQuestion{Name: qname, Type: qtype, Class: 1, Size: 32, Count: 1}
		return event
	}
	addr := func(ip string, port uint16) model.IPPortContext {
		return model.IPPortContext{IPNet: net.IPNet{IP: net.ParseIP(ip).To4(), Mask: net.CIDRMask(32, 32)}, Port: port}
	}
	bind := func(tag string, n int, ip string, port uint16, lineage []string) *model.Event {
		event := wpExampleEvent(model.BindEventType, tag, at(n), lineage...)
		event.Bind.AddrFamily = unix.AF_INET
		event.Bind.Addr = addr(ip, port)
		event.Bind.Protocol = unix.IPPROTO_TCP
		return event
	}
	connect := func(tag string, n int, ip string, port uint16, lineage []string) *model.Event {
		event := wpExampleEvent(model.ConnectEventType, tag, at(n), lineage...)
		event.Connect.AddrFamily = unix.AF_INET
		event.Connect.Addr = addr(ip, port)
		event.Connect.Protocol = unix.IPPROTO_TCP
		return event
	}
	syscalls := func(tag string, n int, lineage []string, nrs ...model.Syscall) *model.Event {
		event := wpExampleEvent(model.SyscallsEventType, tag, at(n), lineage...)
		event.Syscalls.Syscalls = nrs
		return event
	}
	capability := func(tag string, n int, capability uint64, lineage []string) *model.Event {
		event := wpExampleEvent(model.CapabilitiesEventType, tag, at(n), lineage...)
		event.CapabilitiesUsage.Attempted = 1 << capability
		event.CapabilitiesUsage.Used = 1 << capability
		return event
	}
	mount := func(tag string, n int) *model.Event {
		event := wpExampleEvent(model.FileMountEventType, tag, at(n), wpEntrypoint)
		event.Mount.Mount.Path = "/data"
		event.Mount.Mount.RootStr = "/"
		event.Mount.Mount.FSType = "ext4"
		return event
	}
	return []*model.Event{
		// redis 7.2
		wpExampleEvent(model.ExecEventType, wpTag1, at(0), wpEntrypoint),
		mount(wpTag1, 0),
		bind(wpTag1, 1, "0.0.0.0", 6379, server),
		capability(wpTag1, 1, unix.CAP_NET_BIND_SERVICE, server),
		syscalls(wpTag1, 1, server, model.SysBind),
		open(wpTag1, 2, "/data/redis/dump.rdb", server),
		dns(wpTag1, 2, "replica.redis.local", 1, server),
		syscalls(wpTag1, 2, server, model.SysOpenat, model.SysFstat),
		open(wpTag1, 3, "/data/redis/appendonly.aof", server),
		dns(wpTag1, 3, "replica.redis.local", 28, server),
		connect(wpTag1, 3, "10.0.1.8", 6379, server),
		syscalls(wpTag1, 3, server, model.SysOpenat, model.SysConnect),
		dns(wpTag1, 4, "backup.redis.local", 1, server),
		connect(wpTag1, 4, "10.0.2.4", 6379, server),
		syscalls(wpTag1, 4, server, model.SysWrite, model.SysConnect),
		capability(wpTag1, 4, unix.CAP_NET_ADMIN, server),
		open(wpTag1, 4, "/var/log/sentinel.log", sentinel),
		syscalls(wpTag1, 4, sentinel, model.SysOpenat),
		// redis 7.4
		mount(wpTag2, 5),
		bind(wpTag2, 5, "0.0.0.0", 26379, sentinel),
		capability(wpTag2, 5, unix.CAP_NET_BIND_SERVICE, sentinel),
		syscalls(wpTag2, 5, sentinel, model.SysBind),
		open(wpTag2, 6, "/var/log/sentinel.log", sentinel),
		dns(wpTag2, 6, "sentinel.redis.local", 1, sentinel),
		connect(wpTag2, 6, "10.0.1.8", 6379, sentinel),
		syscalls(wpTag2, 6, sentinel, model.SysOpenat, model.SysWrite, model.SysConnect),
	}
}

var wpCapabilityNames = map[uint64]string{
	unix.CAP_NET_BIND_SERVICE: "CAP_NET_BIND_SERVICE",
	unix.CAP_NET_ADMIN:        "CAP_NET_ADMIN",
}

var wpDNSTypeNames = map[uint32]string{1: "A", 28: "AAAA"}

// wpSeenLabel renders the seen entries of a node of a dump: tag[first seen-last seen], relative to t0.
func wpSeenLabel(base *adproto.NodeBase, t0 time.Time) string {
	var entries []string
	for tag, times := range base.GetSeen() {
		entries = append(entries, fmt.Sprintf("%s[t%d-t%d]", tag, (int64(times.GetFirstSeen())-t0.UnixNano())/int64(time.Second), (int64(times.GetLastSeen())-t0.UnixNano())/int64(time.Second)))
	}
	sort.Strings(entries)
	return strings.Join(entries, " ")
}

// wpRenderBlock is a node of the rendering of a dump, with the lines of its subtree.
type wpRenderBlock struct {
	line     string
	children []wpRenderBlock
}

func (b wpRenderBlock) write(sb *strings.Builder, depth int) {
	sb.WriteString(strings.Repeat("  ", depth) + b.line + "\n")
	for _, child := range b.children {
		child.write(sb, depth+1)
	}
}

func sortedWPBlocks(blocks []wpRenderBlock) []wpRenderBlock {
	sort.Slice(blocks, func(i, j int) bool { return blocks[i].line < blocks[j].line })
	return blocks
}

func wpRenderFile(file *adproto.FileActivityNode, t0 time.Time) wpRenderBlock {
	block := wpRenderBlock{line: "/ " + file.GetName() + " " + wpSeenLabel(file.GetNodeBase(), t0)}
	for _, child := range file.GetChildren() {
		block.children = append(block.children, wpRenderFile(child, t0))
	}
	block.children = sortedWPBlocks(block.children)
	return block
}

func wpRenderProcess(node *adproto.ProcessActivityNode, t0 time.Time) wpRenderBlock {
	block := wpRenderBlock{line: "* " + filepath.Base(node.GetProcess().GetFile().GetPath()) + " " + wpSeenLabel(node.GetNodeBase(), t0)}
	var processes, files, dns, sockets, syscalls, capabilities []wpRenderBlock
	for _, child := range node.GetChildren() {
		processes = append(processes, wpRenderProcess(child, t0))
	}
	for _, file := range node.GetFiles() {
		files = append(files, wpRenderFile(file, t0))
	}
	for _, dnsNode := range node.GetDnsNames() {
		name := ""
		if len(dnsNode.GetRequests()) > 0 {
			name = dnsNode.GetRequests()[0].GetName()
		}
		var requests []*adproto.NodeBase
		for _, request := range dnsNode.GetRequests() {
			requests = append(requests, request.GetNodeBase())
		}
		dnsBlock := wpRenderBlock{line: "? " + name + " " + wpSeenLabel(wpGroupSeen(requests...), t0)}
		for _, request := range dnsNode.GetRequests() {
			dnsBlock.children = append(dnsBlock.children, wpRenderBlock{line: wpDNSRequestLine(request, t0)})
		}
		dnsBlock.children = sortedWPBlocks(dnsBlock.children)
		dns = append(dns, dnsBlock)
	}
	for _, sock := range node.GetSockets() {
		sockBlock := wpRenderBlock{line: wpSocketLine(sock, t0)}
		var binds, connects []wpRenderBlock
		for _, bind := range sock.GetBind() {
			binds = append(binds, wpRenderBlock{line: fmt.Sprintf("> %s:%d %s", bind.GetIp(), bind.GetPort(), wpSeenLabel(bind.GetNodeBase(), t0))})
		}
		for _, connect := range sock.GetConnect() {
			connects = append(connects, wpRenderBlock{line: fmt.Sprintf("< %s:%d %s", connect.GetIp(), connect.GetPort(), wpSeenLabel(connect.GetNodeBase(), t0))})
		}
		sockBlock.children = append(sortedWPBlocks(binds), sortedWPBlocks(connects)...)
		sockets = append(sockets, sockBlock)
	}
	for _, sc := range node.GetSyscallNodes() {
		name := strings.ToLower(strings.TrimPrefix(model.Syscall(sc.GetSyscall()).String(), "Sys"))
		syscalls = append(syscalls, wpRenderBlock{line: "# " + name + " " + wpSeenLabel(sc.GetNodeBase(), t0)})
	}
	for _, capability := range node.GetCapabilityNodes() {
		name, ok := wpCapabilityNames[capability.GetCapability()]
		if !ok {
			name = fmt.Sprintf("cap %d", capability.GetCapability())
		}
		capabilities = append(capabilities, wpRenderBlock{line: "^ " + name + " " + wpSeenLabel(capability.GetNodeBase(), t0)})
	}
	for _, group := range [][]wpRenderBlock{processes, files, dns, sockets, syscalls, capabilities} {
		block.children = append(block.children, sortedWPBlocks(group)...)
	}
	return block
}

// wpRenderDump draws the profile a dump carries: one line per node, below its parent.
func wpRenderDump(dump *adproto.SecDump, t0 time.Time) string {
	var sb strings.Builder
	var roots []wpRenderBlock
	for _, root := range dump.GetTree() {
		roots = append(roots, wpRenderProcess(root, t0))
	}
	for _, block := range sortedWPBlocks(roots) {
		block.write(&sb, 0)
	}
	var mounts []wpRenderBlock
	for _, mount := range dump.GetMounts() {
		mounts = append(mounts, wpRenderBlock{line: "~ " + mount.GetMountPoint() + " " + wpSeenLabel(mount.GetNodeBase(), t0)})
	}
	for _, block := range sortedWPBlocks(mounts) {
		block.write(&sb, 0)
	}
	return sb.String()
}

// wpDNSRequestLine renders a DNS request of a dump, keyed by its type, with its seen entries.
func wpDNSRequestLine(request *adproto.DNSInfo, t0 time.Time) string {
	return wpDNSTypeNames[request.GetType()] + " " + wpSeenLabel(request.GetNodeBase(), t0)
}

// wpSocketLine renders a socket of a dump, keyed by its family, with the seen entries of its bind and connect nodes.
func wpSocketLine(sock *adproto.SocketNode, t0 time.Time) string {
	var leaves []*adproto.NodeBase
	for _, bind := range sock.GetBind() {
		leaves = append(leaves, bind.GetNodeBase())
	}
	for _, connect := range sock.GetConnect() {
		leaves = append(leaves, connect.GetNodeBase())
	}
	return "& " + sock.GetFamily() + " " + wpSeenLabel(wpGroupSeen(leaves...), t0)
}

// wpGroupSeen returns the seen of a DNS or socket node of a dump, which only groups its leaves and has no node base
// of its own: for each image tag, the earliest first seen and the latest last seen of its leaves.
func wpGroupSeen(leaves ...*adproto.NodeBase) *adproto.NodeBase {
	group := &adproto.NodeBase{Seen: map[string]*adproto.ImageTagTimes{}}
	for _, leaf := range leaves {
		for tag, times := range leaf.GetSeen() {
			cur, ok := group.Seen[tag]
			if !ok {
				group.Seen[tag] = &adproto.ImageTagTimes{FirstSeen: times.GetFirstSeen(), LastSeen: times.GetLastSeen()}
				continue
			}
			cur.FirstSeen = min(cur.FirstSeen, times.GetFirstSeen())
			cur.LastSeen = max(cur.LastSeen, times.GetLastSeen())
		}
	}
	return group
}

// The example through the security profile manager: the header of each image tag holds its first and last seen and the
// syscalls of its syscall nodes, and the tick sends one activity dump per profile, each dump holding only the nodes
// and the seen entry of its image tag.
func TestWorkloadProfile_Example(t *testing.T) {
	//	security profile of redis
	//	├─ header 7.2     first seen t0   last seen t4   syscalls bind, connect, fstat, openat, write
	//	├─ header 7.4     first seen t5   last seen t6   syscalls bind, connect, openat, write
	//	└─ tree
	//	   ├─ * docker-entrypoint.sh             7.2[t0-t4] 7.4[t5-t6]
	//	   │  ├─ * redis-sentinel                7.2[t4-t4] 7.4[t5-t6]
	//	   │  │  ├─ / var / log / sentinel.log   7.2[t4-t4] 7.4[t6-t6]
	//	   │  │  ├─ ? sentinel.redis.local       7.4[t6-t6]
	//	   │  │  │  └─ A                         7.4[t6-t6]
	//	   │  │  ├─ & AF_INET                    7.4[t5-t6]
	//	   │  │  │  ├─ > 0.0.0.0:26379           7.4[t5-t5]
	//	   │  │  │  └─ < 10.0.1.8:6379           7.4[t6-t6]
	//	   │  │  ├─ # bind, # connect, # write   7.4
	//	   │  │  ├─ # openat                     7.2[t4-t4] 7.4[t6-t6]
	//	   │  │  └─ ^ CAP_NET_BIND_SERVICE       7.4[t5-t5]
	//	   │  └─ * redis-server                  7.2[t1-t4]
	//	   │     ├─ / data / redis               7.2[t2-t3]
	//	   │     │  ├─ / appendonly.aof          7.2[t3-t3]
	//	   │     │  └─ / dump.rdb                7.2[t2-t2]
	//	   │     ├─ ? backup.redis.local         7.2[t4-t4]
	//	   │     │  └─ A                         7.2[t4-t4]
	//	   │     ├─ ? replica.redis.local        7.2[t2-t3]
	//	   │     │  ├─ A                         7.2[t2-t2]
	//	   │     │  └─ AAAA                      7.2[t3-t3]
	//	   │     ├─ & AF_INET                    7.2[t1-t4]
	//	   │     │  ├─ > 0.0.0.0:6379            7.2[t1-t1]
	//	   │     │  ├─ < 10.0.1.8:6379           7.2[t3-t3]
	//	   │     │  └─ < 10.0.2.4:6379           7.2[t4-t4]
	//	   │     ├─ # bind, # connect, # fstat, # openat, # write   7.2
	//	   │     └─ ^ CAP_NET_ADMIN, ^ CAP_NET_BIND_SERVICE         7.2
	//	   └─ ~ /data                            7.2[t0-t0] 7.4[t5-t5]
	//
	// The tick splits it into the dumps of 7.2 and 7.4 expected below.

	m, handler, _ := newWPDumpManager(t)
	t0 := time.Now().Add(-time.Minute).Truncate(time.Second)
	var p *profile.Profile
	for _, event := range wpExampleEvents(t0) {
		p = wpInsert(t, m, event)
	}

	sorted := func(syscalls ...model.Syscall) []uint32 {
		out := make([]uint32, 0, len(syscalls))
		for _, syscall := range syscalls {
			out = append(out, uint32(syscall))
		}
		slices.Sort(out)
		return out
	}
	for tag, expected := range map[string]struct {
		firstSeen, lastSeen int
		syscalls            []uint32
	}{
		wpTag1: {0, 4, sorted(model.SysOpenat, model.SysFstat, model.SysWrite, model.SysBind, model.SysConnect)},
		wpTag2: {5, 6, sorted(model.SysOpenat, model.SysWrite, model.SysBind, model.SysConnect)},
	} {
		header := wpHeader(t, p, tag)
		assert.Equal(t, uint64(t0.Add(time.Duration(expected.firstSeen)*time.Second).UnixNano()), header.FirstSeenNano, "first seen of %s", tag)
		assert.Equal(t, uint64(t0.Add(time.Duration(expected.lastSeen)*time.Second).UnixNano()), header.LastSeenNano, "last seen of %s", tag)
		assert.Equal(t, expected.syscalls, header.Syscalls, "syscalls of %s", tag)
	}

	// the profiles the dumps carry, each node with the seen entry of the image tag of the dump
	expectedDumps := map[string]string{
		wpTag1: `* docker-entrypoint.sh 7.2[t0-t4]
  * redis-sentinel 7.2[t4-t4]
    / var 7.2[t4-t4]
      / log 7.2[t4-t4]
        / sentinel.log 7.2[t4-t4]
    # openat 7.2[t4-t4]
  * redis-server 7.2[t1-t4]
    / data 7.2[t2-t3]
      / redis 7.2[t2-t3]
        / appendonly.aof 7.2[t3-t3]
        / dump.rdb 7.2[t2-t2]
    ? backup.redis.local 7.2[t4-t4]
      A 7.2[t4-t4]
    ? replica.redis.local 7.2[t2-t3]
      A 7.2[t2-t2]
      AAAA 7.2[t3-t3]
    & AF_INET 7.2[t1-t4]
      > 0.0.0.0:6379 7.2[t1-t1]
      < 10.0.1.8:6379 7.2[t3-t3]
      < 10.0.2.4:6379 7.2[t4-t4]
    # bind 7.2[t1-t1]
    # connect 7.2[t3-t4]
    # fstat 7.2[t2-t2]
    # openat 7.2[t2-t3]
    # write 7.2[t4-t4]
    ^ CAP_NET_ADMIN 7.2[t4-t4]
    ^ CAP_NET_BIND_SERVICE 7.2[t1-t1]
~ /data 7.2[t0-t0]
`,
		wpTag2: `* docker-entrypoint.sh 7.4[t5-t6]
  * redis-sentinel 7.4[t5-t6]
    / var 7.4[t6-t6]
      / log 7.4[t6-t6]
        / sentinel.log 7.4[t6-t6]
    ? sentinel.redis.local 7.4[t6-t6]
      A 7.4[t6-t6]
    & AF_INET 7.4[t5-t6]
      > 0.0.0.0:26379 7.4[t5-t5]
      < 10.0.1.8:6379 7.4[t6-t6]
    # bind 7.4[t5-t5]
    # connect 7.4[t6-t6]
    # openat 7.4[t6-t6]
    # write 7.4[t6-t6]
    ^ CAP_NET_BIND_SERVICE 7.4[t5-t5]
~ /data 7.4[t5-t5]
`,
	}

	m.persistAllProfiles()
	dumps := handler.byTag()
	require.Len(t, handler.dumps, 2, "one dump per profile")
	for tag, expected := range expectedDumps {
		require.Contains(t, dumps, tag)
		assert.Equal(t, testImageName, dumps[tag].imageName)
		assert.Equal(t, expected, wpRenderDump(dumps[tag].dump, t0), "the dump of %s", tag)
		assert.Equal(t, wpHeader(t, p, tag).Syscalls, dumps[tag].dump.GetSyscalls(), "the dump of %s carries the syscalls of its header", tag)
	}
}

// The dumps sent to the backend, one per image tag, say whether this Agent records every capability check.
func TestWorkloadProfile_DumpsReportCapabilitiesMonitoring(t *testing.T) {
	for _, monitored := range []bool{true, false} {
		m, handler, _ := newWPDumpManager(t)
		m.config.Probe = &pconfig.Config{
			CapabilitiesMonitoringEnabled:           true,
			CapabilitiesMonitoringHostUserNSEnabled: monitored,
		}
		wpInsert(t, m, wpOpen(wpTag1, time.Now(), "/tmp/a"))
		wpInsert(t, m, wpOpen(wpTag2, time.Now(), "/tmp/b"))

		m.persistAllProfiles()
		dumps := handler.byTag()
		require.Len(t, dumps, 2)
		for tag, d := range dumps {
			assert.Equal(t, monitored, d.dump.GetCapabilitiesMonitoring(), "dump of %s with the host user namespace hooks attached: %t", tag, monitored)
		}
	}
}

// Instance tags (pod_name, container_id, kube_replica_set, ...) live on the running Instances
// attached to their image tag: they are never stored on VersionContext.Tags or saved to disk,
// and are computed on demand for dumps and anomaly events from the currently running instances only.
func TestWorkloadProfile_InstanceTagsLifecycle(t *testing.T) {
	m, handler, anomalies := newWPDumpManager(t)
	now := time.Now()

	newContainerEvent := func(cid string, inode uint64, imageTag, openPath string, extraTags ...string) (*model.Event, *cgroupModel.CacheEntry) {
		cgce := m.resolvers.CGroupResolver.Add(model.CGroupContext{
			CGroupID:      containerutils.CGroupID("/docker/" + cid),
			CGroupPathKey: model.PathKey{Inode: inode, MountID: 1},
		})
		require.NotNil(t, cgce)
		require.Equal(t, containerutils.ContainerID(cid), cgce.GetContainerID())
		ev := wpOpen(imageTag, now, openPath, extraTags...)
		ev.ProcessCacheEntry.ContainerContext.ContainerID = containerutils.ContainerID(cid)
		ev.ProcessCacheEntry.CGroup = cgce.GetCGroupContext()
		return ev, cgce
	}

	cid1 := fmt.Sprintf("%064x", 1)
	cid2 := fmt.Sprintf("%064x", 2)
	cid3 := fmt.Sprintf("%064x", 3)

	ev1, cgce1 := newContainerEvent(cid1, 1001, wpTag1, "/tmp/a", "service:redis", "env:prod", "pod_name:pod-1", "container_id:"+cid1, "kube_replica_set:rs-1")
	ev2, cgce2 := newContainerEvent(cid2, 1002, wpTag1, "/tmp/b", "service:redis", "env:prod", "pod_name:pod-2", "container_id:"+cid2, "kube_replica_set:rs-1")
	ev3, _ := newContainerEvent(cid3, 1003, wpTag2, "/tmp/c", "service:redis-next", "env:dev", "pod_name:pod-3", "container_id:"+cid3, "kube_replica_set:rs-2")

	p := wpInsert(t, m, ev1)
	wpInsert(t, m, ev2)
	wpInsert(t, m, ev3)

	// Persisted VersionContext.Tags must hold only non-instance tags.
	h1 := wpHeader(t, p, wpTag1)
	assert.ElementsMatch(t, []string{"image_name:" + testImageName, "image_tag:" + wpTag1, "service:redis", "env:prod"}, h1.Tags)
	h2 := wpHeader(t, p, wpTag2)
	assert.ElementsMatch(t, []string{"image_name:" + testImageName, "image_tag:" + wpTag2, "service:redis-next", "env:dev"}, h2.Tags)

	// Saved SecurityProfile protobuf on disk must contain no instance tags.
	diskBuf, err := p.Encode(config.Profile)
	require.NoError(t, err)
	var persisted adproto.SecurityProfile
	require.NoError(t, persisted.UnmarshalVT(diskBuf.Bytes()))
	assert.ElementsMatch(t, h1.Tags, persisted.ProfileContexts[wpTag1].Tags)
	assert.ElementsMatch(t, h2.Tags, persisted.ProfileContexts[wpTag2].Tags)

	// Dumps sent to backend include the running instances' tags for each image tag only.
	m.persistAllProfiles()
	dumps := handler.byTag()
	require.Contains(t, dumps, wpTag1)
	require.Contains(t, dumps, wpTag2)

	expectedTag1 := []string{
		"image_name:" + testImageName, "image_tag:" + wpTag1, "service:redis", "env:prod",
		"pod_name:pod-1", "container_id:" + cid1, "kube_replica_set:rs-1",
		"pod_name:pod-2", "container_id:" + cid2,
	}
	expectedTag2 := []string{
		"image_name:" + testImageName, "image_tag:" + wpTag2, "service:redis-next", "env:dev",
		"pod_name:pod-3", "container_id:" + cid3, "kube_replica_set:rs-2",
	}
	assert.ElementsMatch(t, expectedTag1, dumps[wpTag1].dump.GetTags())
	assert.ElementsMatch(t, expectedTag2, dumps[wpTag2].dump.GetTags())
	ddtags1, _ := dumps[wpTag1].header["ddtags"].(string)
	assert.ElementsMatch(t, expectedTag1, strings.Split(ddtags1, ","))
	ddtags2, _ := dumps[wpTag2].header["ddtags"].(string)
	assert.ElementsMatch(t, expectedTag2, strings.Split(ddtags2, ","))

	// GetVersionContextTags includes the running instances' tags for that image tag.
	tagsBeforeStop1, ok := p.GetVersionContextTags(wpTag1)
	require.True(t, ok)
	assert.ElementsMatch(t, expectedTag1, tagsBeforeStop1)

	// Stop cid1: its instance tags must immediately disappear while cid2 stays.
	m.onCGroupDeleted(cgce1)
	tagsAfterStop1, ok := p.GetVersionContextTags(wpTag1)
	require.True(t, ok)
	expectedAfterStop1 := []string{
		"image_name:" + testImageName, "image_tag:" + wpTag1, "service:redis", "env:prod",
		"pod_name:pod-2", "container_id:" + cid2, "kube_replica_set:rs-1",
	}
	assert.ElementsMatch(t, expectedAfterStop1, tagsAfterStop1)

	// Emit an anomaly on cid2: its SecurityProfileContext.Tags must NOT contain dead cid1/pod-1.
	ev2Anomaly, _ := newContainerEvent(cid2, 1002, wpTag1, "/tmp/anomaly-after-stop1", "service:redis", "env:prod", "pod_name:pod-2", "container_id:"+cid2, "kube_replica_set:rs-1")
	m.onEventTagsResolved(ev2Anomaly)
	require.NotEmpty(t, *anomalies)
	lastAnomaly := (*anomalies)[len(*anomalies)-1]
	assert.ElementsMatch(t, expectedAfterStop1, lastAnomaly.SecurityProfileContext.Tags)

	// Next dump for wpTag1 also reflects only currently running cid2.
	handler.dumps = nil
	m.persistAllProfiles()
	dumps = handler.byTag()
	require.Contains(t, dumps, wpTag1)
	assert.ElementsMatch(t, expectedAfterStop1, dumps[wpTag1].dump.GetTags())

	// Stop cid2 as well: no instance tags remain on wpTag1, version tags stay intact.
	m.onCGroupDeleted(cgce2)
	tagsAfterStopAll, ok := p.GetVersionContextTags(wpTag1)
	require.True(t, ok)
	assert.ElementsMatch(t, []string{"image_name:" + testImageName, "image_tag:" + wpTag1, "service:redis", "env:prod"}, tagsAfterStopAll)
}

// Loading a legacy profile from disk that already accumulated instance tags (e.g. from Agent 7.87)
// strips those dead instance tags so only currently running instances contribute instance tags.
func TestWorkloadProfile_LoadLegacyProfileFiltersInstanceTags(t *testing.T) {
	m, handler, _ := newWPDumpManager(t)
	now := time.Now()

	p := wpInsert(t, m, wpOpen(wpTag1, now, "/tmp/a", "service:redis", "env:prod"))
	buf, err := p.Encode(config.Profile)
	require.NoError(t, err)

	// Inject legacy bloated instance tags into the saved protobuf on disk.
	var persisted adproto.SecurityProfile
	require.NoError(t, persisted.UnmarshalVT(buf.Bytes()))
	for i := range 50 {
		persisted.ProfileContexts[wpTag1].Tags = append(
			persisted.ProfileContexts[wpTag1].Tags,
			fmt.Sprintf("pod_name:dead-pod-%d", i),
			fmt.Sprintf("container_id:%064x", 100+i),
			fmt.Sprintf("kube_replica_set:dead-rs-%d", i),
		)
	}
	raw, err := persisted.MarshalVT()
	require.NoError(t, err)

	// Persist the legacy polluted bytes to local storage and drop the in-memory profile to force a reload.
	p.Metadata.Name = "legacy-polluted-profile"
	require.NoError(t, m.localStorage.Persist(config.StorageRequest{Format: config.Profile}, p, bytes.NewBuffer(raw)))
	delete(m.profiles, testSelector)

	// A new container starts on wpTag1 and triggers reload from disk.
	liveCID := fmt.Sprintf("%064x", 42)
	liveCG := m.resolvers.CGroupResolver.Add(model.CGroupContext{
		CGroupID:      containerutils.CGroupID("/docker/" + liveCID),
		CGroupPathKey: model.PathKey{Inode: 2001, MountID: 1},
	})
	require.Equal(t, containerutils.ContainerID(liveCID), liveCG.GetContainerID())
	liveEv := wpOpen(wpTag1, now.Add(time.Minute), "/tmp/b", "service:redis", "env:prod", "pod_name:live-pod", "container_id:"+liveCID)
	liveEv.ProcessCacheEntry.ContainerContext.ContainerID = containerutils.ContainerID(liveCID)
	liveEv.ProcessCacheEntry.CGroup = liveCG.GetCGroupContext()

	reloaded := wpInsert(t, m, liveEv)
	assert.ElementsMatch(t, []string{"image_name:" + testImageName, "image_tag:" + wpTag1, "service:redis", "env:prod"}, wpHeader(t, reloaded, wpTag1).Tags)

	m.persistAllProfiles()
	dumps := handler.byTag()
	require.Contains(t, dumps, wpTag1)
	assert.ElementsMatch(t, []string{
		"image_name:" + testImageName, "image_tag:" + wpTag1, "service:redis", "env:prod",
		"pod_name:live-pod", "container_id:" + liveCID,
	}, dumps[wpTag1].dump.GetTags())
}

// An instance first seen without an image_tag falls back to "latest", then upgrades to its
// resolved image_tag once a subsequent event supplies it, while a genuine image_tag:latest stays pinned.
func TestWorkloadProfile_FallbackLatestInstanceUpgradesToResolvedImageTag(t *testing.T) {
	m, handler, anomalies := newWPDumpManager(t)
	now := time.Now()

	fallbackCID := fmt.Sprintf("%064x", 70)
	fallbackCG := m.resolvers.CGroupResolver.Add(model.CGroupContext{
		CGroupID:      containerutils.CGroupID("/docker/" + fallbackCID),
		CGroupPathKey: model.PathKey{Inode: 7001, MountID: 1},
	})
	require.Equal(t, containerutils.ContainerID(fallbackCID), fallbackCG.GetContainerID())

	// First event has image_name and instance tags, but no image_tag yet -> falls back to "latest".
	evNoTag := wpOpen("", now, "/tmp/no-tag", "pod_name:upgraded-pod", "container_id:"+fallbackCID)
	evNoTag.ProcessCacheEntry.ContainerContext.ContainerID = containerutils.ContainerID(fallbackCID)
	evNoTag.ProcessCacheEntry.CGroup = fallbackCG.GetCGroupContext()
	evNoTag.ProcessCacheEntry.ContainerContext.Tags = []string{
		"image_name:" + testImageName,
		"pod_name:upgraded-pod",
		"container_id:" + fallbackCID,
	}

	p := wpInsert(t, m, evNoTag)
	latestTags, ok := p.GetVersionContextTags("latest")
	require.True(t, ok)
	assert.Contains(t, latestTags, "pod_name:upgraded-pod")
	assert.Contains(t, latestTags, "container_id:"+fallbackCID)

	// Genuine "latest" container stays attached to "latest".
	realLatestCID := fmt.Sprintf("%064x", 71)
	realLatestCG := m.resolvers.CGroupResolver.Add(model.CGroupContext{
		CGroupID:      containerutils.CGroupID("/docker/" + realLatestCID),
		CGroupPathKey: model.PathKey{Inode: 7002, MountID: 1},
	})
	require.Equal(t, containerutils.ContainerID(realLatestCID), realLatestCG.GetContainerID())
	evRealLatest := wpOpen("latest", now.Add(time.Second), "/tmp/real-latest", "pod_name:real-latest-pod", "container_id:"+realLatestCID)
	evRealLatest.ProcessCacheEntry.ContainerContext.ContainerID = containerutils.ContainerID(realLatestCID)
	evRealLatest.ProcessCacheEntry.CGroup = realLatestCG.GetCGroupContext()
	wpInsert(t, m, evRealLatest)

	// Subsequent event for fallbackCID resolves image_tag to wpTag1 -> instance upgrades from fallback to wpTag1.
	evResolved := wpOpen(wpTag1, now.Add(2*time.Second), "/tmp/resolved", "pod_name:upgraded-pod", "container_id:"+fallbackCID)
	evResolved.ProcessCacheEntry.ContainerContext.ContainerID = containerutils.ContainerID(fallbackCID)
	evResolved.ProcessCacheEntry.CGroup = fallbackCG.GetCGroupContext()
	m.onEventTagsResolved(evResolved)

	v1Tags, ok := p.GetVersionContextTags(wpTag1)
	require.True(t, ok)
	assert.Contains(t, v1Tags, "pod_name:upgraded-pod")
	assert.Contains(t, v1Tags, "container_id:"+fallbackCID)
	assert.NotContains(t, v1Tags, "pod_name:real-latest-pod")

	latestTags, ok = p.GetVersionContextTags("latest")
	require.True(t, ok)
	assert.NotContains(t, latestTags, "pod_name:upgraded-pod")
	assert.Contains(t, latestTags, "pod_name:real-latest-pod")

	// Anomaly emitted on evResolved carries the upgraded instance's tags.
	require.NotEmpty(t, *anomalies)
	lastAnomaly := (*anomalies)[len(*anomalies)-1]
	assert.Contains(t, lastAnomaly.SecurityProfileContext.Tags, "pod_name:upgraded-pod")

	// Dumps carry each instance's tags on its resolved image tag only.
	m.persistAllProfiles()
	dumps := handler.byTag()
	require.Contains(t, dumps, wpTag1)
	require.Contains(t, dumps, "latest")
	assert.Contains(t, dumps[wpTag1].dump.GetTags(), "pod_name:upgraded-pod")
	assert.NotContains(t, dumps["latest"].dump.GetTags(), "pod_name:upgraded-pod")
	assert.Contains(t, dumps["latest"].dump.GetTags(), "pod_name:real-latest-pod")
}
