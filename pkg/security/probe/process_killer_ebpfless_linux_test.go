// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

package probe

import (
	"context"
	"net"
	"os"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/DataDog/datadog-agent/pkg/security/config"
	"github.com/DataDog/datadog-agent/pkg/security/proto/ebpfless"
	"github.com/DataDog/datadog-agent/pkg/security/resolvers"
	"github.com/DataDog/datadog-agent/pkg/security/resolvers/process"
	"github.com/DataDog/datadog-agent/pkg/security/secl/compiler/eval"
	"github.com/DataDog/datadog-agent/pkg/security/secl/containerutils"
	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
	"github.com/DataDog/datadog-agent/pkg/security/secl/rules"
)

type recordedKill struct {
	pid int
	sig uint32
}

type recordedTracerKill struct {
	pid        uint32
	createTime uint64
}

type ebpflessKillTestHarness struct {
	probe  *EBPFLessProbe
	killer *ProcessKillerEBPFLess
	client *client

	mu          sync.Mutex
	procs       map[uint32]ebpflessProcInfo
	killed      []recordedKill
	tracerKills []recordedTracerKill
	tracerCh    chan recordedTracerKill
}

func newEBPFLessKillTestHarness(t *testing.T, selfNSID uint64, fallbackDelay time.Duration) *ebpflessKillTestHarness {
	t.Helper()

	cfg := &config.Config{
		RuntimeSecurity: &config.RuntimeSecurityConfig{
			EnforcementEnabled:           true,
			EnforcementRuleSourceAllowed: []string{"test"},
		},
	}

	resolver, err := process.NewEBPFLessResolver(nil, nil, nil, process.NewResolverOpts())
	require.NoError(t, err)

	r := &resolvers.EBPFLessResolvers{ProcessResolver: resolver}
	fh := &EBPFLessFieldHandlers{BaseFieldHandlers: &BaseFieldHandlers{}, resolvers: r}

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	c1, c2 := net.Pipe()
	t.Cleanup(func() {
		_ = c1.Close()
		_ = c2.Close()
	})

	p := &EBPFLessProbe{
		Resolvers:         r,
		fieldHandlers:     fh,
		event:             NewEBPFLessEvent(fh),
		probe:             &Probe{},
		config:            cfg,
		ctx:               ctx,
		cancelFnc:         cancel,
		clients:           make(map[net.Conn]*client),
		containerContexts: make(map[containerutils.ContainerID]*ebpfless.ContainerContext),
		fileHasher:        &FileHasher{},
	}

	h := &ebpflessKillTestHarness{
		probe:    p,
		procs:    make(map[uint32]ebpflessProcInfo),
		tracerCh: make(chan recordedTracerKill, 4),
	}

	k := NewProcessKillerEBPFLess(p)
	k.selfNSID = selfNSID
	k.selfPID = 9999
	k.fallbackDelay = fallbackDelay
	k.getProcInfoFn = func(pid uint32) (ebpflessProcInfo, error) {
		h.mu.Lock()
		defer h.mu.Unlock()
		info, ok := h.procs[pid]
		if !ok {
			return ebpflessProcInfo{}, assert.AnError
		}
		return info, nil
	}
	k.killProcessFn = func(sig uint32, pc *killContext) error {
		h.mu.Lock()
		h.killed = append(h.killed, recordedKill{pid: pc.pid, sig: sig})
		h.mu.Unlock()
		return nil
	}
	k.killTracerFn = func(pid uint32, expectedCreateTime uint64, _ ebpflessKillScope, _ bool) error {
		rec := recordedTracerKill{pid: pid, createTime: expectedCreateTime}
		h.mu.Lock()
		h.tracerKills = append(h.tracerKills, rec)
		h.mu.Unlock()
		h.tracerCh <- rec
		return nil
	}

	pk, err := NewProcessKiller(cfg, k)
	require.NoError(t, err)
	p.ebpfLessKiller = k
	p.processKiller = pk
	h.killer = k

	cl := &client{conn: c1, probe: p}
	p.clients[c1] = cl
	h.client = cl

	t.Cleanup(func() {
		_ = p.Close()
	})

	return h
}

func (h *ebpflessKillTestHarness) setProc(pid uint32, exe string, createdAt uint64) {
	h.setProcWithContext(pid, exe, createdAt, "ctr-1", "/ecs/task1/ctr-1")
}

func (h *ebpflessKillTestHarness) setProcWithContext(pid uint32, exe string, createdAt uint64, containerID containerutils.ContainerID, cgroupID containerutils.CGroupID) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.procs[pid] = ebpflessProcInfo{
		createdAt:   createdAt,
		exe:         exe,
		containerID: containerID,
		cgroupID:    cgroupID,
	}
}

func (h *ebpflessKillTestHarness) killedPIDs() []recordedKill {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]recordedKill, len(h.killed))
	copy(out, h.killed)
	return out
}

func (h *ebpflessKillTestHarness) tracerKilled() []recordedTracerKill {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]recordedTracerKill, len(h.tracerKills))
	copy(out, h.tracerKills)
	return out
}

func makeEBPFLessKillRule(scope, signal string) (*rules.Rule, *rules.KillDefinition) {
	kd := &rules.KillDefinition{
		Scope:  scope,
		Signal: signal,
	}
	rule := &rules.Rule{
		PolicyRule: &rules.PolicyRule{
			Def: &rules.RuleDefinition{
				ID: "test_ebpfless_kill",
			},
			Policy: rules.PolicyInfo{
				Source: "test",
			},
			Actions: []*rules.Action{
				{
					Def: &rules.ActionDefinition{Kill: kd},
				},
			},
		},
		Rule: &eval.Rule{
			ID: "test_ebpfless_kill",
		},
	}
	return rule, kd
}

func TestProcessKillerLinuxNilCgroupResolverReturnsError(t *testing.T) {
	pkos := NewProcessKillerOS(nil, nil, false)
	ev := model.NewFakeEvent()
	entry := model.NewProcessCacheEntry()
	entry.ContainerContext.ContainerID = "ctr-1"
	entry.CGroup.CGroupID = "/ecs/task1/ctr-1"

	for _, scope := range []string{"container", "cgroup"} {
		t.Run(scope, func(t *testing.T) {
			pcs, err := pkos.getProcesses(scope, ev, entry)
			assert.Error(t, err)
			assert.Empty(t, pcs)
		})
	}
}

func TestProcessKillerEBPFLessContainerAndCGroupScope(t *testing.T) {
	for _, scope := range []string{"container", "cgroup"} {
		t.Run(scope, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newEBPFLessKillTestHarness(t, 42, 200*time.Millisecond)

				// Register tracer (PID 100), entrypoint (PID 200), child (PID 201),
				// sibling container (PID 300), and agent selfPID (PID 9999).
				h.setProc(100, "/opt/datadog-agent/embedded/bin/cws-instrumentation", 1000)
				h.setProc(200, "/usr/bin/caddy", 2000)
				h.setProc(201, "/bin/sh", 3000)
				h.setProcWithContext(300, "/usr/bin/sibling", 4000, "ctr-2", "/ecs/task1/ctr-2")
				h.setProcWithContext(9999, "/opt/datadog-agent/embedded/bin/security-agent", 500, "ctr-agent", "/ecs/task1/ctr-agent")

				// Send Hello with tracer PID 100 in WrappedMode.
				h.probe.handleClientMsg(h.client, &ebpfless.Message{
					Type: ebpfless.MessageTypeHello,
					Hello: &ebpfless.HelloMsg{
						NSID:             42,
						PID:              100,
						Mode:             ebpfless.WrappedMode,
						CGroupID:         "/ecs/task1/ctr-1",
						ContainerContext: &ebpfless.ContainerContext{ID: "ctr-1"},
					},
				})

				// Simulate scanProcfs discovering the tracer itself in the same container/cgroup,
				// plus normal processes and a sibling container in the same PID namespace.
				h.probe.Resolvers.ProcessResolver.AddProcFSEntry(
					process.CacheResolverKey{Pid: 100, NSID: 42}, 1,
					"/opt/datadog-agent/embedded/bin/cws-instrumentation",
					[]string{"cws-instrumentation"}, false, nil, false,
					"ctr-1", "/ecs/task1/ctr-1", 1000, "",
				)
				h.probe.Resolvers.ProcessResolver.AddExecEntry(
					process.CacheResolverKey{Pid: 200, NSID: 42}, 100,
					"/usr/bin/caddy", []string{"caddy"}, false, nil, false,
					"ctr-1", "/ecs/task1/ctr-1", 2000, "",
				)
				child := h.probe.Resolvers.ProcessResolver.AddExecEntry(
					process.CacheResolverKey{Pid: 201, NSID: 42}, 200,
					"/bin/sh", []string{"sh"}, false, nil, false,
					"ctr-1", "/ecs/task1/ctr-1", 3000, "",
				)
				h.probe.Resolvers.ProcessResolver.AddExecEntry(
					process.CacheResolverKey{Pid: 300, NSID: 42}, 1,
					"/usr/bin/sibling", []string{"sibling"}, false, nil, false,
					"ctr-2", "/ecs/task1/ctr-2", 4000, "",
				)
				h.probe.Resolvers.ProcessResolver.AddProcFSEntry(
					process.CacheResolverKey{Pid: 9999, NSID: 42}, 1,
					"/opt/datadog-agent/embedded/bin/security-agent",
					[]string{"security-agent"}, false, nil, false,
					"ctr-agent", "/ecs/task1/ctr-agent", 500, "",
				)

				ev := model.NewFakeEvent()
				ev.ProcessCacheEntry = child
				ev.ProcessContext = &child.ProcessContext

				rule, kd := makeEBPFLessKillRule(scope, "SIGKILL")
				killed, report := h.probe.processKiller.KillAndReport(kd, rule, ev)
				require.True(t, killed)
				require.NotNil(t, report)
				assert.Equal(t, KillActionStatusPerformed, report.Status)
				assert.False(t, report.KilledAt.IsZero())

				// Only PIDs 200 and 201 must be killed (not tracer 100, not sibling 300, not self 9999).
				assert.ElementsMatch(t, []recordedKill{
					{pid: 200, sig: uint32(unix.SIGKILL)},
					{pid: 201, sig: uint32(unix.SIGKILL)},
				}, h.killedPIDs())

				// Simulate tracer exiting cleanly before fallback timeout -> timer cancelled, tracer NOT killed.
				h.probe.handleClientGoodbye(h.client)
				time.Sleep(250 * time.Millisecond)
				synctest.Wait()
				assert.Empty(t, h.tracerKilled())
			})
		})
	}
}

