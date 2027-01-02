// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && functionaltests

// Package tests holds tests related files
package tests

import (
	"context"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	adproto "github.com/DataDog/agent-payload/v5/cws/dumpsv1"
	"github.com/cenkalti/backoff/v7"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	empty "google.golang.org/protobuf/types/known/emptypb"

	"github.com/DataDog/datadog-agent/pkg/security/ebpf/kernel"
	"github.com/DataDog/datadog-agent/pkg/security/proto/api"
	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
	"github.com/DataDog/datadog-agent/pkg/security/secl/rules"
	securityprofile "github.com/DataDog/datadog-agent/pkg/security/security_profile"
	activity_tree "github.com/DataDog/datadog-agent/pkg/security/security_profile/activity_tree"
	"github.com/DataDog/datadog-agent/pkg/security/security_profile/profile"
)

// The tests of this file replay, with real containers, a workload that runs two image tags of the same image, in the
// spirit of the redis example of the workload profiles: a "server" and a "sentinel" process for the first tag, then the
// sentinel only for the second tag. They check the security profile that the agent builds, and the two activity dumps
// it sends, one per image tag.

const (
	wpExampleTag1 = "7.2"
	wpExampleTag2 = "7.4"

	// wpExampleBindPort is the port of the server bind (tag 1)
	wpExampleBindPort = 4261
	// wpExampleConnectPort is the port of the server connect (tag 1)
	wpExampleConnectPort = 4262
	// wpExampleSentinelBindPort is the port of the sentinel bind (tag 2)
	wpExampleSentinelBindPort = 4263
	// wpExampleDomain is the domain resolved by the workload (tag 1)
	wpExampleDomain = "one.one.one.one"
)

var wpExampleTags = []string{wpExampleTag1, wpExampleTag2}

// wpExampleServer returns the path and the basename of the binary that plays the server
func wpExampleServer() (string, string) {
	return workloadProfileExecPath("known"), "wp-exec-known"
}

// wpExampleSentinel returns the path and the basename of the binary that plays the sentinel
func wpExampleSentinel() (string, string) {
	return workloadProfileExecPath("new"), "wp-exec-new"
}

// wpExampleRun runs a command in the container, and fails the test if it fails
func wpExampleRun(t *testing.T, dockerInstance *dockerCmdWrapper, bin string, args ...string) {
	t.Helper()
	if out, err := dockerInstance.Command(bin, args, []string{}).CombinedOutput(); err != nil {
		t.Fatalf("%s %v: %v (%s)", bin, args, err, string(out))
	}
}

// wpExampleDNSSupported returns true if the kernel can capture the DNS activity of the workload
func wpExampleDNSSupported(t *testing.T) bool {
	t.Helper()
	kv, err := kernel.NewKernelVersion()
	if err != nil {
		t.Fatal(err)
	}
	et := workloadProfileEventTypeByName(t, "dns")
	return et.unsupported == nil || !et.unsupported(kv)
}

// Dumps sent by the agent

// wpExampleDumpStream receives the activity dumps that the module sends to the security agent
type wpExampleDumpStream struct {
	grpc.ServerStream
	ctx context.Context

	mu    sync.Mutex
	dumps []*api.ActivityDumpStreamMessage
}

func (s *wpExampleDumpStream) Context() context.Context {
	return s.ctx
}

func (s *wpExampleDumpStream) Send(msg *api.ActivityDumpStreamMessage) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dumps = append(s.dumps, msg)
	return nil
}

// count returns the number of dumps received so far
func (s *wpExampleDumpStream) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.dumps)
}

// latestSince returns the last dump of each image tag of the image, received after the first `since` dumps
func (s *wpExampleDumpStream) latestSince(since int, image string) map[string]*api.ActivityDumpStreamMessage {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]*api.ActivityDumpStreamMessage)
	for _, msg := range s.dumps[since:] {
		if msg.GetSelector().GetName() == image {
			out[msg.GetSelector().GetTag()] = msg
		}
	}
	return out
}

// startWPExampleDumpStream reads the activity dumps of the module until the end of the test
func startWPExampleDumpStream(t *testing.T, test *testModule) *wpExampleDumpStream {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	stream := &wpExampleDumpStream{ctx: ctx}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = test.cws.APIServer().GetActivityDumpStream(&empty.Empty{}, stream)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	return stream
}

// wpExampleDump is an activity dump sent for one image tag
type wpExampleDump struct {
	imageTag string
	dump     *adproto.SecDump
}

// persistAndCollectDumps persists the profiles, as the persistence ticker does, and returns the activity dump sent for
// each image tag of the image
func persistAndCollectDumps(t *testing.T, m *securityprofile.Manager, stream *wpExampleDumpStream, image string, imageTags []string) map[string]wpExampleDump {
	t.Helper()
	since := stream.count()
	m.PersistAllProfiles()

	var msgs map[string]*api.ActivityDumpStreamMessage
	err := retry(t, func() error {
		msgs = stream.latestSince(since, image)
		for _, imageTag := range imageTags {
			if _, ok := msgs[imageTag]; !ok {
				return fmt.Errorf("no activity dump of %s:%s yet", image, imageTag)
			}
		}
		return nil
	}, backoff.WithBackOff(backoff.NewConstantBackOff(time.Second)), backoff.WithMaxTries(15))
	require.NoError(t, err)

	dumps := make(map[string]wpExampleDump, len(msgs))
	for imageTag, msg := range msgs {
		dump := &adproto.SecDump{}
		require.NoError(t, dump.UnmarshalVT(msg.GetData()), "the dump of %s should be a SecDump", imageTag)
		dumps[imageTag] = wpExampleDump{imageTag: imageTag, dump: dump}
	}
	return dumps
}

// dumpProcess returns the first process node of the dump whose binary has the basename
func dumpProcess(nodes []*adproto.ProcessActivityNode, basename string) *adproto.ProcessActivityNode {
	for _, node := range nodes {
		if filepath.Base(node.GetProcess().GetFile().GetPath()) == basename {
			return node
		}
		if found := dumpProcess(node.GetChildren(), basename); found != nil {
			return found
		}
	}
	return nil
}

