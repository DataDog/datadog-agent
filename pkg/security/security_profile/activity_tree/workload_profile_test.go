// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

// Package activitytree holds activitytree related files
package activitytree

// This file holds the unit tests of the workload profiles, driven through the activity tree. Each test names the
// property it guarantees.

import (
	"errors"
	"fmt"
	"hash/fnv"
	"net"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"syscall"
	"testing"
	"time"

	adproto "github.com/DataDog/agent-payload/v5/cws/dumpsv1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/DataDog/datadog-agent/pkg/security/resolvers/path"
	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
)

const (
	wpTag1 = "7.2"
	wpTag2 = "7.4"
	wpTag3 = "7.6"
)

// The comment at the start of a test draws the tree it builds, one node per line below its parent:
//
//	* process          / file or directory   ? DNS name, with its request types below
//	& socket family    > bind                < connect
//	# syscall          ^ capability          ~ mount (a mount is not below a process)
//
// When the test checks them, a node carries the seen entry of each image tag it holds, as tag[first seen-last seen],
// tN being N seconds after wpT0.

// wpT0 is the origin of the timestamps of the tests: wpAt(n) is n seconds after it.
var wpT0 = time.Date(2026, time.December, 1, 0, 0, 0, 0, time.UTC)

func wpAt(seconds int) time.Time {
	return wpT0.Add(time.Duration(seconds) * time.Second)
}

func wpNs(seconds int) int64 {
	return wpAt(seconds).UnixNano()
}

// wpInode derives a stable inode from a path, so that two processes of the same binary share it.
func wpInode(path string) uint64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(path))
	return h.Sum64()%1_000_000 + 2
}

// wpProc returns a process of the workload of the tests, executing path with the provided argv.
func wpProc(path string, argv ...string) model.Process {
	p := model.Process{
		ContainerContext: model.ContainerContext{ContainerID: "123"},
		FileEvent: model.FileEvent{
			PathnameStr: path,
			BasenameStr: filepath.Base(path),
			FileFields:  model.FileFields{PathKey: model.PathKey{Inode: wpInode(path), MountID: 1}},
		},
	}
	if len(argv) > 0 {
		p.Argv0 = argv[0]
		p.Argv = argv[1:]
	}
	return p
}

// wpTree is an activity tree shared by the image tags of one image, with the path reducer and
// the path patterns of the security profiles.
func newWPTree() *ActivityTree {
	tree := NewActivityTree(activityTreeInsertTestValidator{}, NewPathsReducer(), "security_profile")
	tree.Stats.SetPathPatternConfig(DefaultPathPatternConfig())
	return tree
}

// wpEvent returns an event of the provided type, at the provided time, of the last process of the
// lineage. The lineage goes from the root of the workload to the process of the event.
func wpEvent(eventType model.EventType, at time.Time, lineage ...model.Process) *model.Event {
	event := newExecTestEventWithAncestors(lineage)
	event.Type = uint32(eventType)
	event.Timestamp = at
	if event.ProcessCacheEntry.Process.ExecTime.IsZero() {
		event.ProcessCacheEntry.Process.ExecTime = at
	}
	for ancestor := event.ProcessCacheEntry.Ancestor; ancestor != nil; ancestor = ancestor.Ancestor {
		if ancestor.Process.ExecTime.IsZero() {
			ancestor.Process.ExecTime = at
		}
	}
	return event
}

func wpOpen(at time.Time, path string, flags uint32, lineage ...model.Process) *model.Event {
	event := wpEvent(model.FileOpenEventType, at, lineage...)
	event.Open.File = model.FileEvent{IsPathnameStrResolved: true, PathnameStr: path, BasenameStr: filepath.Base(path)}
	event.Open.Flags = flags
	return event
}

func wpDNS(at time.Time, qname string, qtype uint16, lineage ...model.Process) *model.Event {
	event := wpEvent(model.DNSEventType, at, lineage...)
	event.DNS.Question = model.DNSQuestion{Name: qname, Type: qtype, Class: 1, Size: 32, Count: 1}
	return event
}

func wpAddr(ip string, port uint16) model.IPPortContext {
	parsed := net.ParseIP(ip)
	if v4 := parsed.To4(); v4 != nil {
		return model.IPPortContext{IPNet: net.IPNet{IP: v4, Mask: net.CIDRMask(32, 32)}, Port: port}
	}
	return model.IPPortContext{IPNet: net.IPNet{IP: parsed, Mask: net.CIDRMask(128, 128)}, Port: port}
}

func wpBind(at time.Time, ip string, port uint16, retval int64, lineage ...model.Process) *model.Event {
	event := wpEvent(model.BindEventType, at, lineage...)
	event.Bind.AddrFamily = unix.AF_INET
	event.Bind.Addr = wpAddr(ip, port)
	event.Bind.Protocol = unix.IPPROTO_TCP
	event.Bind.SyscallEvent.Retval = retval
	return event
}

func wpConnect(at time.Time, ip string, port uint16, retval int64, lineage ...model.Process) *model.Event {
	event := wpEvent(model.ConnectEventType, at, lineage...)
	event.Connect.AddrFamily = unix.AF_INET
	event.Connect.Addr = wpAddr(ip, port)
	event.Connect.Protocol = unix.IPPROTO_TCP
	event.Connect.SyscallEvent.Retval = retval
	return event
}

func wpSyscalls(at time.Time, syscalls []model.Syscall, lineage ...model.Process) *model.Event {
	event := wpEvent(model.SyscallsEventType, at, lineage...)
	event.Syscalls.Syscalls = syscalls
	return event
}

func wpCapability(at time.Time, capability uint64, used bool, lineage ...model.Process) *model.Event {
	event := wpEvent(model.CapabilitiesEventType, at, lineage...)
	event.CapabilitiesUsage.Attempted = 1 << capability
	if used {
		event.CapabilitiesUsage.Used = 1 << capability
	}
	return event
}

func wpMount(at time.Time, mountPoint, root, fsType string, flags uint32, lineage ...model.Process) *model.Event {
	event := wpEvent(model.FileMountEventType, at, lineage...)
	event.Mount.Mount.Path = mountPoint
	event.Mount.Mount.RootStr = root
	event.Mount.Mount.FSType = fsType
	event.Mount.Mount.MountFlags = flags
	return event
}

func wpInsert(t *testing.T, tree *ActivityTree, tag string, event *model.Event) (bool, *ProcessNode, []*NodeBase) {
	t.Helper()
	inserted, node, nodes, err := tree.Insert(event, true, tag, Runtime, nil)
	require.NoError(t, err)
	return inserted, node, nodes
}

// wpSeen returns the first and last seen of the tag on the node, in nanoseconds.
func wpSeen(t *testing.T, tree *ActivityTree, node *NodeBase, tag string) (int64, int64) {
	t.Helper()
	firstSeen, lastSeen, ok := node.GetSeenTimes(tree.GetImageTagID(tag))
	require.True(t, ok, "the node should carry the image tag %s", tag)
	return firstSeen, lastSeen
}

func wpTags(tree *ActivityTree, node *NodeBase) []string {
	var tags []string
	node.EachSeen(func(id uint64, _, _ int64) {
		tags = append(tags, tree.GetTagFromID(id))
	})
	return tags
}

// wpEdge is a parent to child link of the tree.
type wpEdge struct {
	parent, child *NodeBase
	label         string
}

// wpEdges returns every parent to child link of the tree, down to the leaves.
func wpEdges(tree *ActivityTree) []wpEdge {
	var edges []wpEdge
	var walkFile func(parent *NodeBase, label string, fn *FileNode)
	walkFile = func(parent *NodeBase, label string, fn *FileNode) {
		label += "/" + fn.Name
		edges = append(edges, wpEdge{parent: parent, child: &fn.NodeBase, label: label})
		for _, child := range fn.Children {
			walkFile(&fn.NodeBase, label, child)
		}
	}
	var walkProcess func(pn *ProcessNode)
	walkProcess = func(pn *ProcessNode) {
		label := pn.Process.FileEvent.PathnameStr
		for _, child := range pn.Children {
			edges = append(edges, wpEdge{parent: &pn.NodeBase, child: &child.NodeBase, label: label + " > " + child.Process.FileEvent.PathnameStr})
			walkProcess(child)
		}
		for _, fn := range pn.Files {
			walkFile(&pn.NodeBase, label+" file ", fn)
		}
		for name, dns := range pn.DNSNames {
			dnsSeen := wpDNSSeen(dns)
			edges = append(edges, wpEdge{parent: &pn.NodeBase, child: dnsSeen, label: label + " dns " + name})
			for _, request := range dns.Requests {
				edges = append(edges, wpEdge{parent: dnsSeen, child: &request.NodeBase, label: fmt.Sprintf("%s dns %s request %d", label, name, request.Question.Type)})
			}
		}
		for _, sock := range pn.Sockets {
			sockSeen := wpSocketSeen(sock)
			edges = append(edges, wpEdge{parent: &pn.NodeBase, child: sockSeen, label: label + " socket " + sock.Family})
			for _, bind := range sock.Bind {
				edges = append(edges, wpEdge{parent: sockSeen, child: &bind.NodeBase, label: fmt.Sprintf("%s bind %s:%d", label, bind.IP, bind.Port)})
			}
			for _, connect := range sock.Connect {
				edges = append(edges, wpEdge{parent: sockSeen, child: &connect.NodeBase, label: fmt.Sprintf("%s connect %s:%d", label, connect.IP, connect.Port)})
			}
		}
		for nr, sc := range pn.Syscalls {
			edges = append(edges, wpEdge{parent: &pn.NodeBase, child: &sc.NodeBase, label: fmt.Sprintf("%s syscall %d", label, nr)})
		}
		for _, capability := range pn.Capabilities {
			edges = append(edges, wpEdge{parent: &pn.NodeBase, child: &capability.NodeBase, label: fmt.Sprintf("%s capability %d", label, capability.Capability)})
		}
		for _, device := range pn.NetworkDevices {
			for _, flow := range device.FlowNodes {
				edges = append(edges, wpEdge{parent: &pn.NodeBase, child: &flow.NodeBase, label: fmt.Sprintf("%s flow %s", label, device.Context.IfName)})
			}
		}
	}
	for _, root := range tree.ProcessNodes {
		walkProcess(root)
	}
	return edges
}

// requireWPTagInvariant checks the invariant that holds at any time: any parent's seen list contains at least all
// the image tags its children have.
func requireWPTagInvariant(t *testing.T, tree *ActivityTree) {
	t.Helper()
	for _, edge := range wpEdges(tree) {
		edge.child.EachSeen(func(id uint64, _, _ int64) {
			assert.True(t, edge.parent.HasImageTag(id), "%s: the parent should carry the image tag %s of its child", edge.label, tree.GetTagFromID(id))
		})
	}
}

// requireWPInvariants checks the invariants of the tree, which hold after ActivityTree.SyncLastSeen, for every
// image tag:
//   - any parent's last seen for a tag is at least as recent as the last seen for that tag of each of its children
//   - any parent's seen list contains at least all the image tags its children have
func requireWPInvariants(t *testing.T, tree *ActivityTree) {
	t.Helper()
	for _, edge := range wpEdges(tree) {
		edge.child.EachSeen(func(id uint64, _, childLastSeen int64) {
			_, parentLastSeen, ok := edge.parent.GetSeenTimes(id)
			if !assert.True(t, ok, "%s: the parent should carry the image tag %s of its child", edge.label, tree.GetTagFromID(id)) {
				return
			}
			assert.GreaterOrEqual(t, parentLastSeen, childLastSeen, "%s: the parent's last seen for %s should be at least as recent as its child's", edge.label, tree.GetTagFromID(id))
		})
	}
}

// wpDNSSeen returns the seen of a DNS node, which only groups its requests and has no base node of its own: for each
// image tag, the earliest first seen and the latest last seen of its requests.
func wpDNSSeen(dns *DNSNode) *NodeBase {
	seen := NewNodeBase()
	for _, request := range dns.Requests {
		seen.mergeSeen(&request.NodeBase)
	}
	return &seen
}

// wpSocketSeen returns the seen of a socket node, which only groups its bind and connect nodes and has no base node
// of its own: for each image tag, the earliest first seen and the latest last seen of its bind and connect nodes.
func wpSocketSeen(sock *SocketNode) *NodeBase {
	seen := NewNodeBase()
	for _, bind := range sock.Bind {
		seen.mergeSeen(&bind.NodeBase)
	}
	for _, connect := range sock.Connect {
		seen.mergeSeen(&connect.NodeBase)
	}
	return &seen
}

func wpFindProcess(nodes []*ProcessNode, path string) *ProcessNode {
	for _, pn := range nodes {
		if pn.Process.FileEvent.PathnameStr == path {
			return pn
		}
		if found := wpFindProcess(pn.Children, path); found != nil {
			return found
		}
	}
	return nil
}

// wpFile returns the file node at path below the process node, following the components of the path.
func wpFile(pn *ProcessNode, path string) *FileNode {
	children := pn.Files
	var node *FileNode
	for _, component := range splitWPPath(path) {
		next, ok := children[component]
		if !ok {
			return nil
		}
		node = next
		children = next.Children
	}
	return node
}

func splitWPPath(path string) []string {
	var out []string
	for _, component := range strings.Split(path, "/") {
		if component != "" {
			out = append(out, component)
		}
	}
	return out
}

func wpRequestTypes(dns *DNSNode) []uint16 {
	var out []uint16
	for _, request := range dns.Requests {
		out = append(out, request.Question.Type)
	}
	return out
}

var (
	wpEntrypoint = wpProc("/usr/local/bin/docker-entrypoint.sh")
	wpRedis      = wpProc("/usr/local/bin/redis-server", "redis-server", "--port", "6379")
	wpSentinel   = wpProc("/usr/local/bin/redis-sentinel", "redis-sentinel")
)

// --- Keys of the nodes ---

// A process node is keyed by its parent and the path of its binary: the same binary under the same
// parent reaches the same node, under another parent it gets its own node.
func TestWorkloadProfile_ProcessKeyParentAndPath(t *testing.T) {
	//	* docker-entrypoint.sh
	//	├─ * redis-server           t1 and t2: one node
	//	└─ * redis-sentinel         t3
	//	   └─ * redis-server        t4: another parent, its own node

	tree := newWPTree()
	wpInsert(t, tree, wpTag1, wpEvent(model.ExecEventType, wpAt(1), wpEntrypoint, wpRedis))
	wpInsert(t, tree, wpTag1, wpEvent(model.ExecEventType, wpAt(2), wpEntrypoint, wpRedis))
	wpInsert(t, tree, wpTag1, wpEvent(model.ExecEventType, wpAt(3), wpEntrypoint, wpSentinel))

	require.Len(t, tree.ProcessNodes, 1)
	entrypoint := tree.ProcessNodes[0]
	require.Len(t, entrypoint.Children, 2, "redis-server twice and redis-sentinel once make two children")

	// redis-server below redis-sentinel has another parent
	wpInsert(t, tree, wpTag1, wpEvent(model.ExecEventType, wpAt(4), wpEntrypoint, wpSentinel, wpRedis))
	sentinel := wpFindProcess(tree.ProcessNodes, wpSentinel.FileEvent.PathnameStr)
	require.NotNil(t, sentinel)
	require.Len(t, sentinel.Children, 1)
	assert.NotSame(t, sentinel.Children[0], wpFindProcess(entrypoint.Children, wpRedis.FileEvent.PathnameStr))
}

// The filename of a process matches by path pattern: both paths are absolute and have the same number of
// segments, the first and the last segments are equal, at most 3 segments differ, and each differing
// segment of the incoming path is at least 8 characters.
func TestWorkloadProfile_ProcessKeyPathPattern(t *testing.T) {
	//	* docker-entrypoint.sh
	//	├─ * /opt/app/release-20240101/v1-abcdefgh/bin/server
	//	└─ * <incoming path>        only when it doesn't match the path above

	const known = "/opt/app/release-20240101/v1-abcdefgh/bin/server"
	tests := []struct {
		name     string
		incoming string
		same     bool
	}{
		{"identical path", known, true},
		{"one long differing segment", "/opt/app/release-20250202/v1-abcdefgh/bin/server", true},
		{"three long differing segments", "/opt/app2longname/release-20250202/v2-ijklmnop/bin/server", true},
		{"four differing segments", "/opt/app2longname/release-20250202/v2-ijklmnop/sbin-long/server", false},
		{"short differing segment", "/opt/app/release-20240101/v1-abcdefgh/sbin/server", false},
		{"first segment differs", "/var/app/release-20250202/v1-abcdefgh/bin/server", false},
		{"last segment differs", "/opt/app/release-20250202/v1-abcdefgh/bin/servers", false},
		{"more segments", "/opt/app/release-20250202/v1-abcdefgh/bin/extra/server", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tree := newWPTree()
			wpInsert(t, tree, wpTag1, wpEvent(model.ExecEventType, wpAt(1), wpEntrypoint, wpProc(known)))
			wpInsert(t, tree, wpTag1, wpEvent(model.ExecEventType, wpAt(2), wpEntrypoint, wpProc(tt.incoming)))
			require.Len(t, tree.ProcessNodes, 1)
			if tt.same {
				assert.Len(t, tree.ProcessNodes[0].Children, 1, "%s should reach the node of %s", tt.incoming, known)
			} else {
				assert.Len(t, tree.ProcessNodes[0].Children, 2, "%s should get its own node", tt.incoming)
			}
		})
	}
}

// argv[0] is part of the key of a process only when the filename is busybox.
func TestWorkloadProfile_ProcessKeyArgv0OnlyForBusybox(t *testing.T) {
	//	* docker-entrypoint.sh      * docker-entrypoint.sh
	//	├─ * busybox sh             └─ * python3            argv[0] python3, then python: one node
	//	└─ * busybox ls

	tree := newWPTree()
	wpInsert(t, tree, wpTag1, wpEvent(model.ExecEventType, wpAt(1), wpEntrypoint, wpProc("/bin/busybox", "sh")))
	wpInsert(t, tree, wpTag1, wpEvent(model.ExecEventType, wpAt(2), wpEntrypoint, wpProc("/bin/busybox", "ls")))
	wpInsert(t, tree, wpTag1, wpEvent(model.ExecEventType, wpAt(3), wpEntrypoint, wpProc("/bin/busybox", "sh")))
	require.Len(t, tree.ProcessNodes, 1)
	assert.Len(t, tree.ProcessNodes[0].Children, 2, "busybox sh and busybox ls are two processes")

	tree = newWPTree()
	wpInsert(t, tree, wpTag1, wpEvent(model.ExecEventType, wpAt(1), wpEntrypoint, wpProc("/usr/bin/python3", "python3")))
	wpInsert(t, tree, wpTag1, wpEvent(model.ExecEventType, wpAt(2), wpEntrypoint, wpProc("/usr/bin/python3", "python")))
	require.Len(t, tree.ProcessNodes, 1)
	assert.Len(t, tree.ProcessNodes[0].Children, 1, "argv[0] isn't part of the key of a binary that isn't busybox")
}