func TestProcessKillerEBPFLessTracerFallbackFiresOnTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newEBPFLessKillTestHarness(t, 42, 40*time.Millisecond)

		h.setProc(100, "/cws-instrumentation-volume/cws-instrumentation", 1000)
		h.setProc(200, "/usr/bin/caddy", 2000)

		h.probe.handleClientMsg(h.client, &ebpfless.Message{
			Type: ebpfless.MessageTypeHello,
			Hello: &ebpfless.HelloMsg{
				NSID:             42,
				PID:              100,
				Mode:             ebpfless.WrappedMode,
				CGroupID:         "/ecs/task1/ctr-1",
				ContainerContext: &ebpfless.ContainerContext{ID: "ctr-1"},
			},
		})
		entry := h.probe.Resolvers.ProcessResolver.AddExecEntry(
			process.CacheResolverKey{Pid: 200, NSID: 42}, 100,
			"/usr/bin/caddy", []string{"caddy"}, false, nil, false,
			"ctr-1", "/ecs/task1/ctr-1", 2000, "",
		)

		ev := model.NewFakeEvent()
		ev.ProcessCacheEntry = entry
		ev.ProcessContext = &entry.ProcessContext

		rule, kd := makeEBPFLessKillRule("container", "SIGKILL")
		killed, _ := h.probe.processKiller.KillAndReport(kd, rule, ev)
		require.True(t, killed)

		// No Goodbye arrives: tracer fallback must fire with the tracer's PID and create time.
		select {
		case rec := <-h.tracerCh:
			assert.Equal(t, recordedTracerKill{pid: 100, createTime: 1000}, rec)
		case <-time.After(time.Second):
			t.Fatal("expected tracer fallback SIGKILL to fire")
		}
	})
}

func TestProcessKillerEBPFLessTracerFallbackNotArmedForNonSIGKILL(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newEBPFLessKillTestHarness(t, 42, 40*time.Millisecond)

		h.setProc(100, "/cws-instrumentation-volume/cws-instrumentation", 1000)
		h.setProc(200, "/usr/bin/caddy", 2000)

		h.probe.handleClientMsg(h.client, &ebpfless.Message{
			Type: ebpfless.MessageTypeHello,
			Hello: &ebpfless.HelloMsg{
				NSID:             42,
				PID:              100,
				Mode:             ebpfless.WrappedMode,
				CGroupID:         "/ecs/task1/ctr-1",
				ContainerContext: &ebpfless.ContainerContext{ID: "ctr-1"},
			},
		})
		entry := h.probe.Resolvers.ProcessResolver.AddExecEntry(
			process.CacheResolverKey{Pid: 200, NSID: 42}, 100,
			"/usr/bin/caddy", []string{"caddy"}, false, nil, false,
			"ctr-1", "/ecs/task1/ctr-1", 2000, "",
		)

		ev := model.NewFakeEvent()
		ev.ProcessCacheEntry = entry
		ev.ProcessContext = &entry.ProcessContext

		rule, kd := makeEBPFLessKillRule("container", "SIGTERM")
		killed, _ := h.probe.processKiller.KillAndReport(kd, rule, ev)
		require.True(t, killed)
		assert.Equal(t, []recordedKill{{pid: 200, sig: uint32(unix.SIGTERM)}}, h.killedPIDs())

		time.Sleep(100 * time.Millisecond)
		synctest.Wait()
		assert.Empty(t, h.tracerKilled())
	})
}

func TestProcessKillerEBPFLessTracerFallbackNotArmedForAttachedMode(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newEBPFLessKillTestHarness(t, 42, 40*time.Millisecond)

		h.setProc(100, "/cws-instrumentation-volume/cws-instrumentation", 1000)
		h.setProc(200, "/usr/bin/caddy", 2000)

		origGetProcInfo := h.killer.getProcInfoFn
		helloProbed := false
		h.killer.getProcInfoFn = func(pid uint32) (ebpflessProcInfo, error) {
			helloProbed = true
			return origGetProcInfo(pid)
		}

		h.probe.handleClientMsg(h.client, &ebpfless.Message{
			Type: ebpfless.MessageTypeHello,
			Hello: &ebpfless.HelloMsg{
				NSID:             42,
				PID:              100,
				Mode:             ebpfless.AttachedMode,
				CGroupID:         "/ecs/task1/ctr-1",
				ContainerContext: &ebpfless.ContainerContext{ID: "ctr-1"},
			},
		})
		assert.False(t, helloProbed, "AttachedMode Hello must not probe procfs for tracer fallback")
		assert.Zero(t, h.client.tracerCreateTime)
		h.killer.getProcInfoFn = origGetProcInfo

		entry := h.probe.Resolvers.ProcessResolver.AddExecEntry(
			process.CacheResolverKey{Pid: 200, NSID: 42}, 1,
			"/usr/bin/caddy", []string{"caddy"}, false, nil, false,
			"ctr-1", "/ecs/task1/ctr-1", 2000, "",
		)

		ev := model.NewFakeEvent()
		ev.ProcessCacheEntry = entry
		ev.ProcessContext = &entry.ProcessContext

		rule, kd := makeEBPFLessKillRule("container", "SIGKILL")
		killed, _ := h.probe.processKiller.KillAndReport(kd, rule, ev)
		require.True(t, killed)

		time.Sleep(100 * time.Millisecond)
		synctest.Wait()
		assert.Empty(t, h.tracerKilled())
	})
}

func TestProcessKillerEBPFLessDifferentPIDNamespaceRejected(t *testing.T) {
	h := newEBPFLessKillTestHarness(t, 99, 40*time.Millisecond)
	h.setProc(200, "/usr/bin/caddy", 2000)

	entry := h.probe.Resolvers.ProcessResolver.AddExecEntry(
		process.CacheResolverKey{Pid: 200, NSID: 42}, 100,
		"/usr/bin/caddy", []string{"caddy"}, false, nil, false,
		"ctr-1", "/ecs/task1/ctr-1", 2000, "",
	)
	ev := model.NewFakeEvent()
	ev.ProcessCacheEntry = entry
	ev.ProcessContext = &entry.ProcessContext

	for _, scope := range []string{"process", "container", "cgroup"} {
		t.Run(scope, func(t *testing.T) {
			rule, kd := makeEBPFLessKillRule(scope, "SIGKILL")
			killed, report := h.probe.processKiller.KillAndReport(kd, rule, ev)
			assert.False(t, killed)
			assert.Nil(t, report)
			assert.Empty(t, h.killedPIDs())
		})
	}
}

