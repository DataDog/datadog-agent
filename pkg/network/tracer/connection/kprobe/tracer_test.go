// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux && bpf

package kprobe

import (
	"fmt"
	"slices"
	"syscall"
	"testing"

	manager "github.com/DataDog/ebpf-manager"
	libebpf "github.com/cilium/ebpf"
	"github.com/cilium/ebpf/features"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	ddebpf "github.com/DataDog/datadog-agent/pkg/ebpf"
	"github.com/DataDog/datadog-agent/pkg/ebpf/bytecode"
	"github.com/DataDog/datadog-agent/pkg/ebpf/ebpftest"
	"github.com/DataDog/datadog-agent/pkg/ebpf/perf"
	"github.com/DataDog/datadog-agent/pkg/ebpf/prebuilt"
	"github.com/DataDog/datadog-agent/pkg/network/config"
	"github.com/DataDog/datadog-agent/pkg/network/ebpf/probes"
	"github.com/DataDog/datadog-agent/pkg/network/tracer/connection/util"
	"github.com/DataDog/datadog-agent/pkg/util/kernel"
)

func TestTracerFallback(t *testing.T) {
	if err := isCORETracerSupported(); err == errCORETracerNotSupported {
		t.Skip("CORE tracer not supported on this platform")
	} else {
		require.NoError(t, err)
	}

	prevRCLoader := rcTracerLoader
	prevPrebuiltLoader := prebuiltTracerLoader
	prevCORELoader := coreTracerLoader
	prevRunner := tracerOffsetGuesserRunner
	t.Cleanup(func() {
		tracerOffsetGuesserRunner = prevRunner
		rcTracerLoader = prevRCLoader
		prebuiltTracerLoader = prevPrebuiltLoader
		coreTracerLoader = prevCORELoader
	})

	testTracerFallbackNoErr(t)
	testTracerFallbackRCErr(t)
	testTracerFallbackCOREErr(t)
	testTracerFallbackCOREAndRCErr(t)
	testTracerFallbackQUICErr(t)
}

// A load that fails only with QUIC TLS tags on loads again without them, keeping the tracer type.
func testTracerFallbackQUICErr(t *testing.T) {
	rejectQUIC := func(cfg *config.Config, _ manager.Options, _ *perf.EventHandler) (*ddebpf.Manager, func(), error) {
		if cfg.EnableQUICTLSTags {
			return nil, nil, assert.AnError
		}
		return nil, nil, nil
	}
	coreTracerLoader = rejectQUIC
	rcTracerLoader = rejectQUIC
	prebuiltTracerLoader = rejectQUIC
	tracerOffsetGuesserRunner = func(*config.Config) ([]manager.ConstantEditor, error) { return nil, nil }

	for _, tracerType := range []TracerType{TracerTypeCORE, TracerTypeRuntimeCompiled, TracerTypePrebuilt} {
		cfg := config.New()
		cfg.EnableQUICTLSTags = true
		cfg.EnableCORETracer = tracerType == TracerTypeCORE
		cfg.EnableRuntimeCompiler = tracerType == TracerTypeRuntimeCompiled
		cfg.AllowRuntimeCompiledFallback = true
		cfg.AllowPrebuiltFallback = true
		_, _, loaded, err := LoadTracer(cfg, manager.Options{}, nil)
		require.NoError(t, err, tracerType)
		assert.Equal(t, tracerType, loaded)
		assert.False(t, cfg.EnableQUICTLSTags, tracerType)
	}
}