// argv[1:] is part of the key of a process only when argument differentiation is enabled.
func TestWorkloadProfile_ProcessKeyArgsOnlyWhenDifferentiated(t *testing.T) {
	//	differentiate=false         differentiate=true
	//	* docker-entrypoint.sh      * docker-entrypoint.sh
	//	└─ * curl                   ├─ * curl -s a
	//	                            └─ * curl -v b

	for _, differentiate := range []bool{false, true} {
		t.Run(fmt.Sprintf("differentiate=%v", differentiate), func(t *testing.T) {
			tree := newWPTree()
			if differentiate {
				tree.DifferentiateArgs()
			}
			wpInsert(t, tree, wpTag1, wpEvent(model.ExecEventType, wpAt(1), wpEntrypoint, wpProc("/usr/bin/curl", "curl", "-s", "a")))
			wpInsert(t, tree, wpTag1, wpEvent(model.ExecEventType, wpAt(2), wpEntrypoint, wpProc("/usr/bin/curl", "curl", "-v", "b")))
			require.Len(t, tree.ProcessNodes, 1)
			if differentiate {
				assert.Len(t, tree.ProcessNodes[0].Children, 2)
			} else {
				assert.Len(t, tree.ProcessNodes[0].Children, 1)
			}
		})
	}
}

// A file node is keyed by its parent and its name: a path is a chain of file nodes, one per component.
func TestWorkloadProfile_FileKeyChainOfComponents(t *testing.T) {
	//	* docker-entrypoint.sh
	//	└─ * redis-server
	//	   └─ / data
	//	      └─ / redis
	//	         ├─ / dump.rdb          t1 and t3: one node
	//	         └─ / appendonly.aof    t2

	tree := newWPTree()
	wpInsert(t, tree, wpTag1, wpOpen(wpAt(1), "/data/redis/dump.rdb", unix.O_RDONLY, wpEntrypoint, wpRedis))
	wpInsert(t, tree, wpTag1, wpOpen(wpAt(2), "/data/redis/appendonly.aof", unix.O_RDONLY, wpEntrypoint, wpRedis))
	wpInsert(t, tree, wpTag1, wpOpen(wpAt(3), "/data/redis/dump.rdb", unix.O_RDONLY, wpEntrypoint, wpRedis))

	redis := wpFindProcess(tree.ProcessNodes, wpRedis.FileEvent.PathnameStr)
	require.NotNil(t, redis)
	require.Len(t, redis.Files, 1)
	data := redis.Files["data"]
	require.NotNil(t, data)
	require.Len(t, data.Children, 1)
	dir := data.Children["redis"]
	require.NotNil(t, dir)
	assert.Len(t, dir.Children, 2)
	assert.NotNil(t, dir.Children["dump.rdb"])
	assert.NotNil(t, dir.Children["appendonly.aof"])
}

// The name in the key of a file node is the component after reduction.
func TestWorkloadProfile_FileKeyReducedName(t *testing.T) {
	// For example, for /proc/4242/status:
	//
	//	* docker-entrypoint.sh
	//	└─ * redis-server
	//	   └─ / proc
	//	      └─ / <num>
	//	         └─ / status

	containerID := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	tests := []struct {
		name       string
		path       string
		filesystem string
		reduced    string
	}{
		{"own pid under /proc", "/proc/%d/status", "", "/proc/self/status"},
		{"other pid under /proc", "/proc/4242/status", "", "/proc/<num>/status"},
		{"tid under /task", "/proc/self/task/4243/stat", "", "/proc/self/task/<num>/stat"},
		{"container id", "/var/lib/docker/containers/" + containerID + "/config.json", "", "/var/lib/docker/containers/<container_id>/config.json"},
		{"hex run longer than a container id", "/data/" + containerID + "ab/file", "", "/data/" + containerID + "ab/file"},
		{"kubepods slice on sysfs", "/sys/fs/cgroup/kubepods-burstable-pod1234.slice/cpu.max", "sysfs", "/sys/fs/cgroup/kubepods-<any>.slice/cpu.max"},
		{"kubepods slice off sysfs", "/tmp/kubepods-burstable-pod1234.slice/cpu.max", "ext4", "/tmp/kubepods-burstable-pod1234.slice/cpu.max"},
		{"cri-containerd scope on sysfs", "/sys/fs/cgroup/cri-containerd-abcd.scope/cpu.max", "sysfs", "/sys/fs/cgroup/cri-containerd-<any>.scope/cpu.max"},
		{"dm block device on sysfs", "/sys/devices/virtual/block/dm-3/stat", "sysfs", "/sys/devices/virtual/block/dm-<num>/stat"},
		{"loop block device on sysfs", "/sys/devices/virtual/block/loop12/stat", "sysfs", "/sys/devices/virtual/block/loop<num>/stat"},
		{"service account token", "/var/run/secrets/kubernetes.io/serviceaccount/..2023_05_25_09_34_13.734441344/token", "", "/var/run/secrets/kubernetes.io/serviceaccount/..<date>.<num>/token"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tree := newWPTree()
			wpInsert(t, tree, wpTag1, wpEvent(model.ExecEventType, wpAt(1), wpEntrypoint, wpRedis))
			redis := wpFindProcess(tree.ProcessNodes, wpRedis.FileEvent.PathnameStr)
			require.NotNil(t, redis)

			path := tt.path
			if tt.name == "own pid under /proc" {
				path = fmt.Sprintf(tt.path, redis.Process.Pid)
			}
			event := wpOpen(wpAt(2), path, unix.O_RDONLY, wpEntrypoint, wpRedis)
			event.Open.File.Filesystem = tt.filesystem
			wpInsert(t, tree, wpTag1, event)
			assert.NotNil(t, wpFile(redis, tt.reduced), "the reduced path %s should be in the tree", tt.reduced)
		})
	}
}

// The child of a file node is the one with the exact reduced name when it exists, otherwise the most
// specific sibling pattern that matches the name. A final component that is not a directory does not
// match a directory-only pattern. If two patterns are equally specific, the lexicographically smaller
// name wins.
func TestWorkloadProfile_FileKeyPatternLookup(t *testing.T) {
	// For example, for the most specific pattern:
	//
	//	/ parent
	//	├─ / log-<num>.txt          log-13.txt reaches this node
	//	├─ / log-<alnum>.txt
	//	└─ / <alnum>

	stats := NewActivityTreeNodeStats()
	stats.SetPathPatternConfig(DefaultPathPatternConfig())
	newPattern := func(name string) *FileNode {
		return &FileNode{Name: name, IsPattern: true}
	}

	t.Run("exact name first", func(t *testing.T) {
		children := map[string]*FileNode{"log-12.txt": {Name: "log-12.txt"}, "log-<num>.txt": newPattern("log-<num>.txt")}
		var index *childIndex
		child, ok := findChildWithPatternFallback(children, &index, "log-12.txt", true, stats)
		require.True(t, ok)
		assert.Equal(t, "log-12.txt", child.Name)
	})
	t.Run("most specific pattern", func(t *testing.T) {
		children := map[string]*FileNode{"log-<num>.txt": newPattern("log-<num>.txt"), "<alnum>": newPattern("<alnum>"), "log-<alnum>.txt": newPattern("log-<alnum>.txt")}
		var index *childIndex
		child, ok := findChildWithPatternFallback(children, &index, "log-13.txt", true, stats)
		require.True(t, ok)
		assert.Equal(t, "log-<num>.txt", child.Name)
	})
	t.Run("directory-only pattern", func(t *testing.T) {
		children := map[string]*FileNode{"<alnum>": newPattern("<alnum>")}
		var index *childIndex
		_, ok := findChildWithPatternFallback(children, &index, "abc123", true, stats)
		assert.False(t, ok, "a final component that is not a directory should not match a directory-only pattern")
		child, ok := findChildWithPatternFallback(children, &index, "abc123", false, stats)
		require.True(t, ok, "a directory should match a directory-only pattern")
		assert.Equal(t, "<alnum>", child.Name)
	})
	t.Run("lexicographic tie break", func(t *testing.T) {
		// a<alnum> and <alnum>2 are equally specific, and both match ab12
		children := map[string]*FileNode{"a<alnum>": newPattern("a<alnum>"), "<alnum>2": newPattern("<alnum>2")}
		for range 10 {
			var index *childIndex
			child, ok := findChildWithPatternFallback(children, &index, "ab12", true, stats)
			require.True(t, ok)
			assert.Equal(t, "<alnum>2", child.Name, "equally specific patterns: the lexicographically smaller name wins")
		}
	})
}

// A DNS node is keyed by its qname, a DNS request by its qtype.
func TestWorkloadProfile_DNSKeys(t *testing.T) {
	//	* docker-entrypoint.sh
	//	└─ * redis-server
	//	   ├─ ? replica.redis.local
	//	   │  ├─ A                  t1 and t3: one request
	//	   │  └─ AAAA               t2
	//	   └─ ? backup.redis.local
	//	      └─ A                  t4

	tree := newWPTree()
	wpInsert(t, tree, wpTag1, wpDNS(wpAt(1), "replica.redis.local", 1, wpEntrypoint, wpRedis))
	wpInsert(t, tree, wpTag1, wpDNS(wpAt(2), "replica.redis.local", 28, wpEntrypoint, wpRedis))
	wpInsert(t, tree, wpTag1, wpDNS(wpAt(3), "replica.redis.local", 1, wpEntrypoint, wpRedis))
	wpInsert(t, tree, wpTag1, wpDNS(wpAt(4), "backup.redis.local", 1, wpEntrypoint, wpRedis))

	redis := wpFindProcess(tree.ProcessNodes, wpRedis.FileEvent.PathnameStr)
	require.NotNil(t, redis)
	require.Len(t, redis.DNSNames, 2)
	assert.ElementsMatch(t, []uint16{1, 28}, wpRequestTypes(redis.DNSNames["replica.redis.local"]))
	assert.ElementsMatch(t, []uint16{1}, wpRequestTypes(redis.DNSNames["backup.redis.local"]))
}

// A socket node is keyed by its address family, a bind or connect node by (addr, port, protocol). A bind is
// kept when it succeeds, a connect when it succeeds or is in progress.
func TestWorkloadProfile_SocketKeys(t *testing.T) {
	//	* docker-entrypoint.sh
	//	└─ * redis-server
	//	   ├─ & AF_INET
	//	   │  ├─ > 0.0.0.0:6379 tcp        t1 and t2 (the bind of t3 failed: not kept)
	//	   │  ├─ > 127.0.0.1:6379 tcp      t11, another address
	//	   │  ├─ > 0.0.0.0:26379 tcp       t12, another port
	//	   │  ├─ > 0.0.0.0:6379 udp        t13, another protocol
	//	   │  ├─ < 10.0.1.8:6379 tcp       t4 and t7
	//	   │  ├─ < 10.0.1.8:26379 tcp      t14, another port
	//	   │  ├─ < 10.0.2.4:6379 tcp       t5, in progress (the connect of t6 was refused: not kept)
	//	   │  ├─ < 10.0.4.4:6379 tcp       t8, EAGAIN
	//	   │  └─ < 10.0.1.8:6379 udp       t9, another protocol
	//	   └─ & AF_INET6
	//	      └─ > [::]:6379 tcp           t10

	_ = model.SECLConstants() // the names of the address families, which key the socket nodes, are set by the SECL constants
	tree := newWPTree()
	wpInsert(t, tree, wpTag1, wpBind(wpAt(1), "0.0.0.0", 6379, 0, wpEntrypoint, wpRedis))
	wpInsert(t, tree, wpTag1, wpBind(wpAt(2), "0.0.0.0", 6379, 0, wpEntrypoint, wpRedis))
	wpInsert(t, tree, wpTag1, wpBind(wpAt(3), "0.0.0.0", 6380, -int64(syscall.EADDRINUSE), wpEntrypoint, wpRedis))
	wpInsert(t, tree, wpTag1, wpConnect(wpAt(4), "10.0.1.8", 6379, 0, wpEntrypoint, wpRedis))
	wpInsert(t, tree, wpTag1, wpConnect(wpAt(5), "10.0.2.4", 6379, -int64(syscall.EINPROGRESS), wpEntrypoint, wpRedis))
	wpInsert(t, tree, wpTag1, wpConnect(wpAt(6), "10.0.3.3", 6379, -int64(syscall.ECONNREFUSED), wpEntrypoint, wpRedis))
	wpInsert(t, tree, wpTag1, wpConnect(wpAt(7), "10.0.1.8", 6379, 0, wpEntrypoint, wpRedis))
	wpInsert(t, tree, wpTag1, wpConnect(wpAt(8), "10.0.4.4", 6379, -int64(syscall.EAGAIN), wpEntrypoint, wpRedis))
	udp := wpConnect(wpAt(9), "10.0.1.8", 6379, 0, wpEntrypoint, wpRedis)
	udp.Connect.Protocol = unix.IPPROTO_UDP
	wpInsert(t, tree, wpTag1, udp)
	v6 := wpBind(wpAt(10), "::", 6379, 0, wpEntrypoint, wpRedis)
	v6.Bind.AddrFamily = unix.AF_INET6
	wpInsert(t, tree, wpTag1, v6)
	wpInsert(t, tree, wpTag1, wpBind(wpAt(11), "127.0.0.1", 6379, 0, wpEntrypoint, wpRedis))
	wpInsert(t, tree, wpTag1, wpBind(wpAt(12), "0.0.0.0", 26379, 0, wpEntrypoint, wpRedis))
	udpBind := wpBind(wpAt(13), "0.0.0.0", 6379, 0, wpEntrypoint, wpRedis)
	udpBind.Bind.Protocol = unix.IPPROTO_UDP
	wpInsert(t, tree, wpTag1, udpBind)
	wpInsert(t, tree, wpTag1, wpConnect(wpAt(14), "10.0.1.8", 26379, 0, wpEntrypoint, wpRedis))

	redis := wpFindProcess(tree.ProcessNodes, wpRedis.FileEvent.PathnameStr)
	require.NotNil(t, redis)
	require.Len(t, redis.Sockets, 2, "AF_INET and AF_INET6 are two socket nodes")
	var sock, sock6 *SocketNode
	for _, s := range redis.Sockets {
		if s.Family == model.AddressFamily(unix.AF_INET).String() {
			sock = s
		} else {
			sock6 = s
		}
	}
	require.NotNil(t, sock)
	require.NotNil(t, sock6)
	assert.Equal(t, model.AddressFamily(unix.AF_INET6).String(), sock6.Family)
	require.Len(t, sock6.Bind, 1)
	assert.Equal(t, model.AddressFamily(unix.AF_INET).String(), sock.Family)
	var binds []string
	for _, bind := range sock.Bind {
		binds = append(binds, fmt.Sprintf("%s:%d/%d", bind.IP, bind.Port, bind.Protocol))
	}
	assert.ElementsMatch(t, []string{
		fmt.Sprintf("0.0.0.0:6379/%d", unix.IPPROTO_TCP),
		fmt.Sprintf("127.0.0.1:6379/%d", unix.IPPROTO_TCP),
		fmt.Sprintf("0.0.0.0:26379/%d", unix.IPPROTO_TCP),
		fmt.Sprintf("0.0.0.0:6379/%d", unix.IPPROTO_UDP),
	}, binds, "the failed bind isn't kept, each address, port and protocol is a node")
	var connects []string
	for _, connect := range sock.Connect {
		connects = append(connects, fmt.Sprintf("%s:%d/%d", connect.IP, connect.Port, connect.Protocol))
	}
	assert.ElementsMatch(t, []string{
		fmt.Sprintf("10.0.1.8:6379/%d", unix.IPPROTO_TCP),
		fmt.Sprintf("10.0.1.8:26379/%d", unix.IPPROTO_TCP),
		fmt.Sprintf("10.0.1.8:6379/%d", unix.IPPROTO_UDP),
		fmt.Sprintf("10.0.2.4:6379/%d", unix.IPPROTO_TCP),
		fmt.Sprintf("10.0.4.4:6379/%d", unix.IPPROTO_TCP),
	}, connects, "the refused connect isn't kept, each address, port and protocol is a node")
}

// A syscall node is keyed by its nr, a capability node by (cap, used, attempted_host_userns, used_host_userns).
func TestWorkloadProfile_SyscallAndCapabilityKeys(t *testing.T) {
	//	* docker-entrypoint.sh
	//	└─ * redis-server
	//	   ├─ # openat                                        t1 and t2
	//	   ├─ # write                                         t1
	//	   ├─ ^ CAP_NET_BIND_SERVICE used                     t3 and t4
	//	   ├─ ^ CAP_NET_BIND_SERVICE attempted                t5
	//	   ├─ ^ CAP_NET_BIND_SERVICE attempted, host userns   t6
	//	   ├─ ^ CAP_NET_BIND_SERVICE used, host userns        t7
	//	   ├─ ^ CAP_NET_BIND_SERVICE used, attempted on the host userns, not used there   t8
	//	   └─ ^ CAP_SYS_ADMIN used                            t9, another capability

	tree := newWPTree()
	wpInsert(t, tree, wpTag1, wpSyscalls(wpAt(1), []model.Syscall{model.SysOpenat, model.SysWrite}, wpEntrypoint, wpRedis))
	wpInsert(t, tree, wpTag1, wpSyscalls(wpAt(2), []model.Syscall{model.SysOpenat}, wpEntrypoint, wpRedis))
	wpInsert(t, tree, wpTag1, wpCapability(wpAt(3), unix.CAP_NET_BIND_SERVICE, true, wpEntrypoint, wpRedis))
	wpInsert(t, tree, wpTag1, wpCapability(wpAt(4), unix.CAP_NET_BIND_SERVICE, true, wpEntrypoint, wpRedis))
	wpInsert(t, tree, wpTag1, wpCapability(wpAt(5), unix.CAP_NET_BIND_SERVICE, false, wpEntrypoint, wpRedis))
	attemptedHost := wpCapability(wpAt(6), unix.CAP_NET_BIND_SERVICE, false, wpEntrypoint, wpRedis)
	attemptedHost.CapabilitiesUsage.AttemptedHostUserNS = 1 << unix.CAP_NET_BIND_SERVICE
	wpInsert(t, tree, wpTag1, attemptedHost)
	usedHost := wpCapability(wpAt(7), unix.CAP_NET_BIND_SERVICE, true, wpEntrypoint, wpRedis)
	usedHost.CapabilitiesUsage.AttemptedHostUserNS = 1 << unix.CAP_NET_BIND_SERVICE
	usedHost.CapabilitiesUsage.UsedHostUserNS = 1 << unix.CAP_NET_BIND_SERVICE
	wpInsert(t, tree, wpTag1, usedHost)
	usedAttemptedHost := wpCapability(wpAt(8), unix.CAP_NET_BIND_SERVICE, true, wpEntrypoint, wpRedis)
	usedAttemptedHost.CapabilitiesUsage.AttemptedHostUserNS = 1 << unix.CAP_NET_BIND_SERVICE
	wpInsert(t, tree, wpTag1, usedAttemptedHost)
	wpInsert(t, tree, wpTag1, wpCapability(wpAt(9), unix.CAP_SYS_ADMIN, true, wpEntrypoint, wpRedis))

	redis := wpFindProcess(tree.ProcessNodes, wpRedis.FileEvent.PathnameStr)
	require.NotNil(t, redis)
	assert.Len(t, redis.Syscalls, 2)
	var capabilities []string
	for _, c := range redis.Capabilities {
		capabilities = append(capabilities, fmt.Sprintf("%d used=%t attempted_host=%t used_host=%t", c.Capability, c.Capable, c.AttemptedHostUserNS, c.CapableHostUserNS))
	}
	assert.ElementsMatch(t, []string{
		fmt.Sprintf("%d used=true attempted_host=false used_host=false", unix.CAP_NET_BIND_SERVICE),
		fmt.Sprintf("%d used=false attempted_host=false used_host=false", unix.CAP_NET_BIND_SERVICE),
		fmt.Sprintf("%d used=false attempted_host=true used_host=false", unix.CAP_NET_BIND_SERVICE),
		fmt.Sprintf("%d used=true attempted_host=true used_host=true", unix.CAP_NET_BIND_SERVICE),
		fmt.Sprintf("%d used=true attempted_host=true used_host=false", unix.CAP_NET_BIND_SERVICE),
		fmt.Sprintf("%d used=true attempted_host=false used_host=false", unix.CAP_SYS_ADMIN),
	}, capabilities, "each capability and each value of used, attempted on the host userns and used on the host userns is a node")
}