func TestProcessKillerEBPFLessMissingTracerPIDDisablesContainerAndCGroupKill(t *testing.T) {
	h := newEBPFLessKillTestHarness(t, 42, 40*time.Millisecond)

	h.setProc(150, "/cws-instrumentation-volume/cws-instrumentation", 1500)
	h.setProc(200, "/usr/bin/caddy", 2000)

	// Older cws-instrumentation does not send HelloMsg.PID (PID: 0): container/cgroup kill must be disabled
	// and tracerPID must NOT be inferred from Exec.PPID.
	h.probe.handleClientMsg(h.client, &ebpfless.Message{
		Type: ebpfless.MessageTypeHello,
		Hello: &ebpfless.HelloMsg{
			NSID:             42,
			PID:              0,
			Mode:             ebpfless.WrappedMode,
			CGroupID:         "/ecs/task1/ctr-1",
			ContainerContext: &ebpfless.ContainerContext{ID: "ctr-1"},
		},
	})

	h.probe.handleClientMsg(h.client, &ebpfless.Message{
		Type: ebpfless.MessageTypeSyscall,
		Syscall: &ebpfless.SyscallMsg{
			Type:        ebpfless.SyscallTypeExec,
			PID:         200,
			Timestamp:   2000 * uint64(time.Millisecond),
			ContainerID: "ctr-1",
			CGroupID:    "/ecs/task1/ctr-1",
			Exec: &ebpfless.ExecSyscallMsg{
				PPID: 150,
				File: ebpfless.FileSyscallMsg{Filename: "/usr/bin/caddy"},
				Args: []string{"caddy"},
			},
		},
	})

	entry := h.probe.Resolvers.ProcessResolver.Resolve(process.CacheResolverKey{Pid: 200, NSID: 42})
	require.NotNil(t, entry)

	ev := model.NewFakeEvent()
	ev.ProcessCacheEntry = entry
	ev.ProcessContext = &entry.ProcessContext

	for _, scope := range []string{"container", "cgroup"} {
		t.Run(scope, func(t *testing.T) {
			rule, kd := makeEBPFLessKillRule(scope, "SIGKILL")
			killed, report := h.probe.processKiller.KillAndReport(kd, rule, ev)
			assert.False(t, killed)
			assert.Nil(t, report)
			assert.Empty(t, h.killedPIDs())
			assert.Empty(t, h.tracerKilled())
		})
	}
}

func TestProcessKillerEBPFLessRacingForkAndExecKilled(t *testing.T) {
	h := newEBPFLessKillTestHarness(t, 42, time.Second)

	h.setProc(100, "/cws-instrumentation-volume/cws-instrumentation", 1000)
	h.setProc(200, "/usr/bin/caddy", 2000)
	h.setProc(202, "/bin/sh", 3000)
	h.setProc(203, "/usr/bin/curl", 4000)
	h.setProc(204, "/opt/datadog-agent/bin/agent/agent", 4500)
	h.setProcWithContext(301, "/usr/bin/sibling", 5000, "ctr-2", "/ecs/task1/ctr-2")

	h.probe.handleClientMsg(h.client, &ebpfless.Message{
		Type: ebpfless.MessageTypeHello,
		Hello: &ebpfless.HelloMsg{
			NSID:             42,
			PID:              100,
			Mode:             ebpfless.WrappedMode,
			CGroupID:         "/ecs/task1/ctr-1",
			ContainerContext: &ebpfless.ContainerContext{ID: "ctr-1"},
		},
	})
	entry := h.probe.Resolvers.ProcessResolver.AddExecEntry(
		process.CacheResolverKey{Pid: 200, NSID: 42}, 100,
		"/usr/bin/caddy", []string{"caddy"}, false, nil, false,
		"ctr-1", "/ecs/task1/ctr-1", 2000, "",
	)

	ev := model.NewFakeEvent()
	ev.ProcessCacheEntry = entry
	ev.ProcessContext = &entry.ProcessContext

	rule, kd := makeEBPFLessKillRule("container", "SIGKILL")
	killed, _ := h.probe.processKiller.KillAndReport(kd, rule, ev)
	require.True(t, killed)

	// Racing fork in the same container -> must be killed immediately.
	h.probe.handleClientMsg(h.client, &ebpfless.Message{
		Type: ebpfless.MessageTypeSyscall,
		Syscall: &ebpfless.SyscallMsg{
			Type:        ebpfless.SyscallTypeFork,
			PID:         202,
			Timestamp:   3000,
			ContainerID: "ctr-1",
			CGroupID:    "/ecs/task1/ctr-1",
			Fork:        &ebpfless.ForkSyscallMsg{PPID: 200},
		},
	})

	// Racing exec in the same container -> must be killed immediately.
	h.probe.handleClientMsg(h.client, &ebpfless.Message{
		Type: ebpfless.MessageTypeSyscall,
		Syscall: &ebpfless.SyscallMsg{
			Type:        ebpfless.SyscallTypeExec,
			PID:         203,
			Timestamp:   4000,
			ContainerID: "ctr-1",
			CGroupID:    "/ecs/task1/ctr-1",
			Exec: &ebpfless.ExecSyscallMsg{
				PPID: 202,
				File: ebpfless.FileSyscallMsg{Filename: "/usr/bin/curl"},
			},
		},
	})

	// Excluded binary -> must NOT be killed.
	h.probe.handleClientMsg(h.client, &ebpfless.Message{
		Type: ebpfless.MessageTypeSyscall,
		Syscall: &ebpfless.SyscallMsg{
			Type:        ebpfless.SyscallTypeExec,
			PID:         204,
			Timestamp:   4500,
			ContainerID: "ctr-1",
			CGroupID:    "/ecs/task1/ctr-1",
			Exec: &ebpfless.ExecSyscallMsg{
				PPID: 200,
				File: ebpfless.FileSyscallMsg{Filename: "/opt/datadog-agent/bin/agent/agent"},
			},
		},
	})

	// Procfs scan picking up a sibling container process in pidMode: task -> must NOT be killed.
	h.probe.handleClientMsg(h.client, &ebpfless.Message{
		Type: ebpfless.MessageTypeSyscall,
		Syscall: &ebpfless.SyscallMsg{
			Type:        ebpfless.SyscallTypeExec,
			PID:         301,
			Timestamp:   5000,
			ContainerID: "ctr-2",
			CGroupID:    "/ecs/task1/ctr-2",
			Exec: &ebpfless.ExecSyscallMsg{
				PPID:       1,
				FromProcFS: true,
				File:       ebpfless.FileSyscallMsg{Filename: "/usr/bin/sibling"},
			},
		},
	})

	assert.Equal(t, []recordedKill{
		{pid: 200, sig: uint32(unix.SIGKILL)},
		{pid: 202, sig: uint32(unix.SIGKILL)},
		{pid: 203, sig: uint32(unix.SIGKILL)},
	}, h.killedPIDs())
}

func TestProcessKillerEBPFLessGoodbyeFlushesPendingReports(t *testing.T) {
	h := newEBPFLessKillTestHarness(t, 42, time.Second)

	report := &KillActionReport{
		Signal:   "SIGKILL",
		Scope:    "container",
		Status:   KillActionStatusPerformed,
		KilledAt: time.Now().Add(-killActionFlushDelay - time.Second),
	}
	h.probe.processKiller.Lock()
	h.probe.processKiller.pendingReports = append(h.probe.processKiller.pendingReports, report)
	h.probe.processKiller.Unlock()

	h.probe.handleClientGoodbye(h.client)

	report.RLock()
	assert.True(t, report.resolved)
	report.RUnlock()
}

func TestProcessKillerEBPFLessWarmupDoesNotArmTracerFallbackEarly(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newEBPFLessKillTestHarness(t, 42, 40*time.Millisecond)
		h.probe.config.RuntimeSecurity.EnforcementDisarmerContainerEnabled = true
		h.probe.config.RuntimeSecurity.EnforcementDisarmerContainerMaxAllowed = 2
		h.probe.config.RuntimeSecurity.EnforcementDisarmerContainerPeriod = 150 * time.Millisecond
		h.probe.processKiller.useDisarmers.Store(true)

		h.setProc(100, "/cws-instrumentation-volume/cws-instrumentation", 1000)
		h.setProc(200, "/usr/bin/caddy", 2000)

		h.probe.handleClientMsg(h.client, &ebpfless.Message{
			Type: ebpfless.MessageTypeHello,
			Hello: &ebpfless.HelloMsg{
				NSID:             42,
				PID:              100,
				Mode:             ebpfless.WrappedMode,
				CGroupID:         "/ecs/task1/ctr-1",
				ContainerContext: &ebpfless.ContainerContext{ID: "ctr-1"},
			},
		})
		entry := h.probe.Resolvers.ProcessResolver.AddExecEntry(
			process.CacheResolverKey{Pid: 200, NSID: 42}, 100,
			"/usr/bin/caddy", []string{"caddy"}, false, nil, false,
			"ctr-1", "/ecs/task1/ctr-1", 2000, "",
		)

		ev := model.NewFakeEvent()
		ev.ProcessCacheEntry = entry
		ev.ProcessContext = &entry.ProcessContext

		rule, kd := makeEBPFLessKillRule("container", "SIGKILL")
		killed, report := h.probe.processKiller.KillAndReport(kd, rule, ev)
		require.False(t, killed)
		require.NotNil(t, report)
		assert.Equal(t, KillActionStatusQueued, report.Status)

		// During warmup, neither processes nor the tracer fallback should be triggered.
		time.Sleep(80 * time.Millisecond)
		synctest.Wait()
		assert.Empty(t, h.killedPIDs())
		assert.Empty(t, h.tracerKilled())

		// Once warmup expires and processPendingKills runs, PID 200 is killed and the fallback fires.
		time.Sleep(100 * time.Millisecond)
		h.probe.processKiller.processPendingKills()
		assert.Equal(t, []recordedKill{{pid: 200, sig: uint32(unix.SIGKILL)}}, h.killedPIDs())

		select {
		case rec := <-h.tracerCh:
			assert.Equal(t, recordedTracerKill{pid: 100, createTime: 1000}, rec)
		case <-time.After(time.Second):
			t.Fatal("expected tracer fallback SIGKILL after queued kill executed")
		}
	})
}

