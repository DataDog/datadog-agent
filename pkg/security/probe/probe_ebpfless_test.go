// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

package probe

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vmihailenco/msgpack/v5"

	"github.com/DataDog/datadog-agent/comp/core/tagger/types"
	"github.com/DataDog/datadog-agent/pkg/security/events"
	"github.com/DataDog/datadog-agent/pkg/security/proto/ebpfless"
	"github.com/DataDog/datadog-agent/pkg/security/resolvers"
	"github.com/DataDog/datadog-agent/pkg/security/resolvers/process"
	"github.com/DataDog/datadog-agent/pkg/security/secl/containerutils"
	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
	"github.com/DataDog/datadog-agent/pkg/security/secl/rules"
)

type ebpflessContextEventHandler func(*model.Event)

func (h ebpflessContextEventHandler) HandleEvent(event *model.Event) { h(event) }

func newEBPFLessContextTestProbe(t *testing.T) (*EBPFLessProbe, *client) {
	t.Helper()
	return newEBPFLessContextTestProbeWithOpts(t, process.NewResolverOpts())
}

func newEBPFLessContextTestProbeWithOpts(t *testing.T, opts *process.ResolverOpts) (*EBPFLessProbe, *client) {
	t.Helper()
	resolver, err := process.NewEBPFLessResolver(nil, nil, nil, opts)
	require.NoError(t, err)
	r := &resolvers.EBPFLessResolvers{ProcessResolver: resolver}
	fh := &EBPFLessFieldHandlers{BaseFieldHandlers: &BaseFieldHandlers{}, resolvers: r}
	return &EBPFLessProbe{
		Resolvers: r, fieldHandlers: fh, event: NewEBPFLessEvent(fh),
		probe: &Probe{}, processKiller: &ProcessKiller{}, fileHasher: &FileHasher{},
	}, &client{nsID: 1}
}

func ebpflessTestSnapshot(ppid uint32) *ebpfless.ExecSyscallMsg {
	return &ebpfless.ExecSyscallMsg{
		FromProcFS: true, CreateTime: 200, PPID: ppid,
		File: ebpfless.FileSyscallMsg{Filename: "/worker", Inode: 123, Mode: 0755},
		Args: []string{"worker", "--worker"}, Envs: []string{"WORKER=1"}, TTY: "pts1",
		Credentials: &ebpfless.Credentials{UID: 33, EUID: 33, GID: 34, EGID: 34},
	}
}

// Exercise the actual wire decoder and dispatch path, not just cache insertion.
func handleEBPFLessContextTestMessage(t *testing.T, p *EBPFLessProbe, cl *client, syscall *ebpfless.SyscallMsg) {
	t.Helper()
	handleEBPFLessTestFrame(t, p, cl, &ebpfless.Message{Type: ebpfless.MessageTypeSyscall, Syscall: syscall})
}

// Absent payloads arrive from the decoder as nil pointers.
func handleEBPFLessTestFrame(t *testing.T, p *EBPFLessProbe, cl *client, msg *ebpfless.Message) {
	t.Helper()
	data, err := msgpack.Marshal(msg)
	require.NoError(t, err)
	var message ebpfless.Message
	require.NoError(t, msgpack.Unmarshal(data, &message))
	assert.NotPanics(t, func() { p.handleClientMsg(cl, &message) })
}

