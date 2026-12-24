// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

// Package activitytree holds activitytree related files
package activitytree

import (
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/DataDog/datadog-go/v5/statsd"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/DataDog/datadog-agent/pkg/security/metrics"
	"github.com/DataDog/datadog-agent/pkg/security/resolvers/path"
	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
	"github.com/DataDog/datadog-agent/pkg/security/utils"
)

func TestInsertFileEvent(t *testing.T) {
	pan := ProcessNode{
		Files: make(map[string]*FileNode),
	}
	pan.Process.FileEvent.PathnameStr = "/test/pan"
	pan.Process.Argv0 = "pan"
	pan.NodeBase = NewNodeBase()
	stats := NewActivityTreeNodeStats()

	pathToInserts := []string{
		"/tmp/foo",
		"/tmp/bar",
		"/test/a/b/c/d/e/",
		"/hello",
		"/tmp/bar/test",
	}
	expectedDebugOuput := strings.TrimSpace(`
- process: /test/pan (argv0: pan) (is_exec_exec:false)
  files:
    - hello
    - test
        - a
            - b
                - c
                    - d
                        - e
    - tmp
        - bar
            - test
        - foo
`)

	for _, path := range pathToInserts {
		event := &model.Event{
			BaseEvent: model.BaseEvent{
				FieldHandlers: &model.FakeFieldHandlers{},
			},
			Open: model.OpenEvent{
				File: model.FileEvent{
					IsPathnameStrResolved: true,
					PathnameStr:           path,
				},
			},
		}
		_, _ = pan.InsertFileEvent(&event.Open.File, event, uint64(666), Unknown, stats, false, nil, nil)
	}

	var builder strings.Builder
	pan.debug(&builder, "")
	debugOutput := strings.TrimSpace(builder.String())

	assert.Equal(t, expectedDebugOuput, debugOutput)
}

func TestFileNodeEvictImageTag(t *testing.T) {
	newNode := func(ids ...uint64) *FileNode {
		node := &FileNode{NodeBase: NewNodeBase()}
		for _, id := range ids {
			node.AppendImageTagID(id, time.Now())
		}
		return node
	}

	for _, tc := range []struct {
		name      string
		parentIDs []uint64
	}{
		{name: "untagged directory placeholder"},
		{name: "parent only seen by the evicted version", parentIDs: []uint64{2}},
		{name: "shared parent", parentIDs: []uint64{1, 2}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parent := newNode(tc.parentIDs...)
			parent.Children = map[string]*FileNode{
				"retained": newNode(1),
				"evicted":  newNode(2),
				"shared":   newNode(1, 2),
			}

			removed, freed := parent.evictImageTag(2)
			require.False(t, removed, "a parent must be retained while it has children from another version")
			assert.Positive(t, freed)
			assert.NotContains(t, parent.Children, "evicted")
			for _, name := range []string{"retained", "shared"} {
				child := parent.Children[name]
				require.NotNil(t, child)
				assert.True(t, child.HasImageTag(1))
				assert.False(t, child.HasImageTag(2))
			}

			removed, freed = parent.evictImageTag(1)
			assert.True(t, removed, "an empty directory placeholder must be pruned too")
			assert.Positive(t, freed)
		})
	}
}

func setParentRelationship(parent ProcessNodeParent, node *ProcessNode) {
	node.Parent = parent
	for _, child := range node.Children {
		setParentRelationship(node, child)
	}
}

func assertTreeEqual(t *testing.T, wanted *ActivityTree, tree *ActivityTree) {
	var builder strings.Builder
	tree.Debug(&builder)
	inputResult := strings.TrimSpace(builder.String())

	builder.Reset()
	wanted.Debug(&builder)
	wantedResult := strings.TrimSpace(builder.String())

	assert.Equalf(t, wantedResult, inputResult, "the generated tree didn't match the expected output")
}

// activityTreeInsertTestValidator is a mock validator to test the activity tree insert feature
type activityTreeInsertTestValidator struct{}

func (a activityTreeInsertTestValidator) MatchesSelector(entry *model.ProcessCacheEntry) bool {
	return entry.ContainerContext.ContainerID == "123"
}

func (a activityTreeInsertTestValidator) IsEventTypeValid(_ model.EventType) bool {
	return true
}

func (a activityTreeInsertTestValidator) NewProcessNodeCallback(_ *ProcessNode) {}

// newExecTestEventWithAncestors returns a new exec test event with a process cache entry populated with the input list.
// A final `systemd` node is appended.
func newExecTestEventWithAncestors(lineage []model.Process) *model.Event {
	// build the list of ancestors
	ancestor := new(model.ProcessCacheEntry)
	lineageDup := make([]model.Process, len(lineage))
	copy(lineageDup, lineage)

	// reverse lineageDup
	for i, j := 0, len(lineageDup)-1; i < j; i, j = i+1, j-1 {
		lineageDup[i], lineageDup[j] = lineageDup[j], lineageDup[i]
	}

	cursor := ancestor
	maxPid := uint32(len(lineageDup)) + 1

	nextPid := func(current uint32, IsExecExec bool) uint32 {
		if IsExecExec {
			return current
		}
		return current - 1
	}

	currentPid := maxPid - 1
	for _, p := range lineageDup[1:] {
		cursor.Process = p
		cursor.Process.Pid = currentPid
		currentPid = nextPid(currentPid, cursor.Process.IsExecExec)
		cursor.Ancestor = new(model.ProcessCacheEntry)
		cursor.Parent = &cursor.Ancestor.Process
		cursor = cursor.Ancestor
	}

	// append systemd
	cursor.Process = model.Process{
		PIDContext: model.PIDContext{
			Pid: 1,
		},
		FileEvent: model.FileEvent{
			PathnameStr: "/bin/systemd",
			FileFields: model.FileFields{
				PathKey: model.PathKey{
					Inode: math.MaxUint64,
				},
			},
		},
	}

	lineageDup[0].Pid = nextPid(maxPid, !lineageDup[0].IsExecExec)

	evt := &model.Event{
		BaseEvent: model.BaseEvent{
			Type:           uint32(model.ExecEventType),
			FieldHandlers:  &model.FakeFieldHandlers{},
			ProcessContext: &model.ProcessContext{},
			ProcessCacheEntry: &model.ProcessCacheEntry{
				ProcessContext: model.ProcessContext{
					Process:  lineageDup[0],
					Ancestor: ancestor,
					Parent:   &ancestor.Process,
				},
			},
		},
		Exec: model.ExecEvent{
			Process: &model.Process{},
		},
	}
	return evt
}

func TestActivityTree_Patterns(t *testing.T) {
	t.Run("pattern/learning", func(t *testing.T) {
		tree := &ActivityTree{
			validator: activityTreeInsertTestValidator{},
			Stats:     NewActivityTreeNodeStats(),
		}

		// prepare parent links in the input tree
		for _, rootNode := range tree.ProcessNodes {
			setParentRelationship(tree, rootNode)
		}

		event := newExecTestEventWithAncestors([]model.Process{
			{
				ContainerContext: model.ContainerContext{ContainerID: "123"},
				FileEvent: model.FileEvent{
					PathnameStr: "/tmp/123456789/script.sh",
					FileFields: model.FileFields{
						PathKey: model.PathKey{
							Inode: 1,
						},
					},
				},
			},
		})

		wanted := &ActivityTree{
			ProcessNodes: []*ProcessNode{
				{
					Process: ProcessInfo{
						FileEvent: model.FileEvent{
							PathnameStr: "/tmp/123456789/script.sh",
						},
					},
				},
			},
		}

		_, newEntry, err := tree.CreateProcessNode(event.ProcessCacheEntry, "tag", Runtime, false, nil)
		assert.NoError(t, err)
		assert.True(t, newEntry)
		assertTreeEqual(t, wanted, tree)

		// add an event that generates a pattern
		event = newExecTestEventWithAncestors([]model.Process{
			{
				ContainerContext: model.ContainerContext{ContainerID: "123"},
				FileEvent: model.FileEvent{
					PathnameStr: "/tmp/987654321/script.sh",
					FileFields: model.FileFields{
						PathKey: model.PathKey{
							Inode: 1,
						},
					},
				},
			},
		})

		wanted = &ActivityTree{
			ProcessNodes: []*ProcessNode{
				{
					Process: ProcessInfo{
						FileEvent: model.FileEvent{
							PathnameStr: "/tmp/123456789/script.sh",
						},
					},
				},
			},
		}

		_, newEntry, err = tree.CreateProcessNode(event.ProcessCacheEntry, "tag", Runtime, false, nil)
		assert.NoError(t, err)
		assert.False(t, newEntry)
		assertTreeEqual(t, wanted, tree)
	})

	t.Run("pattern/anamoly", func(t *testing.T) {
		tree := &ActivityTree{
			validator: activityTreeInsertTestValidator{},
			Stats:     NewActivityTreeNodeStats(),
		}

		// prepare parent links in the input tree
		for _, rootNode := range tree.ProcessNodes {
			setParentRelationship(tree, rootNode)
		}

		event := newExecTestEventWithAncestors([]model.Process{
			{
				ContainerContext: model.ContainerContext{ContainerID: "123"},
				FileEvent: model.FileEvent{
					PathnameStr: "/tmp/123456789/script.sh",
					FileFields: model.FileFields{
						PathKey: model.PathKey{
							Inode: 1,
						},
					},
				},
			},
		})

		wanted := &ActivityTree{
			ProcessNodes: []*ProcessNode{
				{
					Process: ProcessInfo{
						FileEvent: model.FileEvent{
							PathnameStr: "/tmp/123456789/script.sh",
						},
					},
				},
			},
		}

		_, newEntry, err := tree.CreateProcessNode(event.ProcessCacheEntry, "tag", Runtime, false, nil)
		assert.NoError(t, err)
		assert.True(t, newEntry)
		assertTreeEqual(t, wanted, tree)

		// add an event that generates a pattern
		event = newExecTestEventWithAncestors([]model.Process{
			{
				ContainerContext: model.ContainerContext{ContainerID: "123"},
				FileEvent: model.FileEvent{
					PathnameStr: "/var/123456789/script.sh",
					FileFields: model.FileFields{
						PathKey: model.PathKey{
							Inode: 1,
						},
					},
				},
			},
		})

		wanted = &ActivityTree{
			ProcessNodes: []*ProcessNode{
				{
					Process: ProcessInfo{
						FileEvent: model.FileEvent{
							PathnameStr: "/tmp/123456789/script.sh",
						},
					},
				},
			},
		}

		_, newEntry, err = tree.CreateProcessNode(event.ProcessCacheEntry, "tag", Runtime, true, nil)
		assert.NoError(t, err)
		assert.True(t, newEntry)
		assertTreeEqual(t, wanted, tree)
	})
}