// A mount node is keyed by (mountpoint, fstype, flags, base mnt_namespace): the mount root isn't part of the key.
func TestWorkloadProfile_MountKeys(t *testing.T) {
	//	~ /data ext4                root / at t1, /sub at t2: one node
	//	~ /data xfs                 t3
	//	~ /data ext4 read-only      t4
	//	~ /cache ext4               t5
	//
	// and, in another tree, the same mount in two mount namespaces:
	//
	//	~ /data ext4                in the base mount namespace of the workload
	//	~ /data ext4                in another mount namespace

	tree := newWPTree()
	wpInsert(t, tree, wpTag1, wpMount(wpAt(1), "/data", "/", "ext4", 0, wpEntrypoint))
	wpInsert(t, tree, wpTag1, wpMount(wpAt(2), "/data", "/sub", "ext4", 0, wpEntrypoint))
	require.Len(t, tree.Mounts, 1, "the mount root isn't part of the key")
	wpInsert(t, tree, wpTag1, wpMount(wpAt(3), "/data", "/", "xfs", 0, wpEntrypoint))
	wpInsert(t, tree, wpTag1, wpMount(wpAt(4), "/data", "/", "ext4", unix.MOUNT_ATTR_RDONLY, wpEntrypoint))
	wpInsert(t, tree, wpTag1, wpMount(wpAt(5), "/cache", "/", "ext4", 0, wpEntrypoint))
	assert.Len(t, tree.Mounts, 4)

	// the same mount in the base mount namespace of the workload and in another one are two nodes
	tree = newWPTree()
	tree.baseMountNSByCgroup[100] = 7
	tagID := tree.GetOrInsertImageTag(wpTag1)
	tree.InsertMount(100, 7, "/data", "/", "ext4", 0, tagID, Runtime, wpAt(1), false)
	tree.InsertMount(100, 7, "/data", "/", "ext4", 0, tagID, Runtime, wpAt(2), false)
	require.Len(t, tree.Mounts, 1)
	tree.InsertMount(100, 8, "/data", "/", "ext4", 0, tagID, Runtime, wpAt(3), false)
	require.Len(t, tree.Mounts, 2)
	assert.NotEqual(t, tree.Mounts[0].InBaseNamespace, tree.Mounts[1].InBaseNamespace)
}

// --- Base node ---

// wpActivity inserts one activity of each kind of node, at the provided time and tag, and returns the node of
// that activity.
type wpActivity struct {
	name   string
	insert func(t *testing.T, tree *ActivityTree, tag string, at time.Time) *NodeBase
}

// The node of each activity, in the tree it is inserted in:
//
//	* docker-entrypoint.sh
//	└─ * redis-server                process
//	   ├─ / data
//	   │  └─ / redis                 directory
//	   │     └─ / dump.rdb           file
//	   ├─ ? replica.redis.local      (groups its requests, no base node)
//	   │  └─ A                       dns request
//	   ├─ & AF_INET                  (groups its binds and connects, no base node)
//	   │  ├─ > 0.0.0.0:6379          bind
//	   │  └─ < 10.0.1.8:6379         connect
//	   ├─ # openat                   syscall
//	   └─ ^ CAP_NET_BIND_SERVICE     capability
//	~ /data                          mount

var wpActivities = []wpActivity{
	{"process", func(t *testing.T, tree *ActivityTree, tag string, at time.Time) *NodeBase {
		_, pn, _ := wpInsert(t, tree, tag, wpEvent(model.ExecEventType, at, wpEntrypoint, wpRedis))
		return &pn.NodeBase
	}},
	{"file", func(t *testing.T, tree *ActivityTree, tag string, at time.Time) *NodeBase {
		_, _, nodes := wpInsert(t, tree, tag, wpOpen(at, "/data/redis/dump.rdb", unix.O_RDONLY, wpEntrypoint, wpRedis))
		return nodes[0]
	}},
	{"directory", func(t *testing.T, tree *ActivityTree, tag string, at time.Time) *NodeBase {
		_, pn, _ := wpInsert(t, tree, tag, wpOpen(at, "/data/redis/dump.rdb", unix.O_RDONLY, wpEntrypoint, wpRedis))
		tree.SyncLastSeen() // a directory catches up with the last seen of its children at the sync
		return &wpFile(pn, "/data/redis").NodeBase
	}},
	{"dns request", func(t *testing.T, tree *ActivityTree, tag string, at time.Time) *NodeBase {
		_, pn, nodes := wpInsert(t, tree, tag, wpDNS(at, "replica.redis.local", 1, wpEntrypoint, wpRedis))
		require.Same(t, &pn.DNSNames["replica.redis.local"].Requests[0].NodeBase, nodes[0], "the node of a DNS event is its request")
		return nodes[0]
	}},
	{"bind", func(t *testing.T, tree *ActivityTree, tag string, at time.Time) *NodeBase {
		_, _, nodes := wpInsert(t, tree, tag, wpBind(at, "0.0.0.0", 6379, 0, wpEntrypoint, wpRedis))
		return nodes[0]
	}},
	{"connect", func(t *testing.T, tree *ActivityTree, tag string, at time.Time) *NodeBase {
		_, _, nodes := wpInsert(t, tree, tag, wpConnect(at, "10.0.1.8", 6379, 0, wpEntrypoint, wpRedis))
		return nodes[0]
	}},
	{"syscall", func(t *testing.T, tree *ActivityTree, tag string, at time.Time) *NodeBase {
		_, _, nodes := wpInsert(t, tree, tag, wpSyscalls(at, []model.Syscall{model.SysOpenat}, wpEntrypoint, wpRedis))
		return nodes[0]
	}},
	{"capability", func(t *testing.T, tree *ActivityTree, tag string, at time.Time) *NodeBase {
		_, _, nodes := wpInsert(t, tree, tag, wpCapability(at, unix.CAP_NET_BIND_SERVICE, true, wpEntrypoint, wpRedis))
		return nodes[0]
	}},
	{"mount", func(t *testing.T, tree *ActivityTree, tag string, at time.Time) *NodeBase {
		_, _, nodes := wpInsert(t, tree, tag, wpMount(at, "/data", "/", "ext4", 0, wpEntrypoint))
		return nodes[0]
	}},
}

// The first seen of a node is set once, to the timestamp of the event that created it. The last seen is the
// timestamp of the most recent event that refreshed the node.
func TestWorkloadProfile_BaseNodeSeen(t *testing.T) {
	// For each activity (see wpActivities), inserted at t10, t20, then at t5 (late):
	//
	//	<node of the activity>      7.2[t10-t20]

	for _, activity := range wpActivities {
		t.Run(activity.name, func(t *testing.T) {
			tree := newWPTree()
			node := activity.insert(t, tree, wpTag1, wpAt(10))
			firstSeen, lastSeen := wpSeen(t, tree, node, wpTag1)
			assert.Equal(t, wpNs(10), firstSeen, "the first seen is the timestamp of the event that created the node")
			assert.Equal(t, wpNs(10), lastSeen)

			again := activity.insert(t, tree, wpTag1, wpAt(20))
			require.Same(t, node, again, "the same activity reaches the same node")
			firstSeen, lastSeen = wpSeen(t, tree, node, wpTag1)
			assert.Equal(t, wpNs(10), firstSeen, "a later event does not move the first seen")
			assert.Equal(t, wpNs(20), lastSeen, "the last seen is the timestamp of the most recent event")

			assert.Equal(t, []string{wpTag1}, wpTags(tree, node), "the seen element holds the tag of the profile")

			// an event that arrives late doesn't move the last seen back, nor the first seen
			activity.insert(t, tree, wpTag1, wpAt(5))
			firstSeen, lastSeen = wpSeen(t, tree, node, wpTag1)
			assert.Equal(t, wpNs(10), firstSeen, "the first seen is set once")
			assert.Equal(t, wpNs(20), lastSeen, "the last seen is the timestamp of the most recent event")
		})
	}
}

// The last anomaly sent of a node is unset until an anomaly is sent, and it is not the last seen. It is stored per
// image tag: an anomaly sent for a tag doesn't set the last anomaly sent of the others, and the eviction of a tag
// removes its last anomaly sent.
func TestWorkloadProfile_BaseNodeLastAnomalySent(t *testing.T) {
	// For each activity (see wpActivities):
	//
	//	<node of the activity>      7.2[t10-t20], last anomaly sent at t15

	for _, activity := range wpActivities {
		t.Run(activity.name, func(t *testing.T) {
			tree := newWPTree()
			node := activity.insert(t, tree, wpTag1, wpAt(10))
			activity.insert(t, tree, wpTag2, wpAt(10))
			tag1, tag2 := tree.GetImageTagID(wpTag1), tree.GetImageTagID(wpTag2)
			_, sent := node.GetLastAnomalySentForImageTag(tag1)
			assert.False(t, sent, "the last anomaly sent is unset until an anomaly is sent")

			node.RecordAnomalySentForImageTag(tag1, wpAt(15))
			lastAnomalySent, sent := node.GetLastAnomalySentForImageTag(tag1)
			require.True(t, sent)
			assert.Equal(t, wpNs(15), lastAnomalySent.UnixNano())
			_, sent = node.GetLastAnomalySentForImageTag(tag2)
			assert.False(t, sent, "an anomaly sent for %s doesn't set the last anomaly sent of %s", wpTag1, wpTag2)
			_, lastSeen := wpSeen(t, tree, node, wpTag1)
			assert.Equal(t, wpNs(10), lastSeen, "sending an anomaly doesn't refresh the node")

			activity.insert(t, tree, wpTag1, wpAt(20))
			lastAnomalySent, _ = node.GetLastAnomalySentForImageTag(tag1)
			assert.Equal(t, wpNs(15), lastAnomalySent.UnixNano(), "refreshing the node doesn't move the last anomaly sent")

			node.EvictImageTag(tag1)
			_, sent = node.GetLastAnomalySentForImageTag(tag1)
			assert.False(t, sent, "the eviction of %s removes its last anomaly sent", wpTag1)
		})
	}
}

// The encoding of a node carries the last anomaly sent of each image tag: once decoded, the cooldown of a tag still
// doesn't apply to the others.
func TestWorkloadProfile_BaseNodeLastAnomalySentEncoding(t *testing.T) {
	//	<node>     7.2[t1-t2] last anomaly sent t5
	//	           7.4[t3-t4] no anomaly sent
	//	   ↓ encoded, then decoded
	//	<node>     7.2: last anomaly sent t5    7.4: none

	tags := map[uint64]string{1: wpTag1, 2: wpTag2}
	ids := map[string]uint64{wpTag1: 1, wpTag2: 2}
	node := NewNodeBase()
	node.RecordWithTimestamps(1, wpAt(1), wpAt(2))
	node.RecordWithTimestamps(2, wpAt(3), wpAt(4))
	node.RecordAnomalySentForImageTag(1, wpAt(5))

	encoded := nodeBaseToProto(&node, tagEncoding{tagName: func(id uint64) string { return tags[id] }})
	assert.Equal(t, uint64(wpNs(5)), encoded.GetSeen()[wpTag1].GetLastAnomalySent())
	assert.Zero(t, encoded.GetSeen()[wpTag2].GetLastAnomalySent())
	assert.Equal(t, uint64(wpNs(5)), encoded.GetLastAnomalySent(), "the node holds the most recent one of its tags")

	decoded := NewNodeBase()
	protoDecodeNodeBase(&decoded, encoded, func(tag string) uint64 { return ids[tag] })
	lastAnomalySent, sent := decoded.GetLastAnomalySentForImageTag(1)
	require.True(t, sent)
	assert.Equal(t, wpNs(5), lastAnomalySent.UnixNano())
	_, sent = decoded.GetLastAnomalySentForImageTag(2)
	assert.False(t, sent, "the cooldown of %s doesn't apply to %s once decoded", wpTag1, wpTag2)

	// the last anomaly sent of a tag never moves back
	decoded.RecordAnomalySentForImageTag(1, wpAt(2))
	lastAnomalySent, _ = decoded.GetLastAnomalySentForImageTag(1)
	assert.Equal(t, wpNs(5), lastAnomalySent.UnixNano(), "an older anomaly doesn't move the last anomaly sent back")
}

// merged into is empty while the node is in the tree. When a merge folds a node into another, it points at the
// node that kept the observations.
func TestWorkloadProfile_BaseNodeMergedInto(t *testing.T) {
	// Before the merge:
	//
	//	* docker-entrypoint.sh
	//	└─ * redis-server
	//	   └─ / var
	//	      └─ / log
	//	         └─ / redis
	//	            ├─ / session-1000.log    7.2[t1-t1]
	//	            ├─ / session-1001.log    7.2[t2-t2]
	//	            ├─ / session-1002.log    7.2[t3-t3]
	//	            └─ / session-1003.log    7.2[t4-t4]
	//
	// After it, the four files point at the pattern node that replaces them:
	//
	//	         └─ / redis
	//	            └─ / <pattern>           7.2[t1-t4]

	tree := newWPTree()
	var folded []*NodeBase
	for i := range 4 {
		_, _, nodes := wpInsert(t, tree, wpTag1, wpOpen(wpAt(i+1), fmt.Sprintf("/var/log/redis/session-%d.log", 1000+i), unix.O_RDONLY, wpEntrypoint, wpRedis))
		require.Len(t, nodes, 1)
		assert.Same(t, nodes[0], nodes[0].Live(), "merged into is empty while the node is in the tree")
		folded = append(folded, nodes[0])
	}

	tree.FinalizePatterns()
	redis := wpFindProcess(tree.ProcessNodes, wpRedis.FileEvent.PathnameStr)
	dir := wpFile(redis, "/var/log/redis")
	require.NotNil(t, dir)
	require.Len(t, dir.Children, 1, "the sessions are folded into one pattern node")
	var survivor *FileNode
	for _, child := range dir.Children {
		survivor = child
	}
	require.True(t, survivor.IsPattern)
	for _, node := range folded {
		assert.Same(t, &survivor.NodeBase, node.Live(), "a folded node points at the node that kept the observations")
	}
	firstSeen, lastSeen := wpSeen(t, tree, &survivor.NodeBase, wpTag1)
	assert.Equal(t, wpNs(1), firstSeen)
	assert.Equal(t, wpNs(4), lastSeen)
}

// --- Insertion ---

// A missing node along the chain is created with the tag of the event and first seen = last seen = the
// timestamp of the event, from the parent down to the activity.
func TestWorkloadProfile_InsertCreatesChainWithEventTime(t *testing.T) {
	// One open at t7 creates the whole chain (redis-sentinel was executed at t1):
	//
	//	* docker-entrypoint.sh          7.2[t7-t7]
	//	└─ * redis-sentinel             7.2[t7-t7]
	//	   └─ / var                     7.2[t7-t7]
	//	      └─ / log                  7.2[t7-t7]
	//	         └─ / redis             7.2[t7-t7]
	//	            └─ / sentinel.log   7.2[t7-t7]

	sentinel := wpProc("/usr/local/bin/redis-sentinel")
	sentinel.ExecTime = wpAt(1)

	tree := newWPTree()
	_, pn, _ := wpInsert(t, tree, wpTag1, wpOpen(wpAt(7), "/var/log/redis/sentinel.log", unix.O_WRONLY, wpEntrypoint, sentinel))
	require.NotNil(t, pn)

	chain := []*NodeBase{&tree.ProcessNodes[0].NodeBase, &pn.NodeBase}
	for _, path := range []string{"/var", "/var/log", "/var/log/redis", "/var/log/redis/sentinel.log"} {
		fn := wpFile(pn, path)
		require.NotNil(t, fn, path)
		chain = append(chain, &fn.NodeBase)
	}
	for i, node := range chain {
		firstSeen, lastSeen := wpSeen(t, tree, node, wpTag1)
		assert.Equal(t, wpNs(7), firstSeen, "node %d of the chain should be created at the timestamp of the event", i)
		assert.Equal(t, wpNs(7), lastSeen, "node %d of the chain", i)
	}
	requireWPInvariants(t, tree)
}