// dumpFilePaths returns the paths of the files of a process node of a dump
func dumpFilePaths(node *adproto.ProcessActivityNode) []string {
	var paths []string
	var walk func(files []*adproto.FileActivityNode)
	walk = func(files []*adproto.FileActivityNode) {
		for _, file := range files {
			if path := file.GetFile().GetPath(); path != "" && len(file.GetChildren()) == 0 {
				paths = append(paths, path)
			}
			walk(file.GetChildren())
		}
	}
	walk(node.GetFiles())
	return paths
}

// dumpPorts returns the bind and connect ports of a process node of a dump
func dumpPorts(node *adproto.ProcessActivityNode) (binds []uint32, connects []uint32) {
	for _, socket := range node.GetSockets() {
		for _, bind := range socket.GetBind() {
			binds = append(binds, bind.GetPort())
		}
		for _, connect := range socket.GetConnect() {
			connects = append(connects, connect.GetPort())
		}
	}
	return binds, connects
}

// dumpHasDomain returns true if a process node of the dump resolved the domain
func dumpHasDomain(nodes []*adproto.ProcessActivityNode, domain string) bool {
	for _, node := range nodes {
		for _, dns := range node.GetDnsNames() {
			for _, request := range dns.GetRequests() {
				if request.GetName() == domain {
					return true
				}
			}
		}
		if dumpHasDomain(node.GetChildren(), domain) {
			return true
		}
	}
	return false
}

// dumpNodeBases calls fn on the base node of every node of the dump, with a description of the node
func dumpNodeBases(dump *adproto.SecDump, fn func(name string, nodeBase *adproto.NodeBase)) {
	var walkFiles func(process string, files []*adproto.FileActivityNode)
	walkFiles = func(process string, files []*adproto.FileActivityNode) {
		for _, file := range files {
			fn(process+" file "+file.GetName(), file.GetNodeBase())
			walkFiles(process, file.GetChildren())
		}
	}
	var walk func(nodes []*adproto.ProcessActivityNode)
	walk = func(nodes []*adproto.ProcessActivityNode) {
		for _, node := range nodes {
			process := node.GetProcess().GetFile().GetPath()
			fn("process "+process, node.GetNodeBase())
			walkFiles(process, node.GetFiles())
			// the DNS and socket nodes only group their requests, bind and connect nodes: they have no node base
			for _, dns := range node.GetDnsNames() {
				for _, request := range dns.GetRequests() {
					fn(process+" dns request "+request.GetName(), request.GetNodeBase())
				}
			}
			for _, socket := range node.GetSockets() {
				for _, bind := range socket.GetBind() {
					fn(process+" bind "+strconv.Itoa(int(bind.GetPort())), bind.GetNodeBase())
				}
				for _, connect := range socket.GetConnect() {
					fn(process+" connect "+strconv.Itoa(int(connect.GetPort())), connect.GetNodeBase())
				}
			}
			for _, syscall := range node.GetSyscallNodes() {
				fn(process+" syscall "+strconv.Itoa(int(syscall.GetSyscall())), syscall.GetNodeBase())
			}
			for _, capability := range node.GetCapabilityNodes() {
				fn(process+" capability", capability.GetNodeBase())
			}
			walk(node.GetChildren())
		}
	}
	walk(dump.GetTree())
	for _, mount := range dump.GetMounts() {
		fn("mount "+mount.GetMountPoint(), mount.GetNodeBase())
	}
}

// Security profile

// wpExampleEdge is a parent-child link of the tree of a security profile
type wpExampleEdge struct {
	name          string
	parent, child *activity_tree.NodeBase
}

// wpExampleEdges returns every parent-child link of the tree, and every node of the tree
func wpExampleEdges(p *profile.Profile) ([]wpExampleEdge, []*activity_tree.NodeBase) {
	var edges []wpExampleEdge
	var nodes []*activity_tree.NodeBase
	link := func(name string, parent, child *activity_tree.NodeBase) {
		edges = append(edges, wpExampleEdge{name: name, parent: parent, child: child})
		nodes = append(nodes, child)
	}
	var walkFile func(process string, parent *activity_tree.FileNode)
	walkFile = func(process string, parent *activity_tree.FileNode) {
		for _, child := range parent.Children {
			link(process+" file "+child.Name, &parent.NodeBase, &child.NodeBase)
			walkFile(process, child)
		}
	}
	var walk func(pn *activity_tree.ProcessNode)
	walk = func(pn *activity_tree.ProcessNode) {
		process := pn.Process.FileEvent.PathnameStr
		for _, child := range pn.Children {
			link("process "+child.Process.FileEvent.PathnameStr, &pn.NodeBase, &child.NodeBase)
			walk(child)
		}
		for _, file := range pn.Files {
			link(process+" file "+file.Name, &pn.NodeBase, &file.NodeBase)
			walkFile(process, file)
		}
		// the DNS and socket nodes only group their requests, bind and connect nodes: the process is their parent
		for name, dns := range pn.DNSNames {
			for _, request := range dns.Requests {
				link(process+" dns request "+name, &pn.NodeBase, &request.NodeBase)
			}
		}
		for _, socket := range pn.Sockets {
			for _, bind := range socket.Bind {
				link(process+" bind "+strconv.Itoa(int(bind.Port)), &pn.NodeBase, &bind.NodeBase)
			}
			for _, connect := range socket.Connect {
				link(process+" connect "+strconv.Itoa(int(connect.Port)), &pn.NodeBase, &connect.NodeBase)
			}
		}
		for nr, syscall := range pn.Syscalls {
			link(process+" syscall "+strconv.Itoa(nr), &pn.NodeBase, &syscall.NodeBase)
		}
		for _, capability := range pn.Capabilities {
			link(process+" capability", &pn.NodeBase, &capability.NodeBase)
		}
	}
	for _, root := range p.ActivityTree.ProcessNodes {
		nodes = append(nodes, &root.NodeBase)
		walk(root)
	}
	for _, mount := range p.ActivityTree.Mounts {
		nodes = append(nodes, &mount.NodeBase)
	}
	return edges, nodes
}