func TestEvictUnusedNodes_ProcessCacheProtection(t *testing.T) {
	t.Run("expired_node_gets_evicted_when_not_in_process_cache", func(t *testing.T) {
		// Create an activity tree with a process node that has an old timestamp
		tree := &ActivityTree{
			validator: activityTreeInsertTestValidator{},
			Stats:     NewActivityTreeNodeStats(),
		}

		testTagID := tree.GetOrInsertImageTag("test-tag")

		// Create a process node with an old "last seen" timestamp
		oldTime := time.Now().Add(-2 * time.Hour)
		processNode := &ProcessNode{
			NodeBase: NewNodeBase(),
			Process: ProcessInfo{
				FileEvent: model.FileEvent{
					PathnameStr: "/usr/bin/expired",
				},
			},
		}
		processNode.AppendImageTagID(testTagID, oldTime)
		tree.ProcessNodes = []*ProcessNode{processNode}

		// Set eviction time to 1 hour ago (node should be evicted)
		evictionTime := time.Now().Add(-1 * time.Hour)

		// Empty process cache (node is not active)
		filepathsInProcessCache := map[ImageProcessKey]bool{}

		// Perform eviction
		evicted := tree.EvictUnusedNodes(evictionTime, filepathsInProcessCache, "test-image", false)

		// The node should be evicted since it's not in the process cache
		assert.Equal(t, 1, evicted, "Expected 1 node to be evicted")
		assert.Empty(t, tree.ProcessNodes, "Expected process node to be removed from tree")
	})

	t.Run("expired_node_gets_protected_when_in_process_cache", func(t *testing.T) {
		// Create an activity tree with a process node that has an old timestamp
		tree := &ActivityTree{
			validator: activityTreeInsertTestValidator{},
			Stats:     NewActivityTreeNodeStats(),
		}

		testTagID := tree.GetOrInsertImageTag("test-tag")

		// Create a process node with an old "last seen" timestamp
		oldTime := time.Now().Add(-2 * time.Hour)
		processNode := &ProcessNode{
			NodeBase: NewNodeBase(),
			Process: ProcessInfo{
				FileEvent: model.FileEvent{
					PathnameStr: "/usr/bin/protected",
				},
			},
		}

		processNode.AppendImageTagID(testTagID, oldTime)
		tree.ProcessNodes = []*ProcessNode{processNode}

		// Set eviction time to 1 hour ago (node would normally be evicted)
		evictionTime := time.Now().Add(-1 * time.Hour)

		// Process cache contains this filepath (node is active)
		filepathsInProcessCache := map[ImageProcessKey]bool{
			{ImageName: "test-image", ImageTag: "test-tag", Filepath: "/usr/bin/protected"}: true,
		}

		// Perform eviction
		evicted := tree.EvictUnusedNodes(evictionTime, filepathsInProcessCache, "test-image", false)

		// The node should NOT be evicted since it's in the process cache
		assert.Equal(t, 0, evicted, "Expected 0 nodes to be evicted")
		assert.Len(t, tree.ProcessNodes, 1, "Expected process node to remain in tree")

		// Verify that the LastSeen timestamp was updated to protect the node
		_, lastSeen, exists := processNode.GetSeenTimes(testTagID)
		assert.True(t, exists, "Expected image tag to still exist")
		assert.Greater(t, lastSeen, evictionTime.UnixNano(), "Expected LastSeen to be updated to current time")
	})

	t.Run("mixed_scenario_some_protected_some_evicted", func(t *testing.T) {
		// Create an activity tree with multiple process nodes
		tree := &ActivityTree{
			validator: activityTreeInsertTestValidator{},
			Stats:     NewActivityTreeNodeStats(),
		}

		// Create process nodes with old timestamps
		oldTime := time.Now().Add(-2 * time.Hour)

		testTagID := tree.GetOrInsertImageTag("test-tag")

		protectedNode := &ProcessNode{
			NodeBase: NewNodeBase(),
			Process: ProcessInfo{
				FileEvent: model.FileEvent{
					PathnameStr: "/usr/bin/protected",
				},
			},
		}

		protectedNode.AppendImageTagID(testTagID, oldTime)

		expiredNode := &ProcessNode{
			NodeBase: NewNodeBase(),
			Process: ProcessInfo{
				FileEvent: model.FileEvent{
					PathnameStr: "/usr/bin/expired",
				},
			},
		}

		expiredNode.AppendImageTagID(testTagID, oldTime)

		tree.ProcessNodes = []*ProcessNode{protectedNode, expiredNode}

		// Set eviction time to 1 hour ago
		evictionTime := time.Now().Add(-1 * time.Hour)

		// Process cache only contains the protected filepath
		filepathsInProcessCache := map[ImageProcessKey]bool{
			{ImageName: "test-image", ImageTag: "test-tag", Filepath: "/usr/bin/protected"}: true,
		}

		// Perform eviction
		evicted := tree.EvictUnusedNodes(evictionTime, filepathsInProcessCache, "test-image", false)

		// Only the expired node should be evicted
		assert.Equal(t, 1, evicted, "Expected 1 node to be evicted")
		assert.Len(t, tree.ProcessNodes, 1, "Expected 1 process node to remain in tree")
		assert.Equal(t, "/usr/bin/protected", tree.ProcessNodes[0].Process.FileEvent.PathnameStr, "Expected protected node to remain")

		// Verify that the protected node's timestamp was updated
		_, lastSeen, exists := tree.ProcessNodes[0].GetSeenTimes(testTagID)
		assert.True(t, exists, "Expected image tag to still exist")
		assert.Greater(t, lastSeen, evictionTime.UnixNano(), "Expected LastSeen to be updated to current time")
	})

	t.Run("node_with_multiple_image_tags_partial_protection", func(t *testing.T) {
		// Test scenario where a node has multiple image tags, some expired, some not
		tree := &ActivityTree{
			validator: activityTreeInsertTestValidator{},
			Stats:     NewActivityTreeNodeStats(),
		}

		// Create a process node with multiple image tags at different times
		veryOldTime := time.Now().Add(-3 * time.Hour)
		oldTime := time.Now().Add(-2 * time.Hour)
		recentTime := time.Now().Add(-30 * time.Minute)

		veryOldTagID := tree.GetOrInsertImageTag("very-old-tag")
		oldTagID := tree.GetOrInsertImageTag("old-tag")
		recentTagID := tree.GetOrInsertImageTag("recent-tag")
		testTagID := tree.GetOrInsertImageTag("test-tag")

		processNode := &ProcessNode{
			NodeBase: NewNodeBase(),
			Process: ProcessInfo{
				FileEvent: model.FileEvent{
					PathnameStr: "/usr/bin/multi-tag",
				},
			},
		}

		processNode.AppendImageTagID(veryOldTagID, veryOldTime)
		processNode.AppendImageTagID(oldTagID, oldTime)
		processNode.AppendImageTagID(recentTagID, recentTime)
		processNode.AppendImageTagID(testTagID, oldTime) // Add the tag of the running process that can be refreshed
		tree.ProcessNodes = []*ProcessNode{processNode}

		// Set eviction time to 1 hour ago (very-old-tag and old-tag should be evicted)
		evictionTime := time.Now().Add(-1 * time.Hour)

		// Process cache contains this filepath (node is active)
		filepathsInProcessCache := map[ImageProcessKey]bool{
			{ImageName: "test-image", ImageTag: "test-tag", Filepath: "/usr/bin/multi-tag"}: true,
		}

		// Perform eviction
		evicted := tree.EvictUnusedNodes(evictionTime, filepathsInProcessCache, "test-image", false)

		// The node should NOT be evicted, but expired tags should be refreshed
		assert.Equal(t, 0, evicted, "Expected 0 nodes to be evicted")
		assert.Len(t, tree.ProcessNodes, 1, "Expected process node to remain in tree")

		// Verify that only the image tag of the running process was refreshed
		node := tree.ProcessNodes[0]
		_, _, veryOldExists := node.GetSeenTimes(veryOldTagID)
		_, _, oldExists := node.GetSeenTimes(oldTagID)
		_, recentLastSeen, recentExists := node.GetSeenTimes(recentTagID)
		_, testLastSeen, testExists := node.GetSeenTimes(testTagID)

		// The very-old-tag and old-tag should have been evicted since they weren't refreshed
		assert.False(t, veryOldExists, "Expected very-old-tag to be evicted")
		assert.False(t, oldExists, "Expected old-tag to be evicted")
		assert.True(t, recentExists, "Expected recent-tag to still exist")
		assert.True(t, testExists, "Expected test-tag to still exist")

		// The test-tag should have been refreshed to current time (it's the tag of the running process)
		assert.Greater(t, testLastSeen, evictionTime.UnixNano(), "Expected test-tag LastSeen to be updated")
		// Recent tag should remain unchanged since it wasn't expired
		assert.Equal(t, recentTime.UnixNano(), recentLastSeen, "Expected recent-tag LastSeen to remain unchanged")
	})

	t.Run("each_image_tag_is_protected_by_its_own_running_processes", func(t *testing.T) {
		tree := &ActivityTree{
			validator: activityTreeInsertTestValidator{},
			Stats:     NewActivityTreeNodeStats(),
		}

		oldTime := time.Now().Add(-2 * time.Hour)
		stoppedTagID := tree.GetOrInsertImageTag("15.4")
		runningTagID := tree.GetOrInsertImageTag("16.1")

		processNode := &ProcessNode{
			NodeBase: NewNodeBase(),
			Process: ProcessInfo{
				FileEvent: model.FileEvent{
					PathnameStr: "/usr/lib/postgresql/bin/postgres",
				},
			},
		}
		processNode.AppendImageTagID(stoppedTagID, oldTime)
		processNode.AppendImageTagID(runningTagID, oldTime)
		tree.ProcessNodes = []*ProcessNode{processNode}

		evictionTime := time.Now().Add(-1 * time.Hour)

		// Only a 16.1 container is running postgres
		filepathsInProcessCache := map[ImageProcessKey]bool{
			{ImageName: "postgres", ImageTag: "16.1", Filepath: "/usr/lib/postgresql/bin/postgres"}: true,
		}

		evicted := tree.EvictUnusedNodes(evictionTime, filepathsInProcessCache, "postgres", false)

		assert.Equal(t, 0, evicted, "Expected the node of a running process to be kept")
		assert.Len(t, tree.ProcessNodes, 1, "Expected process node to remain in tree")

		_, _, stoppedExists := processNode.GetSeenTimes(stoppedTagID)
		_, runningLastSeen, runningExists := processNode.GetSeenTimes(runningTagID)
		assert.False(t, stoppedExists, "Expected the tag without running process to be evicted")
		assert.True(t, runningExists, "Expected the tag of the running process to still exist")
		assert.Greater(t, runningLastSeen, evictionTime.UnixNano(), "Expected the tag of the running process to be refreshed")
	})

	t.Run("empty_process_cache_allows_normal_eviction", func(t *testing.T) {
		// Test that when process cache is empty, normal eviction behavior occurs
		tree := &ActivityTree{
			validator: activityTreeInsertTestValidator{},
			Stats:     NewActivityTreeNodeStats(),
		}

		// Create multiple process nodes with old timestamps
		oldTime := time.Now().Add(-2 * time.Hour)

		node1 := &ProcessNode{
			NodeBase: NewNodeBase(),
			Process: ProcessInfo{
				FileEvent: model.FileEvent{
					PathnameStr: "/usr/bin/node1",
				},
			},
		}
		testTagID := uint64(666)
		node1.AppendImageTagID(testTagID, oldTime)

		node2 := &ProcessNode{
			NodeBase: NewNodeBase(),
			Process: ProcessInfo{
				FileEvent: model.FileEvent{
					PathnameStr: "/usr/bin/node2",
				},
			},
		}
		node2.AppendImageTagID(testTagID, oldTime)

		tree.ProcessNodes = []*ProcessNode{node1, node2}

		// Set eviction time to 1 hour ago
		evictionTime := time.Now().Add(-1 * time.Hour)

		// Empty process cache
		filepathsInProcessCache := map[ImageProcessKey]bool{}

		// Perform eviction
		evicted := tree.EvictUnusedNodes(evictionTime, filepathsInProcessCache, "test-image", false)

		// Both nodes should be evicted
		assert.Equal(t, 2, evicted, "Expected 2 nodes to be evicted")
		assert.Empty(t, tree.ProcessNodes, "Expected all process nodes to be removed from tree")
	})
}