func testTracerFallbackNoErr(t *testing.T) {
	tests := []struct {
		enableCORE            bool
		allowRCFallback       bool
		enableRC              bool
		allowPrebuiltFallback bool

		tracerType TracerType
		err        error
	}{
		{false, false, false, false, TracerTypePrebuilt, nil},
		{false, false, false, true, TracerTypePrebuilt, nil},
		{false, false, true, false, TracerTypeRuntimeCompiled, nil},
		{false, false, true, true, TracerTypeRuntimeCompiled, nil},
		{false, true, false, false, TracerTypePrebuilt, nil},
		{false, true, false, true, TracerTypePrebuilt, nil},
		{false, true, true, false, TracerTypeRuntimeCompiled, nil},
		{false, true, true, true, TracerTypeRuntimeCompiled, nil},
		{true, false, false, false, TracerTypeCORE, nil},
		{true, false, false, true, TracerTypeCORE, nil},
		{true, false, true, false, TracerTypeCORE, nil},
		{true, false, true, true, TracerTypeCORE, nil},
		{true, true, false, false, TracerTypeCORE, nil},
		{true, true, false, true, TracerTypeCORE, nil},
		{true, true, true, false, TracerTypeCORE, nil},
		{true, true, true, true, TracerTypeCORE, nil},
	}

	runFallbackTests(t, "no error", false, false, tests)
}

func testTracerFallbackCOREErr(t *testing.T) {
	tests := []struct {
		enableCORE            bool
		allowRCFallback       bool
		enableRC              bool
		allowPrebuiltFallback bool

		tracerType TracerType
		err        error
	}{
		{false, false, false, false, TracerTypePrebuilt, nil},
		{false, false, false, true, TracerTypePrebuilt, nil},
		{false, false, true, false, TracerTypeRuntimeCompiled, nil},
		{false, false, true, true, TracerTypeRuntimeCompiled, nil},
		{false, true, false, false, TracerTypePrebuilt, nil},
		{false, true, false, true, TracerTypePrebuilt, nil},
		{false, true, true, false, TracerTypeRuntimeCompiled, nil},
		{false, true, true, true, TracerTypeRuntimeCompiled, nil},
		{true, false, false, false, TracerTypeCORE, assert.AnError},
		{true, false, false, true, TracerTypePrebuilt, nil},
		{true, false, true, false, TracerTypeCORE, assert.AnError},
		{true, false, true, true, TracerTypePrebuilt, nil},
		{true, true, false, false, TracerTypeCORE, assert.AnError},
		{true, true, false, true, TracerTypePrebuilt, nil},
		{true, true, true, false, TracerTypeRuntimeCompiled, nil},
		{true, true, true, true, TracerTypeRuntimeCompiled, nil},
	}

	runFallbackTests(t, "CORE error", true, false, tests)
}

func testTracerFallbackRCErr(t *testing.T) {
	tests := []struct {
		enableCORE            bool
		allowRCFallback       bool
		enableRC              bool
		allowPrebuiltFallback bool

		tracerType TracerType
		err        error
	}{
		{false, false, false, false, TracerTypePrebuilt, nil},
		{false, false, false, true, TracerTypePrebuilt, nil},
		{false, false, true, false, TracerTypeRuntimeCompiled, assert.AnError},
		{false, false, true, true, TracerTypePrebuilt, nil},
		{false, true, false, false, TracerTypePrebuilt, nil},
		{false, true, false, true, TracerTypePrebuilt, nil},
		{false, true, true, false, TracerTypeRuntimeCompiled, assert.AnError},
		{false, true, true, true, TracerTypePrebuilt, nil},
		{true, false, false, false, TracerTypeCORE, nil},
		{true, false, false, true, TracerTypeCORE, nil},
		{true, false, true, false, TracerTypeCORE, nil},
		{true, false, true, true, TracerTypeCORE, nil},
		{true, true, false, false, TracerTypeCORE, nil},
		{true, true, false, true, TracerTypeCORE, nil},
		{true, true, true, false, TracerTypeCORE, nil},
		{true, true, true, true, TracerTypeCORE, nil},
	}

	runFallbackTests(t, "RC error", false, true, tests)
}