func TestEBPFLessContextBeforeFirstOpenWithoutExec(t *testing.T) {
	p, cl := newEBPFLessContextTestProbe(t)
	parent := p.Resolvers.ProcessResolver.AddExecEntry(process.CacheResolverKey{Pid: 100, NSID: 1},
		0, "/parent", []string{"parent"}, false, []string{"PARENT=1"}, false, "", "", 100, "")
	parent.Credentials.UID = 99
	calls := 0
	require.NoError(t, p.probe.AddEventHandler(ebpflessContextEventHandler(func(event *model.Event) {
		calls++
		require.Equal(t, model.FileOpenEventType, event.GetEventType())
		entry := event.ProcessCacheEntry
		require.NotNil(t, entry)
		assert.EqualValues(t, 200, entry.Pid)
		assert.EqualValues(t, 100, entry.PPid)
		assert.Equal(t, "/worker", entry.FileEvent.PathnameStr)
		assert.EqualValues(t, 123, entry.FileEvent.Inode)
		assert.EqualValues(t, 0755, entry.FileEvent.Mode)
		assert.EqualValues(t, 33, entry.Credentials.UID)
		assert.EqualValues(t, 34, entry.Credentials.GID)
		require.NotNil(t, entry.ArgsEntry)
		require.NotNil(t, entry.EnvsEntry)
		assert.Equal(t, []string{"worker", "--worker"}, entry.ArgsEntry.Values)
		assert.Equal(t, []string{"WORKER=1"}, entry.EnvsEntry.Values)
		assert.EqualValues(t, "worker-container", entry.ContainerContext.ContainerID)
		assert.EqualValues(t, "worker-cgroup", entry.CGroup.CGroupID)
		assert.Same(t, parent, entry.Ancestor)
		assert.False(t, entry.IsExec)
		assert.True(t, entry.ExecTime.IsZero())
		assert.Equal(t, time.Unix(0, 200), entry.ForkTime)
		assert.EqualValues(t, model.ProcessCacheEntryFromProcFS, entry.Source)
		assert.Equal(t, "/opened-file", event.Open.File.PathnameStr)
		// These are the same accessors used by rules evaluating this first open.
		for field, expected := range map[string]any{
			"process.file.path": "/worker", "process.file.name": "worker",
			"process.uid": 33, "process.created_at": 200,
		} {
			value, err := event.GetFieldValue(field)
			require.NoError(t, err)
			assert.EqualValues(t, expected, value, "field %s", field)
		}
	})))
	handleEBPFLessContextTestMessage(t, p, cl, &ebpfless.SyscallMsg{
		PID: 200, StartTime: 200, Timestamp: 300, Type: ebpfless.SyscallTypeOpen,
		ContainerID: "worker-container", CGroupID: "worker-cgroup", Exec: ebpflessTestSnapshot(100),
		Open: &ebpfless.OpenSyscallMsg{FileSyscallMsg: ebpfless.FileSyscallMsg{Filename: "/opened-file"}},
	})
	assert.Equal(t, 1, calls) // Exec metadata did not dispatch an extra exec or fork
	assert.True(t, parent.ExitTime.IsZero())
	assert.True(t, parent.StopExecutionTime.IsZero())
}

func TestEBPFLessContextFirstExecDoesNotInventReplacementAncestor(t *testing.T) {
	p, cl := newEBPFLessContextTestProbe(t)
	parent := p.Resolvers.ProcessResolver.AddExecEntry(process.CacheResolverKey{Pid: 100, NSID: 1},
		0, "/parent", []string{"parent"}, false, nil, false, "", "", 100, "")
	parent.Credentials.UID = 99
	calls := 0
	require.NoError(t, p.probe.AddEventHandler(ebpflessContextEventHandler(func(event *model.Event) {
		calls++
		require.Equal(t, model.ExecEventType, event.GetEventType())
		entry := event.ProcessCacheEntry
		require.NotNil(t, entry)
		assert.Equal(t, "/replacement", entry.FileEvent.PathnameStr)
		assert.EqualValues(t, 100, entry.PPid)
		assert.EqualValues(t, 33, entry.Credentials.UID)
		assert.True(t, entry.IsExec)
		assert.Equal(t, time.Unix(0, 300), entry.ExecTime)
		require.NotNil(t, entry.Ancestor)
		assert.EqualValues(t, 200, entry.Ancestor.Pid)
		assert.Equal(t, "/parent", entry.Ancestor.FileEvent.PathnameStr)
		assert.EqualValues(t, model.ProcessCacheEntryFromPlaceholder, entry.Ancestor.Source)
		assert.True(t, entry.Ancestor.ForkTime.IsZero())
		assert.Same(t, parent, entry.Ancestor.Ancestor)
	})))
	// The producer enriches the real exec directly; there is no second image.
	handleEBPFLessContextTestMessage(t, p, cl, &ebpfless.SyscallMsg{
		PID: 200, StartTime: 200, Timestamp: 300, Type: ebpfless.SyscallTypeExec,
		Exec: &ebpfless.ExecSyscallMsg{
			PPID: 100, File: ebpfless.FileSyscallMsg{Filename: "/replacement"}, Args: []string{"replacement"},
			Credentials: &ebpfless.Credentials{UID: 33, EUID: 33, GID: 34, EGID: 34},
		},
	})
	assert.Equal(t, 1, calls)
	assert.True(t, parent.ExitTime.IsZero())
	assert.True(t, parent.StopExecutionTime.IsZero())
}

