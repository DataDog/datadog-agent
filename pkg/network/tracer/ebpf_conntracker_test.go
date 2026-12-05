// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux && bpf

package tracer

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/cilium/ebpf"
	"github.com/cilium/ebpf/features"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/goleak"

	ddebpf "github.com/DataDog/datadog-agent/pkg/ebpf"
	"github.com/DataDog/datadog-agent/pkg/ebpf/prebuilt"
	"github.com/DataDog/datadog-agent/pkg/network/config"
	"github.com/DataDog/datadog-agent/pkg/network/ebpf/probes"
	"github.com/DataDog/datadog-agent/pkg/network/tracer/offsetguess"
)

func ebpfPrebuiltConntrackerSupportedOnKernelT(t *testing.T) bool {
	supported, err := ebpfPrebuiltConntrackerSupportedOnKernel()
	require.NoError(t, err)
	return supported
}

func ebpfCOREConntrackerSupportedOnKernelT(t *testing.T) bool {
	supported, err := ebpfCOREConntrackerSupportedOnKernel()
	require.NoError(t, err)
	return supported
}

// loadedBPFMapIDs returns the IDs of all eBPF maps currently loaded on the
// system, so a test can check that none are left behind by a failed load.
func loadedBPFMapIDs() (map[ebpf.MapID]struct{}, error) {
	ids := make(map[ebpf.MapID]struct{})
	var id ebpf.MapID
	for {
		next, err := ebpf.MapGetNextID(id)
		if errors.Is(err, os.ErrNotExist) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("error enumerating loaded eBPF maps: %w", err)
		}
		ids[next] = struct{}{}
		id = next
	}
	return ids, nil
}

// loadedBPFProgramIDs returns the IDs of all eBPF programs currently loaded on
// the system, so a test can check that none are left behind by a failed load.
func loadedBPFProgramIDs() (map[ebpf.ProgramID]struct{}, error) {
	ids := make(map[ebpf.ProgramID]struct{})
	var id ebpf.ProgramID
	for {
		next, err := ebpf.ProgramGetNextID(id)
		if errors.Is(err, os.ErrNotExist) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("error enumerating loaded eBPF programs: %w", err)
		}
		ids[next] = struct{}{}
		id = next
	}
	return ids, nil
}

// leakedIDs returns the IDs present in after but not in before.
func leakedIDs[T comparable](after, before map[T]struct{}) []T {
	var leaked []T
	for id := range after {
		if _, ok := before[id]; !ok {
			leaked = append(leaked, id)
		}
	}
	return leaked
}

// conntrackerMapNames and conntrackerProbeNames are the kernel-visible names of
// the maps and programs the eBPF conntracker can load, including the alternate
// conntrack probes. The telemetry modifier's maps (map_err_telemetry_map,
// helper_err_telemetry_map) are deliberately absent: every eBPF manager creates
// them, so they can't attribute a map to the conntracker on a host where other
// eBPF code runs.
var conntrackerMapNames = []string{
	string(probes.ConntrackMap),
	string(probes.ConntrackTelemetryMap),
	string(probes.ConntrackArgsMap),
}

var conntrackerProbeNames = []string{
	string(probes.ConntrackFillInfo),
	string(probes.ConntrackHashInsert),
	string(probes.ConntrackConfirm),
	string(probes.ConntrackConfirmReturn),
	string(probes.ConntrackHashCheckInsert),
	string(probes.ConntrackHashCheckInsertReturn),
}

// kernelName returns the name a BPF object carries in the kernel, which
// truncates object names to 15 characters.
func kernelName(name string) string {
	const maxBPFObjectName = 15
	if len(name) > maxBPFObjectName {
		return name[:maxBPFObjectName]
	}
	return name
}

func matchesAnyName(name string, names []string) bool {
	for _, n := range names {
		if name == kernelName(n) {
			return true
		}
	}
	return false
}

// isConntrackerMap reports whether the map with the given ID belongs to the
// eBPF conntracker: either it is still registered under the conntracker's
// module, or its kernel object name is one of the maps the conntracker loads.
// Objects loaded by anything else on the host are ignored, so unrelated eBPF
// activity between two snapshots cannot fail the leak check.
func isConntrackerMap(id ebpf.MapID) (name string, ok bool) {
	if module, err := ddebpf.GetModuleFromMapID(uint32(id)); err == nil && module == ebpfConntrackerModule {
		return "registered", true
	}
	// fall back to the kernel object name, for objects whose registry entries
	// were removed even though the objects are still loaded
	m, err := ebpf.NewMapFromID(id)
	if err != nil {
		// the object is already gone; it can't be a leak
		return "", false
	}
	defer m.Close()
	info, err := m.Info()
	if err != nil {
		return "", false
	}
	if matchesAnyName(info.Name, conntrackerMapNames) {
		return info.Name, true
	}
	return info.Name, false
}