// An event refreshes the last seen of the node of its activity and of its process. The nodes above only get the tag
// of the event: their last seen catches up at the next SyncLastSeen, which runs before the eviction tick and the
// encoding of the profile. After it, every node along the chain, from the root of the tree down to the activity, has
// the last seen of the event.
func TestWorkloadProfile_InsertRefreshesChain(t *testing.T) {
	// For each activity, inserted at t1 then at t50, for example a file:
	//
	//	* docker-entrypoint.sh            7.2[t1-t1]    catches up at the next sync
	//	└─ * redis-server                 7.2[t1-t1]
	//	   └─ * redis-check-aof           7.2[t1-t50]   refreshed with its activity
	//	      └─ / data                   7.2[t1-t1]
	//	         └─ / redis               7.2[t1-t1]
	//	            └─ / appendonly.aof   7.2[t1-t50]   the node of the event

	type chainCase struct {
		name   string
		insert func(at time.Time) *model.Event
		chain  func(tree *ActivityTree) []*NodeBase
	}
	worker := wpProc("/usr/local/bin/redis-check-aof")
	lineage := []model.Process{wpEntrypoint, wpRedis, worker}
	processChain := func(tree *ActivityTree) []*NodeBase {
		entrypoint := tree.ProcessNodes[0]
		redis := wpFindProcess(tree.ProcessNodes, wpRedis.FileEvent.PathnameStr)
		check := wpFindProcess(tree.ProcessNodes, worker.FileEvent.PathnameStr)
		return []*NodeBase{&entrypoint.NodeBase, &redis.NodeBase, &check.NodeBase}
	}
	cases := []chainCase{
		{"exec", func(at time.Time) *model.Event {
			return wpEvent(model.ExecEventType, at, lineage...)
		}, processChain},
		{"file", func(at time.Time) *model.Event {
			return wpOpen(at, "/data/redis/appendonly.aof", unix.O_RDONLY, lineage...)
		}, func(tree *ActivityTree) []*NodeBase {
			chain := processChain(tree)
			check := wpFindProcess(tree.ProcessNodes, worker.FileEvent.PathnameStr)
			for _, path := range []string{"/data", "/data/redis", "/data/redis/appendonly.aof"} {
				chain = append(chain, &wpFile(check, path).NodeBase)
			}
			return chain
		}},
		{"dns", func(at time.Time) *model.Event {
			return wpDNS(at, "replica.redis.local", 1, lineage...)
		}, func(tree *ActivityTree) []*NodeBase {
			check := wpFindProcess(tree.ProcessNodes, worker.FileEvent.PathnameStr)
			dns := check.DNSNames["replica.redis.local"]
			return append(processChain(tree), wpDNSSeen(dns), &dns.Requests[0].NodeBase)
		}},
		{"bind", func(at time.Time) *model.Event {
			return wpBind(at, "0.0.0.0", 6379, 0, lineage...)
		}, func(tree *ActivityTree) []*NodeBase {
			check := wpFindProcess(tree.ProcessNodes, worker.FileEvent.PathnameStr)
			return append(processChain(tree), wpSocketSeen(check.Sockets[0]), &check.Sockets[0].Bind[0].NodeBase)
		}},
		{"connect", func(at time.Time) *model.Event {
			return wpConnect(at, "10.0.1.8", 6379, 0, lineage...)
		}, func(tree *ActivityTree) []*NodeBase {
			check := wpFindProcess(tree.ProcessNodes, worker.FileEvent.PathnameStr)
			return append(processChain(tree), wpSocketSeen(check.Sockets[0]), &check.Sockets[0].Connect[0].NodeBase)
		}},
		{"syscall", func(at time.Time) *model.Event {
			return wpSyscalls(at, []model.Syscall{model.SysOpenat}, lineage...)
		}, func(tree *ActivityTree) []*NodeBase {
			check := wpFindProcess(tree.ProcessNodes, worker.FileEvent.PathnameStr)
			return append(processChain(tree), &check.Syscalls[int(model.SysOpenat)].NodeBase)
		}},
		{"capability", func(at time.Time) *model.Event {
			return wpCapability(at, unix.CAP_NET_ADMIN, true, lineage...)
		}, func(tree *ActivityTree) []*NodeBase {
			check := wpFindProcess(tree.ProcessNodes, worker.FileEvent.PathnameStr)
			return append(processChain(tree), &check.Capabilities[0].NodeBase)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tree := newWPTree()
			wpInsert(t, tree, wpTag1, tc.insert(wpAt(1)))
			wpInsert(t, tree, wpTag1, tc.insert(wpAt(50)))
			chain := tc.chain(tree)
			_, lastSeen := wpSeen(t, tree, chain[len(chain)-1], wpTag1)
			assert.Equal(t, wpNs(50), lastSeen, "the node of the activity is refreshed by the event")
			_, lastSeen = wpSeen(t, tree, chain[0], wpTag1)
			assert.Equal(t, wpNs(1), lastSeen, "the root catches up at the next sync")
			requireWPTagInvariant(t, tree)

			tree.SyncLastSeen()
			for i, node := range chain {
				firstSeen, lastSeen := wpSeen(t, tree, node, wpTag1)
				assert.Equal(t, wpNs(1), firstSeen, "node %d of the chain keeps its first seen", i)
				assert.Equal(t, wpNs(50), lastSeen, "node %d of the chain should be refreshed by the event", i)
			}
			requireWPInvariants(t, tree)
		})
	}
}

// After any sequence of insertions, of several image tags, every node carries the tags of its children, and the
// invariants on the last seen hold once SyncLastSeen ran.
func TestWorkloadProfile_InsertKeepsInvariants(t *testing.T) {
	// 60 events, alternately 7.2 and 7.4, synced every 10 events, build:
	//
	//	* docker-entrypoint.sh
	//	├─ * redis-server
	//	│  ├─ / data
	//	│  │  └─ / redis
	//	│  │     └─ / part-<0..2>
	//	│  │        └─ / dump.rdb
	//	│  ├─ # openat, # read, # write...
	//	│  └─ * redis-check-aof
	//	│     ├─ & AF_INET
	//	│     │  └─ > 0.0.0.0:6379, 0.0.0.0:6380
	//	│     └─ ^ CAP_NET_BIND_SERVICE (used or attempted)
	//	└─ * redis-sentinel
	//	   ├─ ? replica.redis.local
	//	   │  └─ A, AAAA
	//	   └─ & AF_INET
	//	      └─ < 10.0.1.8:6379

	tree := newWPTree()
	worker := wpProc("/usr/local/bin/redis-check-aof")
	tags := []string{wpTag1, wpTag2}
	for i := range 60 {
		tag := tags[i%2]
		at := wpAt(i)
		switch i % 7 {
		case 0:
			wpInsert(t, tree, tag, wpEvent(model.ExecEventType, at, wpEntrypoint, wpRedis, worker))
		case 1:
			wpInsert(t, tree, tag, wpOpen(at, fmt.Sprintf("/data/redis/part-%d/dump.rdb", i%3), unix.O_RDONLY, wpEntrypoint, wpRedis))
		case 2:
			wpInsert(t, tree, tag, wpDNS(at, "replica.redis.local", uint16(1+27*(i%2)), wpEntrypoint, wpSentinel))
		case 3:
			wpInsert(t, tree, tag, wpBind(at, "0.0.0.0", uint16(6379+i%2), 0, wpEntrypoint, wpRedis, worker))
		case 4:
			wpInsert(t, tree, tag, wpConnect(at, "10.0.1.8", 6379, 0, wpEntrypoint, wpSentinel))
		case 5:
			wpInsert(t, tree, tag, wpSyscalls(at, []model.Syscall{model.SysOpenat, model.Syscall(i % 3)}, wpEntrypoint, wpRedis))
		case 6:
			wpInsert(t, tree, tag, wpCapability(at, unix.CAP_NET_BIND_SERVICE, i%2 == 0, wpEntrypoint, wpRedis, worker))
		}
		requireWPTagInvariant(t, tree)
		if i%10 == 9 {
			tree.SyncLastSeen()
			requireWPInvariants(t, tree)
		}
	}
}

// SyncLastSeen restores the invariants when a node was refreshed alone, as a kernel sample refresh does: it only
// refreshes the node of the activity and its process. The eviction tick runs it first, so the nodes above an
// activity that is still refreshed are not evicted with their stale last seen.
func TestWorkloadProfile_SyncLastSeenRestoresInvariants(t *testing.T) {
	// The file and its process are refreshed alone at t100, as the kernel sampling does:
	//
	//	* docker-entrypoint.sh          7.2[t1-t1]     → 7.2[t1-t100] after the sync
	//	└─ * redis-server               7.2[t1-t100]
	//	   └─ / data                    7.2[t1-t1]     → 7.2[t1-t100]
	//	      └─ / redis                7.2[t1-t1]     → 7.2[t1-t100]
	//	         └─ / dump.rdb          7.2[t1-t100]
	//
	// then for 7.4 at t200, only on the file and its process: the sync gives 7.4[t200-t200] to every node above.
	//
	// Last, with the file refreshed alone at t100, an eviction at t120 with a threshold of 50s keeps the whole chain.

	refreshAlone := func(tree *ActivityTree, tag string, at time.Time) *FileNode {
		redis := wpFindProcess(tree.ProcessNodes, wpRedis.FileEvent.PathnameStr)
		leaf := wpFile(redis, "/data/redis/dump.rdb")
		id := tree.GetOrInsertImageTag(tag)
		leaf.AppendImageTagID(id, at)
		redis.AppendImageTagID(id, at)
		return leaf
	}

	tree := newWPTree()
	wpInsert(t, tree, wpTag1, wpOpen(wpAt(1), "/data/redis/dump.rdb", unix.O_RDONLY, wpEntrypoint, wpRedis))
	refreshAlone(tree, wpTag1, wpAt(100))
	redis := wpFindProcess(tree.ProcessNodes, wpRedis.FileEvent.PathnameStr)
	_, lastSeen := wpSeen(t, tree, &wpFile(redis, "/data").NodeBase, wpTag1)
	require.Equal(t, wpNs(1), lastSeen, "the directory lags behind until the next sync")

	tree.SyncLastSeen()
	requireWPInvariants(t, tree)
	for _, node := range []*NodeBase{&tree.ProcessNodes[0].NodeBase, &wpFile(redis, "/data").NodeBase, &wpFile(redis, "/data/redis").NodeBase} {
		firstSeen, lastSeen := wpSeen(t, tree, node, wpTag1)
		assert.Equal(t, wpNs(1), firstSeen, "the sync keeps the first seen")
		assert.Equal(t, wpNs(100), lastSeen, "the sync brings the last seen of the children up")
	}

	// a tag that only the leaf has is given to the nodes above it, with the first and last seen of the leaf
	refreshAlone(tree, wpTag2, wpAt(200))
	tree.SyncLastSeen()
	requireWPInvariants(t, tree)
	firstSeen, lastSeen := wpSeen(t, tree, &wpFile(redis, "/data").NodeBase, wpTag2)
	assert.Equal(t, wpNs(200), firstSeen)
	assert.Equal(t, wpNs(200), lastSeen)

	// the eviction tick syncs first: the chain of a file that is still refreshed is kept
	tree = newWPTree()
	wpInsert(t, tree, wpTag1, wpOpen(wpAt(1), "/data/redis/dump.rdb", unix.O_RDONLY, wpEntrypoint, wpRedis))
	refreshAlone(tree, wpTag1, wpAt(100))
	wpEvict(tree, wpAt(120), 50*time.Second)
	redis = wpFindProcess(tree.ProcessNodes, wpRedis.FileEvent.PathnameStr)
	require.NotNil(t, redis, "the process of a file still refreshed is kept")
	leaf := wpFile(redis, "/data/redis/dump.rdb")
	require.NotNil(t, leaf, "a file still refreshed is kept with its directories")
	_, lastSeen = wpSeen(t, tree, &leaf.NodeBase, wpTag1)
	assert.Equal(t, wpNs(100), lastSeen)
	requireWPInvariants(t, tree)
}

// A field that is not part of the key keeps the value of the first insert: a later event, of any image tag,
// does not overwrite it.
func TestWorkloadProfile_InsertKeepsFieldsOutsideKey(t *testing.T) {
	//	* docker-entrypoint.sh
	//	└─ * redis-server           pid 100, uid 999, --port 6379 from t1 (7.2); kept by the exec of t2
	//	   └─ / data
	//	      └─ / redis
	//	         └─ / dump.rdb      mode 0640, uid 999 from t3 (7.2); kept by the open of t4

	tags := []string{wpTag1, wpTag2}
	for _, laterTag := range tags {
		t.Run("later event of "+laterTag, func(t *testing.T) {
			tree := newWPTree()

			// process: pid, credentials and arguments come from the first exec
			first := wpProc("/usr/local/bin/redis-server", "redis-server", "--port", "6379")
			first.Credentials.UID = 999
			firstExec := wpEvent(model.ExecEventType, wpAt(1), wpEntrypoint, first)
			firstExec.ProcessCacheEntry.Process.Pid = 100
			wpInsert(t, tree, wpTag1, firstExec)
			second := wpProc("/usr/local/bin/redis-server", "redis-server", "--port", "7000")
			second.Credentials.UID = 0
			secondExec := wpEvent(model.ExecEventType, wpAt(2), wpEntrypoint, second)
			secondExec.ProcessCacheEntry.Process.Pid = 200
			wpInsert(t, tree, laterTag, secondExec)
			redis := wpFindProcess(tree.ProcessNodes, "/usr/local/bin/redis-server")
			require.NotNil(t, redis)
			assert.Equal(t, uint32(100), redis.Process.Pid)
			assert.Equal(t, uint32(999), redis.Process.Credentials.UID)
			assert.Equal(t, []string{"--port", "6379"}, redis.Process.Argv)

			// file: the file information comes from the first open
			open := wpOpen(wpAt(3), "/data/redis/dump.rdb", unix.O_RDONLY, wpEntrypoint, wpRedis)
			open.Open.File.Mode = 0o640
			open.Open.File.UID = 999
			_, _, nodes := wpInsert(t, tree, wpTag1, open)
			open = wpOpen(wpAt(4), "/data/redis/dump.rdb", unix.O_RDONLY, wpEntrypoint, wpRedis)
			open.Open.File.Mode = 0o600
			open.Open.File.UID = 0
			wpInsert(t, tree, laterTag, open)
			leaf := wpFile(wpFindProcess(tree.ProcessNodes, wpRedis.FileEvent.PathnameStr), "/data/redis/dump.rdb")
			require.Same(t, nodes[0], &leaf.NodeBase)
			assert.Equal(t, uint16(0o640), leaf.File.Mode)
			assert.Equal(t, uint32(999), leaf.File.UID)

		})
	}
}

// A few fields outside the key are enrichments: a later event of any image tag adds to them. The open flags and
// mode are combined with a bitwise OR, the matched rules are appended, the answers of a DNS request are added,
// the exit time of a process is set by its exit event, and the mount root of a mount node is refreshed by a later
// mount with the same key (the root is often per run).
func TestWorkloadProfile_InsertEnrichesSomeFieldsOutsideKey(t *testing.T) {
	//	* docker-entrypoint.sh
	//	└─ * redis-server                exit time t5
	//	   ├─ / data
	//	   │  └─ / redis
	//	   │     └─ / dump.rdb           O_WRONLY|O_APPEND, mode 0640, rules a and b (t1 7.2, t2 7.4)
	//	   └─ ? replica.redis.local
	//	      └─ A                       10.0.1.8, 10.0.1.9, CNAME redis.local (t3 7.2, t4 7.4)
	//	~ /data ext4                     root /run/a at t6, then /run/b at t7

	tree := newWPTree()
	ruleA := &model.MatchedRule{RuleID: "a", RuleVersion: "1", PolicyName: "p", PolicyVersion: "1"}
	ruleB := &model.MatchedRule{RuleID: "b", RuleVersion: "1", PolicyName: "p", PolicyVersion: "1"}

	open := wpOpen(wpAt(1), "/data/redis/dump.rdb", unix.O_WRONLY, wpEntrypoint, wpRedis)
	open.Open.Mode = 0o600
	open.Rules = []*model.MatchedRule{ruleA}
	wpInsert(t, tree, wpTag1, open)
	open = wpOpen(wpAt(2), "/data/redis/dump.rdb", unix.O_APPEND, wpEntrypoint, wpRedis)
	open.Open.Mode = 0o040
	open.Rules = []*model.MatchedRule{ruleB}
	wpInsert(t, tree, wpTag2, open)
	redis := wpFindProcess(tree.ProcessNodes, wpRedis.FileEvent.PathnameStr)
	leaf := wpFile(redis, "/data/redis/dump.rdb")
	require.NotNil(t, leaf)
	assert.Equal(t, uint32(unix.O_WRONLY|unix.O_APPEND), leaf.Open.Flags)
	assert.Equal(t, uint32(0o640), leaf.Open.Mode)
	assert.Len(t, leaf.MatchedRules, 2)

	dns := wpDNS(wpAt(3), "replica.redis.local", 1, wpEntrypoint, wpRedis)
	dns.DNS.Response = &model.DNSResponse{IPs: []net.IPNet{wpAddr("10.0.1.8", 0).IPNet}}
	wpInsert(t, tree, wpTag1, dns)
	dns = wpDNS(wpAt(4), "replica.redis.local", 1, wpEntrypoint, wpRedis)
	dns.DNS.Response = &model.DNSResponse{IPs: []net.IPNet{wpAddr("10.0.1.9", 0).IPNet}, CNames: []string{"redis.local"}}
	wpInsert(t, tree, wpTag2, dns)
	request := redis.DNSNames["replica.redis.local"].Requests[0]
	require.NotNil(t, request.Response)
	assert.Len(t, request.Response.IPs, 2)
	assert.Equal(t, []string{"redis.local"}, request.Response.CNames)

	exit := wpEvent(model.ExitEventType, wpAt(5), wpEntrypoint, wpRedis)
	exit.Exit.Process = &exit.ProcessCacheEntry.Process
	wpInsert(t, tree, wpTag1, exit)
	assert.Equal(t, wpNs(5), redis.Process.ExitTime.UnixNano())

	wpInsert(t, tree, wpTag1, wpMount(wpAt(6), "/data", "/run/a", "ext4", 0, wpEntrypoint))
	wpInsert(t, tree, wpTag2, wpMount(wpAt(7), "/data", "/run/b", "ext4", 0, wpEntrypoint))
	require.Len(t, tree.Mounts, 1, "the mount root isn't part of the key")
	assert.Equal(t, "/run/b", tree.Mounts[0].MountRoot, "a later mount refreshes the mount root")
}

// --- Eviction ---

// wpSnapshot renders every node of the tree with its seen list, and the counters of the tree.
func wpSnapshot(tree *ActivityTree) []string {
	render := func(label string, node *NodeBase) string {
		var seen []string
		node.EachSeen(func(id uint64, firstSeen, lastSeen int64) {
			seen = append(seen, fmt.Sprintf("%s[%d,%d]", tree.GetTagFromID(id), firstSeen, lastSeen))
		})
		slices.Sort(seen)
		return label + " " + strings.Join(seen, " ")
	}
	var lines []string
	for _, root := range tree.ProcessNodes {
		lines = append(lines, render(root.Process.FileEvent.PathnameStr, &root.NodeBase))
	}
	for _, edge := range wpEdges(tree) {
		lines = append(lines, render(edge.label, edge.child))
	}
	var walk func(pn *ProcessNode)
	walk = func(pn *ProcessNode) {
		lines = append(lines, fmt.Sprintf("process %s rules=%d exit=%d", pn.Process.FileEvent.PathnameStr, len(pn.MatchedRules), pn.Process.ExitTime.UnixNano()))
		for _, dns := range pn.DNSNames {
			lines = append(lines, fmt.Sprintf("dns %s rules=%d", dns.Requests[0].Question.Name, len(dns.MatchedRules)))
		}
		for _, child := range pn.Children {
			walk(child)
		}
	}
	for _, root := range tree.ProcessNodes {
		walk(root)
	}
	for eventType, count := range tree.Stats.counts {
		for generationType, added := range count.addedCount {
			if value := added.Load(); value > 0 {
				lines = append(lines, fmt.Sprintf("added %s/%v %d", eventType, generationType, value))
			}
		}
	}
	lines = append(lines, fmt.Sprintf("size %d", tree.Stats.SizeBytes))
	slices.Sort(lines)
	return lines
}