// The kernel delivers a syscall mask that only grows and is never reset between sends, so re-delivering
// an unchanged mask must report no new syscalls.
func TestInsertSyscalls_AccumulatingMask(t *testing.T) {
	newSyscallsEvent := func(syscalls ...int) *model.Event {
		evt := &model.Event{
			BaseEvent: model.BaseEvent{FieldHandlers: &model.FakeFieldHandlers{}},
		}
		for _, s := range syscalls {
			evt.Syscalls.Syscalls = append(evt.Syscalls.Syscalls, model.Syscall(s))
		}
		return evt
	}

	pn := &ProcessNode{NodeBase: NewNodeBase()}
	stats := NewActivityTreeNodeStats()
	syscallMask := make(map[int]int)
	const tagID = uint64(1)

	newEntry, nodes := pn.InsertSyscalls(newSyscallsEvent(1, 2), tagID, syscallMask, stats, false)
	assert.True(t, newEntry, "the first delivery introduces new syscalls")
	require.Len(t, nodes, 2)
	assert.Same(t, &pn.Syscalls[1].NodeBase, nodes[0])
	assert.Same(t, &pn.Syscalls[2].NodeBase, nodes[1])
	assert.Len(t, pn.Syscalls, 2)

	newEntry, nodes = pn.InsertSyscalls(newSyscallsEvent(1, 2), tagID, syscallMask, stats, false)
	assert.False(t, newEntry, "re-delivering the same mask must not report new syscalls")
	require.Len(t, nodes, 2, "an existing syscall is returned with the event")
	assert.Same(t, &pn.Syscalls[1].NodeBase, nodes[0])
	assert.Same(t, &pn.Syscalls[2].NodeBase, nodes[1])
	assert.Len(t, pn.Syscalls, 2, "re-delivery must not duplicate nodes")

	newEntry, nodes = pn.InsertSyscalls(newSyscallsEvent(1, 2, 3), tagID, syscallMask, stats, false)
	assert.True(t, newEntry, "a grown mask reports the newly discovered syscall")
	require.Len(t, nodes, 3)
	assert.Same(t, &pn.Syscalls[1].NodeBase, nodes[0])
	assert.Same(t, &pn.Syscalls[2].NodeBase, nodes[1])
	assert.Same(t, &pn.Syscalls[3].NodeBase, nodes[2])
	assert.Len(t, pn.Syscalls, 3, "only the genuinely new syscall is added")
	assert.Equal(t, map[int]int{1: 1, 2: 2, 3: 3}, syscallMask)

	newEntry, nodes = pn.InsertSyscalls(newSyscallsEvent(4), tagID, syscallMask, stats, true)
	assert.True(t, newEntry, "a dry run still reports a syscall that is not in the tree")
	assert.Nil(t, nodes, "a dry run does not return syscall nodes")
	assert.NotContains(t, pn.Syscalls, 4)
}

func TestInsertCapabilitiesUsageEvent_ReturnsTouchedNodes(t *testing.T) {
	pn := &ProcessNode{NodeBase: NewNodeBase()}
	stats := NewActivityTreeNodeStats()
	const tagID = uint64(1)

	event := &model.Event{BaseEvent: model.BaseEvent{FieldHandlers: &model.FakeFieldHandlers{}}}
	event.CapabilitiesUsage.Attempted = (1 << unix.CAP_SYS_CHROOT) | (1 << unix.CAP_SYS_ADMIN)
	event.CapabilitiesUsage.Used = 1 << unix.CAP_SYS_CHROOT
	event.CapabilitiesUsage.AttemptedHostUserNS = 1 << unix.CAP_SYS_ADMIN

	newEntry, nodes := pn.InsertCapabilitiesUsageEvent(event, tagID, stats, false)
	assert.True(t, newEntry)
	require.Len(t, nodes, 2)
	assert.Same(t, &pn.Capabilities[0].NodeBase, nodes[0])
	assert.Same(t, &pn.Capabilities[1].NodeBase, nodes[1])
	assert.Equal(t, uint64(unix.CAP_SYS_CHROOT), pn.Capabilities[0].Capability)
	assert.Equal(t, uint64(unix.CAP_SYS_ADMIN), pn.Capabilities[1].Capability)

	newEntry, nodes = pn.InsertCapabilitiesUsageEvent(event, tagID, stats, false)
	assert.False(t, newEntry, "re-delivering the same capabilities must not report new nodes")
	require.Len(t, nodes, 2, "existing capability nodes are returned with the event")
	assert.Same(t, &pn.Capabilities[0].NodeBase, nodes[0])
	assert.Same(t, &pn.Capabilities[1].NodeBase, nodes[1])

	// CAP_NET_BIND_SERVICE is numbered below the two existing capabilities, so it is
	// visited first and the returned slice follows capability-number order.
	event.CapabilitiesUsage.Attempted |= 1 << unix.CAP_NET_BIND_SERVICE
	newEntry, nodes = pn.InsertCapabilitiesUsageEvent(event, tagID, stats, false)
	assert.True(t, newEntry)
	require.Len(t, nodes, 3)
	assert.Same(t, &pn.Capabilities[2].NodeBase, nodes[0])
	assert.Same(t, &pn.Capabilities[0].NodeBase, nodes[1])
	assert.Same(t, &pn.Capabilities[1].NodeBase, nodes[2])
	assert.Equal(t, uint64(unix.CAP_NET_BIND_SERVICE), pn.Capabilities[2].Capability)

	event.CapabilitiesUsage.Attempted = 1 << unix.CAP_NET_RAW
	newEntry, nodes = pn.InsertCapabilitiesUsageEvent(event, tagID, stats, true)
	assert.True(t, newEntry, "a dry run still reports a capability that is not in the tree")
	assert.Nil(t, nodes, "a dry run does not return capability nodes")
	assert.Len(t, pn.Capabilities, 3)
}

func TestSyscallsByImageTagID(t *testing.T) {
	tree := NewActivityTree(activityTreeInsertTestValidator{}, nil, "security_profile")

	v1 := tree.GetOrInsertImageTag("v1")
	v2 := tree.GetOrInsertImageTag("v2")
	now := time.Now()

	// A syscall shared by both processes of v1, one exclusive to each tag, and a node carrying
	// both tags at once.
	parent := &ProcessNode{NodeBase: NewNodeBase()}
	parent.Syscalls = map[int]*SyscallNode{
		1:  NewSyscallNode(1, now, v1, Runtime),
		60: NewSyscallNode(60, now, v2, Runtime),
	}
	child := &ProcessNode{NodeBase: NewNodeBase()}
	child.Syscalls = map[int]*SyscallNode{
		1: NewSyscallNode(1, now, v1, Runtime),
		2: NewSyscallNode(2, now, v1, Runtime),
	}
	shared := NewSyscallNode(257, now, v1, Runtime)
	shared.AppendImageTagID(v2, now)
	child.Syscalls[shared.Syscall] = shared

	parent.Children = []*ProcessNode{child}
	tree.ProcessNodes = []*ProcessNode{parent}

	rollup := tree.SyscallsByImageTagID()

	assert.Equal(t, []uint32{1, 2, 257}, rollup[v1], "v1 unions both processes and dedups syscall 1")
	assert.Equal(t, []uint32{60, 257}, rollup[v2], "v2 only sees its own syscalls plus the shared node")
}