func TestEBPFLessContextFirstForkInitializesItsParent(t *testing.T) {
	p, cl := newEBPFLessContextTestProbe(t)
	grandparent := p.Resolvers.ProcessResolver.AddExecEntry(process.CacheResolverKey{Pid: 50, NSID: 1},
		0, "/grandparent", []string{"grandparent"}, false, nil, false, "", "", 100, "")
	calls := 0
	require.NoError(t, p.probe.AddEventHandler(ebpflessContextEventHandler(func(event *model.Event) {
		calls++
		require.Equal(t, model.ForkEventType, event.GetEventType())
		entry := event.ProcessCacheEntry
		require.NotNil(t, entry)
		assert.EqualValues(t, 200, entry.Pid)
		assert.EqualValues(t, 100, entry.PPid)
		assert.Equal(t, "/worker", entry.FileEvent.PathnameStr)
		assert.EqualValues(t, 33, entry.Credentials.UID)
		assert.EqualValues(t, "child-container", entry.ContainerContext.ContainerID)
		assert.EqualValues(t, "child-cgroup", entry.CGroup.CGroupID)
		require.NotNil(t, entry.Ancestor)
		assert.EqualValues(t, 100, entry.Ancestor.Pid)
		assert.Equal(t, "/worker", entry.Ancestor.FileEvent.PathnameStr)
		assert.EqualValues(t, "worker-container", entry.Ancestor.ContainerContext.ContainerID)
		assert.EqualValues(t, "worker-cgroup", entry.Ancestor.CGroup.CGroupID)
		assert.Same(t, grandparent, entry.Ancestor.Ancestor)
	})))
	handleEBPFLessContextTestMessage(t, p, cl, &ebpfless.SyscallMsg{
		PID: 200, StartTime: 300, Timestamp: 300, Type: ebpfless.SyscallTypeFork,
		ContainerID: "child-container", CGroupID: "child-cgroup", Exec: ebpflessTestSnapshot(50),
		Fork: &ebpfless.ForkSyscallMsg{
			PPID: 100, ParentStartTime: 200, ParentContainerID: "worker-container", ParentCGroupID: "worker-cgroup",
		},
	})
	assert.Equal(t, 1, calls)
}

func TestEBPFLessContextStaleForkParentDoesNotReplaceCurrent(t *testing.T) {
	p, cl := newEBPFLessContextTestProbe(t)
	key := process.CacheResolverKey{Pid: 100, NSID: cl.nsID}
	require.True(t, p.Resolvers.ProcessResolver.PrepareProcessGeneration(key, 201, false))
	parent := p.Resolvers.ProcessResolver.AddExecEntry(key, 50, "/current", nil, false, nil, false, "", "", 300, "")
	calls := 0
	require.NoError(t, p.probe.AddEventHandler(ebpflessContextEventHandler(func(*model.Event) { calls++ })))
	handleEBPFLessContextTestMessage(t, p, cl, &ebpfless.SyscallMsg{
		PID: 200, StartTime: 400, Timestamp: 400, Type: ebpfless.SyscallTypeFork,
		Exec: ebpflessTestSnapshot(50), Fork: &ebpfless.ForkSyscallMsg{PPID: 100, ParentStartTime: 200},
	})
	assert.Zero(t, calls)
	assert.Same(t, parent, p.Resolvers.ProcessResolver.Resolve(key))
	assert.Nil(t, p.Resolvers.ProcessResolver.Resolve(process.CacheResolverKey{Pid: 200, NSID: cl.nsID}))
}