// wpExampleSeenTags returns the image tags of wpExampleTags that the node was seen for
func wpExampleSeenTags(p *profile.Profile, node *activity_tree.NodeBase) []string {
	var tags []string
	for _, imageTag := range wpExampleTags {
		if id := p.ActivityTree.GetImageTagID(imageTag); id != 0 && node.HasImageTag(id) {
			tags = append(tags, imageTag)
		}
	}
	return tags
}

// requireWPExampleInvariants checks the two invariants of the tree, for every image tag: a parent holds the image tags
// of its children, with a last seen at least as recent as theirs. It also checks that the header of each image tag is
// at least as recent as every node of that tag.
func requireWPExampleInvariants(t *testing.T, p *profile.Profile) {
	t.Helper()
	edges, nodes := wpExampleEdges(p)
	require.NotEmpty(t, edges, "the tree shouldn't be empty")
	for _, imageTag := range wpExampleTags {
		id := p.ActivityTree.GetImageTagID(imageTag)
		if id == 0 {
			continue
		}
		for _, edge := range edges {
			_, childLastSeen, childHasTag := edge.child.GetSeenTimes(id)
			if !childHasTag {
				continue
			}
			_, parentLastSeen, parentHasTag := edge.parent.GetSeenTimes(id)
			if assert.True(t, parentHasTag, "%s: the parent should hold the image tag %s of its child", edge.name, imageTag) {
				assert.GreaterOrEqual(t, parentLastSeen, childLastSeen, "%s: the parent's last seen for %s should be at least as recent as its child's", edge.name, imageTag)
			}
		}

		header, ok := p.GetVersionContext(imageTag)
		if !assert.True(t, ok, "missing header for %s", imageTag) {
			continue
		}
		for _, node := range nodes {
			if _, lastSeen, found := node.GetSeenTimes(id); found {
				assert.GreaterOrEqual(t, header.LastSeenNano, uint64(lastSeen), "the header of %s should be at least as recent as its nodes", imageTag)
			}
		}
	}
}

// profileProcessNode returns the first process node of the profile whose binary has the basename
func profileProcessNode(t *testing.T, p *profile.Profile, basename string) *activity_tree.ProcessNode {
	t.Helper()
	nodes := walkProfileProcesses(p, func(node *activity_tree.ProcessNode) bool {
		return filepath.Base(node.Process.FileEvent.PathnameStr) == basename
	})
	require.NotEmpty(t, nodes, "the profile should hold the process %s", basename)
	return nodes[0]
}

// wpExampleLatestSeen returns the most recent last seen for the image tag of the process node of the binary with the
// basename and of its files
func wpExampleLatestSeen(t *testing.T, p *profile.Profile, imageTag string, basename string) int64 {
	t.Helper()
	p.Lock()
	defer p.Unlock()
	id := p.ActivityTree.GetImageTagID(imageTag)
	var latest int64
	seen := func(node *activity_tree.NodeBase) {
		if _, lastSeen, ok := node.GetSeenTimes(id); ok {
			latest = max(latest, lastSeen)
		}
	}
	var walkFiles func(files map[string]*activity_tree.FileNode)
	walkFiles = func(files map[string]*activity_tree.FileNode) {
		for _, file := range files {
			seen(&file.NodeBase)
			walkFiles(file.Children)
		}
	}
	pn := profileProcessNode(t, p, basename)
	seen(&pn.NodeBase)
	walkFiles(pn.Files)
	require.NotZero(t, latest, "the process %s should have been seen", basename)
	return latest
}

// wpExampleHasFile returns true if a process node of the binary with the basename holds a file with the file basename
func wpExampleHasFile(p *profile.Profile, execBasename string, basename string) bool {
	var hasFile func(files map[string]*activity_tree.FileNode) bool
	hasFile = func(files map[string]*activity_tree.FileNode) bool {
		for name, file := range files {
			if name == basename || hasFile(file.Children) {
				return true
			}
		}
		return false
	}
	return len(walkProfileProcesses(p, func(node *activity_tree.ProcessNode) bool {
		return filepath.Base(node.Process.FileEvent.PathnameStr) == execBasename && hasFile(node.Files)
	})) > 0
}

// profileFileNode returns the file node at path under the process node
func profileFileNode(t *testing.T, pn *activity_tree.ProcessNode, path string) *activity_tree.FileNode {
	t.Helper()
	var node *activity_tree.FileNode
	children := pn.Files
	for i, component := range splitPath(path) {
		next, ok := children[component]
		require.True(t, ok, "%s should hold %s (missing component %d: %s)", pn.Process.FileEvent.PathnameStr, path, i, component)
		node = next
		children = next.Children
	}
	return node
}

// splitPath returns the components of an absolute path
func splitPath(path string) []string {
	var components []string
	for dir, file := filepath.Split(filepath.Clean(path)); file != ""; dir, file = filepath.Split(filepath.Clean(dir)) {
		components = append([]string{file}, components...)
	}
	return components
}

// profileSocketPorts returns the bind and connect nodes of a process node, by port
func profileSocketPorts(pn *activity_tree.ProcessNode) (binds map[uint16]*activity_tree.NodeBase, connects map[uint16]*activity_tree.NodeBase, sockets []*activity_tree.SocketNode) {
	binds = make(map[uint16]*activity_tree.NodeBase)
	connects = make(map[uint16]*activity_tree.NodeBase)
	for _, socket := range pn.Sockets {
		sockets = append(sockets, socket)
		for _, bind := range socket.Bind {
			binds[bind.Port] = &bind.NodeBase
		}
		for _, connect := range socket.Connect {
			connects[connect.Port] = &connect.NodeBase
		}
	}
	return binds, connects, sockets
}