func TestCreateTimeMatches(t *testing.T) {
	const base uint64 = 1_700_000_000_000

	assert.True(t, createTimeMatches(base, base))
	assert.True(t, createTimeMatches(base, base+1))
	assert.True(t, createTimeMatches(base, base+killWithinMillis))
	assert.False(t, createTimeMatches(base, base+killWithinMillis+1))
	assert.True(t, createTimeMatches(base+1, base))
	assert.True(t, createTimeMatches(base+killWithinMillis, base))
	assert.False(t, createTimeMatches(base+killWithinMillis+1, base))
}

func TestKillProcessFromProcFSCreateTimeSkew(t *testing.T) {
	pid := os.Getpid()
	info, err := getProcInfoFromProcFS(uint32(pid))
	require.NoError(t, err)
	actualCreateTime := info.createdAt

	// Signal 0 checks existence/permissions without affecting the test process.
	require.NoError(t, killProcessFromProcFS(0, &killContext{pid: pid, createdAt: actualCreateTime}))
	require.NoError(t, killProcessFromProcFS(0, &killContext{pid: pid, createdAt: actualCreateTime - 500}))
	require.NoError(t, killProcessFromProcFS(0, &killContext{pid: pid, createdAt: actualCreateTime + 500}))

	err = killProcessFromProcFS(0, &killContext{pid: pid, createdAt: actualCreateTime - killWithinMillis - 1})
	assert.ErrorContains(t, err, "create at timestamps don't match")

	err = killProcessFromProcFS(0, &killContext{pid: pid, createdAt: actualCreateTime + killWithinMillis + 1})
	assert.ErrorContains(t, err, "create at timestamps don't match")

	target := ebpflessKillScope{
		containerID: info.containerID,
		cgroupID:    info.cgroupID,
	}

	err = killTracerFromProcFS(uint32(pid), actualCreateTime-killWithinMillis-1, target, true)
	assert.ErrorContains(t, err, "tracer create at timestamps don't match")

	err = killTracerFromProcFS(uint32(pid), actualCreateTime+killWithinMillis+1, target, true)
	assert.ErrorContains(t, err, "tracer create at timestamps don't match")

	err = killTracerFromProcFS(uint32(pid), 0, target, true)
	assert.ErrorContains(t, err, "tracer create time unavailable")

	err = killTracerWithSignal(uint32(pid), actualCreateTime, ebpflessKillScope{
		containerID: "non-matching-container",
		cgroupID:    "/non-matching/cgroup",
	}, true, 0)
	assert.ErrorContains(t, err, "does not match target")

	if info.containerID != "" || info.cgroupID != "" {
		require.NoError(t, killTracerWithSignal(uint32(pid), actualCreateTime, target, true, 0))
	}
}

func TestProcessKillerEBPFLessZeroPIDNamespaceRejected(t *testing.T) {
	cases := []struct {
		name       string
		selfNSID   uint64
		targetNSID uint64
	}{
		{name: "zero_self_nsid", selfNSID: 0, targetNSID: 42},
		{name: "zero_target_nsid", selfNSID: 42, targetNSID: 0},
		{name: "both_zero", selfNSID: 0, targetNSID: 0},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newEBPFLessKillTestHarness(t, tc.selfNSID, 40*time.Millisecond)
			h.setProc(100, "/cws-instrumentation-volume/cws-instrumentation", 1000)
			h.setProc(200, "/usr/bin/caddy", 2000)

			entry := h.probe.Resolvers.ProcessResolver.AddExecEntry(
				process.CacheResolverKey{Pid: 200, NSID: tc.targetNSID}, 100,
				"/usr/bin/caddy", []string{"caddy"}, false, nil, false,
				"ctr-1", "/ecs/task1/ctr-1", 2000, "",
			)
			ev := model.NewFakeEvent()
			ev.ProcessCacheEntry = entry
			ev.ProcessContext = &entry.ProcessContext

			for _, scope := range []string{"process", "container", "cgroup"} {
				rule, kd := makeEBPFLessKillRule(scope, "SIGKILL")
				killed, report := h.probe.processKiller.KillAndReport(kd, rule, ev)
				assert.False(t, killed, "scope=%s", scope)
				assert.Nil(t, report, "scope=%s", scope)
			}

			h.killer.killRacingProcess(ebpflessKillScope{
				nsID:        tc.targetNSID,
				containerID: "ctr-1",
				cgroupID:    "/ecs/task1/ctr-1",
			}, 200, 2000, "/usr/bin/caddy")
			assert.Empty(t, h.killedPIDs())

			h.probe.Lock()
			h.client.nsID = tc.targetNSID
			h.client.tracerPID = 100
			h.client.tracerCreateTime = 1000
			h.client.containerID = "ctr-1"
			h.client.killing = true
			h.probe.Unlock()

			h.probe.onTracerKillFallbackTimeout(h.client, ebpflessKillScope{
				nsID:        tc.targetNSID,
				containerID: "ctr-1",
				cgroupID:    "/ecs/task1/ctr-1",
			}, 40*time.Millisecond)
			assert.Empty(t, h.tracerKilled())
		})
	}
}

func TestProcessKillerEBPFLessFailedKillDoesNotArmFallback(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newEBPFLessKillTestHarness(t, 42, 40*time.Millisecond)
		h.setProc(100, "/cws-instrumentation-volume/cws-instrumentation", 1000)
		h.setProc(200, "/usr/bin/caddy", 2000)
		h.setProc(202, "/bin/sh", 3000)

		origKill := h.killer.killProcessFn
		h.killer.killProcessFn = func(_ uint32, _ *killContext) error {
			return assert.AnError
		}

		h.probe.handleClientMsg(h.client, &ebpfless.Message{
			Type: ebpfless.MessageTypeHello,
			Hello: &ebpfless.HelloMsg{
				NSID:             42,
				PID:              100,
				Mode:             ebpfless.WrappedMode,
				CGroupID:         "/ecs/task1/ctr-1",
				ContainerContext: &ebpfless.ContainerContext{ID: "ctr-1"},
			},
		})
		entry := h.probe.Resolvers.ProcessResolver.AddExecEntry(
			process.CacheResolverKey{Pid: 200, NSID: 42}, 100,
			"/usr/bin/caddy", []string{"caddy"}, false, nil, false,
			"ctr-1", "/ecs/task1/ctr-1", 2000, "",
		)

		ev := model.NewFakeEvent()
		ev.ProcessCacheEntry = entry
		ev.ProcessContext = &entry.ProcessContext

		rule, kd := makeEBPFLessKillRule("container", "SIGKILL")
		killed, report := h.probe.processKiller.KillAndReport(kd, rule, ev)
		require.True(t, killed)
		require.NotNil(t, report)
		assert.Equal(t, KillActionStatusError, report.Status)

		time.Sleep(100 * time.Millisecond)
		synctest.Wait()
		assert.Empty(t, h.tracerKilled())

		// Subsequent fork must not be treated as a racing process since the kill never armed fallback.
		h.killer.killProcessFn = origKill
		h.probe.handleClientMsg(h.client, &ebpfless.Message{
			Type: ebpfless.MessageTypeSyscall,
			Syscall: &ebpfless.SyscallMsg{
				Type:        ebpfless.SyscallTypeFork,
				PID:         202,
				Timestamp:   3000,
				ContainerID: "ctr-1",
				CGroupID:    "/ecs/task1/ctr-1",
				Fork:        &ebpfless.ForkSyscallMsg{PPID: 200},
			},
		})
		assert.Empty(t, h.killedPIDs())
	})
}