// A lookup (Contains, a dry run of the insertion) never modifies the profile: no node, no image tag, no last seen
// and no counter changes, whether or not the lookup would insert the missing processes.
func TestWorkloadProfile_DryRunDoesNotModifyTree(t *testing.T) {
	//	* docker-entrypoint.sh          7.2 7.4
	//	├─ * redis-server               7.2
	//	│  ├─ / data
	//	│  │  └─ / redis
	//	│  │     └─ / dump.rdb          7.2[t1-t1]
	//	│  ├─ # openat                  7.2[t1-t1]
	//	│  ├─ ^ CAP_NET_ADMIN           7.2[t1-t1]
	//	│  └─ ? replica.redis.local
	//	│     └─ A                      7.2[t1-t1]
	//	└─ * redis-sentinel             7.4[t2-t2]
	//
	// Each lookup at t5 leaves this tree as it is.

	sentinel := wpProc("/usr/local/bin/redis-sentinel")
	cli := wpProc("/usr/local/bin/redis-cli")

	type lookup struct {
		name  string
		tag   string
		event *model.Event
		found *bool
	}
	yes, no := true, false
	lookups := []lookup{
		{name: "known activity under another tag", tag: wpTag2, event: wpOpen(wpAt(5), "/data/redis/dump.rdb", unix.O_RDONLY, wpEntrypoint, wpRedis)},
		{name: "known activity seen later", tag: wpTag1, event: wpOpen(wpAt(5), "/data/redis/dump.rdb", unix.O_RDONLY, wpEntrypoint, wpRedis), found: &yes},
		{name: "new file", tag: wpTag1, event: wpOpen(wpAt(5), "/data/redis/appendonly.aof", unix.O_RDONLY, wpEntrypoint, wpRedis), found: &no},
		{name: "new process", tag: wpTag1, event: wpOpen(wpAt(5), "/tmp/cli.log", unix.O_WRONLY, wpEntrypoint, cli), found: &no},
		{name: "known syscall seen later", tag: wpTag1, event: wpSyscalls(wpAt(5), []model.Syscall{model.SysOpenat}, wpEntrypoint, wpRedis), found: &yes},
		{name: "known syscall under another tag", tag: wpTag2, event: wpSyscalls(wpAt(5), []model.Syscall{model.SysOpenat}, wpEntrypoint, wpRedis)},
		{name: "known capability seen later", tag: wpTag1, event: wpCapability(wpAt(5), unix.CAP_NET_ADMIN, true, wpEntrypoint, wpRedis), found: &yes},
		{name: "known capability under another tag", tag: wpTag2, event: wpCapability(wpAt(5), unix.CAP_NET_ADMIN, true, wpEntrypoint, wpRedis)},
		{name: "known dns with a rule", tag: wpTag1, event: wpWithRule(wpDNS(wpAt(5), "replica.redis.local", 1, wpEntrypoint, wpRedis)), found: &yes},
		{name: "known exec with a rule", tag: wpTag1, event: wpWithRule(wpEvent(model.ExecEventType, wpAt(5), wpEntrypoint, wpRedis)), found: &yes},
		{name: "exit", tag: wpTag1, event: wpExit(wpAt(5), wpEntrypoint, wpRedis)},
	}
	for _, insertMissingProcesses := range []bool{false, true} {
		for _, l := range lookups {
			t.Run(fmt.Sprintf("%s/insertMissingProcesses=%v", l.name, insertMissingProcesses), func(t *testing.T) {
				tree := newWPTree()
				wpInsert(t, tree, wpTag1, wpOpen(wpAt(1), "/data/redis/dump.rdb", unix.O_RDONLY, wpEntrypoint, wpRedis))
				wpInsert(t, tree, wpTag2, wpEvent(model.ExecEventType, wpAt(2), wpEntrypoint, sentinel))
				wpInsert(t, tree, wpTag1, wpSyscalls(wpAt(1), []model.Syscall{model.SysOpenat}, wpEntrypoint, wpRedis))
				wpInsert(t, tree, wpTag1, wpCapability(wpAt(1), unix.CAP_NET_ADMIN, true, wpEntrypoint, wpRedis))
				wpInsert(t, tree, wpTag1, wpDNS(wpAt(1), "replica.redis.local", 1, wpEntrypoint, wpRedis))
				before := wpSnapshot(tree)

				found, err := tree.Contains(l.event, insertMissingProcesses, l.tag, Runtime, nil)
				require.NoError(t, err)
				if l.found != nil {
					assert.Equal(t, *l.found, found)
				}
				assert.Equal(t, before, wpSnapshot(tree), "a lookup should not modify the profile")
			})
		}
	}
}

// wpWithRule returns the event with a matched rule.
func wpWithRule(event *model.Event) *model.Event {
	event.Rules = []*model.MatchedRule{{RuleID: "rule", RuleVersion: "1", PolicyName: "policy", PolicyVersion: "1"}}
	return event
}

// wpExit returns the exit event of the last process of the lineage.
func wpExit(at time.Time, lineage ...model.Process) *model.Event {
	exit := wpEvent(model.ExitEventType, at, lineage...)
	exit.Exit.Process = &exit.ProcessCacheEntry.Process
	return exit
}

// wpEvict runs the eviction tick at now with the provided threshold, without any process in the process cache.
func wpEvict(tree *ActivityTree, now time.Time, threshold time.Duration) int {
	return tree.EvictUnusedNodes(now.Add(-threshold), nil, "redis", false)
}

// A node too old for a tag loses that tag, with every node under it. A node whose tag list is then empty is removed.
func TestWorkloadProfile_EvictionRemovesOldNodes(t *testing.T) {
	// For each activity (see wpActivities), with a threshold of 50s at t101:
	//
	//	* docker-entrypoint.sh
	//	└─ * redis-server
	//	   ├─ <node of the activity>    7.2[t1-t1]       evicted
	//	   └─ / tmp
	//	      └─ / alive                7.2[t100-t100]   keeps the processes

	for _, activity := range wpActivities {
		if activity.name == "mount" || activity.name == "process" || activity.name == "directory" || activity.name == "socket" {
			continue
		}
		t.Run(activity.name, func(t *testing.T) {
			tree := newWPTree()
			node := activity.insert(t, tree, wpTag1, wpAt(1))
			// keep the processes alive with another activity
			wpInsert(t, tree, wpTag1, wpOpen(wpAt(100), "/tmp/alive", unix.O_RDONLY, wpEntrypoint, wpRedis))

			wpEvict(tree, wpAt(101), 50*time.Second)
			redis := wpFindProcess(tree.ProcessNodes, wpRedis.FileEvent.PathnameStr)
			require.NotNil(t, redis, "the process is alive")
			for _, edge := range wpEdges(tree) {
				assert.NotSame(t, node, edge.child, "the old %s node should be removed", activity.name)
			}
			assert.NotNil(t, wpFile(redis, "/tmp/alive"))
			requireWPInvariants(t, tree)
		})
	}
}

// A process node too old for a tag is removed with its whole subtree.
func TestWorkloadProfile_EvictionRemovesOldProcessSubtree(t *testing.T) {
	// With a threshold of 50s at t101:
	//
	//	* docker-entrypoint.sh
	//	├─ * redis-server               7.2[t1-t1]       evicted with its subtree
	//	│  └─ / data
	//	│     └─ / redis
	//	│        └─ / dump.rdb          7.2[t1-t1]
	//	└─ * redis-sentinel             7.2[t100-t100]
	//	   └─ / var
	//	      └─ / log
	//	         └─ / sentinel.log      7.2[t100-t100]

	tree := newWPTree()
	_, redis, files := wpInsert(t, tree, wpTag1, wpOpen(wpAt(1), "/data/redis/dump.rdb", unix.O_RDONLY, wpEntrypoint, wpRedis))
	wpInsert(t, tree, wpTag1, wpOpen(wpAt(100), "/var/log/sentinel.log", unix.O_RDONLY, wpEntrypoint, wpSentinel))

	wpEvict(tree, wpAt(101), 50*time.Second)
	require.Len(t, tree.ProcessNodes, 1)
	assert.Nil(t, wpFindProcess(tree.ProcessNodes, wpRedis.FileEvent.PathnameStr), "redis-server and its files are too old")
	assert.True(t, redis.SeenIsEmpty(), "a removed process keeps no seen element, a sample cookie that still points at it is orphaned")
	assert.True(t, files[0].SeenIsEmpty(), "the nodes of a removed subtree keep no seen element")
	assert.NotNil(t, wpFindProcess(tree.ProcessNodes, wpSentinel.FileEvent.PathnameStr))
	requireWPInvariants(t, tree)
}

// A process node without any seen element, as decoded from an old profile, is evicted with its subtree when none of
// its nodes carries a tag.
func TestWorkloadProfile_EvictionRemovesProcessWithoutSeen(t *testing.T) {
	// With a threshold of 50s at t101:
	//
	//	* docker-entrypoint.sh          7.2[t100-t100]
	//	├─ * redis-server               7.2[t100-t100]
	//	│  └─ / data
	//	│     └─ / redis
	//	│        └─ / dump.rdb          7.2[t100-t100]
	//	└─ * /usr/bin/untagged          no seen at all     evicted

	tree := newWPTree()
	wpInsert(t, tree, wpTag1, wpOpen(wpAt(100), "/data/redis/dump.rdb", unix.O_RDONLY, wpEntrypoint, wpRedis))
	untagged := &ProcessNode{Process: ProcessInfo{FileEvent: model.FileEvent{PathnameStr: "/usr/bin/untagged"}}}
	tree.ProcessNodes[0].AppendChild(untagged)

	wpEvict(tree, wpAt(101), 50*time.Second)
	assert.Nil(t, wpFindProcess(tree.ProcessNodes, "/usr/bin/untagged"), "a process without any image tag is evicted")
	assert.NotNil(t, wpFindProcess(tree.ProcessNodes, wpRedis.FileEvent.PathnameStr))
	requireWPInvariants(t, tree)
}

// A process still running, in the process cache with its image and tag, is refreshed at the eviction tick with its
// lineage, so a parent stays as long as a child runs. The activity below it still follows its own last seen.
func TestWorkloadProfile_EvictionRefreshesRunningProcesses(t *testing.T) {
	// With a threshold of 50s at t1000, redis-server is in the process cache or not:
	//
	//	* docker-entrypoint.sh          7.2[t1-t1]     kept with its running child
	//	└─ * redis-server               7.2[t1-t1]     running: refreshed at the tick
	//	   └─ / data                                   evicted, follows its own last seen
	//	      └─ / redis
	//	         └─ / dump.rdb          7.2[t1-t1]

	for _, running := range []bool{false, true} {
		t.Run(fmt.Sprintf("running=%v", running), func(t *testing.T) {
			tree := newWPTree()
			wpInsert(t, tree, wpTag1, wpOpen(wpAt(1), "/data/redis/dump.rdb", unix.O_RDONLY, wpEntrypoint, wpRedis))
			cache := map[ImageProcessKey]bool{}
			if running {
				cache[ImageProcessKey{ImageName: "redis", ImageTag: wpTag1, Filepath: wpRedis.FileEvent.PathnameStr}] = true
			}

			tree.EvictUnusedNodes(wpAt(1000).Add(-50*time.Second), cache, "redis", false)
			if !running {
				assert.Empty(t, tree.ProcessNodes, "nothing runs: the whole chain is too old")
				return
			}
			require.Len(t, tree.ProcessNodes, 1, "the parent of a running process is kept")
			redis := wpFindProcess(tree.ProcessNodes, wpRedis.FileEvent.PathnameStr)
			require.NotNil(t, redis, "a running process is kept")
			assert.Equal(t, []string{wpTag1}, wpTags(tree, &tree.ProcessNodes[0].NodeBase))
			assert.Nil(t, wpFile(redis, "/data/redis/dump.rdb"), "the activity of a running process follows its own last seen")
			requireWPInvariants(t, tree)
		})
	}
}

// The process cache is looked up on the synced tree: a running process that only got an image tag of its children
// at the sync, as in a profile written before the chain refresh, is kept for this tag.
func TestWorkloadProfile_EvictionRefreshesRunningProcessesOnTheSyncedTree(t *testing.T) {
	// Only the file holds 7.4 before the tick, redis-server runs under 7.4, with a threshold of 50s at t1000:
	//
	//	* docker-entrypoint.sh          7.2[t1-t1]               → 7.4[t1-now], above a running process
	//	└─ * redis-server               7.2[t1-t1]               → 7.4[t1-now], gets 7.4[t1-t1] at the sync, then running
	//	   └─ / data
	//	      └─ / redis
	//	         └─ / dump.rdb          7.2[t1-t1] 7.4[t1-t1]    evicted

	tree := newWPTree()
	wpInsert(t, tree, wpTag1, wpOpen(wpAt(1), "/data/redis/dump.rdb", unix.O_RDONLY, wpEntrypoint, wpRedis))
	redis := wpFindProcess(tree.ProcessNodes, wpRedis.FileEvent.PathnameStr)
	tag2ID := tree.GetOrInsertImageTag(wpTag2)
	wpFile(redis, "/data/redis/dump.rdb").AppendImageTagID(tag2ID, wpAt(1))
	cache := map[ImageProcessKey]bool{{ImageName: "redis", ImageTag: wpTag2, Filepath: wpRedis.FileEvent.PathnameStr}: true}

	tree.EvictUnusedNodes(wpAt(1000).Add(-50*time.Second), cache, "redis", false)
	redis = wpFindProcess(tree.ProcessNodes, wpRedis.FileEvent.PathnameStr)
	require.NotNil(t, redis, "a running process is kept")
	assert.Equal(t, []string{wpTag2}, wpTags(tree, &redis.NodeBase))
	assert.Equal(t, []string{wpTag2}, wpTags(tree, &tree.ProcessNodes[0].NodeBase))
	assert.Nil(t, wpFile(redis, "/data/redis/dump.rdb"))
	requireWPInvariants(t, tree)
}

// A parent stays as long as a child is recent enough: its last seen is at least as recent as its children's.
func TestWorkloadProfile_EvictionKeepsActiveChains(t *testing.T) {
	// With a threshold of 50s at t101:
	//
	//	* docker-entrypoint.sh                      7.2[t1-t100]   kept
	//	└─ * redis-server                           7.2[t1-t100]   kept
	//	   └─ * redis-check-aof                     7.2[t1-t100]   kept
	//	      └─ / data
	//	         └─ / redis
	//	            └─ / part
	//	               ├─ / dump.rdb                7.2[t100-t100]
	//	               ├─ / old.rdb                 7.2[t1-t100]   seen again at t100: kept
	//	               └─ / stale.rdb               7.2[t1-t1]     evicted

	tree := newWPTree()
	worker := wpProc("/usr/local/bin/redis-check-aof")
	wpInsert(t, tree, wpTag1, wpEvent(model.ExecEventType, wpAt(1), wpEntrypoint, wpRedis, worker))
	wpInsert(t, tree, wpTag1, wpOpen(wpAt(100), "/data/redis/part/dump.rdb", unix.O_RDONLY, wpEntrypoint, wpRedis, worker))
	wpInsert(t, tree, wpTag1, wpOpen(wpAt(1), "/data/redis/part/old.rdb", unix.O_RDONLY, wpEntrypoint, wpRedis, worker))
	wpInsert(t, tree, wpTag1, wpOpen(wpAt(100), "/data/redis/part/old.rdb", unix.O_RDONLY, wpEntrypoint, wpRedis, worker))
	wpInsert(t, tree, wpTag1, wpOpen(wpAt(1), "/data/redis/part/stale.rdb", unix.O_RDONLY, wpEntrypoint, wpRedis, worker))

	wpEvict(tree, wpAt(101), 50*time.Second)
	require.Len(t, tree.ProcessNodes, 1, "the root is kept: a process below it is active")
	check := wpFindProcess(tree.ProcessNodes, worker.FileEvent.PathnameStr)
	require.NotNil(t, check, "the active process is kept with its ancestors")
	assert.NotNil(t, wpFile(check, "/data/redis/part/dump.rdb"))
	assert.NotNil(t, wpFile(check, "/data/redis/part/old.rdb"))
	assert.Nil(t, wpFile(check, "/data/redis/part/stale.rdb"), "a nested file too old is evicted")
	requireWPInvariants(t, tree)
}

// A directory whose files are all too old is evicted with them.
func TestWorkloadProfile_EvictionRemovesOldDirectories(t *testing.T) {
	// With a threshold of 50s at t101:
	//
	//	* docker-entrypoint.sh
	//	└─ * redis-server
	//	   ├─ / data                    7.2[t1-t1]       evicted with its subtree
	//	   │  └─ / redis
	//	   │     └─ / dump.rdb          7.2[t1-t1]
	//	   └─ / tmp
	//	      └─ / alive                7.2[t100-t100]

	tree := newWPTree()
	wpInsert(t, tree, wpTag1, wpOpen(wpAt(1), "/data/redis/dump.rdb", unix.O_RDONLY, wpEntrypoint, wpRedis))
	wpInsert(t, tree, wpTag1, wpOpen(wpAt(100), "/tmp/alive", unix.O_RDONLY, wpEntrypoint, wpRedis))

	wpEvict(tree, wpAt(101), 50*time.Second)
	redis := wpFindProcess(tree.ProcessNodes, wpRedis.FileEvent.PathnameStr)
	require.NotNil(t, redis)
	assert.Nil(t, wpFile(redis, "/data"), "the directories of an evicted file are evicted with it")
	assert.NotNil(t, wpFile(redis, "/tmp/alive"))
}

// The node of a DNS event is its request: each question type has its own last anomaly sent.
func TestWorkloadProfile_DNSRequestIsTheNodeOfTheEvent(t *testing.T) {
	//	* docker-entrypoint.sh
	//	└─ * redis-server
	//	   └─ ? replica.redis.local     7.2[t1-t4]
	//	      ├─ A                      7.2[t1-t1]
	//	      └─ TXT                    7.2[t2-t4]   anomaly sent at t3, only on this request

	tree := newWPTree()
	_, _, a := wpInsert(t, tree, wpTag1, wpDNS(wpAt(1), "replica.redis.local", 1, wpEntrypoint, wpRedis))
	_, _, txt := wpInsert(t, tree, wpTag1, wpDNS(wpAt(2), "replica.redis.local", 16, wpEntrypoint, wpRedis))
	require.NotSame(t, a[0], txt[0], "each question type is its own node")
	txt[0].RecordAnomalySent(wpAt(3))
	_, sent := a[0].GetLastAnomalySent()
	assert.False(t, sent, "an anomaly on the TXT request doesn't start the cooldown of the A request")
	_, _, again := wpInsert(t, tree, wpTag1, wpDNS(wpAt(4), "replica.redis.local", 16, wpEntrypoint, wpRedis))
	assert.Same(t, txt[0], again[0])
}