// isConntrackerProgram reports whether the program with the given ID belongs
// to the eBPF conntracker, the same way isConntrackerMap does for maps.
func isConntrackerProgram(id ebpf.ProgramID) (name string, ok bool) {
	if module, err := ddebpf.GetModuleFromProgID(uint32(id)); err == nil && module == ebpfConntrackerModule {
		return "registered", true
	}
	// fall back to the kernel object name, the same way isConntrackerMap does
	p, err := ebpf.NewProgramFromID(id)
	if err != nil {
		// the object is already gone; it can't be a leak
		return "", false
	}
	defer p.Close()
	info, err := p.Info()
	if err != nil {
		return "", false
	}
	return info.Name, matchesAnyName(info.Name, conntrackerProbeNames)
}

func skipPrebuiltEbpfConntrackerTestOnUnsupportedKernel(t *testing.T) {
	if !ebpfPrebuiltConntrackerSupportedOnKernelT(t) || prebuilt.IsDeprecated() {
		t.Skip("Skipping prebuilt ebpf conntracker related test on unsupported kernel")
	}
}

func TestEbpfConntrackerLoadTriggersOffsetGuessing(t *testing.T) {
	skipPrebuiltEbpfConntrackerTestOnUnsupportedKernel(t)

	offsetguess.TracerOffsets.Reset()

	cfg := testConfig()
	cfg.EnableRuntimeCompiler = false
	cfg.EnableCORE = false
	conntracker, err := NewEBPFConntracker(cfg, nil)
	assert.NoError(t, err)
	require.NotNil(t, conntracker)
	t.Cleanup(conntracker.Close)

	offsets, err := offsetguess.TracerOffsets.Offsets(cfg)
	require.NoError(t, err)
	require.NotEmpty(t, offsets)
}

func TestEbpfConntrackerSkipsLoadOnOlderKernels(t *testing.T) {
	if ebpfPrebuiltConntrackerSupportedOnKernelT(t) {
		t.Skip("This test should only run on pre-4.14 kernels without backported eBPF support, like RHEL/CentOS")
	}

	offsetguess.TracerOffsets.Reset()

	cfg := testConfig()
	cfg.EnableRuntimeCompiler = false
	cfg.EnableCORE = false
	conntracker, err := NewEBPFConntracker(cfg, nil)
	assert.Error(t, err)
	assert.ErrorIs(t, err, errPrebuiltConntrackerUnsupported)
	require.Nil(t, conntracker)
}

func TestCOREEbpfConntrackerSkipsLoadOnOlderKernels(t *testing.T) {
	if ebpfCOREConntrackerSupportedOnKernelT(t) {
		t.Skip("This test should only run on pre-4.14 kernels without backported eBPF support, like RHEL/CentOS")
	}

	offsetguess.TracerOffsets.Reset()

	cfg := testConfig()
	cfg.EnableRuntimeCompiler = false
	cfg.EnableCORE = true
	cfg.AllowPrebuiltFallback = false
	conntracker, err := NewEBPFConntracker(cfg, nil)
	assert.Error(t, err)
	assert.ErrorIs(t, err, errCOREConntrackerUnsupported)
	require.Nil(t, conntracker)
}

func TestEbpfConntrackerEnsureMapType(t *testing.T) {
	if !ebpfPrebuiltConntrackerSupportedOnKernelT(t) && !ebpfCOREConntrackerSupportedOnKernelT(t) {
		t.Skip("ebpf conntracker not supported on this kernel")
	}

	haveLRUHash := features.HaveMapType(ebpf.LRUHash) == nil

	checkMap := func(t *testing.T, cfg *config.Config) {
		conntracker, err := NewEBPFConntracker(cfg, nil)
		require.NoError(t, err, "error creating ebpf conntracker")
		t.Cleanup(conntracker.Close)
		m, _, err := conntracker.(*ebpfConntracker).m.GetMap(probes.ConntrackMap)
		require.NoError(t, err, "error getting conntrack map")
		require.NotNil(t, m, "conntrack map is nil")
		if haveLRUHash {
			assert.Equal(t, m.Type(), ebpf.LRUHash)
		} else {
			assert.Equal(t, m.Type(), ebpf.Hash)
		}
	}

	t.Run("runtime-compiled", func(t *testing.T) {
		cfg := testConfig()
		cfg.EnableRuntimeCompiler = true
		cfg.EnableCORE = false
		cfg.AllowPrebuiltFallback = false
		checkMap(t, cfg)
	})

	t.Run("prebuilt", func(t *testing.T) {
		cfg := testConfig()
		cfg.EnableRuntimeCompiler = false
		cfg.EnableCORE = false
		checkMap(t, cfg)
	})

	t.Run("co-re", func(t *testing.T) {
		cfg := testConfig()
		cfg.EnableRuntimeCompiler = false
		cfg.EnableCORE = true
		cfg.AllowPrebuiltFallback = false
		checkMap(t, cfg)
	})
}