func TestProcessKillerEBPFLessFallbackFailureClearsKilling(t *testing.T) {
	cases := []struct {
		name            string
		failKill        bool
		missingCreateAt bool
	}{
		{name: "kill_tracer_error", failKill: true},
		{name: "zero_tracer_create_time", missingCreateAt: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newEBPFLessKillTestHarness(t, 42, 40*time.Millisecond)
				if !tc.missingCreateAt {
					h.setProc(100, "/cws-instrumentation-volume/cws-instrumentation", 1000)
				}
				h.setProc(200, "/usr/bin/caddy", 2000)
				h.setProc(202, "/bin/sh", 3000)

				if tc.failKill {
					h.killer.killTracerFn = func(_ uint32, _ uint64, _ ebpflessKillScope, _ bool) error {
						return assert.AnError
					}
				}

				h.probe.handleClientMsg(h.client, &ebpfless.Message{
					Type: ebpfless.MessageTypeHello,
					Hello: &ebpfless.HelloMsg{
						NSID:             42,
						PID:              100,
						Mode:             ebpfless.WrappedMode,
						CGroupID:         "/ecs/task1/ctr-1",
						ContainerContext: &ebpfless.ContainerContext{ID: "ctr-1"},
					},
				})
				entry := h.probe.Resolvers.ProcessResolver.AddExecEntry(
					process.CacheResolverKey{Pid: 200, NSID: 42}, 100,
					"/usr/bin/caddy", []string{"caddy"}, false, nil, false,
					"ctr-1", "/ecs/task1/ctr-1", 2000, "",
				)

				ev := model.NewFakeEvent()
				ev.ProcessCacheEntry = entry
				ev.ProcessContext = &entry.ProcessContext

				rule, kd := makeEBPFLessKillRule("container", "SIGKILL")
				killed, _ := h.probe.processKiller.KillAndReport(kd, rule, ev)
				require.True(t, killed)
				require.Equal(t, []recordedKill{{pid: 200, sig: uint32(unix.SIGKILL)}}, h.killedPIDs())

				time.Sleep(100 * time.Millisecond)
				synctest.Wait()
				if tc.missingCreateAt {
					assert.Empty(t, h.tracerKilled())
				}

				// After fallback fails (or cannot run), killing state must be cleared so future forks are not probed/killed.
				h.probe.handleClientMsg(h.client, &ebpfless.Message{
					Type: ebpfless.MessageTypeSyscall,
					Syscall: &ebpfless.SyscallMsg{
						Type:        ebpfless.SyscallTypeFork,
						PID:         202,
						Timestamp:   3000,
						ContainerID: "ctr-1",
						CGroupID:    "/ecs/task1/ctr-1",
						Fork:        &ebpfless.ForkSyscallMsg{PPID: 200},
					},
				})
				assert.Equal(t, []recordedKill{{pid: 200, sig: uint32(unix.SIGKILL)}}, h.killedPIDs())
			})
		})
	}
}

func TestProcessKillerEBPFLessGetTracerCreateTimeDoesNotRequireExe(t *testing.T) {
	h := newEBPFLessKillTestHarness(t, 42, 40*time.Millisecond)
	// Empty exe simulates EACCES on /proc/<pid>/exe without CAP_SYS_PTRACE.
	h.setProc(100, "", 12345)

	target := ebpflessKillScope{
		nsID:        42,
		containerID: "ctr-1",
		cgroupID:    "/ecs/task1/ctr-1",
	}

	assert.EqualValues(t, 12345, h.killer.getTracerCreateTime(100, target))
	assert.ErrorContains(t, h.killer.killTracer(100, 0, target), "without verified create time")
}

func TestProcessKillerEBPFLessRecycledPIDInSiblingContainerSkipped(t *testing.T) {
	h := newEBPFLessKillTestHarness(t, 42, time.Second)

	h.setProc(100, "/cws-instrumentation-volume/cws-instrumentation", 1000)
	h.setProc(200, "/usr/bin/caddy", 2000)
	// PIDs 250 and 251 were cached/reported for ctr-1, but procfs shows they now belong to sibling ctr-2.
	h.setProcWithContext(250, "/usr/bin/postgres", 2100, "ctr-2", "/ecs/task1/ctr-2")
	h.setProcWithContext(251, "/usr/bin/worker", 3000, "ctr-2", "/ecs/task1/ctr-2")

	h.probe.handleClientMsg(h.client, &ebpfless.Message{
		Type: ebpfless.MessageTypeHello,
		Hello: &ebpfless.HelloMsg{
			NSID:             42,
			PID:              100,
			Mode:             ebpfless.WrappedMode,
			CGroupID:         "/ecs/task1/ctr-1",
			ContainerContext: &ebpfless.ContainerContext{ID: "ctr-1"},
		},
	})
	entry := h.probe.Resolvers.ProcessResolver.AddExecEntry(
		process.CacheResolverKey{Pid: 200, NSID: 42}, 100,
		"/usr/bin/caddy", []string{"caddy"}, false, nil, false,
		"ctr-1", "/ecs/task1/ctr-1", 2000*uint64(time.Millisecond), "",
	)
	// Stale cache entry for PID 250 still pointing to ctr-1.
	h.probe.Resolvers.ProcessResolver.AddExecEntry(
		process.CacheResolverKey{Pid: 250, NSID: 42}, 200,
		"/bin/sh", []string{"sh"}, false, nil, false,
		"ctr-1", "/ecs/task1/ctr-1", 2050*uint64(time.Millisecond), "",
	)

	ev := model.NewFakeEvent()
	ev.ProcessCacheEntry = entry
	ev.ProcessContext = &entry.ProcessContext

	rule, kd := makeEBPFLessKillRule("container", "SIGKILL")
	killed, _ := h.probe.processKiller.KillAndReport(kd, rule, ev)
	require.True(t, killed)
	assert.Equal(t, []recordedKill{{pid: 200, sig: uint32(unix.SIGKILL)}}, h.killedPIDs())

	// Stale racing fork for PID 251 whose PID was already recycled by sibling ctr-2 must not be killed.
	h.probe.handleClientMsg(h.client, &ebpfless.Message{
		Type: ebpfless.MessageTypeSyscall,
		Syscall: &ebpfless.SyscallMsg{
			Type:        ebpfless.SyscallTypeFork,
			PID:         251,
			Timestamp:   3000 * uint64(time.Millisecond),
			ContainerID: "ctr-1",
			CGroupID:    "/ecs/task1/ctr-1",
			Fork:        &ebpfless.ForkSyscallMsg{PPID: 200},
		},
	})
	assert.Equal(t, []recordedKill{{pid: 200, sig: uint32(unix.SIGKILL)}}, h.killedPIDs())
}

func TestProcessKillerEBPFLessPrivateCGroupNSFallsBackToCreateTime(t *testing.T) {
	h := newEBPFLessKillTestHarness(t, 42, time.Second)
	const baseMs uint64 = 1_700_000_000_000

	// Live procfs exposes empty container/cgroup IDs (e.g. private cgroupns "0::/").
	h.setProcWithContext(100, "/cws-instrumentation-volume/cws-instrumentation", baseMs, "", "")
	h.setProcWithContext(200, "/usr/bin/caddy", baseMs+100, "", "")
	h.setProcWithContext(250, "/usr/bin/recycled", baseMs+10_000, "", "")
	h.setProcWithContext(202, "/bin/sh", baseMs+500, "", "")
	h.setProcWithContext(251, "/usr/bin/recycled-fork", baseMs+20_000, "", "")

	h.probe.handleClientMsg(h.client, &ebpfless.Message{
		Type: ebpfless.MessageTypeHello,
		Hello: &ebpfless.HelloMsg{
			NSID:             42,
			PID:              100,
			Mode:             ebpfless.WrappedMode,
			CGroupID:         "/ecs/task1/ctr-1",
			ContainerContext: &ebpfless.ContainerContext{ID: "ctr-1"},
		},
	})
	entry := h.probe.Resolvers.ProcessResolver.AddExecEntry(
		process.CacheResolverKey{Pid: 200, NSID: 42}, 100,
		"/usr/bin/caddy", []string{"caddy"}, false, nil, false,
		"ctr-1", "/ecs/task1/ctr-1", (baseMs+100)*uint64(time.Millisecond), "",
	)
	// Stale cache entry for PID 250 with an old ExecTime that does not match live createTime.
	h.probe.Resolvers.ProcessResolver.AddExecEntry(
		process.CacheResolverKey{Pid: 250, NSID: 42}, 200,
		"/bin/sh", []string{"sh"}, false, nil, false,
		"ctr-1", "/ecs/task1/ctr-1", (baseMs+150)*uint64(time.Millisecond), "",
	)

	ev := model.NewFakeEvent()
	ev.ProcessCacheEntry = entry
	ev.ProcessContext = &entry.ProcessContext

	rule, kd := makeEBPFLessKillRule("container", "SIGKILL")
	killed, _ := h.probe.processKiller.KillAndReport(kd, rule, ev)
	require.True(t, killed)

	// Racing fork with matching timestamp -> killed.
	h.probe.handleClientMsg(h.client, &ebpfless.Message{
		Type: ebpfless.MessageTypeSyscall,
		Syscall: &ebpfless.SyscallMsg{
			Type:        ebpfless.SyscallTypeFork,
			PID:         202,
			Timestamp:   (baseMs + 500) * uint64(time.Millisecond),
			ContainerID: "ctr-1",
			CGroupID:    "/ecs/task1/ctr-1",
			Fork:        &ebpfless.ForkSyscallMsg{PPID: 200},
		},
	})

	// Racing fork whose PID was recycled much later -> skipped.
	h.probe.handleClientMsg(h.client, &ebpfless.Message{
		Type: ebpfless.MessageTypeSyscall,
		Syscall: &ebpfless.SyscallMsg{
			Type:        ebpfless.SyscallTypeFork,
			PID:         251,
			Timestamp:   (baseMs + 600) * uint64(time.Millisecond),
			ContainerID: "ctr-1",
			CGroupID:    "/ecs/task1/ctr-1",
			Fork:        &ebpfless.ForkSyscallMsg{PPID: 200},
		},
	})

	assert.Equal(t, []recordedKill{
		{pid: 200, sig: uint32(unix.SIGKILL)},
		{pid: 202, sig: uint32(unix.SIGKILL)},
	}, h.killedPIDs())
}