// A DNS request too old is evicted, a recent one of the same DNS node is kept.
func TestWorkloadProfile_EvictionRemovesOldDNSRequests(t *testing.T) {
	// With a threshold of 50s at t101:
	//
	//	* docker-entrypoint.sh
	//	└─ * redis-server
	//	   └─ ? replica.redis.local     7.2[t1-t100]
	//	      ├─ A                      7.2[t1-t1]       evicted
	//	      └─ AAAA                   7.2[t100-t100]

	tree := newWPTree()
	wpInsert(t, tree, wpTag1, wpDNS(wpAt(1), "replica.redis.local", 1, wpEntrypoint, wpRedis))
	wpInsert(t, tree, wpTag1, wpDNS(wpAt(100), "replica.redis.local", 28, wpEntrypoint, wpRedis))

	wpEvict(tree, wpAt(101), 50*time.Second)
	redis := wpFindProcess(tree.ProcessNodes, wpRedis.FileEvent.PathnameStr)
	require.NotNil(t, redis)
	dns := redis.DNSNames["replica.redis.local"]
	require.NotNil(t, dns)
	assert.Equal(t, []uint16{28}, wpRequestTypes(dns), "the A request is too old")
}

// Eviction works per image tag: a node too old for a tag loses that tag and keeps the others.
func TestWorkloadProfile_EvictionIsPerTag(t *testing.T) {
	// For each activity (see wpActivities), with a threshold of 50s at t101:
	//
	//	* docker-entrypoint.sh          7.2[t1-t1] 7.4[t100-t100]   → 7.4[t100-t100]
	//	└─ ...
	//	   └─ <node of the activity>    7.2[t1-t1] 7.4[t100-t100]   → 7.4[t100-t100]

	for _, activity := range wpActivities {
		if activity.name == "mount" {
			continue
		}
		t.Run(activity.name, func(t *testing.T) {
			tree := newWPTree()
			node := activity.insert(t, tree, wpTag1, wpAt(1))
			again := activity.insert(t, tree, wpTag2, wpAt(100))
			require.Same(t, node, again)

			wpEvict(tree, wpAt(101), 50*time.Second)
			require.Len(t, tree.ProcessNodes, 1, "the root process is still seen by %s", wpTag2)
			assert.Equal(t, []string{wpTag2}, wpTags(tree, &tree.ProcessNodes[0].NodeBase), "the root loses %s and keeps %s", wpTag1, wpTag2)
			require.NotEmpty(t, wpEdges(tree))
			assert.Equal(t, []string{wpTag2}, wpTags(tree, node), "the node loses %s and keeps %s", wpTag1, wpTag2)
			firstSeen, lastSeen := wpSeen(t, tree, node, wpTag2)
			assert.Equal(t, wpNs(100), firstSeen)
			assert.Equal(t, wpNs(100), lastSeen)
			for _, edge := range wpEdges(tree) {
				assert.False(t, edge.child.HasImageTag(tree.GetImageTagID(wpTag1)), "%s: no node keeps %s", edge.label, wpTag1)
			}
			requireWPInvariants(t, tree)
		})
	}
}

// An intermediate node with no remaining child that has a tag loses this tag.
func TestWorkloadProfile_EvictionIntermediateLosesTag(t *testing.T) {
	// With a threshold of 50s at t101:
	//
	//	* docker-entrypoint.sh
	//	└─ * redis-server
	//	   ├─ & AF_INET                     7.2 7.4      → 7.4
	//	   │  ├─ > 0.0.0.0:6379             7.2[t1-t1]           evicted
	//	   │  └─ < 10.0.1.8:6379            7.4[t100-t100]
	//	   ├─ ? replica.redis.local         7.2 7.4      → 7.4
	//	   │  ├─ A                          7.2[t1-t1]           evicted
	//	   │  └─ AAAA                       7.4[t100-t100]
	//	   ├─ / data                        7.2 7.4      → 7.4
	//	   │  └─ / redis                    7.2 7.4      → 7.4
	//	   │     ├─ / dump.rdb              7.2[t1-t1]           evicted
	//	   │     └─ / appendonly.aof        7.4[t100-t100]
	//	   └─ / tmp
	//	      └─ / alive                    7.2[t100-t100]       keeps 7.2 on the processes

	tree := newWPTree()
	wpInsert(t, tree, wpTag1, wpBind(wpAt(1), "0.0.0.0", 6379, 0, wpEntrypoint, wpRedis))
	wpInsert(t, tree, wpTag2, wpConnect(wpAt(100), "10.0.1.8", 6379, 0, wpEntrypoint, wpRedis))
	wpInsert(t, tree, wpTag1, wpDNS(wpAt(1), "replica.redis.local", 1, wpEntrypoint, wpRedis))
	wpInsert(t, tree, wpTag2, wpDNS(wpAt(100), "replica.redis.local", 28, wpEntrypoint, wpRedis))
	wpInsert(t, tree, wpTag1, wpOpen(wpAt(1), "/data/redis/dump.rdb", unix.O_RDONLY, wpEntrypoint, wpRedis))
	wpInsert(t, tree, wpTag2, wpOpen(wpAt(100), "/data/redis/appendonly.aof", unix.O_RDONLY, wpEntrypoint, wpRedis))
	wpInsert(t, tree, wpTag1, wpOpen(wpAt(100), "/tmp/alive", unix.O_RDONLY, wpEntrypoint, wpRedis))

	wpEvict(tree, wpAt(101), 50*time.Second)
	redis := wpFindProcess(tree.ProcessNodes, wpRedis.FileEvent.PathnameStr)
	require.NotNil(t, redis)
	require.Len(t, redis.Sockets, 1)
	assert.Equal(t, []string{wpTag2}, wpTags(tree, wpSocketSeen(redis.Sockets[0])), "the socket only has a child of %s left", wpTag2)
	assert.Equal(t, []string{wpTag2}, wpTags(tree, wpDNSSeen(redis.DNSNames["replica.redis.local"])))
	assert.Equal(t, []string{wpTag2}, wpTags(tree, &wpFile(redis, "/data/redis").NodeBase))
	assert.Equal(t, []string{wpTag2}, wpTags(tree, &wpFile(redis, "/data").NodeBase))
	requireWPInvariants(t, tree)
}

// Mount nodes are never evicted by the tick.
func TestWorkloadProfile_EvictionNeverEvictsMounts(t *testing.T) {
	//	~ /data ext4                7.2[t1-t1] 7.4[t1-t1]
	//	~ /cache tmpfs              7.2[t1-t1]
	//
	// The tick at t10000, with a threshold of 1s, keeps both.

	tree := newWPTree()
	wpInsert(t, tree, wpTag1, wpMount(wpAt(1), "/data", "/", "ext4", 0, wpEntrypoint))
	wpInsert(t, tree, wpTag2, wpMount(wpAt(1), "/data", "/", "ext4", 0, wpEntrypoint))
	wpInsert(t, tree, wpTag1, wpMount(wpAt(1), "/cache", "/", "tmpfs", 0, wpEntrypoint))

	wpEvict(tree, wpAt(10_000), time.Second)
	require.Len(t, tree.Mounts, 2)
	for _, mount := range tree.Mounts {
		assert.NotEmpty(t, wpTags(tree, &mount.NodeBase), "the tags of %s are never evicted for age", mount.MountPoint)
	}
	assert.ElementsMatch(t, []string{wpTag1, wpTag2}, wpTags(tree, &tree.Mounts[0].NodeBase))
}

// --- Several image tags in one tree ---

// A node reached by several tags keeps one seen entry per tag, each with its own first and last seen.
func TestWorkloadProfile_MultiTagSeenPerTag(t *testing.T) {
	// For each activity (see wpActivities):
	//
	//	<node of the activity>      7.2[t1-t4] 7.4[t5-t6]

	for _, activity := range wpActivities {
		t.Run(activity.name, func(t *testing.T) {
			tree := newWPTree()
			node := activity.insert(t, tree, wpTag1, wpAt(1))
			activity.insert(t, tree, wpTag1, wpAt(4))
			again := activity.insert(t, tree, wpTag2, wpAt(5))
			activity.insert(t, tree, wpTag2, wpAt(6))
			require.Same(t, node, again, "the dedup key doesn't depend on the tag")

			assert.ElementsMatch(t, []string{wpTag1, wpTag2}, wpTags(tree, node))
			firstSeen, lastSeen := wpSeen(t, tree, node, wpTag1)
			assert.Equal(t, wpNs(1), firstSeen)
			assert.Equal(t, wpNs(4), lastSeen)
			firstSeen, lastSeen = wpSeen(t, tree, node, wpTag2)
			assert.Equal(t, wpNs(5), firstSeen)
			assert.Equal(t, wpNs(6), lastSeen)
		})
	}
}

// merged into is one pointer shared by every tag. A merge looks only at the dedup key, the seen entries of the
// folded node move onto the survivor, and the fields outside the key stay the survivor's first values.
func TestWorkloadProfile_MultiTagMerge(t *testing.T) {
	// Before the merge:
	//
	//	* docker-entrypoint.sh
	//	└─ * redis-server
	//	   └─ / var
	//	      └─ / log
	//	         └─ / redis
	//	            ├─ / session-1000.log    7.2[t1-t1]   uid 1000
	//	            ├─ / session-1001.log    7.2[t2-t2]   uid 1001
	//	            ├─ / session-1002.log    7.4[t3-t3]   uid 1002
	//	            └─ / session-1003.log    7.4[t4-t4]   uid 1003
	//
	// After it, the four files of both tags point at the pattern node that replaces them:
	//
	//	         └─ / redis
	//	            └─ / <pattern>           7.2[t1-t2] 7.4[t3-t4]   uid 1000

	tree := newWPTree()
	var folded []*NodeBase
	for i := range 4 {
		tag := wpTag1
		if i >= 2 {
			tag = wpTag2
		}
		open := wpOpen(wpAt(i+1), fmt.Sprintf("/var/log/redis/session-%d.log", 1000+i), unix.O_RDONLY, wpEntrypoint, wpRedis)
		open.Open.File.UID = uint32(1000 + i)
		_, _, nodes := wpInsert(t, tree, tag, open)
		folded = append(folded, nodes[0])
	}

	tree.FinalizePatterns()
	dir := wpFile(wpFindProcess(tree.ProcessNodes, wpRedis.FileEvent.PathnameStr), "/var/log/redis")
	require.Len(t, dir.Children, 1)
	var survivor *FileNode
	for _, child := range dir.Children {
		survivor = child
	}
	for _, node := range folded {
		assert.Same(t, &survivor.NodeBase, node.Live(), "every tag follows the same merged into")
	}
	assert.ElementsMatch(t, []string{wpTag1, wpTag2}, wpTags(tree, &survivor.NodeBase), "the tags that were separate end up on the pattern node")
	firstSeen, lastSeen := wpSeen(t, tree, &survivor.NodeBase, wpTag1)
	assert.Equal(t, wpNs(1), firstSeen)
	assert.Equal(t, wpNs(2), lastSeen)
	firstSeen, lastSeen = wpSeen(t, tree, &survivor.NodeBase, wpTag2)
	assert.Equal(t, wpNs(3), firstSeen)
	assert.Equal(t, wpNs(4), lastSeen)
	assert.Equal(t, uint32(1000), survivor.File.UID, "the fields outside the key stay the first values of the survivor")
	tree.SyncLastSeen()
	requireWPInvariants(t, tree)
}

// Evicting an image tag from the tree removes it from every node; a node left without any tag is removed,
// mounts included.
func TestWorkloadProfile_MultiTagEvictImageTag(t *testing.T) {
	//	* docker-entrypoint.sh          7.2 7.4
	//	└─ * redis-server               7.2 7.4
	//	   └─ / data                    7.2 7.4
	//	      └─ / redis                7.2 7.4
	//	         ├─ / dump.rdb          7.2 7.4
	//	         └─ / v1-only           7.2          removed with 7.2
	//	~ /v1-only                      7.2          removed with 7.2
	//	~ /data                         7.4
	//
	// After the eviction of 7.2, every node left only holds 7.4.

	tree := newWPTree()
	wpInsert(t, tree, wpTag1, wpOpen(wpAt(1), "/data/redis/dump.rdb", unix.O_RDONLY, wpEntrypoint, wpRedis))
	wpInsert(t, tree, wpTag2, wpOpen(wpAt(2), "/data/redis/dump.rdb", unix.O_RDONLY, wpEntrypoint, wpRedis))
	wpInsert(t, tree, wpTag1, wpOpen(wpAt(3), "/data/redis/v1-only", unix.O_RDONLY, wpEntrypoint, wpRedis))
	wpInsert(t, tree, wpTag1, wpMount(wpAt(1), "/v1-only", "/", "ext4", 0, wpEntrypoint))
	wpInsert(t, tree, wpTag2, wpMount(wpAt(1), "/data", "/", "ext4", 0, wpEntrypoint))

	tree.EvictImageTag(wpTag1)
	redis := wpFindProcess(tree.ProcessNodes, wpRedis.FileEvent.PathnameStr)
	require.NotNil(t, redis)
	assert.Nil(t, wpFile(redis, "/data/redis/v1-only"))
	assert.NotNil(t, wpFile(redis, "/data/redis/dump.rdb"))
	require.Len(t, tree.Mounts, 1)
	assert.Equal(t, "/data", tree.Mounts[0].MountPoint)
	for _, edge := range wpEdges(tree) {
		assert.Equal(t, []string{wpTag2}, wpTags(tree, edge.child), edge.label)
	}
	assert.Equal(t, uint64(0), tree.GetImageTagID(wpTag1))
}

// A process that execs back into the binary of its parent, through a wrapper (sh -> env -> sh), gets the exec chain
// below it: the parent is not matched among its own siblings, so the tree never rebases a node below itself.
func TestWorkloadProfile_ExecBackIntoParentBinary(t *testing.T) {
	// The second /bin/sh is an exec of /usr/bin/env, itself an exec of the first /bin/sh:
	//
	//	* /bin/foo                7.2
	//	└─ * /bin/sh              7.2
	//	   └─ * /usr/bin/env      7.2   exec
	//	      └─ * /bin/sh        7.2   exec

	tree := newWPTree()
	foo := newCookieTestEntry(10, "/bin/foo", newCookieTestShim())
	sh := newCookieTestEntry(20, "/bin/sh", foo)
	_, _, err := tree.CreateProcessNode(sh, wpTag1, Runtime, false, nil)
	require.NoError(t, err)
	env := newCookieTestEntry(21, "/usr/bin/env", sh)
	env.IsExecExec = true
	again := newCookieTestEntry(22, "/bin/sh", env)
	again.IsExecExec = true
	_, _, err = tree.CreateProcessNode(again, wpTag1, Runtime, false, nil)
	require.NoError(t, err)

	require.Len(t, tree.ProcessNodes, 1)
	var chain []string
	for node := tree.ProcessNodes[0]; node != nil; {
		require.Less(t, len(chain), 10, "the tree should have no cycle")
		chain = append(chain, node.Process.FileEvent.PathnameStr)
		if len(node.Children) == 0 {
			break
		}
		require.Len(t, node.Children, 1)
		require.Same(t, node, node.Children[0].Parent, "the parent of %s", node.Children[0].Process.FileEvent.PathnameStr)
		node = node.Children[0]
	}
	assert.Equal(t, []string{"/bin/foo", "/bin/sh", "/usr/bin/env", "/bin/sh"}, chain)
	requireWPTagInvariant(t, tree)
	tree.SyncLastSeen()
	requireWPInvariants(t, tree)
}

// The node excluded from a search among siblings is skipped together with its exec children, which the caller already
// searched as the children of that node.
func TestWorkloadProfile_FindInTreeSkipsExcludedExecChildren(t *testing.T) {
	//	* /bin/sh              excluded
	//	└─ * /usr/bin/env      exec, matches the entry
	tree := newWPTree()
	shEntry := newCookieTestEntry(20, "/bin/sh", newCookieTestShim())
	sh := NewProcessNode(shEntry, Runtime, nil)
	envEntry := newCookieTestEntry(21, "/usr/bin/env", shEntry)
	envEntry.IsExecExec = true
	env := NewProcessNode(envEntry, Runtime, nil)
	sh.AppendChild(env)

	lookup := newCookieTestEntry(22, "/usr/bin/env", shEntry)
	lookup.IsExecExec = true
	found, index := tree.findProcessCacheEntryInTree([]*ProcessNode{sh}, lookup, sh)
	assert.Nil(t, found, "the exec children of the excluded node should be skipped")
	assert.Equal(t, -1, index)

	found, index = tree.findProcessCacheEntryInTree([]*ProcessNode{sh}, lookup, nil)
	assert.Same(t, env, found, "without exclusion, the exec child should be found")
	assert.Equal(t, 0, index)
}

// Rebasing a node below itself keeps the tree as it is, even when the branch to insert starts with a match of that node.
func TestWorkloadProfile_RebaseBelowItselfKeepsTree(t *testing.T) {
	//	* /bin/foo
	//	└─ * /bin/sh           rebased below itself, with the branch /bin/sh -> /usr/bin/env
	tree := newWPTree()
	foo := newCookieTestEntry(10, "/bin/foo", newCookieTestShim())
	shEntry := newCookieTestEntry(20, "/bin/sh", foo)
	_, _, err := tree.CreateProcessNode(shEntry, wpTag1, Runtime, false, nil)
	require.NoError(t, err)
	require.Len(t, tree.ProcessNodes, 1)
	fooNode := tree.ProcessNodes[0]
	require.Len(t, fooNode.Children, 1)
	sh := fooNode.Children[0]
	processNodes := tree.Stats.ProcessNodes

	envEntry := newCookieTestEntry(21, "/usr/bin/env", shEntry)
	envEntry.IsExecExec = true
	branch := []*model.ProcessCacheEntry{envEntry, newCookieTestEntry(22, "/bin/sh", foo)}
	got := tree.rebaseTree(fooNode, 0, sh, branch, 0, time.Time{}, Runtime, nil)

	assert.Same(t, sh, got)
	assert.Empty(t, sh.Children, "no branch should be inserted below the node")
	assert.Equal(t, processNodes, tree.Stats.ProcessNodes)
	assert.Same(t, sh, fooNode.Children[0])
}