func TestEBPFLessContextReplayDoesNotRollBackExec(t *testing.T) {
	p, cl := newEBPFLessContextTestProbe(t)
	var kinds []model.EventType
	var images []string
	var uids []uint32
	require.NoError(t, p.probe.AddEventHandler(ebpflessContextEventHandler(func(event *model.Event) {
		kinds = append(kinds, event.GetEventType())
		images = append(images, event.ProcessCacheEntry.FileEvent.PathnameStr)
		uids = append(uids, event.ProcessCacheEntry.Credentials.UID)
	})))
	open := &ebpfless.SyscallMsg{
		PID: 200, StartTime: 200, Timestamp: 250, Type: ebpfless.SyscallTypeOpen,
		Exec: ebpflessTestSnapshot(100), Open: &ebpfless.OpenSyscallMsg{},
	}
	handleEBPFLessContextTestMessage(t, p, cl, open)
	handleEBPFLessContextTestMessage(t, p, cl, &ebpfless.SyscallMsg{
		PID: 200, StartTime: 200, Timestamp: 300, Type: ebpfless.SyscallTypeExec,
		Exec: &ebpfless.ExecSyscallMsg{
			File: ebpfless.FileSyscallMsg{Filename: "/replacement"}, Credentials: &ebpfless.Credentials{User: "root"},
		},
	})
	handleEBPFLessContextTestMessage(t, p, cl, open)
	assert.Equal(t, []model.EventType{model.FileOpenEventType, model.ExecEventType, model.FileOpenEventType}, kinds)
	assert.Equal(t, []string{"/worker", "/replacement", "/replacement"}, images)
	assert.Equal(t, []uint32{33, 0, 0}, uids)
}

func TestEBPFLessContextPIDReuseRejectsStaleFrames(t *testing.T) {
	p, cl := newEBPFLessContextTestProbe(t)
	key := process.CacheResolverKey{Pid: 200, NSID: cl.nsID}
	require.True(t, p.Resolvers.ProcessResolver.PrepareProcessGeneration(key, 100, false))
	p.Resolvers.ProcessResolver.AddExecEntry(key, 100, "/old", []string{"old"}, false, nil, false, "", "", 1000, "")
	calls := 0
	require.NoError(t, p.probe.AddEventHandler(ebpflessContextEventHandler(func(event *model.Event) {
		calls++
		require.Equal(t, model.FileOpenEventType, event.GetEventType())
		assert.Equal(t, "/new", event.ProcessCacheEntry.FileEvent.PathnameStr)
	})))
	snapshot := ebpflessTestSnapshot(100)
	snapshot.CreateTime = 50 // creation dates are not generation identities
	snapshot.File.Filename = "/new"
	handleEBPFLessContextTestMessage(t, p, cl, &ebpfless.SyscallMsg{
		PID: 200, StartTime: 201, Timestamp: 1100, Type: ebpfless.SyscallTypeOpen, Exec: snapshot,
		Open: &ebpfless.OpenSyscallMsg{FileSyscallMsg: ebpfless.FileSyscallMsg{Filename: "/opened-file"}},
	})
	current := p.Resolvers.ProcessResolver.Resolve(key)
	require.NotNil(t, current)
	for _, stale := range []*ebpfless.SyscallMsg{
		{PID: 200, StartTime: 100, Type: ebpfless.SyscallTypeExec, Exec: &ebpfless.ExecSyscallMsg{File: ebpfless.FileSyscallMsg{Filename: "/stale"}}},
		{PID: 200, StartTime: 100, Type: ebpfless.SyscallTypeExit, Exit: &ebpfless.ExitSyscallMsg{}},
		{PID: 200, StartTime: 200, Type: ebpfless.SyscallTypeOpen, Exec: ebpflessTestSnapshot(100), Open: &ebpfless.OpenSyscallMsg{}},
	} {
		handleEBPFLessContextTestMessage(t, p, cl, stale)
	}
	assert.Equal(t, 1, calls)
	assert.Same(t, current, p.Resolvers.ProcessResolver.Resolve(key))
	assert.True(t, current.ExitTime.IsZero())
}