// A node that only belongs to an evicted image tag must drop out of that tag's rollup.
func TestSyscallsByImageTagID_AfterImageTagEviction(t *testing.T) {
	tree := NewActivityTree(activityTreeInsertTestValidator{}, nil, "security_profile")

	v1 := tree.GetOrInsertImageTag("v1")
	now := time.Now()

	pn := &ProcessNode{NodeBase: NewNodeBase()}
	pn.AppendImageTagID(v1, now)
	pn.Syscalls = map[int]*SyscallNode{42: NewSyscallNode(42, now, v1, Runtime)}
	tree.ProcessNodes = []*ProcessNode{pn}

	require.Equal(t, []uint32{42}, tree.SyscallsByImageTagID()[v1])

	tree.EvictImageTag("v1")

	assert.Empty(t, tree.SyscallsByImageTagID()[v1], "an evicted image tag keeps no syscalls")
}

func TestProcessInfoMatches(t *testing.T) {
	node := ProcessNode{
		Process: ProcessInfo{
			FileEvent: model.FileEvent{PathnameStr: "/usr/bin/curl"},
			Argv0:     "curl",
			Argv:      []string{"-s", "https://example.com"},
		},
	}

	same := ProcessInfo{
		FileEvent: model.FileEvent{PathnameStr: "/usr/bin/curl"},
		Argv0:     "curl",
		Argv:      []string{"-s", "https://example.com"},
	}
	assert.True(t, node.MatchesProcessInfo(&same, false, false))
	assert.True(t, node.MatchesProcessInfo(&same, true, false))
	assert.True(t, node.Process.Matches(&same, true, false))

	differentPath := same
	differentPath.FileEvent.PathnameStr = "/usr/bin/wget"
	assert.False(t, node.MatchesProcessInfo(&differentPath, false, false))

	differentArgs := same
	differentArgs.Argv = []string{"-v", "https://example.com"}
	assert.True(t, node.MatchesProcessInfo(&differentArgs, false, false))
	assert.False(t, node.MatchesProcessInfo(&differentArgs, true, false))

	busybox := ProcessNode{
		Process: ProcessInfo{
			FileEvent: model.FileEvent{PathnameStr: "/bin/busybox"},
			Argv0:     "sh",
		},
	}
	busyboxSame := ProcessInfo{FileEvent: model.FileEvent{PathnameStr: "/bin/busybox"}, Argv0: "sh"}
	busyboxOther := ProcessInfo{FileEvent: model.FileEvent{PathnameStr: "/bin/busybox"}, Argv0: "ls"}
	assert.True(t, busybox.MatchesProcessInfo(&busyboxSame, false, false))
	assert.False(t, busybox.MatchesProcessInfo(&busyboxOther, false, false))

	entry := &model.Process{
		FileEvent: model.FileEvent{PathnameStr: "/usr/bin/curl"},
		Argv0:     "curl",
		Argv:      []string{"-s", "https://example.com"},
	}
	assert.True(t, node.Matches(entry, true, false))
}

func TestInsertionErrorType(t *testing.T) {
	cause := errors.New("cause")
	tests := []struct {
		name string
		err  error
		want string
	}{
		{"broken lineage", &model.ErrProcessBrokenLineage{Err: cause}, InsertionErrorBrokenLineage},
		{"broken lineage in the tree", ErrBrokenLineage, InsertionErrorBrokenLineage},
		{"no process context", model.ErrNoProcessContext, InsertionErrorNoProcessContext},
		{"path resolution", &path.ErrPathResolution{Err: cause}, InsertionErrorPathResolution},
		{"wrapped path resolution", fmt.Errorf("wrapped: %w", &path.ErrPathResolution{Err: cause}), InsertionErrorPathResolution},
		{"path resolution not critical", &path.ErrPathResolutionNotCritical{Err: cause}, InsertionErrorPathResolutionNotCritical},
		{"path resolution wrapping a non critical one", &path.ErrPathResolution{Err: fmt.Errorf("failed to resolve exec path: %w", &path.ErrPathResolutionNotCritical{Err: cause})}, InsertionErrorPathResolution},
		{"dns decoding", model.ErrFailedDNSPacketDecoding, InsertionErrorDNSDecoding},
		{"invalid generation type", fmt.Errorf("%w: %v", ErrInvalidGenerationType, 42), InsertionErrorInvalidGenerationType},
		{"process node not created", ErrProcessNodeNotCreated, InsertionErrorProcessNodeNotCreated},
		{"other", cause, InsertionErrorOther},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := InsertionErrorType(tt.err)
			assert.Equal(t, tt.want, got)
			assert.Contains(t, InsertionErrorTypes, got)
		})
	}
}

func TestEventInsertionError(t *testing.T) {
	brokenLineage := &model.ErrProcessBrokenLineage{Err: errors.New("missing parent")}
	critical := &path.ErrPathResolution{Err: errors.New("dentry not found")}
	notCritical := &path.ErrPathResolutionNotCritical{Err: errors.New("kernel mount")}
	unknown := errors.New("unknown")

	tests := []struct {
		name      string
		eventType model.EventType
		setError  func(event *model.Event)
		want      error
	}{
		{"no error", model.FileOpenEventType, func(*model.Event) {}, nil},
		{"broken lineage", model.FileOpenEventType, func(event *model.Event) { event.Error = brokenLineage }, nil},
		{"path of the opened file", model.FileOpenEventType, func(event *model.Event) {
			event.SetPathResolutionError(&event.Open.File, critical)
		}, critical},
		{"path of the opened file hidden by a later error", model.FileOpenEventType, func(event *model.Event) {
			event.SetPathResolutionError(&event.Open.File, critical)
			event.SetPathResolutionError(&event.ProcessCacheEntry.LinuxBinprm.FileEvent, notCritical)
		}, critical},
		{"path of the binary of an exec hidden by a broken lineage", model.ExecEventType, func(event *model.Event) {
			event.SetPathResolutionError(&event.ProcessCacheEntry.FileEvent, critical)
			event.Error = brokenLineage
		}, critical},
		{"path of another file", model.FileOpenEventType, func(event *model.Event) {
			event.SetPathResolutionError(&event.ProcessCacheEntry.LinuxBinprm.FileEvent, critical)
		}, nil},
		{"path of the opened file on a kernel-internal mount", model.FileOpenEventType, func(event *model.Event) {
			event.SetPathResolutionError(&event.Open.File, notCritical)
		}, nil},
		{"dentry path of the opened file on a kernel-internal mount", model.FileOpenEventType, func(event *model.Event) {
			event.Open.File.SetPathnameStr("/")
			event.SetPathResolutionError(&event.Open.File, notCritical)
		}, notCritical},
		{"path error of a dns event", model.DNSEventType, func(event *model.Event) {
			event.SetPathResolutionError(&event.ProcessCacheEntry.LinuxBinprm.FileEvent, notCritical)
		}, notCritical},
		{"no process context", model.FileOpenEventType, func(event *model.Event) { event.Error = model.ErrNoProcessContext }, nil},
		{"unknown error", model.FileOpenEventType, func(event *model.Event) { event.Error = unknown }, unknown},
		{"dns decoding", model.DNSEventType, func(event *model.Event) { event.Error = model.ErrFailedDNSPacketDecoding }, model.ErrFailedDNSPacketDecoding},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			event := model.NewFakeEvent()
			event.Type = uint32(tt.eventType)
			event.ProcessCacheEntry = model.NewPlaceholderProcessCacheEntry(42, 42, false)
			event.ProcessContext = &event.ProcessCacheEntry.ProcessContext
			tt.setError(event)

			assert.Equal(t, tt.want, EventInsertionError(event))
		})
	}
}

// newCookieTestShim returns the container shim, outside of the container, that starts the lineage of the test entries
func newCookieTestShim() *model.ProcessCacheEntry {
	shim := model.NewPlaceholderProcessCacheEntry(1, 1, false)
	shim.FileEvent.PathnameStr = "/usr/bin/containerd-shim-runc-v2"
	shim.FileEvent.Inode = 1
	return shim
}

// newCookieTestEntry returns a process of the container, whose cookie and exec time derive from its pid
func newCookieTestEntry(pid uint32, pathname string, ancestor *model.ProcessCacheEntry) *model.ProcessCacheEntry {
	entry := model.NewPlaceholderProcessCacheEntry(pid, pid, false)
	entry.ContainerContext.ContainerID = "123"
	entry.FileEvent.PathnameStr = pathname
	entry.FileEvent.Inode = uint64(pid)
	entry.FileEvent.MountID = 1
	entry.Cookie = uint64(pid)
	entry.ExecTime = time.Unix(int64(pid), 0)
	if ancestor != nil {
		entry.Ancestor = ancestor
		entry.Parent = &ancestor.Process
	}
	return entry
}

