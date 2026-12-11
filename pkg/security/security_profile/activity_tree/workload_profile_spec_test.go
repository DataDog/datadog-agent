// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

// Package activitytree holds activitytree related files
package activitytree

// This file holds the unit tests of the workload profile contract, the "Workload Profiles"
// specification: the keys of every node, how an insertion creates and refreshes a chain of
// nodes, how the eviction tick removes nodes per image tag, the invariants of the tree, and
// how the observations of several image tags share one tree. Each test names the property of
// the specification it guarantees.

import (
	"fmt"
	"hash/fnv"
	"net"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
)

const (
	specTag1 = "7.2"
	specTag2 = "7.4"
)

// specT0 is the origin of the timestamps of the tests: specAt(n) is n seconds after it.
var specT0 = time.Date(2026, time.December, 1, 0, 0, 0, 0, time.UTC)

func specAt(seconds int) time.Time {
	return specT0.Add(time.Duration(seconds) * time.Second)
}

func specNs(seconds int) int64 {
	return specAt(seconds).UnixNano()
}

// specInode derives a stable inode from a path, so that two processes of the same binary share it.
func specInode(path string) uint64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(path))
	return h.Sum64()%1_000_000 + 2
}

// specProc returns a process of the workload of the tests, executing path with the provided argv.
func specProc(path string, argv ...string) model.Process {
	p := model.Process{
		ContainerContext: model.ContainerContext{ContainerID: "123"},
		FileEvent: model.FileEvent{
			PathnameStr: path,
			BasenameStr: filepath.Base(path),
			FileFields:  model.FileFields{PathKey: model.PathKey{Inode: specInode(path), MountID: 1}},
		},
	}
	if len(argv) > 0 {
		p.Argv0 = argv[0]
		p.Argv = argv[1:]
	}
	return p
}

// specTree is an activity tree shared by the image tags of one image, with the path reducer and
// the path patterns of the security profiles.
func newSpecTree() *ActivityTree {
	tree := NewActivityTree(activityTreeInsertTestValidator{}, NewPathsReducer(), "security_profile")
	tree.Stats.SetPathPatternConfig(DefaultPathPatternConfig())
	return tree
}

// specEvent returns an event of the provided type, at the provided time, of the last process of the
// lineage. The lineage goes from the root of the workload to the process of the event.
func specEvent(eventType model.EventType, at time.Time, lineage ...model.Process) *model.Event {
	event := newExecTestEventWithAncestors(lineage)
	event.Type = uint32(eventType)
	event.Timestamp = at
	event.ProcessCacheEntry.Process.ExecTime = at
	for ancestor := event.ProcessCacheEntry.Ancestor; ancestor != nil; ancestor = ancestor.Ancestor {
		if ancestor.Process.ExecTime.IsZero() {
			ancestor.Process.ExecTime = at
		}
	}
	return event
}

func specOpen(at time.Time, path string, flags uint32, lineage ...model.Process) *model.Event {
	event := specEvent(model.FileOpenEventType, at, lineage...)
	event.Open.File = model.FileEvent{IsPathnameStrResolved: true, PathnameStr: path, BasenameStr: filepath.Base(path)}
	event.Open.Flags = flags
	return event
}

func specDNS(at time.Time, qname string, qtype uint16, lineage ...model.Process) *model.Event {
	event := specEvent(model.DNSEventType, at, lineage...)
	event.DNS.Question = model.DNSQuestion{Name: qname, Type: qtype, Class: 1, Size: 32, Count: 1}
	return event
}

func specAddr(ip string, port uint16) model.IPPortContext {
	parsed := net.ParseIP(ip)
	if v4 := parsed.To4(); v4 != nil {
		return model.IPPortContext{IPNet: net.IPNet{IP: v4, Mask: net.CIDRMask(32, 32)}, Port: port}
	}
	return model.IPPortContext{IPNet: net.IPNet{IP: parsed, Mask: net.CIDRMask(128, 128)}, Port: port}
}

func specBind(at time.Time, ip string, port uint16, retval int64, lineage ...model.Process) *model.Event {
	event := specEvent(model.BindEventType, at, lineage...)
	event.Bind.AddrFamily = unix.AF_INET
	event.Bind.Addr = specAddr(ip, port)
	event.Bind.Protocol = unix.IPPROTO_TCP
	event.Bind.SyscallEvent.Retval = retval
	return event
}

func specConnect(at time.Time, ip string, port uint16, retval int64, lineage ...model.Process) *model.Event {
	event := specEvent(model.ConnectEventType, at, lineage...)
	event.Connect.AddrFamily = unix.AF_INET
	event.Connect.Addr = specAddr(ip, port)
	event.Connect.Protocol = unix.IPPROTO_TCP
	event.Connect.SyscallEvent.Retval = retval
	return event
}

func specSyscalls(at time.Time, syscalls []model.Syscall, lineage ...model.Process) *model.Event {
	event := specEvent(model.SyscallsEventType, at, lineage...)
	event.Syscalls.Syscalls = syscalls
	return event
}

func specCapability(at time.Time, capability uint64, used bool, lineage ...model.Process) *model.Event {
	event := specEvent(model.CapabilitiesEventType, at, lineage...)
	event.CapabilitiesUsage.Attempted = 1 << capability
	if used {
		event.CapabilitiesUsage.Used = 1 << capability
	}
	return event
}

func specMount(at time.Time, mountPoint, root, fsType string, flags uint32, lineage ...model.Process) *model.Event {
	event := specEvent(model.FileMountEventType, at, lineage...)
	event.Mount.Mount.Path = mountPoint
	event.Mount.Mount.RootStr = root
	event.Mount.Mount.FSType = fsType
	event.Mount.Mount.MountFlags = flags
	return event
}

func specInsert(t *testing.T, tree *ActivityTree, tag string, event *model.Event) (bool, *ProcessNode, []*NodeBase) {
	t.Helper()
	inserted, node, nodes, err := tree.Insert(event, true, tag, Runtime, nil)
	require.NoError(t, err)
	return inserted, node, nodes
}

// specSeen returns the first and last seen of the tag on the node, in nanoseconds.
func specSeen(t *testing.T, tree *ActivityTree, node *NodeBase, tag string) (int64, int64) {
	t.Helper()
	firstSeen, lastSeen, ok := node.GetSeenTimes(tree.GetImageTagID(tag))
	require.True(t, ok, "the node should carry the image tag %s", tag)
	return firstSeen, lastSeen
}

func specTags(tree *ActivityTree, node *NodeBase) []string {
	var tags []string
	node.EachSeen(func(id uint64, _, _ int64) {
		tags = append(tags, tree.GetTagFromID(id))
	})
	return tags
}

// specEdge is a parent to child link of the tree, as the specification draws it.
type specEdge struct {
	parent, child *NodeBase
	label         string
}

// specEdges returns every parent to child link of the tree, down to the leaves.
func specEdges(tree *ActivityTree) []specEdge {
	var edges []specEdge
	var walkFile func(parent *NodeBase, label string, fn *FileNode)
	walkFile = func(parent *NodeBase, label string, fn *FileNode) {
		label += "/" + fn.Name
		edges = append(edges, specEdge{parent: parent, child: &fn.NodeBase, label: label})
		for _, child := range fn.Children {
			walkFile(&fn.NodeBase, label, child)
		}
	}
	var walkProcess func(pn *ProcessNode)
	walkProcess = func(pn *ProcessNode) {
		label := pn.Process.FileEvent.PathnameStr
		for _, child := range pn.Children {
			edges = append(edges, specEdge{parent: &pn.NodeBase, child: &child.NodeBase, label: label + " > " + child.Process.FileEvent.PathnameStr})
			walkProcess(child)
		}
		for _, fn := range pn.Files {
			walkFile(&pn.NodeBase, label+" file ", fn)
		}
		for name, dns := range pn.DNSNames {
			edges = append(edges, specEdge{parent: &pn.NodeBase, child: &dns.NodeBase, label: label + " dns " + name})
			for _, request := range dns.Requests {
				edges = append(edges, specEdge{parent: &dns.NodeBase, child: &request.NodeBase, label: fmt.Sprintf("%s dns %s request %d", label, name, request.Question.Type)})
			}
		}
		for _, sock := range pn.Sockets {
			edges = append(edges, specEdge{parent: &pn.NodeBase, child: &sock.NodeBase, label: label + " socket " + sock.Family})
			for _, bind := range sock.Bind {
				edges = append(edges, specEdge{parent: &sock.NodeBase, child: &bind.NodeBase, label: fmt.Sprintf("%s bind %s:%d", label, bind.IP, bind.Port)})
			}
			for _, connect := range sock.Connect {
				edges = append(edges, specEdge{parent: &sock.NodeBase, child: &connect.NodeBase, label: fmt.Sprintf("%s connect %s:%d", label, connect.IP, connect.Port)})
			}
		}
		for nr, sc := range pn.Syscalls {
			edges = append(edges, specEdge{parent: &pn.NodeBase, child: &sc.NodeBase, label: fmt.Sprintf("%s syscall %d", label, nr)})
		}
		for _, capability := range pn.Capabilities {
			edges = append(edges, specEdge{parent: &pn.NodeBase, child: &capability.NodeBase, label: fmt.Sprintf("%s capability %d", label, capability.Capability)})
		}
	}
	for _, root := range tree.ProcessNodes {
		walkProcess(root)
	}
	return edges
}

