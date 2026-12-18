// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

// Package securityprofile holds security profiles related files
package securityprofile

// This file holds the functional tests of the workload profiles, driven through the security profile manager.

import (
	"errors"
	"net"
	"path/filepath"
	"slices"
	"testing"
	"time"

	adproto "github.com/DataDog/agent-payload/v5/cws/dumpsv1"
	"github.com/cilium/ebpf"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/atomic"
	"golang.org/x/sys/unix"

	"github.com/DataDog/datadog-agent/pkg/security/config"
	"github.com/DataDog/datadog-agent/pkg/security/resolvers/mount"
	"github.com/DataDog/datadog-agent/pkg/security/resolvers/path"
	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
	activity_tree "github.com/DataDog/datadog-agent/pkg/security/security_profile/activity_tree"
	"github.com/DataDog/datadog-agent/pkg/security/security_profile/profile"
)

const (
	wpTag1 = "7.2"
	wpTag2 = "7.4"
	wpHost = "wp-host"
)

// newWPManager returns a manager tracking every event type of a workload profile, and the anomalies it sends.
func newWPManager(t *testing.T) (*ManagerV2, *[]*model.Event) {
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

	return m, anomalies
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
	imageName, _ := p1.GetImageNameTag()
	assert.Equal(t, testImageName, imageName)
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
	_, pn, nodes, err := p.ActivityTree.Insert(event, true, tag, activity_tree.Runtime, nil)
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
	activities := func(t *testing.T, m *ManagerV2) *profile.Profile {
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
		m.config.RuntimeSecurity.SecurityProfileV2EventTypes = slices.DeleteFunc(slices.Clone(m.config.RuntimeSecurity.SecurityProfileV2EventTypes), func(et model.EventType) bool {
			return et == model.SyscallsEventType
		})
		p := activities(t, m)
		m.insertEventIntoProfile(wpSyscalls(wpTag1, base.Add(5*time.Second), model.SysBind, model.SysOpenat))
		assert.Empty(t, wpHeader(t, p, wpTag1).Syscalls, "without the syscalls event type, the header has no syscall")
	})
}