func TestActivityTree_BrokenLineageCookies(t *testing.T) {
	tree := NewActivityTree(activityTreeInsertTestValidator{}, nil, "test")

	// the lineage of these entries breaks at /bin/foo, inside of the container
	brokenParent := newCookieTestEntry(10, "/bin/foo", nil)
	brokenChild := newCookieTestEntry(11, "/bin/bar", brokenParent)
	brokenSibling := newCookieTestEntry(12, "/bin/baz", brokenParent)

	_, _, err := tree.CreateProcessNode(brokenChild, "tag", Runtime, false, nil)
	require.ErrorIs(t, err, ErrBrokenLineage)

	node, newNode, err := tree.CreateProcessNode(newCookieTestEntry(11, "/bin/bar", newCookieTestEntry(10, "/bin/foo", newCookieTestShim())), "tag", Runtime, false, nil)
	require.NoError(t, err)
	require.True(t, newNode)

	found, newNode, err := tree.CreateProcessNode(brokenChild, "tag", Runtime, false, nil)
	require.NoError(t, err)
	assert.False(t, newNode)
	assert.Same(t, node, found)

	otherTagID := tree.GetOrInsertImageTag("other")
	found, _, err = tree.CreateProcessNode(brokenChild, "other", Runtime, true, nil)
	require.NoError(t, err)
	assert.Same(t, node, found)
	assert.False(t, node.HasImageTag(otherTagID))

	sibling, newNode, err := tree.CreateProcessNode(brokenSibling, "tag", Runtime, false, nil)
	require.NoError(t, err)
	assert.True(t, newNode)
	require.Len(t, tree.ProcessNodes, 1)
	assert.Same(t, tree.ProcessNodes[0], sibling.Parent)

	require.Positive(t, tree.EvictUnusedNodes(time.Now(), nil, "", false))
	_, _, err = tree.CreateProcessNode(brokenChild, "tag", Runtime, false, nil)
	assert.ErrorIs(t, err, ErrBrokenLineage)
}

func TestActivityTree_BrokenLineageCookiesAfterRebase(t *testing.T) {
	tree := NewActivityTree(activityTreeInsertTestValidator{}, nil, "test")
	parent := newCookieTestEntry(10, "/bin/foo", newCookieTestShim())

	_, _, err := tree.CreateProcessNode(newCookieTestEntry(12, "/bin/baz", parent), "tag", Runtime, false, nil)
	require.NoError(t, err)

	// /bin/baz turns out to be executed by /bin/bar, which is inserted above it
	execed := newCookieTestEntry(13, "/bin/baz", newCookieTestEntry(11, "/bin/bar", parent))
	execed.IsExecExec = true
	_, _, err = tree.CreateProcessNode(execed, "tag", Runtime, false, nil)
	require.NoError(t, err)
	require.Len(t, tree.ProcessNodes, 1)
	require.Len(t, tree.ProcessNodes[0].Children, 1)
	rebased := tree.ProcessNodes[0].Children[0]
	require.Equal(t, "/bin/bar", rebased.Process.FileEvent.PathnameStr)

	// the lineage of this entry breaks at /bin/bar, inside of the container
	node, newNode, err := tree.CreateProcessNode(newCookieTestEntry(14, "/bin/qux", newCookieTestEntry(11, "/bin/bar", nil)), "tag", Runtime, false, nil)
	require.NoError(t, err)
	assert.True(t, newNode)
	assert.Same(t, rebased, node.Parent)
}

func TestActivityTree_BrokenLineageCookiesAfterRebaseMerge(t *testing.T) {
	tree := NewActivityTree(activityTreeInsertTestValidator{}, nil, "test")
	parent := newCookieTestEntry(10, "/bin/foo", newCookieTestShim())
	bar := newCookieTestEntry(11, "/bin/bar", parent)

	_, _, err := tree.CreateProcessNode(bar, "tag", Runtime, false, nil)
	require.NoError(t, err)
	execed := newCookieTestEntry(12, "/bin/qux", newCookieTestEntry(12, "/bin/baz", parent))
	execed.IsExecExec = true
	_, _, err = tree.CreateProcessNode(execed, "tag", Runtime, false, nil)
	require.NoError(t, err)
	require.Len(t, tree.ProcessNodes[0].Children, 2)
	merged := tree.ProcessNodes[0].Children[1]
	require.Equal(t, "/bin/baz", merged.Process.FileEvent.PathnameStr)

	// /bin/baz turns out to be a child of /bin/bar: the existing /bin/baz node is moved below it
	execed = newCookieTestEntry(14, "/bin/qux", newCookieTestEntry(13, "/bin/baz", bar))
	execed.IsExecExec = true
	_, _, err = tree.CreateProcessNode(execed, "tag", Runtime, false, nil)
	require.NoError(t, err)
	require.Len(t, tree.ProcessNodes[0].Children, 1)
	require.Len(t, tree.ProcessNodes[0].Children[0].Children, 1)
	require.Same(t, merged, tree.ProcessNodes[0].Children[0].Children[0])

	// the lineage of this entry breaks at /bin/baz, inside of the container
	node, newNode, err := tree.CreateProcessNode(newCookieTestEntry(15, "/bin/quux", newCookieTestEntry(13, "/bin/baz", nil)), "tag", Runtime, false, nil)
	require.NoError(t, err)
	assert.True(t, newNode)
	assert.Same(t, merged, node.Parent)
}

func TestActivityTree_BrokenLineageCookiesSameBinary(t *testing.T) {
	tree := NewActivityTree(activityTreeInsertTestValidator{}, nil, "test")
	node, _, err := tree.CreateProcessNode(newCookieTestEntry(10, "/bin/foo", newCookieTestShim()), "tag", Runtime, false, nil)
	require.NoError(t, err)

	// /bin/foo executes itself again, and the lineage breaks at its previous execution
	reexec := newCookieTestEntry(10, "/bin/foo", newCookieTestEntry(10, "/bin/foo", nil))
	reexec.Cookie = 100
	reexec.ExecTime = time.Unix(100, 0)

	found, newNode, err := tree.CreateProcessNode(reexec, "tag", Runtime, false, nil)
	require.NoError(t, err)
	assert.False(t, newNode)
	assert.Same(t, node, found)

	child, newNode, err := tree.CreateProcessNode(newCookieTestEntry(11, "/bin/bar", reexec), "tag", Runtime, false, nil)
	require.NoError(t, err)
	assert.True(t, newNode)
	assert.Same(t, node, child.Parent)
}

func TestActivityTree_BrokenLineageCookiesAfterEviction(t *testing.T) {
	for _, tt := range []struct {
		name  string
		evict func(t *testing.T, tree *ActivityTree)
	}{
		{"unused nodes", func(t *testing.T, tree *ActivityTree) {
			inProcessCache := map[ImageProcessKey]bool{{ImageTag: "v1", Filepath: "/bin/foo"}: true}
			require.Positive(t, tree.EvictUnusedNodes(time.Now(), inProcessCache, "", false))
		}},
		{"image tag", func(_ *testing.T, tree *ActivityTree) {
			tree.EvictImageTag("v2")
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tree := NewActivityTree(activityTreeInsertTestValidator{}, nil, "test")
			kept, _, err := tree.CreateProcessNode(newCookieTestEntry(10, "/bin/foo", newCookieTestShim()), "v1", Runtime, false, nil)
			require.NoError(t, err)
			_, _, err = tree.CreateProcessNode(newCookieTestEntry(20, "/bin/baz", newCookieTestShim()), "v2", Runtime, false, nil)
			require.NoError(t, err)

			tt.evict(t, tree)
			require.Len(t, tree.ProcessNodes, 1)
			require.Same(t, kept, tree.ProcessNodes[0])

			// the lineage of these entries breaks at their parent, inside of the container
			child, _, err := tree.CreateProcessNode(newCookieTestEntry(11, "/bin/bar", newCookieTestEntry(10, "/bin/foo", nil)), "v1", Runtime, false, nil)
			require.NoError(t, err)
			assert.Same(t, kept, child.Parent)
			_, _, err = tree.CreateProcessNode(newCookieTestEntry(21, "/bin/qux", newCookieTestEntry(20, "/bin/baz", nil)), "v2", Runtime, false, nil)
			assert.ErrorIs(t, err, ErrBrokenLineage)
		})
	}
}