func testTracerFallbackCOREAndRCErr(t *testing.T) {
	tests := []struct {
		enableCORE            bool
		allowRCFallback       bool
		enableRC              bool
		allowPrebuiltFallback bool

		tracerType TracerType
		err        error
	}{
		{false, false, false, false, TracerTypePrebuilt, nil},
		{false, false, false, true, TracerTypePrebuilt, nil},
		{false, false, true, false, TracerTypeRuntimeCompiled, assert.AnError},
		{false, false, true, true, TracerTypePrebuilt, nil},
		{false, true, false, false, TracerTypePrebuilt, nil},
		{false, true, false, true, TracerTypePrebuilt, nil},
		{false, true, true, false, TracerTypeRuntimeCompiled, assert.AnError},
		{false, true, true, true, TracerTypePrebuilt, nil},
		{true, false, false, false, TracerTypeCORE, assert.AnError},
		{true, false, false, true, TracerTypePrebuilt, nil},
		{true, false, true, false, TracerTypeCORE, assert.AnError},
		{true, false, true, true, TracerTypePrebuilt, nil},
		{true, true, false, false, TracerTypeCORE, assert.AnError},
		{true, true, false, true, TracerTypePrebuilt, nil},
		{true, true, true, false, TracerTypeRuntimeCompiled, assert.AnError},
		{true, true, true, true, TracerTypePrebuilt, nil},
	}

	runFallbackTests(t, "CORE and RC error", true, true, tests)
}

func loaderFunc(closeFn func(), err error) func(_ *config.Config, _ manager.Options, _ *perf.EventHandler) (*ddebpf.Manager, func(), error) {
	return func(_ *config.Config, _ manager.Options, _ *perf.EventHandler) (*ddebpf.Manager, func(), error) {
		return nil, closeFn, err
	}
}

func prebuiltLoaderFunc(closeFn func(), err error) func(_ *config.Config, _ manager.Options, _ *perf.EventHandler) (*ddebpf.Manager, func(), error) {
	return func(_ *config.Config, _ manager.Options, _ *perf.EventHandler) (*ddebpf.Manager, func(), error) {
		return nil, closeFn, err
	}
}

func runFallbackTests(t *testing.T, desc string, coreErr, rcErr bool, tests []struct {
	enableCORE            bool
	allowRCFallback       bool
	enableRC              bool
	allowPrebuiltFallback bool

	tracerType TracerType
	err        error
}) {
	expectedCloseFn := func() {}
	rcTracerLoader = loaderFunc(expectedCloseFn, nil)
	coreTracerLoader = loaderFunc(expectedCloseFn, nil)
	prebuiltTracerLoader = prebuiltLoaderFunc(expectedCloseFn, nil)
	if rcErr {
		rcTracerLoader = loaderFunc(nil, assert.AnError)
	}
	if coreErr {
		coreTracerLoader = loaderFunc(nil, assert.AnError)
	}

	offsetGuessingRun := 0
	tracerOffsetGuesserRunner = func(*config.Config) ([]manager.ConstantEditor, error) {
		offsetGuessingRun++
		return nil, nil
	}

	cfg := config.New()
	for _, te := range tests {
		t.Run(desc, func(t *testing.T) {
			cfg.EnableCORE = te.enableCORE
			cfg.EnableCORETracer = te.enableCORE
			cfg.AllowRuntimeCompiledFallback = te.allowRCFallback
			cfg.EnableRuntimeCompiler = te.enableRC
			cfg.AllowPrebuiltFallback = te.allowPrebuiltFallback

			prevOffsetGuessingRun := offsetGuessingRun
			_, closeFn, tracerType, err := LoadTracer(cfg, manager.Options{}, nil)
			if te.err == nil {
				assert.NoError(t, err, "%+v", te)
			} else {
				assert.Error(t, err, "%+v", te)
			}

			if te.err != nil {
				assert.Nil(t, closeFn, "%+v", te)
			}

			assert.Equal(t, te.tracerType, tracerType, "%+v", te)

			if te.err == nil {
				if te.tracerType == TracerTypePrebuilt {
					// check if offset guesser was called
					assert.Equal(t, prevOffsetGuessingRun+1, offsetGuessingRun, "%+v: offset guesser was not called", te)
				} else {
					assert.Equal(t, prevOffsetGuessingRun, offsetGuessingRun, "%+v: offset guesser was called", te)
				}
			}
		})
	}

}