func TestProcessKillerEBPFLessFallsBackToCachedExeWhenProcExeUnavailable(t *testing.T) {
	h := newEBPFLessKillTestHarness(t, 42, time.Second)

	// Empty exe simulates EACCES reading /proc/<pid>/exe without CAP_SYS_PTRACE on the agent.
	h.setProc(100, "", 1000)
	h.setProc(200, "", 2000)
	h.setProc(202, "", 3000)
	h.setProc(203, "", 3500)

	h.probe.handleClientMsg(h.client, &ebpfless.Message{
		Type: ebpfless.MessageTypeHello,
		Hello: &ebpfless.HelloMsg{
			NSID:             42,
			PID:              100,
			Mode:             ebpfless.WrappedMode,
			CGroupID:         "/ecs/task1/ctr-1",
			ContainerContext: &ebpfless.ContainerContext{ID: "ctr-1"},
		},
	})
	entry := h.probe.Resolvers.ProcessResolver.AddExecEntry(
		process.CacheResolverKey{Pid: 200, NSID: 42}, 100,
		"/usr/bin/caddy", []string{"caddy"}, false, nil, false,
		"ctr-1", "/ecs/task1/ctr-1", 2000*uint64(time.Millisecond), "",
	)

	ev := model.NewFakeEvent()
	ev.ProcessCacheEntry = entry
	ev.ProcessContext = &entry.ProcessContext

	rule, kd := makeEBPFLessKillRule("container", "SIGKILL")
	killed, _ := h.probe.processKiller.KillAndReport(kd, rule, ev)
	require.True(t, killed)

	// Racing exec of an excluded binary must still be protected via cached/reported path.
	h.probe.handleClientMsg(h.client, &ebpfless.Message{
		Type: ebpfless.MessageTypeSyscall,
		Syscall: &ebpfless.SyscallMsg{
			Type:        ebpfless.SyscallTypeExec,
			PID:         202,
			Timestamp:   3000 * uint64(time.Millisecond),
			ContainerID: "ctr-1",
			CGroupID:    "/ecs/task1/ctr-1",
			Exec: &ebpfless.ExecSyscallMsg{
				PPID: 200,
				File: ebpfless.FileSyscallMsg{Filename: "/opt/datadog-agent/bin/agent/agent"},
			},
		},
	})

	// Racing exec of a normal binary must still be killed when /proc/<pid>/exe is unavailable.
	h.probe.handleClientMsg(h.client, &ebpfless.Message{
		Type: ebpfless.MessageTypeSyscall,
		Syscall: &ebpfless.SyscallMsg{
			Type:        ebpfless.SyscallTypeExec,
			PID:         203,
			Timestamp:   3500 * uint64(time.Millisecond),
			ContainerID: "ctr-1",
			CGroupID:    "/ecs/task1/ctr-1",
			Exec: &ebpfless.ExecSyscallMsg{
				PPID: 200,
				File: ebpfless.FileSyscallMsg{Filename: "/usr/bin/curl"},
			},
		},
	})

	assert.Equal(t, []recordedKill{
		{pid: 200, sig: uint32(unix.SIGKILL)},
		{pid: 203, sig: uint32(unix.SIGKILL)},
	}, h.killedPIDs())
}

func TestProcessKillerEBPFLessProcessScopeCreateTime(t *testing.T) {
	h := newEBPFLessKillTestHarness(t, 42, time.Second)
	const baseMs uint64 = 1_700_000_000_000

	forkTime := time.UnixMilli(int64(baseMs))
	execTime := time.UnixMilli(int64(baseMs + 10_000)) // exec 10s after fork

	entry := model.NewProcessCacheEntry()
	entry.Pid = 200
	entry.NSID = 42
	entry.ForkTime = forkTime
	entry.ExecTime = execTime
	entry.FileEvent.PathnameStr = "/usr/bin/curl"

	ev := model.NewFakeEvent()
	ev.ProcessCacheEntry = entry
	ev.ProcessContext = &entry.ProcessContext

	pcs, err := h.killer.getProcesses("process", ev, entry)
	require.NoError(t, err)
	require.Len(t, pcs, 1)
	assert.EqualValues(t, baseMs, pcs[0].createdAt)

	// Zero ForkTime and ExecTime must return an error instead of wrapping to a huge uint64.
	zeroEntry := model.NewProcessCacheEntry()
	zeroEntry.Pid = 201
	zeroEntry.NSID = 42
	zeroEv := model.NewFakeEvent()
	zeroEv.ProcessCacheEntry = zeroEntry
	zeroEv.ProcessContext = &zeroEntry.ProcessContext

	pcs, err = h.killer.getProcesses("process", zeroEv, zeroEntry)
	assert.ErrorContains(t, err, "process create time unavailable")
	assert.Empty(t, pcs)
}

func TestProcessKillerEBPFLessCGroupNamespaceComparison(t *testing.T) {
	const baseMs uint64 = 1_700_000_000_000

	t.Run("different_cgroup_ns_falls_back_to_create_time", func(t *testing.T) {
		h := newEBPFLessKillTestHarness(t, 42, time.Second)
		h.killer.selfCGroupNSID = 77

		// Agent reads relative path "/../app-scope/worker" (no container ID extracted), while
		// tracer in a different cgroupns (88) reported "/worker".
		h.setProcWithContext(100, "/cws-instrumentation-volume/cws-instrumentation", baseMs, "", "/../app-scope")
		h.setProcWithContext(200, "/usr/bin/caddy", baseMs+100, "", "/../app-scope/worker")
		h.setProcWithContext(250, "/usr/bin/recycled", baseMs+10_000, "", "/../other-scope/worker")

		h.probe.handleClientMsg(h.client, &ebpfless.Message{
			Type: ebpfless.MessageTypeHello,
			Hello: &ebpfless.HelloMsg{
				NSID:             42,
				CGroupNSID:       88,
				PID:              100,
				Mode:             ebpfless.WrappedMode,
				CGroupID:         "/worker",
				ContainerContext: &ebpfless.ContainerContext{ID: "ctr-1"},
			},
		})
		entry := h.probe.Resolvers.ProcessResolver.AddExecEntry(
			process.CacheResolverKey{Pid: 200, NSID: 42}, 100,
			"/usr/bin/caddy", []string{"caddy"}, false, nil, false,
			"ctr-1", "/worker", (baseMs+100)*uint64(time.Millisecond), "",
		)
		h.probe.Resolvers.ProcessResolver.AddExecEntry(
			process.CacheResolverKey{Pid: 250, NSID: 42}, 200,
			"/bin/sh", []string{"sh"}, false, nil, false,
			"ctr-1", "/worker", (baseMs+150)*uint64(time.Millisecond), "",
		)

		ev := model.NewFakeEvent()
		ev.ProcessCacheEntry = entry
		ev.ProcessContext = &entry.ProcessContext

		rule, kd := makeEBPFLessKillRule("cgroup", "SIGKILL")
		killed, _ := h.probe.processKiller.KillAndReport(kd, rule, ev)
		require.True(t, killed)
		assert.Equal(t, []recordedKill{{pid: 200, sig: uint32(unix.SIGKILL)}}, h.killedPIDs())
	})

	t.Run("same_cgroup_ns_compares_cgroup_paths", func(t *testing.T) {
		h := newEBPFLessKillTestHarness(t, 42, time.Second)
		h.killer.selfCGroupNSID = 77

		// Same cgroupns (77): live cgroup path is authoritative even if create time is close.
		h.setProcWithContext(100, "/cws-instrumentation-volume/cws-instrumentation", baseMs, "", "/system.slice/app.service")
		h.setProcWithContext(200, "/usr/bin/caddy", baseMs+100, "", "/system.slice/app.service")
		h.setProcWithContext(250, "/usr/bin/other", baseMs+150, "", "/system.slice/other.service")

		h.probe.handleClientMsg(h.client, &ebpfless.Message{
			Type: ebpfless.MessageTypeHello,
			Hello: &ebpfless.HelloMsg{
				NSID:             42,
				CGroupNSID:       77,
				PID:              100,
				Mode:             ebpfless.WrappedMode,
				CGroupID:         "/system.slice/app.service",
				ContainerContext: &ebpfless.ContainerContext{},
			},
		})
		entry := h.probe.Resolvers.ProcessResolver.AddExecEntry(
			process.CacheResolverKey{Pid: 200, NSID: 42}, 100,
			"/usr/bin/caddy", []string{"caddy"}, false, nil, false,
			"", "/system.slice/app.service", (baseMs+100)*uint64(time.Millisecond), "",
		)
		h.probe.Resolvers.ProcessResolver.AddExecEntry(
			process.CacheResolverKey{Pid: 250, NSID: 42}, 200,
			"/bin/sh", []string{"sh"}, false, nil, false,
			"", "/system.slice/app.service", (baseMs+150)*uint64(time.Millisecond), "",
		)

		ev := model.NewFakeEvent()
		ev.ProcessCacheEntry = entry
		ev.ProcessContext = &entry.ProcessContext

		rule, kd := makeEBPFLessKillRule("cgroup", "SIGKILL")
		killed, _ := h.probe.processKiller.KillAndReport(kd, rule, ev)
		require.True(t, killed)
		assert.Equal(t, []recordedKill{{pid: 200, sig: uint32(unix.SIGKILL)}}, h.killedPIDs())
	})
}