func TestActivityTree_UnattributedActivity(t *testing.T) {
	// the lineage of this entry breaks at its parent, inside of the container
	parent := model.NewPlaceholderProcessCacheEntry(10, 10, false)
	parent.ContainerContext.ContainerID = "123"
	entry := model.NewPlaceholderProcessCacheEntry(11, 11, false)
	entry.ContainerContext.ContainerID = "123"
	entry.FileEvent.PathnameStr = "/bin/bar"
	entry.FileEvent.Inode = 11
	entry.FileEvent.MountID = 1
	entry.Ancestor = parent
	entry.Parent = &parent.Process

	newEvent := func(eventType model.EventType, timestamp time.Time) *model.Event {
		evt := &model.Event{
			BaseEvent: model.BaseEvent{
				Type:              uint32(eventType),
				Timestamp:         timestamp,
				FieldHandlers:     &model.FakeFieldHandlers{},
				ProcessContext:    &entry.ProcessContext,
				ProcessCacheEntry: entry,
			},
		}
		evt.Syscalls.Syscalls = []model.Syscall{1, 2}
		return evt
	}

	t.Run("disabled", func(t *testing.T) {
		tree := NewActivityTree(activityTreeInsertTestValidator{}, nil, "test")

		_, _, _, err := tree.Insert(newEvent(model.SyscallsEventType, time.Now()), true, "v1", Runtime, nil)
		assert.ErrorIs(t, err, ErrBrokenLineage)
		assert.Nil(t, tree.UnattributedActivity)
	})

	t.Run("network flows age out while recent activity keeps the bucket", func(t *testing.T) {
		tree := NewActivityTree(activityTreeInsertTestValidator{}, nil, "test")
		tree.KeepUnattributedActivity = true
		flowEvent := newEvent(model.NetworkFlowMonitorEventType, time.Now().Add(-time.Hour))
		flowEvent.NetworkFlowMonitor.Flows = []model.Flow{{L4Protocol: 6}}
		_, _, _, err := tree.Insert(flowEvent, true, "v1", Runtime, nil)
		require.NoError(t, err)
		_, _, _, err = tree.Insert(newEvent(model.SyscallsEventType, time.Now()), true, "v1", Runtime, nil)
		require.NoError(t, err)
		require.NotNil(t, tree.UnattributedActivity)
		require.Len(t, tree.UnattributedActivity.NetworkDevices, 1)
		sizeBefore := tree.Stats.SizeBytes

		tree.EvictUnusedNodes(time.Now().Add(-time.Minute), nil, "", false)

		require.NotNil(t, tree.UnattributedActivity)
		assert.Empty(t, tree.UnattributedActivity.NetworkDevices)
		assert.Less(t, tree.Stats.SizeBytes, sizeBefore)
	})

	newFailedBind := func() *model.Event {
		evt := newEvent(model.BindEventType, time.Now())
		evt.Bind.AddrFamily = unix.AF_INET
		evt.Bind.SyscallEvent.Retval = -1
		return evt
	}

	t.Run("an event without activity leaves no bucket", func(t *testing.T) {
		tree := NewActivityTree(activityTreeInsertTestValidator{}, nil, "test")
		tree.KeepUnattributedActivity = true

		_, _, _, err := tree.Insert(newFailedBind(), true, "v1", Runtime, nil)

		assert.ErrorIs(t, err, ErrBrokenLineage)
		assert.Nil(t, tree.UnattributedActivity)
		assert.True(t, tree.IsEmpty())
		assert.Zero(t, tree.Stats.SizeBytes)
	})

	t.Run("the bucket goes once its activity ages out", func(t *testing.T) {
		tree := NewActivityTree(activityTreeInsertTestValidator{}, nil, "test")
		tree.KeepUnattributedActivity = true
		_, _, _, err := tree.Insert(newEvent(model.SyscallsEventType, time.Now().Add(-time.Hour)), true, "v1", Runtime, nil)
		require.NoError(t, err)
		_, _, _, err = tree.Insert(newFailedBind(), true, "v1", Runtime, nil)
		require.NoError(t, err)
		require.NotNil(t, tree.UnattributedActivity)

		assert.Equal(t, 1, tree.EvictUnusedNodes(time.Now().Add(-time.Minute), nil, "", false))
		assert.Nil(t, tree.UnattributedActivity)
	})

	tree := NewActivityTree(activityTreeInsertTestValidator{}, nil, "test")
	tree.KeepUnattributedActivity = true

	_, _, _, err := tree.Insert(newEvent(model.ExecEventType, time.Now()), true, "v1", Runtime, nil)
	assert.ErrorIs(t, err, ErrBrokenLineage, "an exec can't be kept without its process")
	assert.Nil(t, tree.UnattributedActivity)

	inserted, node, _, err := tree.Insert(newEvent(model.SyscallsEventType, time.Now()), true, "v1", Runtime, nil)
	require.NoError(t, err)
	assert.True(t, inserted)
	require.NotNil(t, tree.UnattributedActivity)
	assert.Same(t, tree.UnattributedActivity, node)
	assert.Empty(t, tree.ProcessNodes)
	assert.False(t, tree.IsEmpty())
	assert.Equal(t, []uint32{1, 2}, tree.SyscallsByImageTagID()[tree.GetImageTagID("v1")])

	graph := tree.PrepareGraphData("test", "", nil)
	graphNode := graph.Nodes[utils.NewGraphID(utils.NewNodeIDFromPtr(node))]
	require.NotNil(t, graphNode)
	assert.Contains(t, graphNode.Label, "Unattributed activity")
	assert.Len(t, graph.SubGraphs, 1, "its syscalls")

	inserted, _, _, err = tree.Insert(newEvent(model.SyscallsEventType, time.Now()), true, "v1", Runtime, nil)
	require.NoError(t, err)
	assert.False(t, inserted, "the syscalls are already known")

	tree.recomputeSizeBytes()
	require.Positive(t, tree.Stats.SizeBytes)
	tree.EvictImageTag("v1")
	assert.Nil(t, tree.UnattributedActivity)
	assert.True(t, tree.IsEmpty())
	assert.Zero(t, tree.Stats.SizeBytes)

	_, _, _, err = tree.Insert(newEvent(model.SyscallsEventType, time.Now().Add(-time.Hour)), true, "v2", Runtime, nil)
	require.NoError(t, err)
	require.NotNil(t, tree.UnattributedActivity)
	tree.recomputeSizeBytes()
	require.Positive(t, tree.Stats.SizeBytes)
	assert.Equal(t, 1, tree.EvictUnusedNodes(time.Now().Add(-time.Minute), nil, "", false), "the manager only purges its sample cookies when nodes are evicted")
	assert.Nil(t, tree.UnattributedActivity)
	assert.Zero(t, tree.Stats.SizeBytes)
}

func TestInsertReturnsActivityNodes(t *testing.T) {
	tree := NewActivityTree(activityTreeInsertTestValidator{}, nil, "security_profile")
	event := newExecTestEventWithAncestors([]model.Process{
		{
			ContainerContext: model.ContainerContext{ContainerID: "123"},
			FileEvent: model.FileEvent{
				PathnameStr: "/bin/app",
				FileFields:  model.FileFields{PathKey: model.PathKey{Inode: 1}},
			},
		},
	})

	inserted, proc, nodes, err := tree.Insert(event, true, "v1", Runtime, nil)
	require.NoError(t, err)
	require.True(t, inserted)
	require.NotNil(t, proc)
	require.Equal(t, []*NodeBase{&proc.NodeBase}, nodes)

	inserted, proc2, nodes, err := tree.Insert(event, true, "v1", Runtime, nil)
	require.NoError(t, err)
	assert.False(t, inserted)
	require.Same(t, proc, proc2)
	require.Equal(t, []*NodeBase{&proc.NodeBase}, nodes)

	event.Type = uint32(model.FileOpenEventType)
	event.Open.File = model.FileEvent{IsPathnameStrResolved: true, PathnameStr: "/tmp/foo"}
	inserted, proc2, nodes, err = tree.Insert(event, true, "v1", Runtime, nil)
	require.NoError(t, err)
	assert.True(t, inserted)
	require.Same(t, proc, proc2)
	require.Len(t, nodes, 1)
	leaf := proc.Files["tmp"].Children["foo"]
	require.NotNil(t, leaf)
	assert.Same(t, &leaf.NodeBase, nodes[0])

	inserted, _, again, err := tree.Insert(event, true, "v1", Runtime, nil)
	require.NoError(t, err)
	assert.False(t, inserted)
	require.Equal(t, nodes, again)

	event.Type = uint32(model.DNSEventType)
	event.DNS.Question.Name = "example.com"
	event.DNS.Question.Type = 1
	inserted, _, nodes, err = tree.Insert(event, true, "v1", Runtime, nil)
	require.NoError(t, err)
	assert.True(t, inserted)
	dnsNode := proc.DNSNames["example.com"]
	require.NotNil(t, dnsNode)
	require.Equal(t, []*NodeBase{&dnsNode.Requests[0].NodeBase}, nodes)

	inserted, _, again, err = tree.Insert(event, true, "v1", Runtime, nil)
	require.NoError(t, err)
	assert.False(t, inserted)
	require.Equal(t, nodes, again)

	event.Type = uint32(model.BindEventType)
	event.Bind.AddrFamily = unix.AF_INET
	event.Bind.Addr.Port = 80
	inserted, _, nodes, err = tree.Insert(event, true, "v1", Runtime, nil)
	require.NoError(t, err)
	assert.True(t, inserted)
	require.Len(t, proc.Sockets, 1)
	require.Len(t, proc.Sockets[0].Bind, 1)
	require.Equal(t, []*NodeBase{&proc.Sockets[0].Bind[0].NodeBase}, nodes)

	event.Type = uint32(model.SyscallsEventType)
	event.Syscalls.Syscalls = []model.Syscall{1, 2}
	inserted, _, nodes, err = tree.Insert(event, true, "v1", Runtime, nil)
	require.NoError(t, err)
	assert.True(t, inserted)
	require.Equal(t, []*NodeBase{&proc.Syscalls[1].NodeBase, &proc.Syscalls[2].NodeBase}, nodes)

	inserted, _, again, err = tree.Insert(event, true, "v1", Runtime, nil)
	require.NoError(t, err)
	assert.False(t, inserted)
	require.Equal(t, nodes, again)

	event.Type = uint32(model.CapabilitiesEventType)
	event.CapabilitiesUsage.Attempted = (1 << unix.CAP_SYS_CHROOT) | (1 << unix.CAP_SYS_ADMIN)
	event.CapabilitiesUsage.Used = 1 << unix.CAP_SYS_CHROOT
	inserted, _, nodes, err = tree.Insert(event, true, "v1", Runtime, nil)
	require.NoError(t, err)
	assert.True(t, inserted)
	require.Len(t, nodes, 2)

	inserted, _, again, err = tree.Insert(event, true, "v1", Runtime, nil)
	require.NoError(t, err)
	assert.False(t, inserted)
	require.Equal(t, nodes, again)
	assert.Same(t, &proc.Capabilities[0].NodeBase, again[0])
	assert.Same(t, &proc.Capabilities[1].NodeBase, again[1])

	event.Type = uint32(model.FileMountEventType)
	event.Mount.Mount.Path = "/data"
	event.Mount.Mount.RootStr = "/"
	event.Mount.Mount.FSType = "ext4"
	inserted, _, nodes, err = tree.Insert(event, true, "v1", Runtime, nil)
	require.NoError(t, err)
	assert.True(t, inserted)
	require.Len(t, tree.Mounts, 1)
	require.Equal(t, []*NodeBase{&tree.Mounts[0].NodeBase}, nodes)

	inserted, _, again, err = tree.Insert(event, true, "v1", Runtime, nil)
	require.NoError(t, err)
	assert.False(t, inserted)
	require.Equal(t, nodes, again)

	event.Mount.Mount.MountFlags = 1
	inserted, _, nodes, err = tree.Insert(event, true, "v1", Runtime, nil)
	require.NoError(t, err)
	assert.True(t, inserted)
	require.Len(t, nodes, 1)
	require.Len(t, tree.Mounts, 2)
	assert.Same(t, &tree.Mounts[1].NodeBase, nodes[0])
}

type countRecorder struct {
	statsd.NoOpClient
	counts map[string]map[string]int64
}

func (r *countRecorder) Count(name string, value int64, tags []string, _ float64) error {
	if r.counts == nil {
		r.counts = make(map[string]map[string]int64)
	}
	if r.counts[name] == nil {
		r.counts[name] = make(map[string]int64)
	}
	r.counts[name][strings.Join(tags, ",")] += value
	return nil
}