// TestTracerFallbackKeepsConstantEditors checks that when the CO-RE tracer fails with a
// non-verifier error, the runtime-compiled or prebuilt fallback still receives the constant
// editors set up by the caller (e.g. the ephemeral port range and NAT lookup mode).
func TestTracerFallbackKeepsConstantEditors(t *testing.T) {
	if err := isCORETracerSupported(); err == errCORETracerNotSupported {
		t.Skip("CORE tracer not supported on this platform")
	} else {
		require.NoError(t, err)
	}

	prevRCLoader := rcTracerLoader
	prevPrebuiltLoader := prebuiltTracerLoader
	prevCORELoader := coreTracerLoader
	prevRunner := tracerOffsetGuesserRunner
	t.Cleanup(func() {
		tracerOffsetGuesserRunner = prevRunner
		rcTracerLoader = prevRCLoader
		prebuiltTracerLoader = prevPrebuiltLoader
		coreTracerLoader = prevCORELoader
	})

	callerEditors := []manager.ConstantEditor{
		{Name: "tcpv4_enabled", Value: uint64(1)},
		{Name: "ephemeral_range_begin", Value: uint64(32768)},
		{Name: "ephemeral_range_end", Value: uint64(60999)},
		{Name: "nat_lookup_mode", Value: uint64(2)},
	}
	offsetEditors := []manager.ConstantEditor{{Name: "offset_saddr", Value: uint64(4)}}

	tests := []struct {
		name                  string
		enableRC              bool
		allowRCFallback       bool
		allowPrebuiltFallback bool
		tracerType            TracerType
		expected              []manager.ConstantEditor
	}{
		{"runtime compiled", true, true, false, TracerTypeRuntimeCompiled, callerEditors},
		{"prebuilt", false, false, true, TracerTypePrebuilt, append(slices.Clone(callerEditors), offsetEditors...)},
	}

	for _, te := range tests {
		t.Run(te.name, func(t *testing.T) {
			coreTracerLoader = func(_ *config.Config, mgrOpts manager.Options, _ *perf.EventHandler) (*ddebpf.Manager, func(), error) {
				// a CO-RE attempt adds its own editors to its copy of the options before failing to load
				util.AddBoolConst(&mgrOpts, "core_only", true)
				return nil, nil, assert.AnError
			}
			var got []manager.ConstantEditor
			fallbackCalled := false
			capture := func(_ *config.Config, mgrOpts manager.Options, _ *perf.EventHandler) (*ddebpf.Manager, func(), error) {
				fallbackCalled = true
				got = slices.Clone(mgrOpts.ConstantEditors)
				return nil, func() {}, nil
			}
			rcTracerLoader = capture
			prebuiltTracerLoader = capture
			tracerOffsetGuesserRunner = func(*config.Config) ([]manager.ConstantEditor, error) {
				return offsetEditors, nil
			}

			cfg := config.New()
			cfg.EnableCORE = true
			cfg.EnableCORETracer = true
			cfg.EnableRuntimeCompiler = te.enableRC
			cfg.AllowRuntimeCompiledFallback = te.allowRCFallback
			cfg.AllowPrebuiltFallback = te.allowPrebuiltFallback

			_, _, tracerType, err := LoadTracer(cfg, manager.Options{ConstantEditors: slices.Clone(callerEditors)}, nil)
			require.NoError(t, err)
			require.True(t, fallbackCalled, "fallback loader was not called")
			assert.Equal(t, te.tracerType, tracerType)
			assert.Equal(t, te.expected, got)
		})
	}
}