// requireSpecInvariants checks the invariants of the tree, for every image tag:
//   - any parent's last seen for a tag is at least as recent as the last seen for that tag of each of its children
//   - any parent's seen list contains at least all the image tags its children have
func requireSpecInvariants(t *testing.T, tree *ActivityTree) {
	t.Helper()
	for _, edge := range specEdges(tree) {
		edge.child.EachSeen(func(id uint64, _, childLastSeen int64) {
			_, parentLastSeen, ok := edge.parent.GetSeenTimes(id)
			if !assert.True(t, ok, "%s: the parent should carry the image tag %s of its child", edge.label, tree.GetTagFromID(id)) {
				return
			}
			assert.GreaterOrEqual(t, parentLastSeen, childLastSeen, "%s: the parent's last seen for %s should be at least as recent as its child's", edge.label, tree.GetTagFromID(id))
		})
	}
}

func specFindProcess(nodes []*ProcessNode, path string) *ProcessNode {
	for _, pn := range nodes {
		if pn.Process.FileEvent.PathnameStr == path {
			return pn
		}
		if found := specFindProcess(pn.Children, path); found != nil {
			return found
		}
	}
	return nil
}

// specFile returns the file node at path below the process node, following the components of the path.
func specFile(pn *ProcessNode, path string) *FileNode {
	children := pn.Files
	var node *FileNode
	for _, component := range splitSpecPath(path) {
		next, ok := children[component]
		if !ok {
			return nil
		}
		node = next
		children = next.Children
	}
	return node
}

func splitSpecPath(path string) []string {
	var out []string
	for _, component := range strings.Split(path, "/") {
		if component != "" {
			out = append(out, component)
		}
	}
	return out
}

func specRequestTypes(dns *DNSNode) []uint16 {
	var out []uint16
	for _, request := range dns.Requests {
		out = append(out, request.Question.Type)
	}
	return out
}

var (
	specEntrypoint = specProc("/usr/local/bin/docker-entrypoint.sh")
	specRedis      = specProc("/usr/local/bin/redis-server", "redis-server", "--port", "6379")
	specSentinel   = specProc("/usr/local/bin/redis-sentinel", "redis-sentinel")
)

// --- Keys of the nodes ---

// A process node is keyed by its parent and the path of its binary: the same binary under the same
// parent reaches the same node, under another parent it gets its own node.
func TestWorkloadProfileSpec_ProcessKeyParentAndPath(t *testing.T) {
	tree := newSpecTree()
	specInsert(t, tree, specTag1, specEvent(model.ExecEventType, specAt(1), specEntrypoint, specRedis))
	specInsert(t, tree, specTag1, specEvent(model.ExecEventType, specAt(2), specEntrypoint, specRedis))
	specInsert(t, tree, specTag1, specEvent(model.ExecEventType, specAt(3), specEntrypoint, specSentinel))

	require.Len(t, tree.ProcessNodes, 1)
	entrypoint := tree.ProcessNodes[0]
	require.Len(t, entrypoint.Children, 2, "redis-server twice and redis-sentinel once make two children")

	// redis-server below redis-sentinel has another parent
	specInsert(t, tree, specTag1, specEvent(model.ExecEventType, specAt(4), specEntrypoint, specSentinel, specRedis))
	sentinel := specFindProcess(tree.ProcessNodes, specSentinel.FileEvent.PathnameStr)
	require.NotNil(t, sentinel)
	require.Len(t, sentinel.Children, 1)
	assert.NotSame(t, sentinel.Children[0], specFindProcess(entrypoint.Children, specRedis.FileEvent.PathnameStr))
}