func TestProcessKillerEBPFLessTracerFallbackRejectsSiblingPID(t *testing.T) {
	const baseMs uint64 = 1_700_000_000_000

	t.Run("sibling_in_other_container_rejected_at_hello_and_timeout", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			h := newEBPFLessKillTestHarness(t, 42, 40*time.Millisecond)

			// Workload in ctr-1, sibling process in ctr-2 (shared PID namespace).
			h.setProcWithContext(200, "/usr/bin/app", baseMs+100, "ctr-1", "/docker/ctr-1")
			h.setProcWithContext(300, "/usr/bin/sibling", baseMs, "ctr-2", "/docker/ctr-2")

			// Unprivileged workload in ctr-1 claims sibling PID 300 as its tracer in HelloMsg.
			h.probe.handleClientMsg(h.client, &ebpfless.Message{
				Type: ebpfless.MessageTypeHello,
				Hello: &ebpfless.HelloMsg{
					NSID:             42,
					PID:              300,
					Mode:             ebpfless.WrappedMode,
					CGroupID:         "/docker/ctr-1",
					ContainerContext: &ebpfless.ContainerContext{ID: "ctr-1"},
				},
			})

			assert.Zero(t, h.client.tracerCreateTime, "sibling PID must not be accepted as tracer at Hello")

			entry := h.probe.Resolvers.ProcessResolver.AddExecEntry(
				process.CacheResolverKey{Pid: 200, NSID: 42}, 1,
				"/usr/bin/app", []string{"app"}, false, nil, false,
				"ctr-1", "/docker/ctr-1", (baseMs+100)*uint64(time.Millisecond), "",
			)
			ev := model.NewFakeEvent()
			ev.ProcessCacheEntry = entry
			ev.ProcessContext = &entry.ProcessContext

			rule, kd := makeEBPFLessKillRule("cgroup", "SIGKILL")
			killed, _ := h.probe.processKiller.KillAndReport(kd, rule, ev)
			require.True(t, killed)
			assert.Equal(t, []recordedKill{{pid: 200, sig: uint32(unix.SIGKILL)}}, h.killedPIDs())

			time.Sleep(100 * time.Millisecond)
			synctest.Wait()
			assert.Empty(t, h.tracerKilled(), "fallback must not kill sibling PID 300")
		})
	})

	t.Run("tracer_pid_recycled_by_sibling_before_timeout_rejected", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			h := newEBPFLessKillTestHarness(t, 42, 40*time.Millisecond)

			h.setProcWithContext(100, "/cws-instrumentation-volume/cws-instrumentation", baseMs, "ctr-1", "/docker/ctr-1")
			h.setProcWithContext(200, "/usr/bin/app", baseMs+100, "ctr-1", "/docker/ctr-1")

			h.probe.handleClientMsg(h.client, &ebpfless.Message{
				Type: ebpfless.MessageTypeHello,
				Hello: &ebpfless.HelloMsg{
					NSID:             42,
					PID:              100,
					Mode:             ebpfless.WrappedMode,
					CGroupID:         "/docker/ctr-1",
					ContainerContext: &ebpfless.ContainerContext{ID: "ctr-1"},
				},
			})
			require.Equal(t, baseMs, h.client.tracerCreateTime)

			entry := h.probe.Resolvers.ProcessResolver.AddExecEntry(
				process.CacheResolverKey{Pid: 200, NSID: 42}, 100,
				"/usr/bin/app", []string{"app"}, false, nil, false,
				"ctr-1", "/docker/ctr-1", (baseMs+100)*uint64(time.Millisecond), "",
			)
			ev := model.NewFakeEvent()
			ev.ProcessCacheEntry = entry
			ev.ProcessContext = &entry.ProcessContext

			rule, kd := makeEBPFLessKillRule("container", "SIGKILL")
			killed, _ := h.probe.processKiller.KillAndReport(kd, rule, ev)
			require.True(t, killed)

			// Before fallback fires, PID 100 is recycled by sibling container ctr-2 within killWithinMillis.
			h.setProcWithContext(100, "/usr/bin/sibling", baseMs+500, "ctr-2", "/docker/ctr-2")

			time.Sleep(100 * time.Millisecond)
			synctest.Wait()
			assert.Empty(t, h.tracerKilled(), "fallback must not kill recycled PID belonging to sibling container")
		})
	})

	t.Run("private_cgroup_ns_matches_observed_workload_cgroup_and_rejects_sibling", func(t *testing.T) {
		for _, tc := range []struct {
			name            string
			tracerCGroup    containerutils.CGroupID
			expectTracerSig bool
		}{
			{
				name:            "matching_relative_cgroup",
				tracerCGroup:    "/../app-scope/worker",
				expectTracerSig: true,
			},
			{
				name:            "sibling_relative_cgroup",
				tracerCGroup:    "/../other-scope/worker",
				expectTracerSig: false,
			},
			{
				name:            "empty_unverifiable_cgroup_fails_closed",
				tracerCGroup:    "",
				expectTracerSig: false,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					h := newEBPFLessKillTestHarness(t, 42, 40*time.Millisecond)
					h.killer.selfCGroupNSID = 77

					h.setProcWithContext(100, "/cws-instrumentation-volume/cws-instrumentation", baseMs, "", tc.tracerCGroup)
					h.setProcWithContext(200, "/usr/bin/app", baseMs+100, "", "/../app-scope/worker")

					h.probe.handleClientMsg(h.client, &ebpfless.Message{
						Type: ebpfless.MessageTypeHello,
						Hello: &ebpfless.HelloMsg{
							NSID:             42,
							CGroupNSID:       88,
							PID:              100,
							Mode:             ebpfless.WrappedMode,
							CGroupID:         "/worker",
							ContainerContext: &ebpfless.ContainerContext{ID: "ctr-1"},
						},
					})

					entry := h.probe.Resolvers.ProcessResolver.AddExecEntry(
						process.CacheResolverKey{Pid: 200, NSID: 42}, 100,
						"/usr/bin/app", []string{"app"}, false, nil, false,
						"ctr-1", "/worker", (baseMs+100)*uint64(time.Millisecond), "",
					)
					ev := model.NewFakeEvent()
					ev.ProcessCacheEntry = entry
					ev.ProcessContext = &entry.ProcessContext

					rule, kd := makeEBPFLessKillRule("cgroup", "SIGKILL")
					killed, _ := h.probe.processKiller.KillAndReport(kd, rule, ev)
					require.True(t, killed)

					time.Sleep(100 * time.Millisecond)
					synctest.Wait()
					if tc.expectTracerSig {
						assert.Equal(t, []recordedTracerKill{{pid: 100, createTime: baseMs}}, h.tracerKilled())
					} else {
						assert.Empty(t, h.tracerKilled())
					}
				})
			})
		}
	})

	t.Run("same_cgroup_ns_non_container_cgroup_validation", func(t *testing.T) {
		for _, tc := range []struct {
			name            string
			tracerCGroup    containerutils.CGroupID
			expectTracerSig bool
		}{
			{
				name:            "matching_cgroup",
				tracerCGroup:    "/system.slice/app.service",
				expectTracerSig: true,
			},
			{
				name:            "mismatched_sibling_cgroup",
				tracerCGroup:    "/system.slice/other.service",
				expectTracerSig: false,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					h := newEBPFLessKillTestHarness(t, 42, 40*time.Millisecond)
					h.killer.selfCGroupNSID = 77

					h.setProcWithContext(100, "/cws-instrumentation-volume/cws-instrumentation", baseMs, "", tc.tracerCGroup)
					h.setProcWithContext(200, "/usr/bin/app", baseMs+100, "", "/system.slice/app.service")

					h.probe.handleClientMsg(h.client, &ebpfless.Message{
						Type: ebpfless.MessageTypeHello,
						Hello: &ebpfless.HelloMsg{
							NSID:             42,
							CGroupNSID:       77,
							PID:              100,
							Mode:             ebpfless.WrappedMode,
							CGroupID:         "/system.slice/app.service",
							ContainerContext: &ebpfless.ContainerContext{},
						},
					})

					entry := h.probe.Resolvers.ProcessResolver.AddExecEntry(
						process.CacheResolverKey{Pid: 200, NSID: 42}, 100,
						"/usr/bin/app", []string{"app"}, false, nil, false,
						"", "/system.slice/app.service", (baseMs+100)*uint64(time.Millisecond), "",
					)
					ev := model.NewFakeEvent()
					ev.ProcessCacheEntry = entry
					ev.ProcessContext = &entry.ProcessContext

					rule, kd := makeEBPFLessKillRule("cgroup", "SIGKILL")
					killed, _ := h.probe.processKiller.KillAndReport(kd, rule, ev)
					require.True(t, killed)

					time.Sleep(100 * time.Millisecond)
					synctest.Wait()
					if tc.expectTracerSig {
						assert.Equal(t, []recordedTracerKill{{pid: 100, createTime: baseMs}}, h.tracerKilled())
					} else {
						assert.Empty(t, h.tracerKilled())
					}
				})
			})
		}
	})

	t.Run("pid_namespaced_mode_keeps_hello_working_without_kill", func(t *testing.T) {
		h := newEBPFLessKillTestHarness(t, 99, 40*time.Millisecond)

		h.probe.handleClientMsg(h.client, &ebpfless.Message{
			Type: ebpfless.MessageTypeHello,
			Hello: &ebpfless.HelloMsg{
				NSID:             42,
				PID:              1,
				Mode:             ebpfless.WrappedMode,
				CGroupID:         "/docker/ctr-1",
				ContainerContext: &ebpfless.ContainerContext{ID: "ctr-1"},
			},
		})

		assert.EqualValues(t, 42, h.client.nsID)
		assert.Equal(t, containerutils.ContainerID("ctr-1"), h.client.containerID)
		assert.Zero(t, h.client.tracerCreateTime)
		_, ok := h.probe.containerContexts["ctr-1"]
		assert.True(t, ok, "PID-namespaced Hello must still register container context for tracing")
	})

	t.Run("shared_cgroup_path_with_different_container_id_does_not_cross_signal_sibling_client", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			h := newEBPFLessKillTestHarness(t, 42, 40*time.Millisecond)

			// Sibling client cl2 belongs to ctr-2 (valid tracer PID 300 in ctr-2),
			// but reports the same cgroup path as ctr-1 (e.g. private cgroupns or forged CGroupID).
			c3, c4 := net.Pipe()
			t.Cleanup(func() {
				_ = c3.Close()
				_ = c4.Close()
			})
			cl2 := &client{conn: c3, probe: h.probe}
			h.probe.Lock()
			h.probe.clients[c3] = cl2
			h.probe.Unlock()

			h.setProcWithContext(100, "/cws-instrumentation-volume/cws-instrumentation", baseMs, "ctr-1", "/docker/ctr-1")
			h.setProcWithContext(200, "/usr/bin/app", baseMs+100, "ctr-1", "/docker/ctr-1")
			h.setProcWithContext(300, "/cws-instrumentation-volume/cws-instrumentation", baseMs+200, "ctr-2", "/docker/ctr-2")

			h.probe.handleClientMsg(cl2, &ebpfless.Message{
				Type: ebpfless.MessageTypeHello,
				Hello: &ebpfless.HelloMsg{
					NSID:             42,
					PID:              300,
					Mode:             ebpfless.WrappedMode,
					CGroupID:         "/worker",
					ContainerContext: &ebpfless.ContainerContext{ID: "ctr-2"},
				},
			})
			require.Equal(t, baseMs+200, cl2.tracerCreateTime)

			// Before ctr-1's own client registers, findClientLocked must NOT match cl2 for ctr-1.
			h.probe.Lock()
			assert.Nil(t, h.probe.findClientLocked(42, "ctr-1", "/worker"))
			h.probe.Unlock()

			// Register ctr-1's real client with the same relative cgroup path "/worker".
			h.probe.handleClientMsg(h.client, &ebpfless.Message{
				Type: ebpfless.MessageTypeHello,
				Hello: &ebpfless.HelloMsg{
					NSID:             42,
					PID:              100,
					Mode:             ebpfless.WrappedMode,
					CGroupID:         "/worker",
					ContainerContext: &ebpfless.ContainerContext{ID: "ctr-1"},
				},
			})

			entry := h.probe.Resolvers.ProcessResolver.AddExecEntry(
				process.CacheResolverKey{Pid: 200, NSID: 42}, 100,
				"/usr/bin/app", []string{"app"}, false, nil, false,
				"ctr-1", "/worker", (baseMs+100)*uint64(time.Millisecond), "",
			)
			ev := model.NewFakeEvent()
			ev.ProcessCacheEntry = entry
			ev.ProcessContext = &entry.ProcessContext

			rule, kd := makeEBPFLessKillRule("cgroup", "SIGKILL")
			killed, _ := h.probe.processKiller.KillAndReport(kd, rule, ev)
			require.True(t, killed)

			select {
			case rec := <-h.tracerCh:
				assert.Equal(t, recordedTracerKill{pid: 100, createTime: baseMs}, rec)
			case <-time.After(time.Second):
				t.Fatal("expected ctr-1's tracer fallback to fire")
			}
			assert.Equal(t, []recordedTracerKill{{pid: 100, createTime: baseMs}}, h.tracerKilled())
		})
	})

	t.Run("timeout_validates_against_original_workload_scope_not_client_fields", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			h := newEBPFLessKillTestHarness(t, 42, 40*time.Millisecond)

			h.setProcWithContext(200, "/usr/bin/app", baseMs+100, "ctr-1", "/docker/ctr-1")
			h.setProcWithContext(300, "/usr/bin/sibling", baseMs, "ctr-2", "/docker/ctr-2")

			// Client omits containerID and matches by cgroupID, with a sibling PID in ctr-2.
			h.probe.Lock()
			h.client.nsID = 42
			h.client.mode = ebpfless.WrappedMode
			h.client.containerID = ""
			h.client.cgroupID = "/worker"
			h.client.tracerPID = 300
			h.client.tracerCreateTime = baseMs
			h.probe.Unlock()

			// Workload kill targets ctr-1. Even though findClientLocked falls back to h.client
			// via cgroupID "/worker", timeout validation must use ctr-1's scope and reject PID 300.
			h.probe.armContainerKillFallback(ebpflessKillScope{
				nsID:             42,
				containerID:      "ctr-1",
				cgroupID:         "/worker",
				observedCGroupID: "/docker/ctr-1",
			})

			time.Sleep(100 * time.Millisecond)
			synctest.Wait()
			assert.Empty(t, h.tracerKilled(), "timeout must validate tracer against original workload scope ctr-1")
		})
	})

	t.Run("containerized_proc_rejected_for_non_container_target_regardless_of_cgroup_ns", func(t *testing.T) {
		info := ebpflessProcInfo{
			createdAt:   baseMs,
			containerID: "ctr-2",
			cgroupID:    "/system.slice/app.service",
		}
		target := ebpflessKillScope{
			nsID:             42,
			cgroupNSID:       88,
			containerID:      "",
			cgroupID:         "/system.slice/app.service",
			observedCGroupID: "/system.slice/app.service",
		}
		for _, sameCGroupNS := range []bool{true, false} {
			assert.False(t, procMatchesTarget(info, target, baseMs, sameCGroupNS), "sameCGroupNS=%v", sameCGroupNS)
			assert.False(t, tracerMatchesHelloScope(info, target, sameCGroupNS), "sameCGroupNS=%v", sameCGroupNS)
			assert.False(t, tracerMatchesTarget(info, target, sameCGroupNS), "sameCGroupNS=%v", sameCGroupNS)
		}
	})
}