func TestStatsSendStatsEventProcessedTags(t *testing.T) {
	stats := NewActivityTreeNodeStats()
	stats.counts[model.FileOpenEventType].processedCount.Add(3)
	stats.counts[model.ExecEventType].processedCount.Add(2)

	recorder := &countRecorder{}
	require.NoError(t, stats.SendStats(recorder, "security_profile"))

	assert.Equal(t, map[string]int64{
		"tree_type:security_profile,event_type:open": 3,
		"tree_type:security_profile,event_type:exec": 2,
	}, recorder.counts[metrics.MetricActivityDumpEventProcessed])
}

func TestInsertNewImageTagCountsAsAddedNode(t *testing.T) {
	tree := NewActivityTree(activityTreeInsertTestValidator{}, nil, "security_profile")
	now := time.Now()
	// the process cache entry of the event (lineage included) is what insertion walks
	event := newExecTestEventWithAncestors([]model.Process{{
		PIDContext: model.PIDContext{Pid: 100},
		FileEvent:  model.FileEvent{PathnameStr: "/bin/app"},
		ExecTime:   now,
	}})
	// the validator only accepts the processes of the container "123"
	event.ProcessCacheEntry.ContainerContext.ContainerID = "123"
	event.Type = uint32(model.FileOpenEventType)
	event.Timestamp = now
	event.Open.File.PathnameStr = "/etc/hosts"

	inserted, _, _, err := tree.Insert(event, true, "v1", Runtime, nil)
	require.NoError(t, err)
	assert.True(t, inserted)
	assert.Equal(t, uint64(1), tree.Stats.counts[model.ExecEventType].addedCount[Runtime].Load())
	assert.Equal(t, uint64(1), tree.Stats.counts[model.FileOpenEventType].addedCount[Runtime].Load())

	// Same tag: no new node added.
	inserted, _, _, err = tree.Insert(event, true, "v1", Runtime, nil)
	require.NoError(t, err)
	assert.False(t, inserted)
	assert.Equal(t, uint64(1), tree.Stats.counts[model.ExecEventType].addedCount[Runtime].Load())
	assert.Equal(t, uint64(1), tree.Stats.counts[model.FileOpenEventType].addedCount[Runtime].Load())

	// Register "v2" with the activity of another process, so that the lookups below run the dry run
	// of the insertion instead of returning early on an unknown image tag.
	other := newExecTestEventWithAncestors([]model.Process{{
		PIDContext: model.PIDContext{Pid: 200},
		FileEvent:  model.FileEvent{PathnameStr: "/bin/other"},
		ExecTime:   now,
	}})
	other.ProcessCacheEntry.ContainerContext.ContainerID = "123"
	other.Type = uint32(model.FileOpenEventType)
	other.Timestamp = now
	other.Open.File.PathnameStr = "/tmp/other"
	_, _, _, err = tree.Insert(other, true, "v2", Runtime, nil)
	require.NoError(t, err)
	execAdded := tree.Stats.counts[model.ExecEventType].addedCount[Runtime].Load()
	openAdded := tree.Stats.counts[model.FileOpenEventType].addedCount[Runtime].Load()

	// Contains (dryRun) with a tag the nodes don't hold yet must neither tag them nor increment addedCount,
	// whether or not the lookup would insert the missing processes.
	for _, insertMissingProcesses := range []bool{false, true} {
		_, err = tree.Contains(event, insertMissingProcesses, "v2", Runtime, nil)
		require.NoError(t, err)
		assert.Equal(t, execAdded, tree.Stats.counts[model.ExecEventType].addedCount[Runtime].Load())
		assert.Equal(t, openAdded, tree.Stats.counts[model.FileOpenEventType].addedCount[Runtime].Load())
	}

	// New tag on existing nodes: no node is created (newEntry stays false), but the tag added to
	// the open node and its propagated process lineage is counted.
	inserted, _, _, err = tree.Insert(event, true, "v2", Runtime, nil)
	require.NoError(t, err)
	assert.False(t, inserted)
	assert.Equal(t, execAdded+1, tree.Stats.counts[model.ExecEventType].addedCount[Runtime].Load())
	assert.Equal(t, openAdded+1, tree.Stats.counts[model.FileOpenEventType].addedCount[Runtime].Load())
}

func TestInsertBranchPropagatesLeafExecTime(t *testing.T) {
	tree := NewActivityTree(activityTreeInsertTestValidator{}, nil, "security_profile")
	t1 := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	t2 := t1.Add(1 * time.Minute)
	t3 := t1.Add(2 * time.Minute)
	t4 := t1.Add(3 * time.Minute)

	makeExecEvent := func(lineage []model.Process) *model.Event {
		evt := newExecTestEventWithAncestors(lineage)
		// Set ContainerID on the lineage entries, leaving the extra host systemd ancestor untouched.
		pce := evt.ProcessCacheEntry
		for range lineage {
			pce.ContainerContext.ContainerID = "123"
			pce = pce.Ancestor
		}
		evt.Timestamp = lineage[len(lineage)-1].ExecTime
		return evt
	}

	systemd := model.Process{
		FileEvent: model.FileEvent{PathnameStr: "/sbin/init-app", FileFields: model.FileFields{PathKey: model.PathKey{Inode: 1}}},
		ExecTime:  t1,
	}
	bash := model.Process{
		FileEvent: model.FileEvent{PathnameStr: "/bin/bash", FileFields: model.FileFields{PathKey: model.PathKey{Inode: 2}}},
		ExecTime:  t2,
	}
	python := model.Process{
		FileEvent: model.FileEvent{PathnameStr: "/usr/bin/python", FileFields: model.FileFields{PathKey: model.PathKey{Inode: 3}}},
		ExecTime:  t3,
	}
	curl := model.Process{
		FileEvent: model.FileEvent{PathnameStr: "/usr/bin/curl", FileFields: model.FileFields{PathKey: model.PathKey{Inode: 4}}},
		ExecTime:  t4,
	}

	// Insert init-app under v1.
	_, systemdNode, _, err := tree.Insert(makeExecEvent([]model.Process{systemd}), true, "v1", Runtime, nil)
	require.NoError(t, err)
	require.NotNil(t, systemdNode)
	v1ID := tree.GetImageTagID("v1")
	fs, ls, found := systemdNode.GetSeenTimes(v1ID)
	require.True(t, found)
	assert.Equal(t, t1.UnixNano(), fs)
	assert.Equal(t, t1.UnixNano(), ls)

	// Insert a new branch (bash -> python) under existing init-app with a new tag v2.
	// All nodes in the lineage must record the leaf's ExecTime (t3).
	_, pythonNode, _, err := tree.Insert(makeExecEvent([]model.Process{systemd, bash, python}), true, "v2", Runtime, nil)
	require.NoError(t, err)
	require.NotNil(t, pythonNode)
	bashNode, ok := pythonNode.GetParent().(*ProcessNode)
	require.True(t, ok)

	v2ID := tree.GetImageTagID("v2")
	for name, node := range map[string]*ProcessNode{"systemd": systemdNode, "bash": bashNode, "python": pythonNode} {
		fs, ls, found := node.GetSeenTimes(v2ID)
		require.True(t, found, "node %s should have tag v2", name)
		assert.Equal(t, t3.UnixNano(), fs, "node %s firstSeen", name)
		assert.Equal(t, t3.UnixNano(), ls, "node %s lastSeen", name)
	}

	// Insert a new child (curl) under existing bash with the same tag v2.
	// Existing ancestors catch up with curl's ExecTime (t4) when the tree syncs its last seen.
	_, curlNode, _, err := tree.Insert(makeExecEvent([]model.Process{systemd, bash, curl}), true, "v2", Runtime, nil)
	require.NoError(t, err)
	require.NotNil(t, curlNode)

	fs, ls, found = curlNode.GetSeenTimes(v2ID)
	require.True(t, found)
	assert.Equal(t, t4.UnixNano(), fs)
	assert.Equal(t, t4.UnixNano(), ls)

	tree.SyncLastSeen()
	for name, node := range map[string]*ProcessNode{"systemd": systemdNode, "bash": bashNode} {
		fs, ls, found := node.GetSeenTimes(v2ID)
		require.True(t, found, "node %s should have tag v2", name)
		assert.Equal(t, t3.UnixNano(), fs, "node %s firstSeen should stay t3", name)
		assert.Equal(t, t4.UnixNano(), ls, "node %s lastSeen should advance to t4", name)
	}
}

// newAddedCountTestEvent returns an open of path by the processes of lineage, in the container the test validator accepts.
func newAddedCountTestEvent(lineage []model.Process, path string, at time.Time) *model.Event {
	event := newExecTestEventWithAncestors(lineage)
	pce := event.ProcessCacheEntry
	for range lineage {
		pce.ContainerContext.ContainerID = "123"
		pce = pce.Ancestor
	}
	event.Type = uint32(model.FileOpenEventType)
	event.Timestamp = at
	event.Open.File.PathnameStr = path
	return event
}

func TestInsertBranchWithoutImageTagCountsNewProcesses(t *testing.T) {
	tree := NewActivityTree(activityTreeInsertTestValidator{}, nil, "security_profile")
	now := time.Now()
	shell := model.Process{PIDContext: model.PIDContext{Pid: 100}, FileEvent: model.FileEvent{PathnameStr: "/bin/sh", FileFields: model.FileFields{PathKey: model.PathKey{Inode: 11}}}, ExecTime: now}
	app := model.Process{PIDContext: model.PIDContext{Pid: 101}, FileEvent: model.FileEvent{PathnameStr: "/bin/app", FileFields: model.FileFields{PathKey: model.PathKey{Inode: 12}}}, ExecTime: now}
	tool := model.Process{PIDContext: model.PIDContext{Pid: 102}, FileEvent: model.FileEvent{PathnameStr: "/bin/tool", FileFields: model.FileFields{PathKey: model.PathKey{Inode: 13}}}, ExecTime: now}
	execAdded := func() uint64 { return tree.Stats.counts[model.ExecEventType].addedCount[Runtime].Load() }

	// without an image tag (an activity dump, for example), the new processes still count as added nodes
	_, _, _, err := tree.Insert(newAddedCountTestEvent([]model.Process{shell, app}, "/etc/hosts", now), true, "", Runtime, nil)
	require.NoError(t, err)
	assert.Equal(t, uint64(2), execAdded())

	// a new process under existing ones adds one node
	_, _, _, err = tree.Insert(newAddedCountTestEvent([]model.Process{shell, tool}, "/etc/hosts", now), true, "", Runtime, nil)
	require.NoError(t, err)
	assert.Equal(t, uint64(3), execAdded())

	// known processes add nothing
	_, _, _, err = tree.Insert(newAddedCountTestEvent([]model.Process{shell, tool}, "/etc/hosts", now), true, "", Runtime, nil)
	require.NoError(t, err)
	assert.Equal(t, uint64(3), execAdded())
}