func TestCORETracerSupported(t *testing.T) {
	prevCORELoader := coreTracerLoader
	prevPrebuiltLoader := prebuiltTracerLoader
	t.Cleanup(func() {
		coreTracerLoader = prevCORELoader
		prebuiltTracerLoader = prevPrebuiltLoader
	})

	coreCalled := false
	coreTracerLoader = func(*config.Config, manager.Options, *perf.EventHandler) (*ddebpf.Manager, func(), error) {
		coreCalled = true
		return nil, nil, nil
	}
	prebuiltCalled := false
	prebuiltTracerLoader = func(*config.Config, manager.Options, *perf.EventHandler) (*ddebpf.Manager, func(), error) {
		prebuiltCalled = true
		return nil, nil, nil
	}

	kv, err := kernel.HostVersion()
	require.NoError(t, err)

	platform, err := kernel.Platform()
	require.NoError(t, err)

	cfg := config.New()
	cfg.EnableCORE = true
	cfg.EnableCORETracer = true
	cfg.AllowRuntimeCompiledFallback = false
	_, _, _, err = LoadTracer(cfg, manager.Options{}, nil)
	assert.False(t, prebuiltCalled)
	if kv < kernel.VersionCode(4, 4, 128) && platform != "centos" && platform != "redhat" {
		assert.False(t, coreCalled)
		assert.ErrorIs(t, err, errCORETracerNotSupported)
	} else {
		assert.True(t, coreCalled)
		assert.NoError(t, err)
	}

	coreCalled = false
	prebuiltCalled = false
	cfg.AllowRuntimeCompiledFallback = true
	_, _, _, err = LoadTracer(cfg, manager.Options{}, nil)
	assert.NoError(t, err)
	if kv < kernel.VersionCode(4, 4, 128) && platform != "centos" && platform != "redhat" {
		assert.False(t, coreCalled)
		assert.True(t, prebuiltCalled)
	} else {
		assert.True(t, coreCalled)
		assert.False(t, prebuiltCalled)
	}
}

func TestDefaultKprobeMaxActiveSet(t *testing.T) {
	prevLoader := tracerLoaderFromAsset
	tracerLoaderFromAsset = func(_ bytecode.AssetReader, runtimeTracer, coreTracer bool, _ *config.Config, mgrOpts manager.Options, _ *perf.EventHandler) (*ddebpf.Manager, func(), error) {
		assert.Equal(t, mgrOpts.DefaultKProbeMaxActive, 128)
		if !runtimeTracer && !coreTracer {
			// prebuilt doesn't collect certs, so it doesn't preallocate their maps
			assert.Equal(t, uint32(1), mgrOpts.MapSpecEditors[probes.SSLCertInfoMap].MaxEntries)
		}
		return nil, nil, nil
	}
	t.Cleanup(func() { tracerLoaderFromAsset = prevLoader })

	ebpftest.TestBuildModes(t, []ebpftest.BuildMode{ebpftest.CORE, ebpftest.Prebuilt, ebpftest.RuntimeCompiled}, "", func(t *testing.T) {
		if ebpftest.GetBuildMode() == ebpftest.Prebuilt && prebuilt.IsDeprecated() {
			t.Skip("prebuilt not supported on this platform")
		}
		cfg := config.New()
		// no map spec editors, which the prebuilt loader must handle
		_, _, _, err := LoadTracer(cfg, manager.Options{DefaultKProbeMaxActive: 128}, nil)
		require.NoError(t, err)
	})
}