// TestEBPFConntrackerInitTimeoutReleasesObjects checks that a conntrack init
// that times out releases the eBPF objects it loaded: the conntrack maps and
// kprobe programs stay attached for the life of the process if the manager is
// not stopped on the timeout path. This covers the synchronous init
// (network_config.conntrack_init_async disabled); the background dump's paths
// are covered by TestEBPFConntrackerInitAsync.
func TestEBPFConntrackerInitTimeoutReleasesObjects(t *testing.T) {
	if !ebpfPrebuiltConntrackerSupportedOnKernelT(t) && !ebpfCOREConntrackerSupportedOnKernelT(t) {
		t.Skip("ebpf conntracker not supported on this kernel")
	}

	// the interrupted dump must not leave a goroutine behind either
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())

	mapsBefore, err := loadedBPFMapIDs()
	require.NoError(t, err)
	progsBefore, err := loadedBPFProgramIDs()
	require.NoError(t, err)

	cfg := testConfig()
	if ebpfCOREConntrackerSupportedOnKernelT(t) {
		cfg.EnableRuntimeCompiler = false
		cfg.EnableCORE = true
		cfg.AllowPrebuiltFallback = false
	} else {
		cfg.EnableRuntimeCompiler = false
		cfg.EnableCORE = false
	}
	cfg.ConntrackInitAsync = false
	// expire before the initial dump can complete
	cfg.ConntrackInitTimeout = time.Nanosecond

	conntracker, err := NewEBPFConntracker(cfg, nil)
	require.Error(t, err)
	require.Nil(t, conntracker)
	require.ErrorIs(t, err, context.DeadlineExceeded)

	// only objects attributable to the conntracker count as leaks, so
	// unrelated eBPF activity between the two snapshots is ignored.
	//
	// The kernel frees a program's maps asynchronously, once the deferred
	// unload of the last program referencing them runs, so the maps can still
	// appear loaded for a short window after the manager closed every fd.
	// Wait for them to disappear instead of asserting immediately.
	var lastMaps, lastProgs []string
	objectsGone := func() bool {
		lastMaps, lastProgs = nil, nil
		mapsNow, err := loadedBPFMapIDs()
		if err != nil {
			return false
		}
		for _, id := range leakedIDs(mapsNow, mapsBefore) {
			if name, ok := isConntrackerMap(id); ok {
				lastMaps = append(lastMaps, fmt.Sprintf("map %d (%s)", id, name))
			}
		}
		progsNow, err := loadedBPFProgramIDs()
		if err != nil {
			return false
		}
		for _, id := range leakedIDs(progsNow, progsBefore) {
			if name, ok := isConntrackerProgram(id); ok {
				lastProgs = append(lastProgs, fmt.Sprintf("program %d (%s)", id, name))
			}
		}
		return len(lastMaps) == 0 && len(lastProgs) == 0
	}
	if !assert.Eventually(t, objectsGone, 30*time.Second, 250*time.Millisecond) {
		t.Fatalf("eBPF objects still loaded after a timed-out ebpf conntracker init: maps %v, programs %v", lastMaps, lastProgs)
	}
}

// installBlockedDump replaces the per-family conntrack dump with one that
// reports it started through the returned channel and then blocks until its
// context is done, returning the context's error the way the real dump does.
// It can only be ended by its deadline or by closing the conntracker, so a
// constructor still holding on to it cannot go unnoticed.
func installBlockedDump(t *testing.T) (started <-chan struct{}) {
	origDump := dumpConntrackTable
	t.Cleanup(func() { dumpConntrackTable = origDump })

	startedCh := make(chan struct{})
	var startedOnce sync.Once
	dumpConntrackTable = func(ctx context.Context, _ *ebpfConntracker, _ uint8) error {
		startedOnce.Do(func() { close(startedCh) })
		<-ctx.Done()
		return ctx.Err()
	}
	return startedCh
}

// installFailingDump replaces the per-family conntrack dump with one that
// returns an error immediately.
func installFailingDump(t *testing.T) {
	origDump := dumpConntrackTable
	t.Cleanup(func() { dumpConntrackTable = origDump })

	dumpConntrackTable = func(context.Context, *ebpfConntracker, uint8) error {
		return errors.New("dump failed")
	}
}

// ebpfConntrackerTestConfig returns a config that loads the eBPF conntracker
// in the first build mode the kernel supports, like the other tests here.
func ebpfConntrackerTestConfig(t *testing.T) *config.Config {
	cfg := testConfig()
	if ebpfCOREConntrackerSupportedOnKernelT(t) {
		cfg.EnableRuntimeCompiler = false
		cfg.EnableCORE = true
		cfg.AllowPrebuiltFallback = false
	} else {
		cfg.EnableRuntimeCompiler = false
		cfg.EnableCORE = false
	}
	return cfg
}