func TestInsertNewImageTagOnSingleComponentFileCountsAsAddedNode(t *testing.T) {
	tree := NewActivityTree(activityTreeInsertTestValidator{}, nil, "security_profile")
	now := time.Now()
	app := model.Process{PIDContext: model.PIDContext{Pid: 100}, FileEvent: model.FileEvent{PathnameStr: "/bin/app"}, ExecTime: now}
	openAdded := func() uint64 { return tree.Stats.counts[model.FileOpenEventType].addedCount[Runtime].Load() }

	for _, path := range []string{"/entrypoint.sh", "/etc/hosts"} {
		before := openAdded()
		_, _, _, err := tree.Insert(newAddedCountTestEvent([]model.Process{app}, path, now), true, "v1", Runtime, nil)
		require.NoError(t, err)
		assert.Equal(t, before+1, openAdded(), "%s is a new file", path)

		before = openAdded()
		_, _, _, err = tree.Insert(newAddedCountTestEvent([]model.Process{app}, path, now), true, "v2", Runtime, nil)
		require.NoError(t, err)
		assert.Equal(t, before+1, openAdded(), "%s gains the image tag v2", path)

		before = openAdded()
		_, _, _, err = tree.Insert(newAddedCountTestEvent([]model.Process{app}, path, now), true, "v2", Runtime, nil)
		require.NoError(t, err)
		assert.Equal(t, before, openAdded(), "%s already holds the image tag v2", path)
	}
}

func TestInsertNewImageTagOnDirectoryOnlyIsNotAnAddedNode(t *testing.T) {
	tree := NewActivityTree(activityTreeInsertTestValidator{}, nil, "security_profile")
	now := time.Now()
	app := model.Process{PIDContext: model.PIDContext{Pid: 100}, FileEvent: model.FileEvent{PathnameStr: "/bin/app"}, ExecTime: now}
	openAdded := func() uint64 { return tree.Stats.counts[model.FileOpenEventType].addedCount[Runtime].Load() }

	for _, tag := range []string{"v1", "v2"} {
		_, _, _, err := tree.Insert(newAddedCountTestEvent([]model.Process{app}, "/etc/redis/redis.conf", now), true, tag, Runtime, nil)
		require.NoError(t, err)
	}
	// a profile written before the directories carried the image tags of their files: /etc/redis lost v2, while
	// /etc/redis/redis.conf kept it
	require.Len(t, tree.ProcessNodes, 1)
	require.NotNil(t, tree.ProcessNodes[0].Files["etc"])
	redis := tree.ProcessNodes[0].Files["etc"].Children["redis"]
	require.NotNil(t, redis)
	redis.NodeBase.EvictImageTag(tree.GetImageTagID("v2"))

	// the open of a file that already holds v2 adds no node, even if its directory gains v2 back
	before := openAdded()
	_, _, _, err := tree.Insert(newAddedCountTestEvent([]model.Process{app}, "/etc/redis/redis.conf", now), true, "v2", Runtime, nil)
	require.NoError(t, err)
	assert.True(t, redis.HasImageTag(tree.GetImageTagID("v2")))
	assert.Equal(t, before, openAdded())
}

func TestEvictImageTagReturnsTheRemovedEntries(t *testing.T) {
	tree := NewActivityTree(activityTreeInsertTestValidator{}, nil, "security_profile")
	now := time.Now()
	app := model.Process{PIDContext: model.PIDContext{Pid: 100}, FileEvent: model.FileEvent{PathnameStr: "/bin/app"}, ExecTime: now}
	for _, tag := range []string{"v1", "v2"} {
		_, _, _, err := tree.Insert(newAddedCountTestEvent([]model.Process{app}, "/etc/hosts", now), true, tag, Runtime, nil)
		require.NoError(t, err)
	}
	// the process lost v2 while its files kept it (a profile written before the processes carried the image tags of
	// their activity): the eviction syncs the tree first, which gives v2 back to the process, and only counts the
	// entries it removes
	require.Len(t, tree.ProcessNodes, 1)
	tree.ProcessNodes[0].NodeBase.EvictImageTag(tree.GetImageTagID("v2"))

	removed := tree.EvictImageTag("v1")
	require.Len(t, tree.ProcessNodes, 1, "the process keeps v2")
	assert.Equal(t, 3, removed, "v1 of the process, /etc and /etc/hosts")
	assert.Equal(t, 3, tree.NodeEntries(), "v2 of the process, /etc and /etc/hosts")
}

// newAddedCountDNSTestEvent returns a DNS event of the lineage for the domain and the request type.
func newAddedCountDNSTestEvent(lineage []model.Process, qname string, qtype uint16, at time.Time) *model.Event {
	event := newAddedCountTestEvent(lineage, "", at)
	event.Type = uint32(model.DNSEventType)
	event.DNS.Question = model.DNSQuestion{Name: qname, Type: qtype, Class: 1, Size: 16, Count: 1}
	return event
}

// A known DNS request that gains an image tag counts as an added node, even when its domain already holds the tag
// through another request.
func TestInsertNewImageTagOnKnownDNSRequestCountsAsAddedNode(t *testing.T) {
	tree := NewActivityTree(activityTreeInsertTestValidator{}, nil, "security_profile")
	now := time.Now()
	app := model.Process{PIDContext: model.PIDContext{Pid: 100}, FileEvent: model.FileEvent{PathnameStr: "/bin/app"}, ExecTime: now}
	dnsAdded := func() uint64 { return tree.Stats.counts[model.DNSEventType].addedCount[Runtime].Load() }
	insert := func(tag string, qtype uint16) {
		_, _, _, err := tree.Insert(newAddedCountDNSTestEvent([]model.Process{app}, "replica.redis.local", qtype, now), true, tag, Runtime, nil)
		require.NoError(t, err)
	}

	insert("v1", 1)
	insert("v1", 28)
	insert("v2", 1)
	before := dnsAdded()
	insert("v2", 28)
	assert.Equal(t, before+1, dnsAdded(), "the AAAA request gains the image tag v2")

	before = dnsAdded()
	insert("v2", 28)
	assert.Equal(t, before, dnsAdded(), "the AAAA request already holds the image tag v2")
}

// The entries of the DNS requests and of the bind and connect nodes count in the entries of the tree: evicting one of
// them is counted. The DNS and socket nodes only group them, and have no entries of their own.
func TestNodeEntriesCountDNSRequestsAndSockets(t *testing.T) {
	tree := NewActivityTree(activityTreeInsertTestValidator{}, nil, "security_profile")
	now := time.Now()
	old := now.Add(-time.Hour)
	app := model.Process{PIDContext: model.PIDContext{Pid: 100}, FileEvent: model.FileEvent{PathnameStr: "/bin/app"}, ExecTime: now}
	_, _, _, err := tree.Insert(newAddedCountDNSTestEvent([]model.Process{app}, "replica.redis.local", 1, now), true, "v1", Runtime, nil)
	require.NoError(t, err)
	_, _, _, err = tree.Insert(newAddedCountDNSTestEvent([]model.Process{app}, "replica.redis.local", 28, old), true, "v1", Runtime, nil)
	require.NoError(t, err)
	assert.Equal(t, 3, tree.NodeEntries(), "the process and the two requests of the DNS node")

	_, evicted, _ := tree.EvictUnusedNodesAt(now.Add(-time.Minute), now, nil, "test-image", false)
	assert.Equal(t, map[string]int{"v1": 1}, evicted, "the AAAA request is evicted")

	bind := &BindNode{NodeBase: NewNodeBase(), IP: "0.0.0.0", Port: 6379}
	bind.AppendImageTagID(tree.GetImageTagID("v1"), now)
	require.Len(t, tree.ProcessNodes, 1)
	tree.ProcessNodes[0].Sockets = append(tree.ProcessNodes[0].Sockets, &SocketNode{Family: "AF_INET", Bind: []*BindNode{bind}})
	assert.Equal(t, 3, tree.NodeEntries(), "the process, the A request and the bind")
}

// The eviction tick only counts the entries it evicts, not the ones that its sync gives to the parents.
func TestEvictUnusedNodesCountsOnlyTheEvictedEntries(t *testing.T) {
	tree := NewActivityTree(activityTreeInsertTestValidator{}, nil, "security_profile")
	now := time.Now()
	old := now.Add(-time.Hour)
	app := model.Process{PIDContext: model.PIDContext{Pid: 100}, FileEvent: model.FileEvent{PathnameStr: "/bin/app"}, ExecTime: now}
	for _, tag := range []string{"v1", "v2"} {
		_, _, _, err := tree.Insert(newAddedCountTestEvent([]model.Process{app}, "/etc/hosts", now), true, tag, Runtime, nil)
		require.NoError(t, err)
	}
	_, _, _, err := tree.Insert(newAddedCountTestEvent([]model.Process{app}, "/tmp/old", old), true, "v1", Runtime, nil)
	require.NoError(t, err)
	// the process lost v2 while its files kept it: the sync of the tick gives it back
	require.Len(t, tree.ProcessNodes, 1)
	tree.ProcessNodes[0].NodeBase.EvictImageTag(tree.GetImageTagID("v2"))

	_, evicted, _ := tree.EvictUnusedNodesAt(now.Add(-time.Minute), now, nil, "test-image", false)
	assert.Equal(t, map[string]int{"v1": 2}, evicted, "/tmp and /tmp/old, both under v1")
}