// When the top of the branch of a rebase matches the process to rebase, the two are merged: the process is moved,
// and the rest of the branch is inserted on top of it. That part of the branch is seen for the image tag of the
// event, at its time, as the rest of the branch: its ancestors get the image tag right away, and its time once the
// tree is synced.
//
//	before                               after
//	* /bin/foo                           * /bin/foo
//	├─ * /bin/a          7.2      →      └─ * /bin/a                7.2 7.4[at]
//	└─ * /bin/b          7.4                └─ * /bin/b             7.4[at]   merged with the top of the branch
//	   └─ * /bin/t       7.4                   └─ * /bin/t          7.4[at]
func TestWorkloadProfile_RebaseMergeSeesTheBranch(t *testing.T) {
	tree := newWPTree()
	foo := newCookieTestEntry(10, "/bin/foo", newCookieTestShim())
	_, _, err := tree.CreateProcessNode(newCookieTestEntry(11, "/bin/a", foo), wpTag1, Runtime, false, nil)
	require.NoError(t, err)
	b := newCookieTestEntry(12, "/bin/b", foo)
	execed := newCookieTestEntry(12, "/bin/t", b)
	execed.IsExecExec = true
	_, _, err = tree.CreateProcessNode(execed, wpTag2, Runtime, false, nil)
	require.NoError(t, err)
	require.Len(t, tree.ProcessNodes, 1)
	fooNode := tree.ProcessNodes[0]
	require.Len(t, fooNode.Children, 2)
	aNode, bNode := fooNode.Children[0], fooNode.Children[1]
	require.Equal(t, "/bin/b", bNode.Process.FileEvent.PathnameStr)

	// later than the insertions above, which are seen now
	at := time.Now().Add(time.Hour)
	branch := []*model.ProcessCacheEntry{execed, newCookieTestEntry(13, "/bin/b", nil)}
	tree.rebaseTree(fooNode, 1, aNode, branch, tree.GetImageTagID(wpTag2), at, Runtime, nil)

	require.Len(t, aNode.Children, 1)
	require.Same(t, bNode, aNode.Children[0], "/bin/b is merged with the top of the branch")
	require.Len(t, bNode.Children, 1)
	tNode := bNode.Children[0]
	_, lastSeen := wpSeen(t, tree, &tNode.NodeBase, wpTag2)
	assert.Equal(t, at.UnixNano(), lastSeen, "/bin/t is seen for 7.4 at the time of the event")
	requireWPTagInvariant(t, tree)

	// its ancestors follow once the tree is synced
	tree.SyncLastSeen()
	for label, node := range map[string]*NodeBase{"/bin/b": &bNode.NodeBase, "/bin/a": &aNode.NodeBase} {
		_, lastSeen := wpSeen(t, tree, node, wpTag2)
		assert.Equal(t, at.UnixNano(), lastSeen, "%s is seen for 7.4 at the time of the event once synced", label)
	}
}

// A rebase inserts the processes of an exec chain above a process of the profile, or moves a process below another
// one: the rebased process keeps its image tags, and its new ancestors get them too.
func TestWorkloadProfile_RebaseKeepsTagInvariant(t *testing.T) {
	// processes-inserted-above: /bin/baz, seen under 7.4, turns out to be executed by /bin/bar under 7.2:
	//
	//	* /bin/foo                      * /bin/foo                7.2 7.4
	//	└─ * /bin/baz      7.4    →     └─ * /bin/bar             7.2 7.4   inserted above
	//	                                   └─ * /bin/baz          7.2 7.4
	//
	// process-moved-below: /bin/baz, seen under 7.4, turns out to be a child of /bin/bar under 7.2:
	//
	//	* /bin/foo                      * /bin/foo                7.2 7.4
	//	├─ * /bin/bar      7.2    →     └─ * /bin/bar             7.2 7.4   the new parent
	//	└─ * /bin/baz      7.4             └─ * /bin/baz          7.2 7.4
	//	   └─ * /bin/qux                      └─ * /bin/qux

	t.Run("processes-inserted-above", func(t *testing.T) {
		tree := newWPTree()
		parent := newCookieTestEntry(10, "/bin/foo", newCookieTestShim())
		_, _, err := tree.CreateProcessNode(newCookieTestEntry(12, "/bin/baz", parent), wpTag2, Runtime, false, nil)
		require.NoError(t, err)

		// /bin/baz turns out to be executed by /bin/bar, seen under the other tag: /bin/bar is inserted above it
		execed := newCookieTestEntry(13, "/bin/baz", newCookieTestEntry(11, "/bin/bar", parent))
		execed.IsExecExec = true
		_, _, err = tree.CreateProcessNode(execed, wpTag1, Runtime, false, nil)
		require.NoError(t, err)
		require.Len(t, tree.ProcessNodes, 1)
		require.Len(t, tree.ProcessNodes[0].Children, 1)
		bar := tree.ProcessNodes[0].Children[0]
		require.Equal(t, "/bin/bar", bar.Process.FileEvent.PathnameStr)
		require.Len(t, bar.Children, 1)
		assert.Contains(t, wpTags(tree, &bar.Children[0].NodeBase), wpTag2, "the rebased process keeps its tags")
		assert.ElementsMatch(t, []string{wpTag1, wpTag2}, wpTags(tree, &bar.NodeBase), "the inserted process gets the tags of the rebased one")
		requireWPTagInvariant(t, tree)

		// the eviction of the tag of the rebased process removes it from the whole lineage
		tree.EvictImageTag(wpTag2)
		require.Len(t, tree.ProcessNodes, 1)
		assert.Equal(t, []string{wpTag1}, wpTags(tree, &tree.ProcessNodes[0].NodeBase))
		requireWPTagInvariant(t, tree)
	})

	t.Run("process-moved-below", func(t *testing.T) {
		tree := newWPTree()
		parent := newCookieTestEntry(10, "/bin/foo", newCookieTestShim())
		bar := newCookieTestEntry(11, "/bin/bar", parent)
		_, _, err := tree.CreateProcessNode(bar, wpTag1, Runtime, false, nil)
		require.NoError(t, err)
		execed := newCookieTestEntry(12, "/bin/qux", newCookieTestEntry(12, "/bin/baz", parent))
		execed.IsExecExec = true
		_, _, err = tree.CreateProcessNode(execed, wpTag2, Runtime, false, nil)
		require.NoError(t, err)
		require.Len(t, tree.ProcessNodes[0].Children, 2)
		baz := tree.ProcessNodes[0].Children[1]
		require.Equal(t, "/bin/baz", baz.Process.FileEvent.PathnameStr)

		// /bin/baz turns out to be a child of /bin/bar, seen under the other tag: /bin/baz is moved below /bin/bar
		execed = newCookieTestEntry(14, "/bin/qux", newCookieTestEntry(13, "/bin/baz", bar))
		execed.IsExecExec = true
		_, _, err = tree.CreateProcessNode(execed, wpTag1, Runtime, false, nil)
		require.NoError(t, err)
		require.Len(t, tree.ProcessNodes[0].Children, 1)
		barNode := tree.ProcessNodes[0].Children[0]
		require.Len(t, barNode.Children, 1)
		require.Same(t, baz, barNode.Children[0])
		assert.ElementsMatch(t, []string{wpTag1, wpTag2}, wpTags(tree, &barNode.NodeBase), "the new parent gets the tags of the moved process")
		requireWPTagInvariant(t, tree)
	})
}

// The eviction of an image tag removes it from every node, even a node whose ancestors don't carry it yet, so
// that no node passes it to the next tag that reuses its ID.
func TestWorkloadProfile_EvictImageTagRemovesTagEverywhere(t *testing.T) {
	// Only the file holds 7.4, before any sync:
	//
	//	* docker-entrypoint.sh          7.2
	//	└─ * redis-server               7.2
	//	   └─ / data                    7.2
	//	      └─ / redis                7.2
	//	         └─ / dump.rdb          7.2 7.4      loses 7.4 with the eviction of 7.4

	tree := newWPTree()
	wpInsert(t, tree, wpTag1, wpOpen(wpAt(1), "/data/redis/dump.rdb", unix.O_RDONLY, wpEntrypoint, wpRedis))
	redis := wpFindProcess(tree.ProcessNodes, wpRedis.FileEvent.PathnameStr)
	leaf := wpFile(redis, "/data/redis/dump.rdb")
	tag2ID := tree.GetOrInsertImageTag(wpTag2)
	leaf.AppendImageTagID(tag2ID, wpAt(2))

	tree.EvictImageTag(wpTag2)
	require.Len(t, tree.ProcessNodes, 1)
	assert.False(t, tree.ProcessNodes[0].HasImageTag(tag2ID))
	for _, edge := range wpEdges(tree) {
		assert.False(t, edge.child.HasImageTag(tag2ID), "%s: the evicted tag should be removed", edge.label)
	}
}

// The network flows are children of their process, like the other activities: the sync brings the process up to
// their last seen.
func TestWorkloadProfile_SyncLastSeenIncludesNetworkFlows(t *testing.T) {
	//	* docker-entrypoint.sh          7.2[t1-t1]                → 7.2[t1-t100] 7.4[t200-t200] after the sync
	//	└─ * redis-server               7.2[t1-t1]                → 7.2[t1-t100] 7.4[t200-t200]
	//	   ├─ / data
	//	   │  └─ / redis
	//	   │     └─ / dump.rdb          7.2[t1-t1]
	//	   └─ flow on eth0              7.2[t100-t100] 7.4[t200-t200]

	tree := newWPTree()
	wpInsert(t, tree, wpTag1, wpOpen(wpAt(1), "/data/redis/dump.rdb", unix.O_RDONLY, wpEntrypoint, wpRedis))
	redis := wpFindProcess(tree.ProcessNodes, wpRedis.FileEvent.PathnameStr)
	flow := &FlowNode{}
	flow.AppendImageTagID(tree.GetImageTagID(wpTag1), wpAt(100))
	flow.AppendImageTagID(tree.GetOrInsertImageTag(wpTag2), wpAt(200))
	redis.NetworkDevices = map[model.NetworkDeviceContext]*NetworkDeviceNode{
		{IfName: "eth0"}: {Context: model.NetworkDeviceContext{IfName: "eth0"}, FlowNodes: map[model.FiveTuple]*FlowNode{{}: flow}},
	}

	tree.SyncLastSeen()
	requireWPInvariants(t, tree)
	_, lastSeen := wpSeen(t, tree, &redis.NodeBase, wpTag1)
	assert.Equal(t, wpNs(100), lastSeen)
	_, lastSeen = wpSeen(t, tree, &tree.ProcessNodes[0].NodeBase, wpTag2)
	assert.Equal(t, wpNs(200), lastSeen)
}

// A network flow is a leaf: the tick evicts it once it has no image tag recent enough, even when it had none.
func TestWorkloadProfile_EvictionRemovesOldNetworkFlows(t *testing.T) {
	// With a threshold of 50s at t110:
	//
	//	* docker-entrypoint.sh
	//	└─ * redis-server
	//	   ├─ / data
	//	   │  └─ / redis
	//	   │     └─ / dump.rdb          7.2[t100-t100]
	//	   └─ eth0
	//	      ├─ flow 1                 7.2[t100-t100]   kept
	//	      ├─ flow 2                 7.2[t1-t1]       evicted
	//	      └─ flow 3                 no seen at all   evicted

	tree := newWPTree()
	wpInsert(t, tree, wpTag1, wpOpen(wpAt(100), "/data/redis/dump.rdb", unix.O_RDONLY, wpEntrypoint, wpRedis))
	redis := wpFindProcess(tree.ProcessNodes, wpRedis.FileEvent.PathnameStr)
	tagID := tree.GetImageTagID(wpTag1)
	recent, old := &FlowNode{}, &FlowNode{}
	recent.AppendImageTagID(tagID, wpAt(100))
	old.AppendImageTagID(tagID, wpAt(1))
	device := &NetworkDeviceNode{FlowNodes: map[model.FiveTuple]*FlowNode{
		{L4Protocol: 1}: recent,
		{L4Protocol: 2}: old,
		{L4Protocol: 3}: {},
	}}
	redis.NetworkDevices = map[model.NetworkDeviceContext]*NetworkDeviceNode{{IfName: "eth0"}: device}

	wpEvict(tree, wpAt(110), 50*time.Second)
	require.NotNil(t, wpFindProcess(tree.ProcessNodes, wpRedis.FileEvent.PathnameStr))
	assert.Len(t, device.FlowNodes, 1, "the old flow and the flow without any image tag should be evicted")
	assert.Same(t, recent, device.FlowNodes[model.FiveTuple{L4Protocol: 1}])
}

// The unattributed activity is removed once it has no activity left: its seen elements are cleared, so that the
// references that outlive it, such as the sample cookies, see it as orphaned.
func TestWorkloadProfile_RemovedUnattributedActivityIsOrphaned(t *testing.T) {
	//	* docker-entrypoint.sh          7.2[t100-t100]
	//	└─ * redis-server
	//	   └─ / data
	//	      └─ / redis
	//	         └─ / dump.rdb          7.2[t100-t100]
	//	unattributed activity           7.2 7.4, without any activity
	//
	// Evicting 7.4, or a tick at t110, removes the unattributed activity and clears its seen elements.

	newTree := func() (*ActivityTree, *ProcessNode) {
		tree := newWPTree()
		wpInsert(t, tree, wpTag1, wpOpen(wpAt(100), "/data/redis/dump.rdb", unix.O_RDONLY, wpEntrypoint, wpRedis))
		ua := &ProcessNode{NodeBase: NewNodeBase()}
		ua.AppendImageTagID(tree.GetImageTagID(wpTag1), wpAt(100))
		ua.AppendImageTagID(tree.GetOrInsertImageTag(wpTag2), wpAt(100))
		tree.UnattributedActivity = ua
		return tree, ua
	}

	t.Run("image-tag-eviction", func(t *testing.T) {
		tree, ua := newTree()
		tree.EvictImageTag(wpTag2)
		assert.Nil(t, tree.UnattributedActivity)
		assert.True(t, ua.SeenIsEmpty())
	})

	t.Run("eviction-tick", func(t *testing.T) {
		tree, ua := newTree()
		wpEvict(tree, wpAt(110), 50*time.Second)
		assert.Nil(t, tree.UnattributedActivity)
		assert.True(t, ua.SeenIsEmpty())
	})
}

// --- Example: redis 7.2 then redis 7.4 ---

// The example replays the life of the image redis in two versions, each one running in its own container, tN being
// N seconds after wpT0:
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

// wpExampleEvent is one event of the example, with the image tag of its workload.
type wpExampleEvent struct {
	tag   string
	event *model.Event
}

// wpExampleEvents returns the events of the example: redis 7.2 runs from t0 to t4, redis 7.4 from t5 to t6.
func wpExampleEvents() []wpExampleEvent {
	model.SECLConstants() // the names of the address families of the socket nodes
	server := []model.Process{wpEntrypoint, wpRedis}
	sentinel := []model.Process{wpEntrypoint, wpSentinel}
	return []wpExampleEvent{
		// redis 7.2
		{wpTag1, wpEvent(model.ExecEventType, wpAt(0), wpEntrypoint)},
		{wpTag1, wpMount(wpAt(0), "/data", "/", "ext4", 0, wpEntrypoint)},
		{wpTag1, wpBind(wpAt(1), "0.0.0.0", 6379, 0, server...)},
		{wpTag1, wpCapability(wpAt(1), unix.CAP_NET_BIND_SERVICE, true, server...)},
		{wpTag1, wpSyscalls(wpAt(1), []model.Syscall{model.SysBind}, server...)},
		{wpTag1, wpOpen(wpAt(2), "/data/redis/dump.rdb", unix.O_RDONLY, server...)},
		{wpTag1, wpDNS(wpAt(2), "replica.redis.local", 1, server...)},
		{wpTag1, wpSyscalls(wpAt(2), []model.Syscall{model.SysOpenat, model.SysFstat}, server...)},
		{wpTag1, wpOpen(wpAt(3), "/data/redis/appendonly.aof", unix.O_RDONLY, server...)},
		{wpTag1, wpDNS(wpAt(3), "replica.redis.local", 28, server...)},
		{wpTag1, wpConnect(wpAt(3), "10.0.1.8", 6379, 0, server...)},
		{wpTag1, wpSyscalls(wpAt(3), []model.Syscall{model.SysOpenat, model.SysConnect}, server...)},
		{wpTag1, wpDNS(wpAt(4), "backup.redis.local", 1, server...)},
		{wpTag1, wpConnect(wpAt(4), "10.0.2.4", 6379, -int64(syscall.EINPROGRESS), server...)},
		{wpTag1, wpSyscalls(wpAt(4), []model.Syscall{model.SysWrite, model.SysConnect}, server...)},
		{wpTag1, wpCapability(wpAt(4), unix.CAP_NET_ADMIN, true, server...)},
		{wpTag1, wpOpen(wpAt(4), "/var/log/sentinel.log", unix.O_WRONLY, sentinel...)},
		{wpTag1, wpSyscalls(wpAt(4), []model.Syscall{model.SysOpenat}, sentinel...)},
		// redis 7.4
		{wpTag2, wpMount(wpAt(5), "/data", "/", "ext4", 0, wpEntrypoint)},
		{wpTag2, wpBind(wpAt(5), "0.0.0.0", 26379, 0, sentinel...)},
		{wpTag2, wpCapability(wpAt(5), unix.CAP_NET_BIND_SERVICE, true, sentinel...)},
		{wpTag2, wpSyscalls(wpAt(5), []model.Syscall{model.SysBind}, sentinel...)},
		{wpTag2, wpOpen(wpAt(6), "/var/log/sentinel.log", unix.O_WRONLY, sentinel...)},
		{wpTag2, wpDNS(wpAt(6), "sentinel.redis.local", 1, sentinel...)},
		{wpTag2, wpConnect(wpAt(6), "10.0.1.8", 6379, 0, sentinel...)},
		{wpTag2, wpSyscalls(wpAt(6), []model.Syscall{model.SysOpenat, model.SysWrite, model.SysConnect}, sentinel...)},
	}
}

var wpCapabilityNames = map[uint64]string{
	unix.CAP_NET_BIND_SERVICE: "CAP_NET_BIND_SERVICE",
	unix.CAP_NET_ADMIN:        "CAP_NET_ADMIN",
}

var wpDNSTypeNames = map[uint16]string{1: "A", 28: "AAAA"}

// wpSeenLabel renders the seen entries of a node: tag[first seen-last seen].
func wpSeenLabel(tree *ActivityTree, node *NodeBase) string {
	var entries []string
	node.EachSeen(func(id uint64, firstSeen, lastSeen int64) {
		entries = append(entries, fmt.Sprintf("%s[t%d-t%d]", tree.GetTagFromID(id), (firstSeen-wpT0.UnixNano())/int64(time.Second), (lastSeen-wpT0.UnixNano())/int64(time.Second)))
	})
	sort.Strings(entries)
	return strings.Join(entries, " ")
}

// wpRenderBlock is a node of the rendering, with the lines of its subtree.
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

func wpRenderFile(tree *ActivityTree, fn *FileNode) wpRenderBlock {
	block := wpRenderBlock{line: "/ " + fn.Name + " " + wpSeenLabel(tree, &fn.NodeBase)}
	for _, child := range fn.Children {
		block.children = append(block.children, wpRenderFile(tree, child))
	}
	block.children = sortedWPBlocks(block.children)
	return block
}