func TestEBPFLessPartialContextBeforeCredentialChange(t *testing.T) {
	p, cl := newEBPFLessContextTestProbe(t)
	calls := 0
	require.NoError(t, p.probe.AddEventHandler(ebpflessContextEventHandler(func(event *model.Event) {
		calls++
		require.Equal(t, model.SetuidEventType, event.GetEventType())
		entry := event.ProcessCacheEntry
		require.NotNil(t, entry)
		assert.EqualValues(t, 100, entry.PPid)
		assert.Empty(t, entry.FileEvent.PathnameStr)
		assert.Empty(t, entry.FileEvent.BasenameStr)
		assert.EqualValues(t, 33, entry.Credentials.UID)
		assert.EqualValues(t, 34, entry.Credentials.EUID)
		assert.Equal(t, "worker", entry.Credentials.User)
		assert.Equal(t, "effective-worker", entry.Credentials.EUser)
	})))
	handleEBPFLessContextTestMessage(t, p, cl, &ebpfless.SyscallMsg{
		PID: 200, StartTime: 200, Timestamp: 300, Type: ebpfless.SyscallTypeSetUID,
		Exec:   &ebpfless.ExecSyscallMsg{PPID: 100, FromProcFS: true},
		SetUID: &ebpfless.SetUIDSyscallMsg{UID: 33, EUID: 34, User: "worker", EUser: "effective-worker"},
	})
	assert.Equal(t, 1, calls)
}

func TestEBPFLessECSTaskID(t *testing.T) {
	const (
		taskID      = "dc2291f7a6a244d1872a33c1bc424d61"
		containerID = taskID + "-3148110421"
		cgroupID    = "/ecs/" + taskID + "/" + containerID
	)

	exec := func(containerID containerutils.ContainerID, cgroupID containerutils.CGroupID) *ebpfless.SyscallMsg {
		return &ebpfless.SyscallMsg{
			PID: 200, StartTime: 200, Timestamp: 300, Type: ebpfless.SyscallTypeExec,
			ContainerID: containerID, CGroupID: cgroupID,
			Exec: &ebpfless.ExecSyscallMsg{File: ebpfless.FileSyscallMsg{Filename: "/app"}, Args: []string{"app"}},
		}
	}

	tests := []struct {
		name     string
		disabled bool
		setup    func(p *EBPFLessProbe, cl *client)
		syscall  *ebpfless.SyscallMsg
		expected string
	}{
		{
			name:     "exec",
			syscall:  exec(containerID, cgroupID),
			expected: taskID,
		},
		{
			name:     "exec-without-container",
			syscall:  exec("", cgroupID),
			expected: "",
		},
		{
			name:     "not-an-ecs-task",
			syscall:  exec(containerID, "/docker/"+containerID),
			expected: "",
		},
		{ // like on EKS Fargate, whose cgroups also start with /ecs/<id>/
			name:     "resolution-disabled",
			disabled: true,
			syscall:  exec(containerID, cgroupID),
			expected: "",
		},
		{
			name: "procfs-snapshot",
			syscall: &ebpfless.SyscallMsg{
				PID: 200, StartTime: 200, Timestamp: 300, Type: ebpfless.SyscallTypeOpen,
				ContainerID: containerID, CGroupID: cgroupID,
				Exec: ebpflessTestSnapshot(1), Open: &ebpfless.OpenSyscallMsg{},
			},
			expected: taskID,
		},
		{
			name: "fork-of-unknown-parent",
			syscall: &ebpfless.SyscallMsg{
				PID: 200, StartTime: 200, Timestamp: 300, Type: ebpfless.SyscallTypeFork,
				ContainerID: containerID, CGroupID: cgroupID,
				Fork: &ebpfless.ForkSyscallMsg{PPID: 100},
			},
			expected: taskID,
		},
		{
			name: "fork-inherits-from-parent",
			setup: func(p *EBPFLessProbe, cl *client) {
				p.Resolvers.ProcessResolver.AddExecEntry(process.CacheResolverKey{Pid: 100, NSID: cl.nsID},
					1, "/parent", []string{"parent"}, false, nil, false, containerID, cgroupID, 100, "")
			},
			syscall: &ebpfless.SyscallMsg{
				PID: 200, StartTime: 200, Timestamp: 300, Type: ebpfless.SyscallTypeFork,
				Fork: &ebpfless.ForkSyscallMsg{PPID: 100},
			},
			expected: taskID,
		},
		{
			name: "cgroup-filled-by-a-later-event",
			setup: func(p *EBPFLessProbe, cl *client) {
				p.Resolvers.ProcessResolver.AddExecEntry(process.CacheResolverKey{Pid: 200, NSID: cl.nsID},
					1, "/app", []string{"app"}, false, nil, false, containerID, "", 100, "")
			},
			syscall: &ebpfless.SyscallMsg{
				PID: 200, Timestamp: 300, Type: ebpfless.SyscallTypeOpen,
				ContainerID: containerID, CGroupID: cgroupID,
				Open: &ebpfless.OpenSyscallMsg{},
			},
			expected: taskID,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			opts := process.NewResolverOpts()
			if !test.disabled {
				opts.WithECSTaskIDResolutionEnabled()
			}
			p, cl := newEBPFLessContextTestProbeWithOpts(t, opts)
			if test.setup != nil {
				test.setup(p, cl)
			}
			calls := 0
			require.NoError(t, p.probe.AddEventHandler(ebpflessContextEventHandler(func(event *model.Event) {
				calls++
				value, err := event.GetFieldValue("process.container.ecs_task_id")
				require.NoError(t, err)
				assert.Equal(t, test.expected, value)
			})))
			handleEBPFLessContextTestMessage(t, p, cl, test.syscall)
			assert.Equal(t, 1, calls)
		})
	}
}