// dumpStartWait bounds how long the tests wait for the background initial
// dump to reach its first per-family dump. It only fires on a bug, so it is
// generous enough that loading the eBPF objects on a busy runner cannot trip
// it: a regression to a blocking init fails earlier, on the constructor's own
// deadline.
const dumpStartWait = 90 * time.Second

// TestEBPFConntrackerInitAsync checks the background initial conntrack dump
// (network_config.conntrack_init_async): the conntracker is returned without
// waiting for the dump, a dump that exceeds its deadline is reported, and
// closing the conntracker aborts the dump, waits for it to exit and reports it
// as incomplete.
func TestEBPFConntrackerInitAsync(t *testing.T) {
	if !ebpfPrebuiltConntrackerSupportedOnKernelT(t) && !ebpfCOREConntrackerSupportedOnKernelT(t) {
		t.Skip("ebpf conntracker not supported on this kernel")
	}

	t.Run("constructor returns while the dump is running", func(t *testing.T) {
		started := installBlockedDump(t)

		cfg := ebpfConntrackerTestConfig(t)
		cfg.ConntrackInitAsync = true
		// the budget a regression to a blocking init would consume before
		// failing, so it fails on this deadline instead of the dump's
		cfg.ConntrackInitTimeout = 30 * time.Second
		cfg.ConntrackInitAsyncTimeout = time.Minute

		ct, err := NewEBPFConntracker(cfg, nil)
		require.NoError(t, err)
		require.NotNil(t, ct)
		t.Cleanup(ct.Close)

		// the dump cannot finish on its own, so the constructor can only have
		// returned before it: the dump still being in flight is the assertion
		select {
		case <-started:
		case <-time.After(dumpStartWait):
			t.Fatal("the initial dump never started")
		}
		e := ct.(*ebpfConntracker)
		require.Equal(t, "running", e.BackfillState())
	})

	t.Run("close aborts the dump and reports it incomplete", func(t *testing.T) {
		started := installBlockedDump(t)
		// the dump goroutine must be gone once Close returns
		defer goleak.VerifyNone(t, goleak.IgnoreCurrent())

		cfg := ebpfConntrackerTestConfig(t)
		cfg.ConntrackInitAsync = true
		cfg.ConntrackInitAsyncTimeout = time.Minute

		ct, err := NewEBPFConntracker(cfg, nil)
		require.NoError(t, err)
		require.NotNil(t, ct)
		closed := false
		t.Cleanup(func() {
			if !closed {
				ct.Close()
			}
		})

		select {
		case <-started:
		case <-time.After(dumpStartWait):
			t.Fatal("the initial dump never started")
		}
		require.Equal(t, "running", ct.(*ebpfConntracker).BackfillState())

		// Close must return even though the dump is blocked, having aborted it
		closedNow := make(chan struct{})
		go func() {
			ct.Close()
			close(closedNow)
		}()
		select {
		case <-closedNow:
			closed = true
		case <-time.After(30 * time.Second):
			t.Fatal("Close did not return while the initial dump was running")
		}

		require.Equal(t, "cancelled", ct.(*ebpfConntracker).BackfillState())
	})

	t.Run("dump exceeding its deadline is reported", func(t *testing.T) {
		started := installBlockedDump(t)

		cfg := ebpfConntrackerTestConfig(t)
		cfg.ConntrackInitAsync = true
		cfg.ConntrackInitAsyncTimeout = 100 * time.Millisecond

		ct, err := NewEBPFConntracker(cfg, nil)
		require.NoError(t, err)
		require.NotNil(t, ct)
		t.Cleanup(ct.Close)

		select {
		case <-started:
		case <-time.After(dumpStartWait):
			t.Fatal("the initial dump never started")
		}

		require.Eventually(t, func() bool {
			return ct.(*ebpfConntracker).BackfillState() == "timeout"
		}, 10*time.Second, 50*time.Millisecond, "the dump was not reported as timed out")
	})

	t.Run("dump failure is reported", func(t *testing.T) {
		installFailingDump(t)

		cfg := ebpfConntrackerTestConfig(t)
		cfg.ConntrackInitAsync = true
		cfg.ConntrackInitAsyncTimeout = time.Minute

		ct, err := NewEBPFConntracker(cfg, nil)
		require.NoError(t, err)
		require.NotNil(t, ct)
		t.Cleanup(ct.Close)

		require.Eventually(t, func() bool {
			return ct.(*ebpfConntracker).BackfillState() == "failed"
		}, 10*time.Second, 50*time.Millisecond, "the dump was not reported as failed")
	})
}