var _ = declareInlineConfig(TestWorkloadProfileDedicatedExample)

// TestWorkloadProfileDedicatedExample runs two image tags of one image, then checks the security profile of the image
// (every expected node with the image tags it was seen for, the invariants, the headers) and the two activity dumps
// sent, one per image tag, each holding only the nodes and the header of its tag.
func TestWorkloadProfileDedicatedExample(t *testing.T) {
	// The security profile of the image, once both containers ran (times are not checked, only their order):
	//
	//	security profile of the image
	//	├─ header 7.2     first seen ≤ last seen, syscalls of its syscall nodes
	//	├─ header 7.4     first seen ≤ last seen, after the first seen of 7.2
	//	└─ tree
	//	   ├─ * <container shim>                        7.2 7.4
	//	   │  ├─ * mkdir                                7.2 7.4
	//	   │  ├─ * wp-exec-known (the server)           7.2
	//	   │  │  ├─ / tmp / wp-example / redis          7.2
	//	   │  │  │  ├─ / dump.rdb                       7.2
	//	   │  │  │  └─ / appendonly.aof                 7.2
	//	   │  │  ├─ & AF_INET                           7.2
	//	   │  │  │  ├─ > any:4261 udp                   7.2
	//	   │  │  │  └─ < any:4262 udp                   7.2
	//	   │  │  └─ # syscalls                          7.2
	//	   │  ├─ * nslookup                             7.2   when the kernel captures DNS
	//	   │  │  └─ ? one.one.one.one                   7.2
	//	   │  └─ * wp-exec-new (the sentinel)           7.2 7.4
	//	   │     ├─ / tmp / wp-example / sentinel.log   7.2 7.4
	//	   │     ├─ & AF_INET                           7.4
	//	   │     │  └─ > any:4263 udp                   7.4
	//	   │     └─ # syscalls                          7.2 7.4
	//	   └─ ~ mounts                                  7.2 7.4
	//
	//	dump 7.2: header 7.2, the server, nslookup, the sentinel and its log, without the bind on 4263
	//	dump 7.4: header 7.4, the sentinel, its log and its bind on 4263, without the server nor the DNS

	skipIfNoWorkloadProfileEnv(t)

	tagger := NewFakeManualTagger()
	opts := workloadProfileTestOpts(t.TempDir(), tagger)
	test, err := newTestModule(t, nil, []*rules.RuleDefinition{}, withStaticOpts(opts))
	if err != nil {
		t.Fatal(err)
	}
	defer test.CloseTest()

	syscallTester, err := loadSyscallTester(t, test, "syscall_tester")
	if err != nil {
		t.Fatal(err)
	}
	m, err := getProfileManager(test)
	if err != nil {
		t.Fatal(err)
	}
	stream := startWPExampleDumpStream(t, test)
	dnsSupported := wpExampleDNSSupported(t)
	server, serverName := wpExampleServer()
	sentinel, sentinelName := wpExampleSentinel()
	image := newWorkloadProfileImage()

	// first image tag: the server writes its data files, listens, connects to a replica and resolves its name, and the
	// sentinel writes its log
	tag1Instance, selector := startWorkloadProfileContainer(t, test, tagger, syscallTester, image, wpExampleTag1)
	runUntilSentinel(t, test, tag1Instance, func() error {
		wpExampleRun(t, tag1Instance, "mkdir", "-p", "/tmp/wp-example/redis")
		wpExampleRun(t, tag1Instance, server, "open", "/tmp/wp-example/redis/dump.rdb")
		wpExampleRun(t, tag1Instance, server, "open", "/tmp/wp-example/redis/appendonly.aof")
		wpExampleRun(t, tag1Instance, server, "bind", "AF_INET", "any", "udp", strconv.Itoa(wpExampleBindPort))
		wpExampleRun(t, tag1Instance, server, "connect", "AF_INET", "any", "udp", strconv.Itoa(wpExampleConnectPort))
		if dnsSupported {
			// the resolution may fail without network access: the request is what the profile learns
			_, _ = tag1Instance.Command("nslookup", []string{wpExampleDomain}, []string{}).CombinedOutput()
		}
		wpExampleRun(t, tag1Instance, sentinel, "open", "/tmp/wp-example/sentinel.log")
		return nil
	}, nil)

	// second image tag: only the sentinel runs, writes its log and listens
	tag2Instance, _ := startWorkloadProfileContainer(t, test, tagger, syscallTester, image, wpExampleTag2)
	runUntilSentinel(t, test, tag2Instance, func() error {
		wpExampleRun(t, tag2Instance, "mkdir", "-p", "/tmp/wp-example")
		wpExampleRun(t, tag2Instance, sentinel, "open", "/tmp/wp-example/sentinel.log")
		wpExampleRun(t, tag2Instance, sentinel, "bind", "AF_INET", "any", "udp", strconv.Itoa(wpExampleSentinelBindPort))
		return nil
	}, nil)

	if last, err := waitForWorkloadProfile(t, test, selector, func(p *profile.Profile) bool {
		versions := p.GetVersions()
		return slices.Contains(versions, wpExampleTag1) && slices.Contains(versions, wpExampleTag2) &&
			wpExampleHasFile(p, serverName, "appendonly.aof") &&
			profileHasSocket(p, wpExampleConnectPort, false) &&
			profileHasSocket(p, wpExampleSentinelBindPort, true) &&
			(!dnsSupported || profileHasDNS(p, wpExampleDomain))
	}); err != nil {
		wpLogProfileMismatch(t, last, wpExampleExpectedProfile)
		t.Fatal(err)
	}

	// the dumps are built at persistence time, after the tree synced its last seen
	dumps := persistAndCollectDumps(t, m, stream, image, wpExampleTags)
	p := getWorkloadProfile(t, test, selector)
	require.NotNil(t, p)

	t.Run("profile", func(t *testing.T) {
		defer func() {
			if t.Failed() {
				wpLogProfileMismatch(t, p, wpExampleExpectedProfile)
			}
		}()
		assert.ElementsMatch(t, wpExampleTags, p.GetVersions(), "the security profile holds one header per image tag")
		requireWPExampleInvariants(t, p)

		serverNode := profileProcessNode(t, p, serverName)
		assert.Equal(t, []string{wpExampleTag1}, wpExampleSeenTags(p, &serverNode.NodeBase), "the server only ran in %s", wpExampleTag1)
		for _, path := range []string{"/tmp", "/tmp/wp-example", "/tmp/wp-example/redis", "/tmp/wp-example/redis/dump.rdb", "/tmp/wp-example/redis/appendonly.aof"} {
			assert.Equal(t, []string{wpExampleTag1}, wpExampleSeenTags(p, &profileFileNode(t, serverNode, path).NodeBase), "%s of the server", path)
		}
		binds, connects, _ := profileSocketPorts(serverNode)
		if assert.Contains(t, binds, uint16(wpExampleBindPort)) {
			assert.Equal(t, []string{wpExampleTag1}, wpExampleSeenTags(p, binds[wpExampleBindPort]), "bind of the server")
		}
		if assert.Contains(t, connects, uint16(wpExampleConnectPort)) {
			assert.Equal(t, []string{wpExampleTag1}, wpExampleSeenTags(p, connects[wpExampleConnectPort]), "connect of the server")
		}

		sentinelNode := profileProcessNode(t, p, sentinelName)
		assert.Equal(t, wpExampleTags, wpExampleSeenTags(p, &sentinelNode.NodeBase), "the sentinel ran in both image tags")
		assert.Equal(t, wpExampleTags, wpExampleSeenTags(p, &profileFileNode(t, sentinelNode, "/tmp/wp-example/sentinel.log").NodeBase), "the sentinel log was written in both image tags")
		binds, connects, _ = profileSocketPorts(sentinelNode)
		if assert.Contains(t, binds, uint16(wpExampleSentinelBindPort)) {
			assert.Equal(t, []string{wpExampleTag2}, wpExampleSeenTags(p, binds[wpExampleSentinelBindPort]), "the sentinel only listened in %s", wpExampleTag2)
		}
		assert.Empty(t, connects, "the sentinel never connected")

		if dnsSupported {
			for _, node := range walkProfileProcesses(p, func(node *activity_tree.ProcessNode) bool {
				_, ok := node.DNSNames[wpExampleDomain]
				return ok
			}) {
				dns := node.DNSNames[wpExampleDomain]
				for _, request := range dns.Requests {
					assert.Equal(t, []string{wpExampleTag1}, wpExampleSeenTags(p, &request.NodeBase), "each request of the domain was only seen in %s", wpExampleTag1)
				}
			}
		}

		header1, _ := p.GetVersionContext(wpExampleTag1)
		header2, _ := p.GetVersionContext(wpExampleTag2)
		require.NotNil(t, header1)
		require.NotNil(t, header2)
		for imageTag, header := range map[string]*profile.VersionContext{wpExampleTag1: header1, wpExampleTag2: header2} {
			assert.NotZero(t, header.FirstSeenNano, "first seen of %s", imageTag)
			assert.LessOrEqual(t, header.FirstSeenNano, header.LastSeenNano, "first and last seen of %s", imageTag)
			assert.Equal(t, []string{imageTag}, tagValues(header.Tags, "image_tag"), "the header of %s holds its own image tag", imageTag)
		}
		assert.Less(t, header1.FirstSeenNano, header2.FirstSeenNano, "%s ran before %s", wpExampleTag1, wpExampleTag2)
	})

	t.Run("dumps", func(t *testing.T) {
		require.Len(t, dumps, 2, "one activity dump per image tag")
		for _, imageTag := range wpExampleTags {
			d := dumps[imageTag]
			require.NotNil(t, d.dump, "missing the dump of %s", imageTag)

			dumpNodeBases(d.dump, func(name string, nodeBase *adproto.NodeBase) {
				if assert.NotNil(t, nodeBase, "%s: %s should carry its base node", imageTag, name) {
					seen := make([]string, 0, len(nodeBase.GetSeen()))
					for seenTag := range nodeBase.GetSeen() {
						seen = append(seen, seenTag)
					}
					assert.Equal(t, []string{imageTag}, seen, "%s: %s should only carry the seen element of its image tag", imageTag, name)
				}
			})

			assert.Equal(t, []string{imageTag}, tagValues(d.dump.GetTags(), "image_tag"), "the dump of %s carries its own image tag", imageTag)
			header, ok := p.GetVersionContext(imageTag)
			if assert.True(t, ok) {
				assert.Equal(t, header.FirstSeenNano, d.dump.GetMetadata().GetStart(), "the start of the dump of %s is the first seen of its header", imageTag)
				assert.LessOrEqual(t, d.dump.GetMetadata().GetEnd(), header.LastEditNano, "the end of the dump of %s is the last seen of its header when it was sent", imageTag)
				for _, syscall := range d.dump.GetSyscalls() {
					assert.Contains(t, header.Syscalls, syscall, "the syscalls of the dump of %s come from its header", imageTag)
				}
			}
		}

		tag1 := dumps[wpExampleTag1].dump
		serverDump := dumpProcess(tag1.GetTree(), serverName)
		if assert.NotNil(t, serverDump, "the dump of %s holds the server", wpExampleTag1) {
			assert.Subset(t, dumpFilePaths(serverDump), []string{"/tmp/wp-example/redis/dump.rdb", "/tmp/wp-example/redis/appendonly.aof"})
			binds, connects := dumpPorts(serverDump)
			assert.Contains(t, binds, uint32(wpExampleBindPort))
			assert.Contains(t, connects, uint32(wpExampleConnectPort))
		}
		sentinelDump := dumpProcess(tag1.GetTree(), sentinelName)
		if assert.NotNil(t, sentinelDump, "the dump of %s holds the sentinel", wpExampleTag1) {
			assert.Contains(t, dumpFilePaths(sentinelDump), "/tmp/wp-example/sentinel.log")
			binds, _ := dumpPorts(sentinelDump)
			assert.NotContains(t, binds, uint32(wpExampleSentinelBindPort), "the sentinel didn't listen in %s", wpExampleTag1)
		}
		if dnsSupported {
			assert.True(t, dumpHasDomain(tag1.GetTree(), wpExampleDomain), "the dump of %s holds the resolved domain", wpExampleTag1)
		}

		tag2 := dumps[wpExampleTag2].dump
		assert.Nil(t, dumpProcess(tag2.GetTree(), serverName), "the server never ran in %s", wpExampleTag2)
		assert.False(t, dumpHasDomain(tag2.GetTree(), wpExampleDomain), "the domain was never resolved in %s", wpExampleTag2)
		sentinelDump = dumpProcess(tag2.GetTree(), sentinelName)
		if assert.NotNil(t, sentinelDump, "the dump of %s holds the sentinel", wpExampleTag2) {
			assert.Contains(t, dumpFilePaths(sentinelDump), "/tmp/wp-example/sentinel.log")
			binds, connects := dumpPorts(sentinelDump)
			assert.Contains(t, binds, uint32(wpExampleSentinelBindPort))
			assert.Empty(t, connects)
		}
	})

	t.Run("dumps-leave-the-profile-unchanged", func(t *testing.T) {
		// building the dumps of each image tag doesn't remove anything from the security profile
		after := getWorkloadProfile(t, test, selector)
		require.NotNil(t, after)
		assert.ElementsMatch(t, wpExampleTags, after.GetVersions())
		serverNode := profileProcessNode(t, after, serverName)
		assert.Equal(t, []string{wpExampleTag1}, wpExampleSeenTags(after, &serverNode.NodeBase))
		sentinelNode := profileProcessNode(t, after, sentinelName)
		assert.Equal(t, wpExampleTags, wpExampleSeenTags(after, &sentinelNode.NodeBase))
	})
}