type ebpflessCustomEventHandler func(*events.CustomEvent)

func (h ebpflessCustomEventHandler) HandleCustomEvent(_ *rules.Rule, event *events.CustomEvent) {
	h(event)
}

type ebpflessCountingTagger struct{ calls int }

func (t *ebpflessCountingTagger) Tag(types.EntityID, types.TagCardinality) ([]string, error) {
	t.calls++
	return nil, nil
}

func (t *ebpflessCountingTagger) GlobalTags(types.TagCardinality) ([]string, error) { return nil, nil }

func countEBPFLessProcessEntries(p *EBPFLessProbe) int {
	n := 0
	p.Resolvers.ProcessResolver.Walk(func(*model.ProcessCacheEntry) { n++ })
	return n
}

func TestEBPFLessDropsSyscallWithoutPayload(t *testing.T) {
	for typ := ebpfless.SyscallTypeExec; typ <= ebpfless.SyscallTypeSocket; typ++ {
		if typ == ebpfless.SyscallTypeUmount {
			continue // its handler reads no payload
		}
		for _, withSnapshot := range []bool{false, true} {
			if withSnapshot && typ == ebpfless.SyscallTypeExec {
				continue // the snapshot is the Exec payload
			}
			t.Run(fmt.Sprintf("type-%d-snapshot-%t", typ, withSnapshot), func(t *testing.T) {
				p, cl := newEBPFLessContextTestProbe(t)
				calls := 0
				require.NoError(t, p.probe.AddEventHandler(ebpflessContextEventHandler(func(*model.Event) { calls++ })))
				msg := &ebpfless.SyscallMsg{PID: 200, StartTime: 200, Timestamp: 300, Type: typ}
				if withSnapshot {
					msg.Exec = ebpflessTestSnapshot(100)
				}
				handleEBPFLessContextTestMessage(t, p, cl, msg)
				assert.Zero(t, calls)
				assert.Zero(t, countEBPFLessProcessEntries(p))
			})
		}
	}
}