func TestNetDevQueueProbeSelection(t *testing.T) {
	cfg := config.New()
	// prebuilt rejects UDPv6 on 5.18+
	cfg.CollectUDPv6Conns = false
	if !ClassificationSupported(cfg) {
		t.Skip("protocol classification not supported")
	}
	if features.HaveProgramType(libebpf.RawTracepoint) != nil {
		t.Skip("raw tracepoints not supported")
	}
	prev := netDevQueueTPBTFSupported
	t.Cleanup(func() {
		netDevQueueTPBTFSupported = prev
		util.NetDevQueueTPBTFRejected.Store(false)
	})

	netDevQueueProbes := []probes.ProbeFuncName{
		probes.NetDevQueueTPBTF,
		probes.NetDevQueueRawTracepoint,
		probes.NetDevQueueTracepoint,
		probes.DevQueueXmitNitKprobe,
	}
	for _, tc := range []struct {
		name            string
		runtime, core   bool
		tpBTFSupported  bool
		tpBTFRejected   bool
		expectedNetDevQ probes.ProbeFuncName
	}{
		{"CO-RE with tp_btf", false, true, true, false, probes.NetDevQueueTPBTF},
		{"CO-RE without tp_btf", false, true, false, false, probes.NetDevQueueRawTracepoint},
		{"CO-RE with tp_btf rejected", false, true, true, true, probes.NetDevQueueRawTracepoint},
		{"runtime compiled", true, false, true, false, probes.NetDevQueueRawTracepoint},
		{"prebuilt", false, false, true, false, probes.NetDevQueueRawTracepoint},
	} {
		t.Run(tc.name, func(t *testing.T) {
			netDevQueueTPBTFSupported = func() bool { return tc.tpBTFSupported }
			util.NetDevQueueTPBTFRejected.Store(tc.tpBTFRejected)
			enabled, err := enabledProbes(cfg, tc.runtime, tc.core, false)
			require.NoError(t, err)
			for _, p := range netDevQueueProbes {
				_, ok := enabled[manager.ProbeIdentificationPair{EBPFFuncName: p, UID: probeUID}]
				assert.Equal(t, p == tc.expectedNetDevQ, ok, "probe %s", p)
			}

			// with the conntracker's map, no net_dev_queue probe is enabled
			enabled, err = enabledProbes(cfg, tc.runtime, tc.core, true)
			require.NoError(t, err)
			for _, p := range netDevQueueProbes {
				_, ok := enabled[manager.ProbeIdentificationPair{EBPFFuncName: p, UID: probeUID}]
				assert.False(t, ok, "probe %s with natFromConntrack", p)
			}
		})
	}
}

func verifierErrorFor(prog string, cause error) error {
	return fmt.Errorf("failed to init ebpf manager: verifier error loading eBPF programs: %w",
		fmt.Errorf("program %s: load program: %w", prog, &libebpf.VerifierError{Cause: cause}))
}

func TestLoadCORETracerRetriesWithoutTPBTF(t *testing.T) {
	if err := isCORETracerSupported(); err != nil {
		t.Skipf("CO-RE tracer not supported: %s", err)
	}
	prevLoader := tracerLoaderFromAsset
	t.Cleanup(func() {
		tracerLoaderFromAsset = prevLoader
		util.NetDevQueueTPBTFRejected.Store(false)
	})

	for _, tc := range []struct {
		name          string
		firstErr      error
		expectedCalls int
	}{
		{"tp_btf verifier error", verifierErrorFor(probes.NetDevQueueTPBTF, syscall.EACCES), 2},
		{"other program verifier error", verifierErrorFor(probes.NetDevQueueRawTracepoint, syscall.EACCES), 1},
		{"tp_btf ENOMEM", verifierErrorFor(probes.NetDevQueueTPBTF, syscall.ENOMEM), 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			util.NetDevQueueTPBTFRejected.Store(false)
			var calls int
			var rejectedOnRetry bool
			tracerLoaderFromAsset = func(bytecode.AssetReader, bool, bool, *config.Config, manager.Options, *perf.EventHandler) (*ddebpf.Manager, func(), error) {
				calls++
				if calls == 1 {
					return nil, nil, tc.firstErr
				}
				rejectedOnRetry = util.NetDevQueueTPBTFRejected.Load()
				return nil, nil, nil
			}

			_, _, err := loadCORETracer(config.New(), manager.Options{}, nil)
			assert.Equal(t, tc.expectedCalls, calls)
			coreResult := ddebpf.GetCORETelemetryByAsset()["tracer"]
			if tc.expectedCalls == 1 {
				assert.ErrorIs(t, err, tc.firstErr)
				assert.False(t, util.NetDevQueueTPBTFRejected.Load())
				assert.Equal(t, int32(ddebpf.VerifierError), coreResult)
				return
			}
			assert.NoError(t, err)
			assert.True(t, rejectedOnRetry)
			// a recovered rejection is not a CO-RE verifier failure
			assert.NotEqual(t, int32(ddebpf.VerifierError), coreResult)
		})
	}
}