var _ = declareInlineConfig(TestWorkloadProfileDedicatedExampleEviction)

// TestWorkloadProfileDedicatedExampleEviction runs a first process, then the rest of the workload in both image tags,
// and evicts what was last seen before the rest, as the eviction ticker does once the node eviction timeout has passed.
// The eviction removes the first process only: the rest of the tree, the headers and the mounts stay, the invariants
// hold, and the dump of the image tag doesn't hold the evicted process anymore.
func TestWorkloadProfileDedicatedExampleEviction(t *testing.T) {
	// The first process runs, then the rest runs, and the eviction evicts what was last seen before the rest.
	//
	//	security profile of the image
	//	├─ header 7.2                                   kept
	//	├─ header 7.4                                   kept
	//	└─ tree
	//	   ├─ * <container shim>                        7.2 7.4
	//	   │  ├─ * wp-exec-args (the first process)     7.2   last seen before the cutoff: evicted with its file
	//	   │  │  └─ / tmp / wp-example-first            7.2
	//	   │  ├─ * wp-exec-known (the server)           7.2
	//	   │  │  ├─ / tmp / wp-example-data             7.2
	//	   │  │  └─ & AF_INET
	//	   │  │     └─ > any:4261 udp                   7.2
	//	   │  └─ * wp-exec-new (the sentinel)           7.2 7.4
	//	   │     └─ / tmp / wp-example-sentinel.log     7.2 7.4
	//	   └─ ~ mounts                                  kept
	//
	//	dump 7.2: without the first process

	skipIfNoWorkloadProfileEnv(t)

	tagger := NewFakeManualTagger()
	opts := workloadProfileTestOpts(t.TempDir(), tagger)
	test, err := newTestModule(t, nil, []*rules.RuleDefinition{}, withStaticOpts(opts))
	if err != nil {
		t.Fatal(err)
	}
	defer test.CloseTest()

	syscallTester, err := loadSyscallTester(t, test, "syscall_tester")
	if err != nil {
		t.Fatal(err)
	}
	m, err := getProfileManager(test)
	if err != nil {
		t.Fatal(err)
	}
	stream := startWPExampleDumpStream(t, test)
	server, serverName := wpExampleServer()
	sentinel, sentinelName := wpExampleSentinel()
	first, firstName := workloadProfileExecPath("args"), "wp-exec-args"
	image := newWorkloadProfileImage()

	tag1Instance, selector := startWorkloadProfileContainer(t, test, tagger, syscallTester, image, wpExampleTag1)
	runUntilSentinel(t, test, tag1Instance, func() error {
		wpExampleRun(t, tag1Instance, first, "open", "/tmp/wp-example-first")
		return nil
	}, nil)
	firstProfile, err := waitForWorkloadProfile(t, test, selector, func(p *profile.Profile) bool {
		return profileHasProcess(p, firstName)
	})
	if err != nil {
		t.Fatal(err)
	}

	// everything seen from now on is recent: the eviction below evicts what was last seen up to the first process and
	// its files, as the eviction ticker does once the node eviction timeout has passed since then. The cutoff comes from
	// the timestamps of the nodes, so that a drift between the wall clock and the clock of the events can't move it.
	cutoff := time.Unix(0, wpExampleLatestSeen(t, firstProfile, wpExampleTag1, firstName)+1)

	runUntilSentinel(t, test, tag1Instance, func() error {
		wpExampleRun(t, tag1Instance, server, "open", "/tmp/wp-example-data")
		wpExampleRun(t, tag1Instance, server, "bind", "AF_INET", "any", "udp", strconv.Itoa(wpExampleBindPort))
		wpExampleRun(t, tag1Instance, sentinel, "open", "/tmp/wp-example-sentinel.log")
		return nil
	}, nil)
	tag2Instance, _ := startWorkloadProfileContainer(t, test, tagger, syscallTester, image, wpExampleTag2)
	runUntilSentinel(t, test, tag2Instance, func() error {
		wpExampleRun(t, tag2Instance, sentinel, "open", "/tmp/wp-example-sentinel.log")
		return nil
	}, nil)

	before, err := waitForWorkloadProfile(t, test, selector, func(p *profile.Profile) bool {
		versions := p.GetVersions()
		return slices.Contains(versions, wpExampleTag2) && wpExampleHasFile(p, serverName, "wp-example-data") &&
			profileHasSocket(p, wpExampleBindPort, true) && wpExampleHasFile(p, sentinelName, "wp-example-sentinel.log")
	})
	if err != nil {
		t.Fatal(err)
	}

	m.EvictUnusedNodesBefore(cutoff)

	p := getWorkloadProfile(t, test, selector)
	require.NotNil(t, p, "the node eviction doesn't remove the security profile")
	assert.False(t, profileHasProcess(p, firstName), "the first process was last seen before the cutoff")
	assert.False(t, profileHasFile(p, "wp-example-first"), "the file of the first process goes with it")
	assert.True(t, wpExampleHasFile(p, serverName, "wp-example-data"), "the server ran after the cutoff")
	assert.True(t, profileHasSocket(p, wpExampleBindPort, true), "the server listened after the cutoff")
	assert.True(t, wpExampleHasFile(p, sentinelName, "wp-example-sentinel.log"), "the sentinel ran after the cutoff")
	assert.ElementsMatch(t, wpExampleTags, p.GetVersions(), "the headers survive the node eviction")
	assert.Len(t, p.ActivityTree.Mounts, len(before.ActivityTree.Mounts), "the mounts are never evicted by the tick")
	requireWPExampleInvariants(t, p)

	dumps := persistAndCollectDumps(t, m, stream, image, wpExampleTags)
	tag1 := dumps[wpExampleTag1].dump
	assert.Nil(t, dumpProcess(tag1.GetTree(), firstName), "the dump of %s doesn't hold the evicted process", wpExampleTag1)
	assert.NotNil(t, dumpProcess(tag1.GetTree(), serverName), "the dump of %s holds the server", wpExampleTag1)
	assert.NotNil(t, dumpProcess(dumps[wpExampleTag2].dump.GetTree(), sentinelName), "the dump of %s holds the sentinel", wpExampleTag2)
}