func wpRenderProcess(tree *ActivityTree, pn *ProcessNode) wpRenderBlock {
	block := wpRenderBlock{line: "* " + pn.Process.FileEvent.BasenameStr + " " + wpSeenLabel(tree, &pn.NodeBase)}
	var processes, files, dns, sockets, syscalls, capabilities []wpRenderBlock
	for _, child := range pn.Children {
		processes = append(processes, wpRenderProcess(tree, child))
	}
	for _, fn := range pn.Files {
		files = append(files, wpRenderFile(tree, fn))
	}
	for name, dnsNode := range pn.DNSNames {
		dnsBlock := wpRenderBlock{line: "? " + name + " " + wpSeenLabel(tree, wpDNSSeen(dnsNode))}
		for i := range dnsNode.Requests {
			dnsBlock.children = append(dnsBlock.children, wpRenderBlock{line: wpDNSRequestLine(tree, dnsNode, i)})
		}
		dnsBlock.children = sortedWPBlocks(dnsBlock.children)
		dns = append(dns, dnsBlock)
	}
	for _, sock := range pn.Sockets {
		sockBlock := wpRenderBlock{line: "& " + sock.Family + " " + wpSeenLabel(tree, wpSocketSeen(sock))}
		var binds, connects []wpRenderBlock
		for _, bind := range sock.Bind {
			binds = append(binds, wpRenderBlock{line: fmt.Sprintf("> %s:%d %s", bind.IP, bind.Port, wpSeenLabel(tree, &bind.NodeBase))})
		}
		for _, connect := range sock.Connect {
			connects = append(connects, wpRenderBlock{line: fmt.Sprintf("< %s:%d %s", connect.IP, connect.Port, wpSeenLabel(tree, &connect.NodeBase))})
		}
		sockBlock.children = append(sortedWPBlocks(binds), sortedWPBlocks(connects)...)
		sockets = append(sockets, sockBlock)
	}
	for _, sc := range pn.Syscalls {
		name := strings.ToLower(strings.TrimPrefix(model.Syscall(sc.Syscall).String(), "Sys"))
		syscalls = append(syscalls, wpRenderBlock{line: "# " + name + " " + wpSeenLabel(tree, &sc.NodeBase)})
	}
	for _, capability := range pn.Capabilities {
		name, ok := wpCapabilityNames[capability.Capability]
		if !ok {
			name = fmt.Sprintf("cap %d", capability.Capability)
		}
		capabilities = append(capabilities, wpRenderBlock{line: "^ " + name + " " + wpSeenLabel(tree, &capability.NodeBase)})
	}
	for _, group := range [][]wpRenderBlock{processes, files, dns, sockets, syscalls, capabilities} {
		block.children = append(block.children, sortedWPBlocks(group)...)
	}
	return block
}

// wpRender draws the tree: one line per node, below its parent, with the seen entries of each image tag.
func wpRender(tree *ActivityTree) string {
	var sb strings.Builder
	var roots []wpRenderBlock
	for _, root := range tree.ProcessNodes {
		roots = append(roots, wpRenderProcess(tree, root))
	}
	for _, block := range sortedWPBlocks(roots) {
		block.write(&sb, 0)
	}
	var mounts []wpRenderBlock
	for _, mount := range tree.Mounts {
		mounts = append(mounts, wpRenderBlock{line: "~ " + mount.MountPoint + " " + wpSeenLabel(tree, &mount.NodeBase)})
	}
	for _, block := range sortedWPBlocks(mounts) {
		block.write(&sb, 0)
	}
	return sb.String()
}

// The events of redis 7.2 then redis 7.4 build one security profile for the image redis, shared by both image tags:
// every node holds one seen entry per image tag it was seen with, and the invariants hold. redis-server only ran in
// 7.2, and the nodes below redis-sentinel hold 7.2, 7.4 or both.
func TestWorkloadProfile_ExampleSecurityProfile(t *testing.T) {
	tree := newWPTree()
	for _, e := range wpExampleEvents() {
		wpInsert(t, tree, e.tag, e.event)
	}
	tree.SyncLastSeen() // the tree as the eviction tick and the dumps see it

	expected := `* docker-entrypoint.sh 7.2[t0-t4] 7.4[t5-t6]
  * redis-sentinel 7.2[t4-t4] 7.4[t5-t6]
    / var 7.2[t4-t4] 7.4[t6-t6]
      / log 7.2[t4-t4] 7.4[t6-t6]
        / sentinel.log 7.2[t4-t4] 7.4[t6-t6]
    ? sentinel.redis.local 7.4[t6-t6]
      A 7.4[t6-t6]
    & AF_INET 7.4[t5-t6]
      > 0.0.0.0:26379 7.4[t5-t5]
      < 10.0.1.8:6379 7.4[t6-t6]
    # bind 7.4[t5-t5]
    # connect 7.4[t6-t6]
    # openat 7.2[t4-t4] 7.4[t6-t6]
    # write 7.4[t6-t6]
    ^ CAP_NET_BIND_SERVICE 7.4[t5-t5]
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
~ /data 7.2[t0-t0] 7.4[t5-t5]
`
	assert.Equal(t, expected, wpRender(tree))
	requireWPInvariants(t, tree)
}

// Evicting the image tag 7.4 from the security profile of the example leaves the profile redis x 7.2: the nodes only
// 7.4 saw are removed (sentinel.redis.local, the bind on 26379, the connect of redis-sentinel...), and the others
// keep their 7.2 seen entry only.
func TestWorkloadProfile_ExampleProfile(t *testing.T) {
	tree := newWPTree()
	for _, e := range wpExampleEvents() {
		wpInsert(t, tree, e.tag, e.event)
	}
	tree.SyncLastSeen()
	tree.EvictImageTag(wpTag2)

	expected := `* docker-entrypoint.sh 7.2[t0-t4]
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
`
	assert.Equal(t, expected, wpRender(tree))
	requireWPInvariants(t, tree)
}

// wpDNSRequestLine renders the i-th request of a DNS node, keyed by its type, with its seen entries.
func wpDNSRequestLine(tree *ActivityTree, dns *DNSNode, i int) string {
	request := dns.Requests[i]
	return wpDNSTypeNames[request.Question.Type] + " " + wpSeenLabel(tree, &request.NodeBase)
}

func TestWorkloadProfile_LineageRejectionResolvesNoField(t *testing.T) {
	// The tree is empty and the missing processes aren't inserted: the connect of /usr/bin/proc is rejected by its
	// lineage, before any field of the event is resolved.
	//
	//	(empty tree)
	//	└─ (* /usr/bin/proc     not in the tree, its connect is rejected)
	//	   └─ (& AF_INET > 10.0.0.1:443)

	tree := newWPTree()
	event := wpConnect(wpAt(0), "10.0.0.1", 443, 0, wpProc("/usr/bin/proc"))
	fake, ok := event.FieldHandlers.(*model.FakeFieldHandlers)
	require.True(t, ok)
	handlers := &wpCountingHandlers{FakeFieldHandlers: fake}
	event.FieldHandlers = handlers

	_, node, _, err := tree.Insert(event, false /* insertMissingProcesses */, "7.2", Runtime, nil)
	require.NoError(t, err)
	assert.Nil(t, node, "the connect shouldn't be inserted")
	assert.Empty(t, tree.ProcessNodes, "the tree should stay empty")
	assert.Zero(t, handlers.paths, "an event rejected by its lineage shouldn't resolve its fields")

	// once its process is in the tree, the event is inserted with its fields resolved
	_, node, _, err = tree.Insert(event, true /* insertMissingProcesses */, "7.2", Runtime, nil)
	require.NoError(t, err)
	assert.NotNil(t, node, "the connect should be inserted")
	assert.NotZero(t, handlers.paths, "an inserted event should resolve its fields")
}

// wpCountingHandlers counts the file paths resolved for an event.
type wpCountingHandlers struct {
	*model.FakeFieldHandlers
	paths int
}

func (h *wpCountingHandlers) ResolveFilePath(ev *model.Event, e *model.FileEvent) string {
	h.paths++
	return h.FakeFieldHandlers.ResolveFilePath(ev, e)
}

func TestWorkloadProfile_NewForImageTag(t *testing.T) {
	// The activity is new for an image tag when this image tag didn't have it yet, even if another image tag did:
	//
	//	* docker-entrypoint.sh       7.2  7.4
	//	└─ * redis-server            7.2  7.4
	//	   ├─ / data / dump.rdb      7.2  7.4   new for 7.4 once, then known
	//	   ├─ ? replica.redis.local
	//	   │  └─ A                   7.2  7.4   new for 7.4 once, a response included
	//	   ├─ & AF_INET
	//	   │  └─ > 0.0.0.0:6379      7.2  7.4
	//	   ├─ # bind                 7.2  7.4
	//	   └─ ^ CAP_NET_BIND_SERVICE 7.2  7.4
	server := wpProc("/usr/local/bin/redis-server")
	events := []struct {
		name  string
		event func(at time.Time) *model.Event
	}{
		{"exec", func(at time.Time) *model.Event { return wpEvent(model.ExecEventType, at, wpEntrypoint, server) }},
		{"open", func(at time.Time) *model.Event {
			return wpOpen(at, "/data/dump.rdb", unix.O_RDONLY, wpEntrypoint, server)
		}},
		{"dns", func(at time.Time) *model.Event { return wpDNS(at, "replica.redis.local", 1, wpEntrypoint, server) }},
		{"bind", func(at time.Time) *model.Event { return wpBind(at, "0.0.0.0", 6379, 0, wpEntrypoint, server) }},
		{"syscalls", func(at time.Time) *model.Event {
			return wpSyscalls(at, []model.Syscall{model.SysBind}, wpEntrypoint, server)
		}},
		{"capability", func(at time.Time) *model.Event {
			return wpCapability(at, unix.CAP_NET_BIND_SERVICE, true, wpEntrypoint, server)
		}},
	}
	for _, tc := range events {
		t.Run(tc.name, func(t *testing.T) {
			tree := newWPTree()
			wpInsert(t, tree, wpTag1, tc.event(wpAt(1)))
			assert.True(t, tree.NewForImageTag(), "the first insert of the activity is new")
			wpInsert(t, tree, wpTag1, tc.event(wpAt(2)))
			assert.False(t, tree.NewForImageTag(), "7.2 already has the activity")

			inserted, _, _ := wpInsert(t, tree, wpTag2, tc.event(wpAt(3)))
			assert.False(t, inserted, "the tree already has the activity")
			assert.True(t, tree.NewForImageTag(), "7.4 didn't have the activity yet")
			wpInsert(t, tree, wpTag2, tc.event(wpAt(4)))
			assert.False(t, tree.NewForImageTag(), "7.4 now has the activity")

			// the eviction of 7.2 shortens the seen of the nodes without releasing its capacity
			tree.EvictImageTag(wpTag1)
			wpInsert(t, tree, wpTag3, tc.event(wpAt(5)))
			assert.True(t, tree.NewForImageTag(), "7.6 didn't have the activity yet, after the eviction of 7.2")
			wpInsert(t, tree, wpTag3, tc.event(wpAt(6)))
			assert.False(t, tree.NewForImageTag(), "7.6 now has the activity")
			tree.SyncLastSeen()
			requireWPInvariants(t, tree)
		})
	}

	t.Run("dns response", func(t *testing.T) {
		tree := newWPTree()
		withResponse := func(at time.Time) *model.Event {
			event := wpDNS(at, "replica.redis.local", 1, wpEntrypoint, server)
			event.DNS.Response = &model.DNSResponse{}
			return event
		}
		wpInsert(t, tree, wpTag1, withResponse(wpAt(1)))
		wpInsert(t, tree, wpTag2, withResponse(wpAt(2)))
		assert.True(t, tree.NewForImageTag(), "7.4 didn't have the request yet")
		wpInsert(t, tree, wpTag2, withResponse(wpAt(3)))
		assert.False(t, tree.NewForImageTag())
	})

	t.Run("a parent that gets the tag doesn't make a known activity new", func(t *testing.T) {
		// a profile decoded from a version that didn't tag the directories: the file has 7.2, its directory doesn't
		tree := newWPTree()
		_, pn, _ := wpInsert(t, tree, wpTag1, wpOpen(wpAt(1), "/data/dump.rdb", unix.O_RDONLY, wpEntrypoint, server))
		require.NotNil(t, pn)
		data := wpFile(pn, "/data")
		require.NotNil(t, data)
		data.EvictImageTag(tree.GetImageTagID(wpTag1))
		require.False(t, data.HasImageTag(tree.GetImageTagID(wpTag1)))

		wpInsert(t, tree, wpTag1, wpOpen(wpAt(2), "/data/dump.rdb", unix.O_RDONLY, wpEntrypoint, server))
		assert.True(t, data.HasImageTag(tree.GetImageTagID(wpTag1)), "the insertion gives the tag back to the directory")
		assert.False(t, tree.NewForImageTag(), "the file already had 7.2")
	})

	t.Run("a rejected event is not new", func(t *testing.T) {
		tree := newWPTree()
		event := wpOpen(wpAt(1), "/data/dump.rdb", unix.O_RDONLY, wpEntrypoint, server)
		resolutionErr := &path.ErrPathResolution{Err: errors.New("dentry not found")}
		event.Open.File.PathResolutionError = resolutionErr
		event.Error = resolutionErr
		_, _, _, err := tree.Insert(event, true, wpTag1, Runtime, nil)
		require.Error(t, err)
		assert.False(t, tree.NewForImageTag())
	})
}

// The dump of an image tag holds a DNS node only with requests of the image tag: the DNS node only groups its
// requests.
func TestWorkloadProfile_DumpSkipsDNSNodeWithoutRequestOfItsTag(t *testing.T) {
	//	* docker-entrypoint.sh                7.2 7.4
	//	└─ * redis-server                     7.2 7.4
	//	   ├─ ? replica.redis.local                      in the dump of 7.2 only
	//	   │  └─ A                            7.2
	//	   └─ / data
	//	      └─ / redis
	//	         └─ / dump.rdb                7.4

	tree := newWPTree()
	wpInsert(t, tree, wpTag1, wpDNS(wpAt(1), "replica.redis.local", 1, wpEntrypoint, wpRedis))
	wpInsert(t, tree, wpTag2, wpOpen(wpAt(2), "/data/redis/dump.rdb", unix.O_RDONLY, wpEntrypoint, wpRedis))
	redis := wpFindProcess(tree.ProcessNodes, wpRedis.FileEvent.PathnameStr)
	require.Len(t, redis.DNSNames, 1)

	var dnsNodes int
	var walk func(nodes []*adproto.ProcessActivityNode)
	walk = func(nodes []*adproto.ProcessActivityNode) {
		for _, node := range nodes {
			dnsNodes += len(node.GetDnsNames())
			walk(node.GetChildren())
		}
	}
	walk(ToProtoForImageTag(tree, wpTag2))
	assert.Zero(t, dnsNodes, "the dump of %s should hold no DNS node", wpTag2)
	walk(ToProtoForImageTag(tree, wpTag1))
	assert.Equal(t, 1, dnsNodes, "the dump of %s should hold its DNS node", wpTag1)
}

// A network device without any flow of the image tag carries no activity of it: it is left out of the dump of the tag,
// as a socket without bind or connect.
func TestWorkloadProfile_DumpSkipsNetworkDeviceWithoutFlow(t *testing.T) {
	//	* docker-entrypoint.sh                7.2
	//	└─ * redis-server                     7.2
	//	   ├─ network device eth0             no flow: in no dump
	//	   └─ / data
	//	      └─ / redis
	//	         └─ / dump.rdb                7.2

	tree := newWPTree()
	wpInsert(t, tree, wpTag1, wpOpen(wpAt(1), "/data/redis/dump.rdb", unix.O_RDONLY, wpEntrypoint, wpRedis))
	redis := wpFindProcess(tree.ProcessNodes, wpRedis.FileEvent.PathnameStr)
	device := model.NetworkDeviceContext{IfIndex: 2, IfName: "eth0"}
	redis.NetworkDevices = map[model.NetworkDeviceContext]*NetworkDeviceNode{device: {Context: device}}

	var devices int
	var walk func(nodes []*adproto.ProcessActivityNode)
	walk = func(nodes []*adproto.ProcessActivityNode) {
		for _, node := range nodes {
			devices += len(node.GetNetworkDevices())
			walk(node.GetChildren())
		}
	}
	walk(ToProtoForImageTag(tree, wpTag1))
	assert.Zero(t, devices, "the dump of %s should hold no network device without flow", wpTag1)
}

// The encoding of the whole tree keeps every node, even one without any seen element, as in an activity dump that
// doesn't track image tags. Only the encoding of an image tag drops the nodes that don't hold it.
//
//	tree
//	└─ * /bin/app             no seen element
//	   └─ / etc / hosts       no seen element
func TestWorkloadProfile_WholeTreeEncodingKeepsNodesWithoutSeen(t *testing.T) {
	tree := NewActivityTree(activityTreeInsertTestValidator{}, nil, "security_profile")
	file := &FileNode{NodeBase: NewNodeBase(), Name: "hosts"}
	dir := &FileNode{NodeBase: NewNodeBase(), Name: "etc", Children: map[string]*FileNode{"hosts": file}}
	pn := &ProcessNode{NodeBase: NewNodeBase(), Files: map[string]*FileNode{"etc": dir}}
	pn.Process.FileEvent.PathnameStr = "/bin/app"
	tree.ProcessNodes = append(tree.ProcessNodes, pn)
	tree.GetOrInsertImageTag("v1")

	whole := ToProto(tree)
	require.Len(t, whole, 1, "the process is kept")
	require.Len(t, whole[0].GetFiles(), 1, "its files are kept")
	assert.Empty(t, ToProtoForImageTag(tree, "v1"), "the encoding of v1 drops the nodes that don't hold v1")
}

// A path-pattern merge changes the node that absorbs another one, its flags, rules and seen elements included: the
// image tags of both nodes are edited, so that both are sent again.
//
//	/ log-<num>    v1      absorbs
//	/ log-2        v2      absorbed
func TestWorkloadProfile_MergeEditsTheAbsorbingNode(t *testing.T) {
	now := time.Now()
	broad := &FileNode{NodeBase: NewNodeBase(), Name: "log-<num>", IsPattern: true, Open: &OpenNode{Flags: 1}}
	broad.AppendImageTagID(1, now)
	narrow := &FileNode{NodeBase: NewNodeBase(), Name: "log-2", Open: &OpenNode{Flags: 2}}
	narrow.AppendImageTagID(2, now)
	stats := NewActivityTreeNodeStats()

	broad.mergeInto(narrow, stats)

	assert.Equal(t, map[uint64]struct{}{1: {}, 2: {}}, stats.TakeEditedImageTagIDs(), "v1 holds a changed node, v2 a moved one")
}