func TestEBPFLessDropsMessageWithoutPayload(t *testing.T) {
	for _, msgType := range []ebpfless.MessageType{ebpfless.MessageTypeHello, ebpfless.MessageTypeSyscall} {
		t.Run(fmt.Sprintf("type-%d", msgType), func(t *testing.T) {
			p, cl := newEBPFLessContextTestProbe(t)
			cl.nsID = 0
			calls := 0
			require.NoError(t, p.probe.AddEventHandler(ebpflessContextEventHandler(func(*model.Event) { calls++ })))
			require.NoError(t, p.probe.AddCustomEventHandler(ebpflessCustomEventHandler(func(*events.CustomEvent) { calls++ })))
			handleEBPFLessTestFrame(t, p, cl, &ebpfless.Message{Type: msgType})
			assert.Zero(t, calls)
			assert.Zero(t, cl.nsID)
		})
	}
}

func TestEBPFLessHelloContainerContext(t *testing.T) {
	tests := []struct {
		name             string
		containerContext *ebpfless.ContainerContext
		taggerCalls      int
	}{
		{name: "absent"},
		{name: "present", containerContext: &ebpfless.ContainerContext{ID: "app-container"}, taggerCalls: 1},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			p, cl := newEBPFLessContextTestProbe(t)
			cl.nsID = 0
			p.containerContexts = make(map[containerutils.ContainerID]*ebpfless.ContainerContext)
			tagger := &ebpflessCountingTagger{}
			p.probe.Opts.Tagger = tagger
			var hellos []string
			require.NoError(t, p.probe.AddCustomEventHandler(ebpflessCustomEventHandler(func(event *events.CustomEvent) {
				data, err := event.MarshalJSON()
				require.NoError(t, err)
				hellos = append(hellos, string(data))
			})))
			handleEBPFLessTestFrame(t, p, cl, &ebpfless.Message{Type: ebpfless.MessageTypeHello, Hello: &ebpfless.HelloMsg{
				NSID: 42, ContainerContext: test.containerContext, EntrypointArgs: []string{"app"},
			}})
			require.Len(t, hellos, 1)
			var hello struct {
				NSID      uint64 `json:"nsid"`
				Container struct {
					ID string `json:"id"`
				} `json:"workload_container"`
			}
			require.NoError(t, json.Unmarshal([]byte(hellos[0]), &hello))
			assert.EqualValues(t, 42, hello.NSID)
			assert.EqualValues(t, 42, cl.nsID)
			assert.Equal(t, test.taggerCalls, tagger.calls)
			if test.containerContext == nil {
				assert.Empty(t, hello.Container.ID)
				assert.Empty(t, cl.containerID)
				assert.Empty(t, p.containerContexts)
			} else {
				assert.Equal(t, "app-container", hello.Container.ID)
				assert.EqualValues(t, "app-container", cl.containerID)
				assert.Len(t, p.containerContexts, 1)
			}
		})
	}
}

func TestEBPFLessKeepsMessagesWithPayload(t *testing.T) {
	p, cl := newEBPFLessContextTestProbe(t)
	var got []model.EventType
	require.NoError(t, p.probe.AddEventHandler(ebpflessContextEventHandler(func(event *model.Event) {
		got = append(got, event.GetEventType())
	})))
	// A dropped frame must not affect later ones on the same client.
	handleEBPFLessContextTestMessage(t, p, cl, &ebpfless.SyscallMsg{PID: 200, StartTime: 200, Timestamp: 300, Type: ebpfless.SyscallTypeOpen})
	handleEBPFLessContextTestMessage(t, p, cl, &ebpfless.SyscallMsg{PID: 200, StartTime: 200, Timestamp: 300, Type: ebpfless.SyscallTypeUmount})
	handleEBPFLessContextTestMessage(t, p, cl, &ebpfless.SyscallMsg{
		PID: 200, StartTime: 200, Timestamp: 400, Type: ebpfless.SyscallTypeExit, Exit: &ebpfless.ExitSyscallMsg{},
	})
	assert.Equal(t, []model.EventType{model.FileUmountEventType, model.ExitEventType}, got)
}