// Drawing of a profile

// wpExampleExpectedProfile is the tree that TestWorkloadProfileDedicatedExample expects, in the notation of
// wpDrawProfile without the times. The nodes that the test doesn't check (the container init, the sentinel commands of
// the harness, the files and sockets of nslookup, most syscalls, ...) are left out.
const wpExampleExpectedProfile = `* mkdir                                 7.2 7.4
* wp-exec-known                         7.2
├─ / tmp                                7.2
│  └─ / wp-example                      7.2
│     └─ / redis                        7.2
│        ├─ / appendonly.aof            7.2
│        └─ / dump.rdb                  7.2
├─ & AF_INET                            7.2
│  ├─ > 0.0.0.0:4261 udp                7.2
│  └─ < 0.0.0.0:4262 udp                7.2
└─ # bind, connect, openat, ...         7.2
* nslookup                              7.2   (when the kernel captures DNS)
└─ ? one.one.one.one                    7.2
   ├─ ? A                               7.2
   └─ ? AAAA                            7.2
* wp-exec-new                           7.2 7.4
├─ / tmp                                7.2 7.4
│  └─ / wp-example                      7.2 7.4
│     └─ / sentinel.log                 7.2 7.4
├─ & AF_INET                            7.4
│  └─ > 0.0.0.0:4263 udp                7.4
└─ # bind, openat, ...                  7.2 7.4
~ <mounts>                              7.2 7.4`