// The filename of a process matches by path pattern: both paths are absolute and have the same number of
// segments, the first and the last segments are equal, at most 3 segments differ, and each differing
// segment of the incoming path is at least 8 characters.
func TestWorkloadProfileSpec_ProcessKeyPathPattern(t *testing.T) {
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
			tree := newSpecTree()
			specInsert(t, tree, specTag1, specEvent(model.ExecEventType, specAt(1), specEntrypoint, specProc(known)))
			specInsert(t, tree, specTag1, specEvent(model.ExecEventType, specAt(2), specEntrypoint, specProc(tt.incoming)))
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
func TestWorkloadProfileSpec_ProcessKeyArgv0OnlyForBusybox(t *testing.T) {
	tree := newSpecTree()
	specInsert(t, tree, specTag1, specEvent(model.ExecEventType, specAt(1), specEntrypoint, specProc("/bin/busybox", "sh")))
	specInsert(t, tree, specTag1, specEvent(model.ExecEventType, specAt(2), specEntrypoint, specProc("/bin/busybox", "ls")))
	specInsert(t, tree, specTag1, specEvent(model.ExecEventType, specAt(3), specEntrypoint, specProc("/bin/busybox", "sh")))
	require.Len(t, tree.ProcessNodes, 1)
	assert.Len(t, tree.ProcessNodes[0].Children, 2, "busybox sh and busybox ls are two processes")

	tree = newSpecTree()
	specInsert(t, tree, specTag1, specEvent(model.ExecEventType, specAt(1), specEntrypoint, specProc("/usr/bin/python3", "python3")))
	specInsert(t, tree, specTag1, specEvent(model.ExecEventType, specAt(2), specEntrypoint, specProc("/usr/bin/python3", "python")))
	require.Len(t, tree.ProcessNodes, 1)
	assert.Len(t, tree.ProcessNodes[0].Children, 1, "argv[0] isn't part of the key of a binary that isn't busybox")
}

// argv[1:] is part of the key of a process only when argument differentiation is enabled.
func TestWorkloadProfileSpec_ProcessKeyArgsOnlyWhenDifferentiated(t *testing.T) {
	for _, differentiate := range []bool{false, true} {
		t.Run(fmt.Sprintf("differentiate=%v", differentiate), func(t *testing.T) {
			tree := newSpecTree()
			if differentiate {
				tree.DifferentiateArgs()
			}
			specInsert(t, tree, specTag1, specEvent(model.ExecEventType, specAt(1), specEntrypoint, specProc("/usr/bin/curl", "curl", "-s", "a")))
			specInsert(t, tree, specTag1, specEvent(model.ExecEventType, specAt(2), specEntrypoint, specProc("/usr/bin/curl", "curl", "-v", "b")))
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
func TestWorkloadProfileSpec_FileKeyChainOfComponents(t *testing.T) {
	tree := newSpecTree()
	specInsert(t, tree, specTag1, specOpen(specAt(1), "/data/redis/dump.rdb", unix.O_RDONLY, specEntrypoint, specRedis))
	specInsert(t, tree, specTag1, specOpen(specAt(2), "/data/redis/appendonly.aof", unix.O_RDONLY, specEntrypoint, specRedis))
	specInsert(t, tree, specTag1, specOpen(specAt(3), "/data/redis/dump.rdb", unix.O_RDONLY, specEntrypoint, specRedis))

	redis := specFindProcess(tree.ProcessNodes, specRedis.FileEvent.PathnameStr)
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
func TestWorkloadProfileSpec_FileKeyReducedName(t *testing.T) {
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
			tree := newSpecTree()
			specInsert(t, tree, specTag1, specEvent(model.ExecEventType, specAt(1), specEntrypoint, specRedis))
			redis := specFindProcess(tree.ProcessNodes, specRedis.FileEvent.PathnameStr)
			require.NotNil(t, redis)

			path := tt.path
			if tt.name == "own pid under /proc" {
				path = fmt.Sprintf(tt.path, redis.Process.Pid)
			}
			event := specOpen(specAt(2), path, unix.O_RDONLY, specEntrypoint, specRedis)
			event.Open.File.Filesystem = tt.filesystem
			specInsert(t, tree, specTag1, event)
			assert.NotNil(t, specFile(redis, tt.reduced), "the reduced path %s should be in the tree", tt.reduced)
		})
	}
}

// The child of a file node is the one with the exact reduced name when it exists, otherwise the most
// specific sibling pattern that matches the name. A final component that is not a directory does not
// match a directory-only pattern. If two patterns are equally specific, the lexicographically smaller
// name wins.
func TestWorkloadProfileSpec_FileKeyPatternLookup(t *testing.T) {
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
func TestWorkloadProfileSpec_DNSKeys(t *testing.T) {
	tree := newSpecTree()
	specInsert(t, tree, specTag1, specDNS(specAt(1), "replica.redis.local", 1, specEntrypoint, specRedis))
	specInsert(t, tree, specTag1, specDNS(specAt(2), "replica.redis.local", 28, specEntrypoint, specRedis))
	specInsert(t, tree, specTag1, specDNS(specAt(3), "replica.redis.local", 1, specEntrypoint, specRedis))
	specInsert(t, tree, specTag1, specDNS(specAt(4), "backup.redis.local", 1, specEntrypoint, specRedis))

	redis := specFindProcess(tree.ProcessNodes, specRedis.FileEvent.PathnameStr)
	require.NotNil(t, redis)
	require.Len(t, redis.DNSNames, 2)
	assert.ElementsMatch(t, []uint16{1, 28}, specRequestTypes(redis.DNSNames["replica.redis.local"]))
	assert.ElementsMatch(t, []uint16{1}, specRequestTypes(redis.DNSNames["backup.redis.local"]))
}

// A socket node is keyed by its address family, a bind or connect node by (addr, port, protocol). A bind is
// kept when it succeeds, a connect when it succeeds or is in progress.
func TestWorkloadProfileSpec_SocketKeys(t *testing.T) {
	tree := newSpecTree()
	specInsert(t, tree, specTag1, specBind(specAt(1), "0.0.0.0", 6379, 0, specEntrypoint, specRedis))
	specInsert(t, tree, specTag1, specBind(specAt(2), "0.0.0.0", 6379, 0, specEntrypoint, specRedis))
	specInsert(t, tree, specTag1, specBind(specAt(3), "0.0.0.0", 6380, -int64(syscall.EADDRINUSE), specEntrypoint, specRedis))
	specInsert(t, tree, specTag1, specConnect(specAt(4), "10.0.1.8", 6379, 0, specEntrypoint, specRedis))
	specInsert(t, tree, specTag1, specConnect(specAt(5), "10.0.2.4", 6379, -int64(syscall.EINPROGRESS), specEntrypoint, specRedis))
	specInsert(t, tree, specTag1, specConnect(specAt(6), "10.0.3.3", 6379, -int64(syscall.ECONNREFUSED), specEntrypoint, specRedis))
	specInsert(t, tree, specTag1, specConnect(specAt(7), "10.0.1.8", 6379, 0, specEntrypoint, specRedis))

	redis := specFindProcess(tree.ProcessNodes, specRedis.FileEvent.PathnameStr)
	require.NotNil(t, redis)
	require.Len(t, redis.Sockets, 1, "every activity is AF_INET")
	sock := redis.Sockets[0]
	assert.Equal(t, model.AddressFamily(unix.AF_INET).String(), sock.Family)
	require.Len(t, sock.Bind, 1, "the failed bind isn't kept")
	assert.Equal(t, uint16(6379), sock.Bind[0].Port)
	require.Len(t, sock.Connect, 2, "the refused connect isn't kept")
	var ips []string
	for _, connect := range sock.Connect {
		ips = append(ips, connect.IP)
	}
	assert.ElementsMatch(t, []string{"10.0.1.8", "10.0.2.4"}, ips)
}

// A syscall node is keyed by its nr, a capability node by (cap, used, attempted_host_userns, used_host_userns).
func TestWorkloadProfileSpec_SyscallAndCapabilityKeys(t *testing.T) {
	tree := newSpecTree()
	specInsert(t, tree, specTag1, specSyscalls(specAt(1), []model.Syscall{model.SysOpenat, model.SysWrite}, specEntrypoint, specRedis))
	specInsert(t, tree, specTag1, specSyscalls(specAt(2), []model.Syscall{model.SysOpenat}, specEntrypoint, specRedis))
	specInsert(t, tree, specTag1, specCapability(specAt(3), unix.CAP_NET_BIND_SERVICE, true, specEntrypoint, specRedis))
	specInsert(t, tree, specTag1, specCapability(specAt(4), unix.CAP_NET_BIND_SERVICE, true, specEntrypoint, specRedis))
	specInsert(t, tree, specTag1, specCapability(specAt(5), unix.CAP_NET_BIND_SERVICE, false, specEntrypoint, specRedis))

	redis := specFindProcess(tree.ProcessNodes, specRedis.FileEvent.PathnameStr)
	require.NotNil(t, redis)
	assert.Len(t, redis.Syscalls, 2)
	assert.Len(t, redis.Capabilities, 2, "a used and an attempted CAP_NET_BIND_SERVICE are two nodes")
}

// A mount node is keyed by (mountpoint, fstype, flags, base mnt_namespace): the mount root isn't part of the key.
func TestWorkloadProfileSpec_MountKeys(t *testing.T) {
	tree := newSpecTree()
	specInsert(t, tree, specTag1, specMount(specAt(1), "/data", "/", "ext4", 0, specEntrypoint))
	specInsert(t, tree, specTag1, specMount(specAt(2), "/data", "/sub", "ext4", 0, specEntrypoint))
	require.Len(t, tree.Mounts, 1, "the mount root isn't part of the key")
	specInsert(t, tree, specTag1, specMount(specAt(3), "/data", "/", "xfs", 0, specEntrypoint))
	specInsert(t, tree, specTag1, specMount(specAt(4), "/data", "/", "ext4", unix.MOUNT_ATTR_RDONLY, specEntrypoint))
	assert.Len(t, tree.Mounts, 3)
}

// --- Base node ---

// specActivity inserts one activity of each kind of node, at the provided time and tag, and returns the node of
// that activity.
type specActivity struct {
	name   string
	insert func(t *testing.T, tree *ActivityTree, tag string, at time.Time) *NodeBase
}

var specActivities = []specActivity{
	{"process", func(t *testing.T, tree *ActivityTree, tag string, at time.Time) *NodeBase {
		_, pn, _ := specInsert(t, tree, tag, specEvent(model.ExecEventType, at, specEntrypoint, specRedis))
		return &pn.NodeBase
	}},
	{"file", func(t *testing.T, tree *ActivityTree, tag string, at time.Time) *NodeBase {
		_, _, nodes := specInsert(t, tree, tag, specOpen(at, "/data/redis/dump.rdb", unix.O_RDONLY, specEntrypoint, specRedis))
		return nodes[0]
	}},
	{"directory", func(t *testing.T, tree *ActivityTree, tag string, at time.Time) *NodeBase {
		_, pn, _ := specInsert(t, tree, tag, specOpen(at, "/data/redis/dump.rdb", unix.O_RDONLY, specEntrypoint, specRedis))
		return &specFile(pn, "/data/redis").NodeBase
	}},
	{"dns", func(t *testing.T, tree *ActivityTree, tag string, at time.Time) *NodeBase {
		_, _, nodes := specInsert(t, tree, tag, specDNS(at, "replica.redis.local", 1, specEntrypoint, specRedis))
		return nodes[0]
	}},
	{"dns request", func(t *testing.T, tree *ActivityTree, tag string, at time.Time) *NodeBase {
		_, pn, _ := specInsert(t, tree, tag, specDNS(at, "replica.redis.local", 1, specEntrypoint, specRedis))
		return &pn.DNSNames["replica.redis.local"].Requests[0].NodeBase
	}},
	{"socket", func(t *testing.T, tree *ActivityTree, tag string, at time.Time) *NodeBase {
		_, pn, _ := specInsert(t, tree, tag, specBind(at, "0.0.0.0", 6379, 0, specEntrypoint, specRedis))
		return &pn.Sockets[0].NodeBase
	}},
	{"bind", func(t *testing.T, tree *ActivityTree, tag string, at time.Time) *NodeBase {
		_, _, nodes := specInsert(t, tree, tag, specBind(at, "0.0.0.0", 6379, 0, specEntrypoint, specRedis))
		return nodes[0]
	}},
	{"connect", func(t *testing.T, tree *ActivityTree, tag string, at time.Time) *NodeBase {
		_, _, nodes := specInsert(t, tree, tag, specConnect(at, "10.0.1.8", 6379, 0, specEntrypoint, specRedis))
		return nodes[0]
	}},
	{"syscall", func(t *testing.T, tree *ActivityTree, tag string, at time.Time) *NodeBase {
		_, _, nodes := specInsert(t, tree, tag, specSyscalls(at, []model.Syscall{model.SysOpenat}, specEntrypoint, specRedis))
		return nodes[0]
	}},
	{"capability", func(t *testing.T, tree *ActivityTree, tag string, at time.Time) *NodeBase {
		_, _, nodes := specInsert(t, tree, tag, specCapability(at, unix.CAP_NET_BIND_SERVICE, true, specEntrypoint, specRedis))
		return nodes[0]
	}},
	{"mount", func(t *testing.T, tree *ActivityTree, tag string, at time.Time) *NodeBase {
		_, _, nodes := specInsert(t, tree, tag, specMount(at, "/data", "/", "ext4", 0, specEntrypoint))
		return nodes[0]
	}},
}

// The first seen of a node is set once, to the timestamp of the event that created it. The last seen is the
// timestamp of the most recent event that refreshed the node.
func TestWorkloadProfileSpec_BaseNodeSeen(t *testing.T) {
	for _, activity := range specActivities {
		t.Run(activity.name, func(t *testing.T) {
			tree := newSpecTree()
			node := activity.insert(t, tree, specTag1, specAt(10))
			firstSeen, lastSeen := specSeen(t, tree, node, specTag1)
			assert.Equal(t, specNs(10), firstSeen, "the first seen is the timestamp of the event that created the node")
			assert.Equal(t, specNs(10), lastSeen)

			again := activity.insert(t, tree, specTag1, specAt(20))
			require.Same(t, node, again, "the same activity reaches the same node")
			firstSeen, lastSeen = specSeen(t, tree, node, specTag1)
			assert.Equal(t, specNs(10), firstSeen, "a later event does not move the first seen")
			assert.Equal(t, specNs(20), lastSeen, "the last seen is the timestamp of the most recent event")

			assert.Equal(t, []string{specTag1}, specTags(tree, node), "the seen element holds the tag of the profile")

			// an event that arrives late doesn't move the last seen back, nor the first seen
			activity.insert(t, tree, specTag1, specAt(5))
			firstSeen, lastSeen = specSeen(t, tree, node, specTag1)
			assert.Equal(t, specNs(10), firstSeen, "the first seen is set once")
			assert.Equal(t, specNs(20), lastSeen, "the last seen is the timestamp of the most recent event")
		})
	}
}

// The last anomaly sent of a node is unset until an anomaly is sent, and it is not the last seen. It is stored per
// image tag: an anomaly sent for a tag doesn't set the last anomaly sent of the others, and the eviction of a tag
// removes its last anomaly sent.
func TestWorkloadProfileSpec_BaseNodeLastAnomalySent(t *testing.T) {
	for _, activity := range specActivities {
		t.Run(activity.name, func(t *testing.T) {
			tree := newSpecTree()
			node := activity.insert(t, tree, specTag1, specAt(10))
			activity.insert(t, tree, specTag2, specAt(10))
			tag1, tag2 := tree.GetImageTagID(specTag1), tree.GetImageTagID(specTag2)
			_, sent := node.GetLastAnomalySentForImageTag(tag1)
			assert.False(t, sent, "the last anomaly sent is unset until an anomaly is sent")

			node.RecordAnomalySentForImageTag(tag1, specAt(15))
			lastAnomalySent, sent := node.GetLastAnomalySentForImageTag(tag1)
			require.True(t, sent)
			assert.Equal(t, specNs(15), lastAnomalySent.UnixNano())
			_, sent = node.GetLastAnomalySentForImageTag(tag2)
			assert.False(t, sent, "an anomaly sent for %s doesn't set the last anomaly sent of %s", specTag1, specTag2)
			_, lastSeen := specSeen(t, tree, node, specTag1)
			assert.Equal(t, specNs(10), lastSeen, "sending an anomaly doesn't refresh the node")

			activity.insert(t, tree, specTag1, specAt(20))
			lastAnomalySent, _ = node.GetLastAnomalySentForImageTag(tag1)
			assert.Equal(t, specNs(15), lastAnomalySent.UnixNano(), "refreshing the node doesn't move the last anomaly sent")

			node.EvictImageTag(tag1)
			_, sent = node.GetLastAnomalySentForImageTag(tag1)
			assert.False(t, sent, "the eviction of %s removes its last anomaly sent", specTag1)
		})
	}
}

// The encoding of a node carries the last anomaly sent of each image tag: once decoded, the cooldown of a tag still
// doesn't apply to the others. A node written when the last anomaly sent was a single value keeps it for every tag.
func TestWorkloadProfileSpec_BaseNodeLastAnomalySentEncoding(t *testing.T) {
	tags := map[uint64]string{1: specTag1, 2: specTag2}
	ids := map[string]uint64{specTag1: 1, specTag2: 2}
	node := NewNodeBase()
	node.RecordWithTimestamps(1, specAt(1), specAt(2))
	node.RecordWithTimestamps(2, specAt(3), specAt(4))
	node.RecordAnomalySentForImageTag(1, specAt(5))

	encoded := nodeBaseToProto(&node, func(id uint64) string { return tags[id] })
	assert.Equal(t, uint64(specNs(5)), encoded.GetSeen()[specTag1].GetLastAnomalySent())
	assert.Zero(t, encoded.GetSeen()[specTag2].GetLastAnomalySent())
	assert.Equal(t, uint64(specNs(5)), encoded.GetLastAnomalySent(), "the node holds the most recent one of its tags")

	decoded := NewNodeBase()
	protoDecodeNodeBase(&decoded, encoded, func(tag string) uint64 { return ids[tag] })
	lastAnomalySent, sent := decoded.GetLastAnomalySentForImageTag(1)
	require.True(t, sent)
	assert.Equal(t, specNs(5), lastAnomalySent.UnixNano())
	_, sent = decoded.GetLastAnomalySentForImageTag(2)
	assert.False(t, sent, "the cooldown of %s doesn't apply to %s once decoded", specTag1, specTag2)

	// written when the last anomaly sent was a single value: it applies to every tag
	for _, times := range encoded.GetSeen() {
		times.LastAnomalySent = 0
	}
	legacy := NewNodeBase()
	protoDecodeNodeBase(&legacy, encoded, func(tag string) uint64 { return ids[tag] })
	for _, id := range []uint64{1, 2} {
		lastAnomalySent, sent := legacy.GetLastAnomalySentForImageTag(id)
		require.True(t, sent, tags[id])
		assert.Equal(t, specNs(5), lastAnomalySent.UnixNano())
	}
}

// merged into is empty while the node is in the tree. When a merge folds a node into another, it points at the
// node that kept the observations.
func TestWorkloadProfileSpec_BaseNodeMergedInto(t *testing.T) {
	tree := newSpecTree()
	var folded []*NodeBase
	for i := range 4 {
		_, _, nodes := specInsert(t, tree, specTag1, specOpen(specAt(i+1), fmt.Sprintf("/var/log/redis/session-%d.log", 1000+i), unix.O_RDONLY, specEntrypoint, specRedis))
		require.Len(t, nodes, 1)
		assert.Same(t, nodes[0], nodes[0].Live(), "merged into is empty while the node is in the tree")
		folded = append(folded, nodes[0])
	}

	tree.FinalizePatterns()
	redis := specFindProcess(tree.ProcessNodes, specRedis.FileEvent.PathnameStr)
	dir := specFile(redis, "/var/log/redis")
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
	firstSeen, lastSeen := specSeen(t, tree, &survivor.NodeBase, specTag1)
	assert.Equal(t, specNs(1), firstSeen)
	assert.Equal(t, specNs(4), lastSeen)
}

// --- Insertion ---

// A missing node along the chain is created with the tag of the event and first seen = last seen = the
// timestamp of the event, from the parent down to the activity.
func TestWorkloadProfileSpec_InsertCreatesChainWithEventTime(t *testing.T) {
	sentinel := specProc("/usr/local/bin/redis-sentinel")
	sentinel.ExecTime = specAt(1)

	tree := newSpecTree()
	_, pn, _ := specInsert(t, tree, specTag1, specOpen(specAt(7), "/var/log/redis/sentinel.log", unix.O_WRONLY, specEntrypoint, sentinel))
	require.NotNil(t, pn)

	chain := []*NodeBase{&tree.ProcessNodes[0].NodeBase, &pn.NodeBase}
	for _, path := range []string{"/var", "/var/log", "/var/log/redis", "/var/log/redis/sentinel.log"} {
		fn := specFile(pn, path)
		require.NotNil(t, fn, path)
		chain = append(chain, &fn.NodeBase)
	}
	for i, node := range chain {
		firstSeen, lastSeen := specSeen(t, tree, node, specTag1)
		assert.Equal(t, specNs(7), firstSeen, "node %d of the chain should be created at the timestamp of the event", i)
		assert.Equal(t, specNs(7), lastSeen, "node %d of the chain", i)
	}
	requireSpecInvariants(t, tree)
}

// An event refreshes the last seen of every node along its chain, from the root of the tree down to the activity.
func TestWorkloadProfileSpec_InsertRefreshesChain(t *testing.T) {
	type chainCase struct {
		name   string
		insert func(at time.Time) *model.Event
		chain  func(tree *ActivityTree) []*NodeBase
	}
	worker := specProc("/usr/local/bin/redis-check-aof")
	lineage := []model.Process{specEntrypoint, specRedis, worker}
	processChain := func(tree *ActivityTree) []*NodeBase {
		entrypoint := tree.ProcessNodes[0]
		redis := specFindProcess(tree.ProcessNodes, specRedis.FileEvent.PathnameStr)
		check := specFindProcess(tree.ProcessNodes, worker.FileEvent.PathnameStr)
		return []*NodeBase{&entrypoint.NodeBase, &redis.NodeBase, &check.NodeBase}
	}
	cases := []chainCase{
		{"exec", func(at time.Time) *model.Event {
			return specEvent(model.ExecEventType, at, lineage...)
		}, processChain},
		{"file", func(at time.Time) *model.Event {
			return specOpen(at, "/data/redis/appendonly.aof", unix.O_RDONLY, lineage...)
		}, func(tree *ActivityTree) []*NodeBase {
			chain := processChain(tree)
			check := specFindProcess(tree.ProcessNodes, worker.FileEvent.PathnameStr)
			for _, path := range []string{"/data", "/data/redis", "/data/redis/appendonly.aof"} {
				chain = append(chain, &specFile(check, path).NodeBase)
			}
			return chain
		}},
		{"dns", func(at time.Time) *model.Event {
			return specDNS(at, "replica.redis.local", 1, lineage...)
		}, func(tree *ActivityTree) []*NodeBase {
			check := specFindProcess(tree.ProcessNodes, worker.FileEvent.PathnameStr)
			dns := check.DNSNames["replica.redis.local"]
			return append(processChain(tree), &dns.NodeBase, &dns.Requests[0].NodeBase)
		}},
		{"bind", func(at time.Time) *model.Event {
			return specBind(at, "0.0.0.0", 6379, 0, lineage...)
		}, func(tree *ActivityTree) []*NodeBase {
			check := specFindProcess(tree.ProcessNodes, worker.FileEvent.PathnameStr)
			return append(processChain(tree), &check.Sockets[0].NodeBase, &check.Sockets[0].Bind[0].NodeBase)
		}},
		{"connect", func(at time.Time) *model.Event {
			return specConnect(at, "10.0.1.8", 6379, 0, lineage...)
		}, func(tree *ActivityTree) []*NodeBase {
			check := specFindProcess(tree.ProcessNodes, worker.FileEvent.PathnameStr)
			return append(processChain(tree), &check.Sockets[0].NodeBase, &check.Sockets[0].Connect[0].NodeBase)
		}},
		{"syscall", func(at time.Time) *model.Event {
			return specSyscalls(at, []model.Syscall{model.SysOpenat}, lineage...)
		}, func(tree *ActivityTree) []*NodeBase {
			check := specFindProcess(tree.ProcessNodes, worker.FileEvent.PathnameStr)
			return append(processChain(tree), &check.Syscalls[int(model.SysOpenat)].NodeBase)
		}},
		{"capability", func(at time.Time) *model.Event {
			return specCapability(at, unix.CAP_NET_ADMIN, true, lineage...)
		}, func(tree *ActivityTree) []*NodeBase {
			check := specFindProcess(tree.ProcessNodes, worker.FileEvent.PathnameStr)
			return append(processChain(tree), &check.Capabilities[0].NodeBase)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tree := newSpecTree()
			specInsert(t, tree, specTag1, tc.insert(specAt(1)))
			specInsert(t, tree, specTag1, tc.insert(specAt(50)))
			for i, node := range tc.chain(tree) {
				firstSeen, lastSeen := specSeen(t, tree, node, specTag1)
				assert.Equal(t, specNs(1), firstSeen, "node %d of the chain keeps its first seen", i)
				assert.Equal(t, specNs(50), lastSeen, "node %d of the chain should be refreshed by the event", i)
			}
			requireSpecInvariants(t, tree)
		})
	}
}

// The invariants hold after any sequence of insertions, of several image tags.
func TestWorkloadProfileSpec_InsertKeepsInvariants(t *testing.T) {
	tree := newSpecTree()
	worker := specProc("/usr/local/bin/redis-check-aof")
	tags := []string{specTag1, specTag2}
	for i := range 60 {
		tag := tags[i%2]
		at := specAt(i)
		switch i % 7 {
		case 0:
			specInsert(t, tree, tag, specEvent(model.ExecEventType, at, specEntrypoint, specRedis, worker))
		case 1:
			specInsert(t, tree, tag, specOpen(at, fmt.Sprintf("/data/redis/part-%d/dump.rdb", i%3), unix.O_RDONLY, specEntrypoint, specRedis))
		case 2:
			specInsert(t, tree, tag, specDNS(at, "replica.redis.local", uint16(1+27*(i%2)), specEntrypoint, specSentinel))
		case 3:
			specInsert(t, tree, tag, specBind(at, "0.0.0.0", uint16(6379+i%2), 0, specEntrypoint, specRedis, worker))
		case 4:
			specInsert(t, tree, tag, specConnect(at, "10.0.1.8", 6379, 0, specEntrypoint, specSentinel))
		case 5:
			specInsert(t, tree, tag, specSyscalls(at, []model.Syscall{model.SysOpenat, model.Syscall(i % 3)}, specEntrypoint, specRedis))
		case 6:
			specInsert(t, tree, tag, specCapability(at, unix.CAP_NET_BIND_SERVICE, i%2 == 0, specEntrypoint, specRedis, worker))
		}
		requireSpecInvariants(t, tree)
	}
}

// A field that is not part of the key keeps the value of the first insert: a later event, of any image tag,
// does not overwrite it.
func TestWorkloadProfileSpec_InsertKeepsFieldsOutsideKey(t *testing.T) {
	tags := []string{specTag1, specTag2}
	for _, laterTag := range tags {
		t.Run("later event of "+laterTag, func(t *testing.T) {
			tree := newSpecTree()

			// process: pid, credentials and arguments come from the first exec
			first := specProc("/usr/local/bin/redis-server", "redis-server", "--port", "6379")
			first.Credentials.UID = 999
			_, pn, _ := specInsert(t, tree, specTag1, specEvent(model.ExecEventType, specAt(1), specEntrypoint, first))
			firstPid := pn.Process.Pid
			second := specProc("/usr/local/bin/redis-server", "redis-server", "--port", "7000")
			second.Credentials.UID = 0
			specInsert(t, tree, laterTag, specEvent(model.ExecEventType, specAt(2), specEntrypoint, second))
			redis := specFindProcess(tree.ProcessNodes, "/usr/local/bin/redis-server")
			require.NotNil(t, redis)
			assert.Equal(t, firstPid, redis.Process.Pid)
			assert.Equal(t, uint32(999), redis.Process.Credentials.UID)
			assert.Equal(t, []string{"--port", "6379"}, redis.Process.Argv)

			// file: the file information comes from the first open
			open := specOpen(specAt(3), "/data/redis/dump.rdb", unix.O_RDONLY, specEntrypoint, specRedis)
			open.Open.File.Mode = 0o640
			open.Open.File.UID = 999
			_, _, nodes := specInsert(t, tree, specTag1, open)
			open = specOpen(specAt(4), "/data/redis/dump.rdb", unix.O_RDONLY, specEntrypoint, specRedis)
			open.Open.File.Mode = 0o600
			open.Open.File.UID = 0
			specInsert(t, tree, laterTag, open)
			leaf := specFile(specFindProcess(tree.ProcessNodes, specRedis.FileEvent.PathnameStr), "/data/redis/dump.rdb")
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
func TestWorkloadProfileSpec_InsertEnrichesDocumentedFields(t *testing.T) {
	tree := newSpecTree()
	ruleA := &model.MatchedRule{RuleID: "a", RuleVersion: "1", PolicyName: "p", PolicyVersion: "1"}
	ruleB := &model.MatchedRule{RuleID: "b", RuleVersion: "1", PolicyName: "p", PolicyVersion: "1"}

	open := specOpen(specAt(1), "/data/redis/dump.rdb", unix.O_RDONLY, specEntrypoint, specRedis)
	open.Rules = []*model.MatchedRule{ruleA}
	specInsert(t, tree, specTag1, open)
	open = specOpen(specAt(2), "/data/redis/dump.rdb", unix.O_APPEND, specEntrypoint, specRedis)
	open.Rules = []*model.MatchedRule{ruleB}
	specInsert(t, tree, specTag2, open)
	redis := specFindProcess(tree.ProcessNodes, specRedis.FileEvent.PathnameStr)
	leaf := specFile(redis, "/data/redis/dump.rdb")
	require.NotNil(t, leaf)
	assert.Equal(t, uint32(unix.O_RDONLY|unix.O_APPEND), leaf.Open.Flags)
	assert.Len(t, leaf.MatchedRules, 2)

	dns := specDNS(specAt(3), "replica.redis.local", 1, specEntrypoint, specRedis)
	dns.DNS.Response = &model.DNSResponse{IPs: []net.IPNet{specAddr("10.0.1.8", 0).IPNet}}
	specInsert(t, tree, specTag1, dns)
	dns = specDNS(specAt(4), "replica.redis.local", 1, specEntrypoint, specRedis)
	dns.DNS.Response = &model.DNSResponse{IPs: []net.IPNet{specAddr("10.0.1.9", 0).IPNet}, CNames: []string{"redis.local"}}
	specInsert(t, tree, specTag2, dns)
	request := redis.DNSNames["replica.redis.local"].Requests[0]
	require.NotNil(t, request.Response)
	assert.Len(t, request.Response.IPs, 2)
	assert.Equal(t, []string{"redis.local"}, request.Response.CNames)

	exit := specEvent(model.ExitEventType, specAt(5), specEntrypoint, specRedis)
	exit.Exit.Process = &exit.ProcessCacheEntry.Process
	specInsert(t, tree, specTag1, exit)
	assert.Equal(t, specNs(5), redis.Process.ExitTime.UnixNano())

	specInsert(t, tree, specTag1, specMount(specAt(6), "/data", "/run/a", "ext4", 0, specEntrypoint))
	specInsert(t, tree, specTag2, specMount(specAt(7), "/data", "/run/b", "ext4", 0, specEntrypoint))
	require.Len(t, tree.Mounts, 1, "the mount root isn't part of the key")
	assert.Equal(t, "/run/b", tree.Mounts[0].MountRoot, "a later mount refreshes the mount root")
}

// --- Eviction ---

// specEvict runs the eviction tick at now with the provided threshold, without any process in the process cache.
func specEvict(tree *ActivityTree, now time.Time, threshold time.Duration) int {
	return tree.EvictUnusedNodes(now.Add(-threshold), nil, "redis")
}

// A node too old for a tag loses that tag, with every node under it. A node whose tag list is then empty is removed.
func TestWorkloadProfileSpec_EvictionRemovesOldNodes(t *testing.T) {
	for _, activity := range specActivities {
		if activity.name == "mount" || activity.name == "process" || activity.name == "directory" || activity.name == "socket" {
			continue
		}
		t.Run(activity.name, func(t *testing.T) {
			tree := newSpecTree()
			node := activity.insert(t, tree, specTag1, specAt(1))
			// keep the processes alive with another activity
			specInsert(t, tree, specTag1, specOpen(specAt(100), "/tmp/alive", unix.O_RDONLY, specEntrypoint, specRedis))

			specEvict(tree, specAt(101), 50*time.Second)
			redis := specFindProcess(tree.ProcessNodes, specRedis.FileEvent.PathnameStr)
			require.NotNil(t, redis, "the process is alive")
			for _, edge := range specEdges(tree) {
				assert.NotSame(t, node, edge.child, "the old %s node should be removed", activity.name)
			}
			assert.NotNil(t, specFile(redis, "/tmp/alive"))
			requireSpecInvariants(t, tree)
		})
	}
}

// A process node too old for a tag is removed with its whole subtree.
func TestWorkloadProfileSpec_EvictionRemovesOldProcessSubtree(t *testing.T) {
	tree := newSpecTree()
	specInsert(t, tree, specTag1, specOpen(specAt(1), "/data/redis/dump.rdb", unix.O_RDONLY, specEntrypoint, specRedis))
	specInsert(t, tree, specTag1, specOpen(specAt(100), "/var/log/sentinel.log", unix.O_RDONLY, specEntrypoint, specSentinel))

	specEvict(tree, specAt(101), 50*time.Second)
	require.Len(t, tree.ProcessNodes, 1)
	assert.Nil(t, specFindProcess(tree.ProcessNodes, specRedis.FileEvent.PathnameStr), "redis-server and its files are too old")
	assert.NotNil(t, specFindProcess(tree.ProcessNodes, specSentinel.FileEvent.PathnameStr))
	requireSpecInvariants(t, tree)
}

// A parent stays as long as a child is recent enough: its last seen is at least as recent as its children's.
func TestWorkloadProfileSpec_EvictionKeepsActiveChains(t *testing.T) {
	tree := newSpecTree()
	worker := specProc("/usr/local/bin/redis-check-aof")
	specInsert(t, tree, specTag1, specEvent(model.ExecEventType, specAt(1), specEntrypoint, specRedis, worker))
	specInsert(t, tree, specTag1, specOpen(specAt(100), "/data/redis/part/dump.rdb", unix.O_RDONLY, specEntrypoint, specRedis, worker))
	specInsert(t, tree, specTag1, specOpen(specAt(1), "/data/redis/part/old.rdb", unix.O_RDONLY, specEntrypoint, specRedis, worker))
	specInsert(t, tree, specTag1, specOpen(specAt(100), "/data/redis/part/old.rdb", unix.O_RDONLY, specEntrypoint, specRedis, worker))
	specInsert(t, tree, specTag1, specOpen(specAt(1), "/data/redis/part/stale.rdb", unix.O_RDONLY, specEntrypoint, specRedis, worker))

	specEvict(tree, specAt(101), 50*time.Second)
	require.Len(t, tree.ProcessNodes, 1, "the root is kept: a process below it is active")
	check := specFindProcess(tree.ProcessNodes, worker.FileEvent.PathnameStr)
	require.NotNil(t, check, "the active process is kept with its ancestors")
	assert.NotNil(t, specFile(check, "/data/redis/part/dump.rdb"))
	assert.NotNil(t, specFile(check, "/data/redis/part/old.rdb"))
	assert.Nil(t, specFile(check, "/data/redis/part/stale.rdb"), "a nested file too old is evicted")
	requireSpecInvariants(t, tree)
}

// A directory whose files are all too old is evicted with them.
func TestWorkloadProfileSpec_EvictionRemovesOldDirectories(t *testing.T) {
	tree := newSpecTree()
	specInsert(t, tree, specTag1, specOpen(specAt(1), "/data/redis/dump.rdb", unix.O_RDONLY, specEntrypoint, specRedis))
	specInsert(t, tree, specTag1, specOpen(specAt(100), "/tmp/alive", unix.O_RDONLY, specEntrypoint, specRedis))

	specEvict(tree, specAt(101), 50*time.Second)
	redis := specFindProcess(tree.ProcessNodes, specRedis.FileEvent.PathnameStr)
	require.NotNil(t, redis)
	assert.Nil(t, specFile(redis, "/data"), "the directories of an evicted file are evicted with it")
	assert.NotNil(t, specFile(redis, "/tmp/alive"))
}

// A DNS request too old is evicted, a recent one of the same DNS node is kept.
func TestWorkloadProfileSpec_EvictionRemovesOldDNSRequests(t *testing.T) {
	tree := newSpecTree()
	specInsert(t, tree, specTag1, specDNS(specAt(1), "replica.redis.local", 1, specEntrypoint, specRedis))
	specInsert(t, tree, specTag1, specDNS(specAt(100), "replica.redis.local", 28, specEntrypoint, specRedis))

	specEvict(tree, specAt(101), 50*time.Second)
	redis := specFindProcess(tree.ProcessNodes, specRedis.FileEvent.PathnameStr)
	require.NotNil(t, redis)
	dns := redis.DNSNames["replica.redis.local"]
	require.NotNil(t, dns)
	assert.Equal(t, []uint16{28}, specRequestTypes(dns), "the A request is too old")
}

// Eviction works per image tag: a node too old for a tag loses that tag and keeps the others.
func TestWorkloadProfileSpec_EvictionIsPerTag(t *testing.T) {
	for _, activity := range specActivities {
		if activity.name == "mount" {
			continue
		}
		t.Run(activity.name, func(t *testing.T) {
			tree := newSpecTree()
			node := activity.insert(t, tree, specTag1, specAt(1))
			again := activity.insert(t, tree, specTag2, specAt(100))
			require.Same(t, node, again)

			specEvict(tree, specAt(101), 50*time.Second)
			assert.Equal(t, []string{specTag2}, specTags(tree, node), "the node loses %s and keeps %s", specTag1, specTag2)
			firstSeen, lastSeen := specSeen(t, tree, node, specTag2)
			assert.Equal(t, specNs(100), firstSeen)
			assert.Equal(t, specNs(100), lastSeen)
			for _, edge := range specEdges(tree) {
				assert.False(t, edge.child.HasImageTag(tree.GetImageTagID(specTag1)), "%s: no node keeps %s", edge.label, specTag1)
			}
			requireSpecInvariants(t, tree)
		})
	}
}

// An intermediate node with no remaining child that has a tag loses this tag.
func TestWorkloadProfileSpec_EvictionIntermediateLosesTag(t *testing.T) {
	tree := newSpecTree()
	specInsert(t, tree, specTag1, specBind(specAt(1), "0.0.0.0", 6379, 0, specEntrypoint, specRedis))
	specInsert(t, tree, specTag2, specConnect(specAt(100), "10.0.1.8", 6379, 0, specEntrypoint, specRedis))
	specInsert(t, tree, specTag1, specDNS(specAt(1), "replica.redis.local", 1, specEntrypoint, specRedis))
	specInsert(t, tree, specTag2, specDNS(specAt(100), "replica.redis.local", 28, specEntrypoint, specRedis))
	specInsert(t, tree, specTag1, specOpen(specAt(1), "/data/redis/dump.rdb", unix.O_RDONLY, specEntrypoint, specRedis))
	specInsert(t, tree, specTag2, specOpen(specAt(100), "/data/redis/appendonly.aof", unix.O_RDONLY, specEntrypoint, specRedis))
	specInsert(t, tree, specTag1, specOpen(specAt(100), "/tmp/alive", unix.O_RDONLY, specEntrypoint, specRedis))

	specEvict(tree, specAt(101), 50*time.Second)
	redis := specFindProcess(tree.ProcessNodes, specRedis.FileEvent.PathnameStr)
	require.NotNil(t, redis)
	require.Len(t, redis.Sockets, 1)
	assert.Equal(t, []string{specTag2}, specTags(tree, &redis.Sockets[0].NodeBase), "the socket only has a child of %s left", specTag2)
	assert.Equal(t, []string{specTag2}, specTags(tree, &redis.DNSNames["replica.redis.local"].NodeBase))
	assert.Equal(t, []string{specTag2}, specTags(tree, &specFile(redis, "/data/redis").NodeBase))
	assert.Equal(t, []string{specTag2}, specTags(tree, &specFile(redis, "/data").NodeBase))
	requireSpecInvariants(t, tree)
}

// Mount nodes are never evicted by the tick.
func TestWorkloadProfileSpec_EvictionNeverEvictsMounts(t *testing.T) {
	tree := newSpecTree()
	specInsert(t, tree, specTag1, specMount(specAt(1), "/data", "/", "ext4", 0, specEntrypoint))
	specInsert(t, tree, specTag2, specMount(specAt(1), "/data", "/", "ext4", 0, specEntrypoint))
	specInsert(t, tree, specTag1, specMount(specAt(1), "/cache", "/", "tmpfs", 0, specEntrypoint))

	specEvict(tree, specAt(10_000), time.Second)
	require.Len(t, tree.Mounts, 2)
	for _, mount := range tree.Mounts {
		assert.NotEmpty(t, specTags(tree, &mount.NodeBase), "the tags of %s are never evicted for age", mount.MountPoint)
	}
	assert.ElementsMatch(t, []string{specTag1, specTag2}, specTags(tree, &tree.Mounts[0].NodeBase))
}

// --- Several image tags in one tree ---

// A node reached by several tags keeps one seen entry per tag, each with its own first and last seen.
func TestWorkloadProfileSpec_MultiTagSeenPerTag(t *testing.T) {
	for _, activity := range specActivities {
		t.Run(activity.name, func(t *testing.T) {
			tree := newSpecTree()
			node := activity.insert(t, tree, specTag1, specAt(1))
			activity.insert(t, tree, specTag1, specAt(4))
			again := activity.insert(t, tree, specTag2, specAt(5))
			activity.insert(t, tree, specTag2, specAt(6))
			require.Same(t, node, again, "the dedup key doesn't depend on the tag")

			assert.ElementsMatch(t, []string{specTag1, specTag2}, specTags(tree, node))
			firstSeen, lastSeen := specSeen(t, tree, node, specTag1)
			assert.Equal(t, specNs(1), firstSeen)
			assert.Equal(t, specNs(4), lastSeen)
			firstSeen, lastSeen = specSeen(t, tree, node, specTag2)
			assert.Equal(t, specNs(5), firstSeen)
			assert.Equal(t, specNs(6), lastSeen)
		})
	}
}

// merged into is one pointer shared by every tag. A merge looks only at the dedup key, the seen entries of the
// folded node move onto the survivor, and the fields outside the key stay the survivor's first values.
func TestWorkloadProfileSpec_MultiTagMerge(t *testing.T) {
	tree := newSpecTree()
	var folded []*NodeBase
	for i := range 4 {
		tag := specTag1
		if i >= 2 {
			tag = specTag2
		}
		open := specOpen(specAt(i+1), fmt.Sprintf("/var/log/redis/session-%d.log", 1000+i), unix.O_RDONLY, specEntrypoint, specRedis)
		open.Open.File.UID = uint32(1000 + i)
		_, _, nodes := specInsert(t, tree, tag, open)
		folded = append(folded, nodes[0])
	}

	tree.FinalizePatterns()
	dir := specFile(specFindProcess(tree.ProcessNodes, specRedis.FileEvent.PathnameStr), "/var/log/redis")
	require.Len(t, dir.Children, 1)
	var survivor *FileNode
	for _, child := range dir.Children {
		survivor = child
	}
	for _, node := range folded {
		assert.Same(t, &survivor.NodeBase, node.Live(), "every tag follows the same merged into")
	}
	assert.ElementsMatch(t, []string{specTag1, specTag2}, specTags(tree, &survivor.NodeBase), "the tags that were separate end up on the pattern node")
	firstSeen, lastSeen := specSeen(t, tree, &survivor.NodeBase, specTag1)
	assert.Equal(t, specNs(1), firstSeen)
	assert.Equal(t, specNs(2), lastSeen)
	firstSeen, lastSeen = specSeen(t, tree, &survivor.NodeBase, specTag2)
	assert.Equal(t, specNs(3), firstSeen)
	assert.Equal(t, specNs(4), lastSeen)
	requireSpecInvariants(t, tree)
}

// Evicting an image tag from the tree removes it from every node; a node left without any tag is removed,
// mounts included.
func TestWorkloadProfileSpec_MultiTagEvictImageTag(t *testing.T) {
	tree := newSpecTree()
	specInsert(t, tree, specTag1, specOpen(specAt(1), "/data/redis/dump.rdb", unix.O_RDONLY, specEntrypoint, specRedis))
	specInsert(t, tree, specTag2, specOpen(specAt(2), "/data/redis/dump.rdb", unix.O_RDONLY, specEntrypoint, specRedis))
	specInsert(t, tree, specTag1, specOpen(specAt(3), "/data/redis/v1-only", unix.O_RDONLY, specEntrypoint, specRedis))
	specInsert(t, tree, specTag1, specMount(specAt(1), "/v1-only", "/", "ext4", 0, specEntrypoint))
	specInsert(t, tree, specTag2, specMount(specAt(1), "/data", "/", "ext4", 0, specEntrypoint))

	tree.EvictImageTag(specTag1)
	redis := specFindProcess(tree.ProcessNodes, specRedis.FileEvent.PathnameStr)
	require.NotNil(t, redis)
	assert.Nil(t, specFile(redis, "/data/redis/v1-only"))
	assert.NotNil(t, specFile(redis, "/data/redis/dump.rdb"))
	require.Len(t, tree.Mounts, 1)
	assert.Equal(t, "/data", tree.Mounts[0].MountPoint)
	for _, edge := range specEdges(tree) {
		assert.Equal(t, []string{specTag2}, specTags(tree, edge.child), edge.label)
	}
	assert.Equal(t, uint64(0), tree.GetImageTagID(specTag1))
}

// --- The example of the specification ---

// specExampleEvent is one event of the example of the specification, with the image tag of its workload.
type specExampleEvent struct {
	tag   string
	event *model.Event
}

// specExampleEvents returns the events of the example of the "Implementation" section of the specification: redis
// 7.2 runs from t0 to t4, redis 7.4 from t5 to t6.
func specExampleEvents() []specExampleEvent {
	model.SECLConstants() // the names of the address families of the socket nodes
	server := []model.Process{specEntrypoint, specRedis}
	sentinel := []model.Process{specEntrypoint, specSentinel}
	return []specExampleEvent{
		// redis 7.2
		{specTag1, specEvent(model.ExecEventType, specAt(0), specEntrypoint)},
		{specTag1, specMount(specAt(0), "/data", "/", "ext4", 0, specEntrypoint)},
		{specTag1, specBind(specAt(1), "0.0.0.0", 6379, 0, server...)},
		{specTag1, specCapability(specAt(1), unix.CAP_NET_BIND_SERVICE, true, server...)},
		{specTag1, specSyscalls(specAt(1), []model.Syscall{model.SysBind}, server...)},
		{specTag1, specOpen(specAt(2), "/data/redis/dump.rdb", unix.O_RDONLY, server...)},
		{specTag1, specDNS(specAt(2), "replica.redis.local", 1, server...)},
		{specTag1, specSyscalls(specAt(2), []model.Syscall{model.SysOpenat, model.SysFstat}, server...)},
		{specTag1, specOpen(specAt(3), "/data/redis/appendonly.aof", unix.O_RDONLY, server...)},
		{specTag1, specDNS(specAt(3), "replica.redis.local", 28, server...)},
		{specTag1, specConnect(specAt(3), "10.0.1.8", 6379, 0, server...)},
		{specTag1, specSyscalls(specAt(3), []model.Syscall{model.SysOpenat, model.SysConnect}, server...)},
		{specTag1, specDNS(specAt(4), "backup.redis.local", 1, server...)},
		{specTag1, specConnect(specAt(4), "10.0.2.4", 6379, -int64(syscall.EINPROGRESS), server...)},
		{specTag1, specSyscalls(specAt(4), []model.Syscall{model.SysWrite, model.SysConnect}, server...)},
		{specTag1, specCapability(specAt(4), unix.CAP_NET_ADMIN, true, server...)},
		{specTag1, specOpen(specAt(4), "/var/log/sentinel.log", unix.O_WRONLY, sentinel...)},
		{specTag1, specSyscalls(specAt(4), []model.Syscall{model.SysOpenat}, sentinel...)},
		// redis 7.4
		{specTag2, specMount(specAt(5), "/data", "/", "ext4", 0, specEntrypoint)},
		{specTag2, specBind(specAt(5), "0.0.0.0", 26379, 0, sentinel...)},
		{specTag2, specCapability(specAt(5), unix.CAP_NET_BIND_SERVICE, true, sentinel...)},
		{specTag2, specSyscalls(specAt(5), []model.Syscall{model.SysBind}, sentinel...)},
		{specTag2, specOpen(specAt(6), "/var/log/sentinel.log", unix.O_WRONLY, sentinel...)},
		{specTag2, specDNS(specAt(6), "sentinel.redis.local", 1, sentinel...)},
		{specTag2, specConnect(specAt(6), "10.0.1.8", 6379, 0, sentinel...)},
		{specTag2, specSyscalls(specAt(6), []model.Syscall{model.SysOpenat, model.SysWrite, model.SysConnect}, sentinel...)},
	}
}

// specExampleTree is the security profile of the example of the "Implementation" section of the specification. Each
// node lists its seen entries as tag[first seen-last seen], tN being N seconds after specT0.
const specExampleTree = `* docker-entrypoint.sh 7.2[t0-t4] 7.4[t5-t6]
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

var specCapabilityNames = map[uint64]string{
	unix.CAP_NET_BIND_SERVICE: "CAP_NET_BIND_SERVICE",
	unix.CAP_NET_ADMIN:        "CAP_NET_ADMIN",
}

var specDNSTypeNames = map[uint16]string{1: "A", 28: "AAAA"}

// specSeenLabel renders the seen entries of a node as the specification draws them: tag[first seen-last seen].
func specSeenLabel(tree *ActivityTree, node *NodeBase) string {
	var entries []string
	node.EachSeen(func(id uint64, firstSeen, lastSeen int64) {
		entries = append(entries, fmt.Sprintf("%s[t%d-t%d]", tree.GetTagFromID(id), (firstSeen-specT0.UnixNano())/int64(time.Second), (lastSeen-specT0.UnixNano())/int64(time.Second)))
	})
	sort.Strings(entries)
	return strings.Join(entries, " ")
}

// specRenderBlock is a node of the rendering, with the lines of its subtree.
type specRenderBlock struct {
	line     string
	children []specRenderBlock
}

func (b specRenderBlock) write(sb *strings.Builder, depth int) {
	sb.WriteString(strings.Repeat("  ", depth) + b.line + "\n")
	for _, child := range b.children {
		child.write(sb, depth+1)
	}
}

func sortedSpecBlocks(blocks []specRenderBlock) []specRenderBlock {
	sort.Slice(blocks, func(i, j int) bool { return blocks[i].line < blocks[j].line })
	return blocks
}

func specRenderFile(tree *ActivityTree, fn *FileNode) specRenderBlock {
	block := specRenderBlock{line: "/ " + fn.Name + " " + specSeenLabel(tree, &fn.NodeBase)}
	for _, child := range fn.Children {
		block.children = append(block.children, specRenderFile(tree, child))
	}
	block.children = sortedSpecBlocks(block.children)
	return block
}

func specRenderProcess(tree *ActivityTree, pn *ProcessNode) specRenderBlock {
	block := specRenderBlock{line: "* " + pn.Process.FileEvent.BasenameStr + " " + specSeenLabel(tree, &pn.NodeBase)}
	var processes, files, dns, sockets, syscalls, capabilities []specRenderBlock
	for _, child := range pn.Children {
		processes = append(processes, specRenderProcess(tree, child))
	}
	for _, fn := range pn.Files {
		files = append(files, specRenderFile(tree, fn))
	}
	for name, dnsNode := range pn.DNSNames {
		dnsBlock := specRenderBlock{line: "? " + name + " " + specSeenLabel(tree, &dnsNode.NodeBase)}
		for i := range dnsNode.Requests {
			dnsBlock.children = append(dnsBlock.children, specRenderBlock{line: specDNSRequestLine(tree, dnsNode, i)})
		}
		dnsBlock.children = sortedSpecBlocks(dnsBlock.children)
		dns = append(dns, dnsBlock)
	}
	for _, sock := range pn.Sockets {
		sockBlock := specRenderBlock{line: "& " + sock.Family + " " + specSeenLabel(tree, &sock.NodeBase)}
		var binds, connects []specRenderBlock
		for _, bind := range sock.Bind {
			binds = append(binds, specRenderBlock{line: fmt.Sprintf("> %s:%d %s", bind.IP, bind.Port, specSeenLabel(tree, &bind.NodeBase))})
		}
		for _, connect := range sock.Connect {
			connects = append(connects, specRenderBlock{line: fmt.Sprintf("< %s:%d %s", connect.IP, connect.Port, specSeenLabel(tree, &connect.NodeBase))})
		}
		sockBlock.children = append(sortedSpecBlocks(binds), sortedSpecBlocks(connects)...)
		sockets = append(sockets, sockBlock)
	}
	for _, sc := range pn.Syscalls {
		name := strings.ToLower(strings.TrimPrefix(model.Syscall(sc.Syscall).String(), "Sys"))
		syscalls = append(syscalls, specRenderBlock{line: "# " + name + " " + specSeenLabel(tree, &sc.NodeBase)})
	}
	for _, capability := range pn.Capabilities {
		name, ok := specCapabilityNames[capability.Capability]
		if !ok {
			name = fmt.Sprintf("cap %d", capability.Capability)
		}
		capabilities = append(capabilities, specRenderBlock{line: "^ " + name + " " + specSeenLabel(tree, &capability.NodeBase)})
	}
	for _, group := range [][]specRenderBlock{processes, files, dns, sockets, syscalls, capabilities} {
		block.children = append(block.children, sortedSpecBlocks(group)...)
	}
	return block
}

// specRender draws the tree as the specification does: one line per node, below its parent, with the seen entries
// of each image tag.
func specRender(tree *ActivityTree) string {
	var sb strings.Builder
	var roots []specRenderBlock
	for _, root := range tree.ProcessNodes {
		roots = append(roots, specRenderProcess(tree, root))
	}
	for _, block := range sortedSpecBlocks(roots) {
		block.write(&sb, 0)
	}
	var mounts []specRenderBlock
	for _, mount := range tree.Mounts {
		mounts = append(mounts, specRenderBlock{line: "~ " + mount.MountPoint + " " + specSeenLabel(tree, &mount.NodeBase)})
	}
	for _, block := range sortedSpecBlocks(mounts) {
		block.write(&sb, 0)
	}
	return sb.String()
}

// The example of the "Implementation" section of the specification: the events of redis 7.2 then 7.4 build the
// security profile it draws, with the seen entries of each image tag on every node, and the invariants hold.
func TestWorkloadProfileSpec_ExampleSecurityProfile(t *testing.T) {
	tree := newSpecTree()
	for _, e := range specExampleEvents() {
		specInsert(t, tree, e.tag, e.event)
	}
	assert.Equal(t, specExampleTree, specRender(tree))
	requireSpecInvariants(t, tree)
}

// The example of the "Definition" section of the specification is the profile redis x 7.2: evicting the image tag
// 7.4 from the security profile of the example leaves it.
func TestWorkloadProfileSpec_ExampleProfile(t *testing.T) {
	tree := newSpecTree()
	for _, e := range specExampleEvents() {
		specInsert(t, tree, e.tag, e.event)
	}
	tree.EvictImageTag(specTag2)
	assert.Equal(t, specExampleProfile72, specRender(tree))
	requireSpecInvariants(t, tree)
}

// specExampleProfile72 is the profile redis x 7.2 of the example of the "Definition" section of the specification.
const specExampleProfile72 = `* docker-entrypoint.sh 7.2[t0-t4]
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

// specDNSRequestLine renders the i-th request of a DNS node, keyed by its type, with its seen entries.
func specDNSRequestLine(tree *ActivityTree, dns *DNSNode, i int) string {
	request := dns.Requests[i]
	return specDNSTypeNames[request.Question.Type] + " " + specSeenLabel(tree, &request.NodeBase)
}