// wpDrawProfile draws the tree of a profile in the notation of the workload profiles (* process, / file, ? DNS, & socket,
// > bind, < connect, # syscall, ^ capability, ~ mount), each node followed by its seen element per image tag, as
// "tag[first→last]" in seconds since the first event of the profile.
func wpDrawProfile(p *profile.Profile) string {
	if p == nil || p.ActivityTree == nil {
		return "<no profile>"
	}
	var origin int64
	for _, imageTag := range p.GetVersions() {
		if ctx, ok := p.GetVersionContext(imageTag); ok && ctx.FirstSeenNano != 0 && (origin == 0 || int64(ctx.FirstSeenNano) < origin) {
			origin = int64(ctx.FirstSeenNano)
		}
	}
	imageTags := p.GetVersions()
	slices.Sort(imageTags)
	seen := func(node *activity_tree.NodeBase) string {
		var parts []string
		for _, imageTag := range imageTags {
			id := p.ActivityTree.GetImageTagID(imageTag)
			if first, last, ok := node.GetSeenTimes(id); id != 0 && ok {
				parts = append(parts, fmt.Sprintf("%s[%+.1fs→%+.1fs]", imageTag, float64(first-origin)/1e9, float64(last-origin)/1e9))
			}
		}
		if len(parts) == 0 {
			return "<no seen>"
		}
		return strings.Join(parts, " ")
	}

	// seenUnion returns the seen elements of several nodes merged per image tag
	seenUnion := func(nodes []*activity_tree.NodeBase) string {
		var parts []string
		for _, imageTag := range imageTags {
			id := p.ActivityTree.GetImageTagID(imageTag)
			var first, last int64
			for _, node := range nodes {
				if f, l, ok := node.GetSeenTimes(id); id != 0 && ok {
					if first == 0 || f < first {
						first = f
					}
					last = max(last, l)
				}
			}
			if first != 0 {
				parts = append(parts, fmt.Sprintf("%s[%+.1fs→%+.1fs]", imageTag, float64(first-origin)/1e9, float64(last-origin)/1e9))
			}
		}
		return strings.Join(parts, " ")
	}

	type drawNode struct {
		label    string
		node     *activity_tree.NodeBase
		seenText string
		children []drawNode
	}
	var fileNodes func(files map[string]*activity_tree.FileNode) []drawNode
	fileNodes = func(files map[string]*activity_tree.FileNode) []drawNode {
		var out []drawNode
		for _, name := range slices.Sorted(maps.Keys(files)) {
			file := files[name]
			out = append(out, drawNode{label: "/ " + name, node: &file.NodeBase, children: fileNodes(file.Children)})
		}
		return out
	}
	var processNode func(pn *activity_tree.ProcessNode) drawNode
	processNode = func(pn *activity_tree.ProcessNode) drawNode {
		name := filepath.Base(pn.Process.FileEvent.PathnameStr)
		if name == "busybox" && pn.Process.Argv0 != "" {
			name = filepath.Base(pn.Process.Argv0)
		}
		d := drawNode{label: "* " + name, node: &pn.NodeBase}
		d.children = append(d.children, fileNodes(pn.Files)...)
		// the DNS and socket nodes only group their leaves: they are drawn with the union of their seen elements
		for _, socket := range pn.Sockets {
			var leaves []*activity_tree.NodeBase
			for _, bind := range socket.Bind {
				leaves = append(leaves, &bind.NodeBase)
			}
			for _, connect := range socket.Connect {
				leaves = append(leaves, &connect.NodeBase)
			}
			s := drawNode{label: "& " + socket.Family, node: &activity_tree.NodeBase{}, seenText: seenUnion(leaves)}
			for _, bind := range socket.Bind {
				s.children = append(s.children, drawNode{label: fmt.Sprintf("> %s:%d %s", bind.IP, bind.Port, wpProtocol(bind.Protocol)), node: &bind.NodeBase})
			}
			for _, connect := range socket.Connect {
				s.children = append(s.children, drawNode{label: fmt.Sprintf("< %s:%d %s", connect.IP, connect.Port, wpProtocol(connect.Protocol)), node: &connect.NodeBase})
			}
			d.children = append(d.children, s)
		}
		for _, domain := range slices.Sorted(maps.Keys(pn.DNSNames)) {
			dns := pn.DNSNames[domain]
			var leaves []*activity_tree.NodeBase
			for _, request := range dns.Requests {
				leaves = append(leaves, &request.NodeBase)
			}
			n := drawNode{label: "? " + domain, node: &activity_tree.NodeBase{}, seenText: seenUnion(leaves)}
			for _, request := range dns.Requests {
				n.children = append(n.children, drawNode{label: "? " + model.QType(request.Question.Type).String(), node: &request.NodeBase})
			}
			d.children = append(d.children, n)
		}
		if len(pn.Syscalls) > 0 {
			// the syscall nodes are drawn as one line, with the union of their seen elements
			var names []string
			bases := make([]*activity_tree.NodeBase, 0, len(pn.Syscalls))
			for nr, syscall := range pn.Syscalls {
				names = append(names, strings.ToLower(strings.TrimPrefix(model.Syscall(nr).String(), "Sys")))
				bases = append(bases, &syscall.NodeBase)
			}
			slices.Sort(names)
			d.children = append(d.children, drawNode{label: "# " + strings.Join(names, ", "), node: bases[0], seenText: seenUnion(bases)})
		}
		for _, capability := range pn.Capabilities {
			d.children = append(d.children, drawNode{label: fmt.Sprintf("^ %s capable:%v", model.KernelCapability(uint64(1)<<capability.Capability).String(), capability.Capable), node: &capability.NodeBase})
		}
		children := slices.Clone(pn.Children)
		slices.SortFunc(children, func(a, b *activity_tree.ProcessNode) int {
			return strings.Compare(a.Process.FileEvent.PathnameStr+a.Process.Argv0, b.Process.FileEvent.PathnameStr+b.Process.Argv0)
		})
		for _, child := range children {
			d.children = append(d.children, processNode(child))
		}
		return d
	}

	var roots []drawNode
	processes := slices.Clone(p.ActivityTree.ProcessNodes)
	slices.SortFunc(processes, func(a, b *activity_tree.ProcessNode) int {
		return strings.Compare(a.Process.FileEvent.PathnameStr+a.Process.Argv0, b.Process.FileEvent.PathnameStr+b.Process.Argv0)
	})
	for _, pn := range processes {
		roots = append(roots, processNode(pn))
	}
	for _, mount := range p.ActivityTree.Mounts {
		roots = append(roots, drawNode{label: fmt.Sprintf("~ %s (%s)", mount.MountPoint, mount.Filesystem), node: &mount.NodeBase})
	}

	var sb strings.Builder
	var draw func(d drawNode, prefix string, branch string)
	draw = func(d drawNode, prefix string, branch string) {
		line := prefix + branch + d.label
		text := d.seenText
		if text == "" {
			text = seen(d.node)
		}
		fmt.Fprintf(&sb, "%-48s %s\n", line, text)
		childPrefix := prefix
		switch branch {
		case "├─ ":
			childPrefix += "│  "
		case "└─ ":
			childPrefix += "   "
		}
		for i, child := range d.children {
			b := "├─ "
			if i == len(d.children)-1 {
				b = "└─ "
			}
			draw(child, childPrefix, b)
		}
	}
	for _, root := range roots {
		draw(root, "", "")
	}
	for _, imageTag := range imageTags {
		if ctx, ok := p.GetVersionContext(imageTag); ok {
			fmt.Fprintf(&sb, "header %s: first seen %+.1fs, last seen %+.1fs, syscalls %v\n", imageTag, float64(int64(ctx.FirstSeenNano)-origin)/1e9, float64(int64(ctx.LastSeenNano)-origin)/1e9, ctx.Syscalls)
		}
	}
	return sb.String()
}

// wpProtocol returns the short name of a layer 4 protocol
func wpProtocol(protocol uint16) string {
	return strings.TrimPrefix(strings.ToLower(model.L4Protocol(protocol).String()), "ip_proto_")
}

// wpLogProfileMismatch logs the profile that the agent built next to the expected one
func wpLogProfileMismatch(t *testing.T, got *profile.Profile, expected string) {
	t.Helper()
	t.Logf("the profile doesn't match the expected one\n\n--- got:\n%s\n--- expected:\n%s\n", wpDrawProfile(got), expected)
}
