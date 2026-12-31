// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

//go:build linux && bpf

// Package connection provides tracing for connections
package connection

import (
	"errors"
	"fmt"
	"maps"
	"strconv"
	"testing"
	"unique"
	"unsafe"

	manager "github.com/DataDog/ebpf-manager"
	"github.com/cilium/ebpf"
	"github.com/cilium/ebpf/btf"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	ddebpf "github.com/DataDog/datadog-agent/pkg/ebpf"
	ebpfmaps "github.com/DataDog/datadog-agent/pkg/ebpf/maps"
	"github.com/DataDog/datadog-agent/pkg/ebpf/perf"
	ebpftelemetry "github.com/DataDog/datadog-agent/pkg/ebpf/telemetry"
	"github.com/DataDog/datadog-agent/pkg/network"
	"github.com/DataDog/datadog-agent/pkg/network/config"
	netebpf "github.com/DataDog/datadog-agent/pkg/network/ebpf"
	"github.com/DataDog/datadog-agent/pkg/network/ebpf/probes"
	"github.com/DataDog/datadog-agent/pkg/network/tracer/connection/fentry"
	"github.com/DataDog/datadog-agent/pkg/network/tracer/connection/kprobe"
	"github.com/DataDog/datadog-agent/pkg/network/tracer/connection/sk"
	ddsync "github.com/DataDog/datadog-agent/pkg/util/sync"
)

// TestSKLoadFailureFallback checks which SK tracer load failures fall back to the fentry or
// kprobe tracer instead of failing tracer creation. A BTF lookup failure (e.g. a kernel that
// changed inet_csk_accept again) returns sk.ErrorUnsupported wrapped through
// enabledPrograms and initSKTracer; it must load the fentry tracer, not error out and leave
// system-probe collecting no connections.
func TestSKLoadFailureFallback(t *testing.T) {
	prevSKLoader, prevFentryLoader, prevKprobeLoader := skTracerLoader, fentryTracerLoader, kprobeTracerLoader
	t.Cleanup(func() {
		skTracerLoader, fentryTracerLoader, kprobeTracerLoader = prevSKLoader, prevFentryLoader, prevKprobeLoader
	})

	skMgr, fentryMgr, kprobeMgr := &ddebpf.Manager{}, &ddebpf.Manager{}, &ddebpf.Manager{}
	var fentryCalled, kprobeCalled bool
	fentryTracerLoader = func(*config.Config, manager.Options, *perf.EventHandler) (*ddebpf.Manager, func(), error) {
		fentryCalled = true
		return fentryMgr, func() {}, nil
	}
	kprobeTracerLoader = func(*config.Config, manager.Options, *perf.EventHandler) (*ddebpf.Manager, func(), kprobe.TracerType, error) {
		kprobeCalled = true
		return kprobeMgr, func() {}, kprobe.TracerTypeCORE, nil
	}

	// the error an inet_csk_accept BTF lookup failure produces: sk.enabledPrograms wraps it in
	// sk.ErrorUnsupported, and sk.initSKTracer wraps that in "invalid probe configuration"
	btfLookupFailure := fmt.Errorf("invalid probe configuration: %w",
		fmt.Errorf("%w: could not determine inet_csk_accept signature: %w", sk.ErrorUnsupported, btf.ErrMultipleMatches))

	tests := []struct {
		name      string
		skErr     error
		wantType  TracerType
		wantErrIs []error
	}{
		{name: "sk loads", wantType: TracerTypeSK},
		{name: "BTF lookup failure falls back to fentry", skErr: btfLookupFailure, wantType: TracerTypeFentry},
		{name: "disabled sk loads fentry", skErr: sk.ErrorDisabled, wantType: TracerTypeFentry},
		{name: "unsupported sk falls back to fentry", skErr: fmt.Errorf("%w: %s", sk.ErrorUnsupported, "udp_sendmsg attach probe failed"), wantType: TracerTypeFentry},
		// an unexpected load failure stays a hard error rather than a silent fallback
		{name: "unexpected load error is fatal", skErr: assert.AnError, wantErrIs: []error{assert.AnError}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fentryCalled, kprobeCalled = false, false
			skTracerLoader = func(*config.Config, manager.Options, *perf.EventHandler) (*ddebpf.Manager, func(), error) {
				if tt.skErr != nil {
					return nil, nil, tt.skErr
				}
				return skMgr, func() {}, nil
			}

			cfg := &config.Config{AllowKprobeFallback: true, MaxTrackedConnections: 1024}
			m, closeFn, tracerType, err := loadSKOrFallbackTracer(cfg, manager.Options{MapSpecEditors: map[string]manager.MapSpecEditor{}}, nil, options{})

			if len(tt.wantErrIs) > 0 {
				require.Error(t, err)
				for _, target := range tt.wantErrIs {
					assert.ErrorIs(t, err, target)
				}
				assert.Nil(t, m)
				assert.Nil(t, closeFn)
				assert.False(t, fentryCalled, "a fatal SK error must not fall back")
				return
			}

			require.NoError(t, err)
			assert.Equal(t, tt.wantType, tracerType)
			require.NotNil(t, closeFn)
			closeFn()
			switch tt.wantType {
			case TracerTypeSK:
				assert.False(t, fentryCalled)
				assert.Same(t, skMgr, m)
			case TracerTypeFentry:
				assert.True(t, fentryCalled)
				assert.Same(t, fentryMgr, m)
			}
			assert.False(t, kprobeCalled)
		})
	}
}

func TestFailedConnectionTelemetryMapLoads(t *testing.T) {
	tr, err := newEbpfTracer(config.New(), nil, options{})
	require.NoError(t, err, "could not load tracer")
	t.Cleanup(tr.Stop)

	require.NotNil(t, tr.(*ebpfTracer).tcpFailuresTelemetryMap, "error loading tcp failure telemetry map")
}

func TestConntrackNATMapLoadFailureFallsBack(t *testing.T) {
	// a key size the placeholder doesn't have, so loading with it fails
	bad, err := ebpf.NewMap(&ebpf.MapSpec{Type: ebpf.Hash, KeySize: 4, ValueSize: 4, MaxEntries: 1})
	require.NoError(t, err)
	t.Cleanup(func() { bad.Close() })

	// the loaded programs' instructions aren't kept, so record the options the successful load got
	var loaded struct {
		mode   uint64
		shared bool
	}
	record := func(o manager.Options, err error) {
		if err != nil {
			return
		}
		loaded.shared = o.MapEditors[probes.ConntrackMap] != nil
		for _, c := range o.ConstantEditors {
			if c.Name == "nat_lookup_mode" {
				loaded.mode, _ = c.Value.(uint64)
			}
		}
	}
	prevFentryLoader, prevKprobeLoader := fentryTracerLoader, kprobeTracerLoader
	t.Cleanup(func() { fentryTracerLoader, kprobeTracerLoader = prevFentryLoader, prevKprobeLoader })
	fentryTracerLoader = func(c *config.Config, o manager.Options, h *perf.EventHandler) (*ddebpf.Manager, func(), error) {
		m, closeFn, err := prevFentryLoader(c, o, h)
		record(o, err)
		return m, closeFn, err
	}
	kprobeTracerLoader = func(c *config.Config, o manager.Options, h *perf.EventHandler) (*ddebpf.Manager, func(), kprobe.TracerType, error) {
		m, closeFn, tt, err := prevKprobeLoader(c, o, h)
		record(o, err)
		return m, closeFn, tt, err
	}

	cfg := config.New()
	tr, err := newEbpfTracer(cfg, nil, options{conntrackNATMap: bad})
	require.NoError(t, err, "tracer should load without the shared map")
	t.Cleanup(tr.Stop)
	if tr.Type() == TracerTypeSK {
		t.Skip("the sk tracer doesn't use the conntrack map")
	}

	// compare key sizes rather than map IDs, which old kernels don't report
	ct, err := tr.GetMap(probes.ConntrackMap)
	require.NoError(t, err)
	assert.Equal(t, uint32(unsafe.Sizeof(netebpf.ConntrackTuple{})), ct.KeySize(), "tracer kept the bad map")

	// net_dev_queue is loaded again, to be attached on start, with its map at full size
	skb, err := tr.GetMap(probes.ConnectionTupleToSocketSKBConnMap)
	require.NoError(t, err)
	assert.Equal(t, cfg.MaxTrackedConnections, skb.MaxEntries())
	mgr := tr.(*ebpfTracer).m.Manager
	classifies := kprobe.ClassificationSupported(cfg)
	if tr.Type() == TracerTypeFentry {
		classifies = fentry.ClassificationSupported(cfg)
	}
	if classifies {
		assert.True(t, programLoaded(t, mgr, probes.NetDevQueueTPBTF, probes.NetDevQueueRawTracepoint, probes.NetDevQueueTracepoint, probes.DevQueueXmitNitKprobe), "net_dev_queue isn't loaded")
	}

	// and the programs were loaded to look up NAT'd tuples in its map, not the conntracker's
	assert.Equal(t, natLookupSKBCache, loaded.mode, "nat_lookup_mode")
	assert.False(t, loaded.shared, "loaded with the conntracker's map")
}

// programLoaded reports whether a program with one of the given function names was loaded. Excluded programs
// aren't, and the tracer attaches the loaded ones when it starts.
func programLoaded(t *testing.T, m *manager.Manager, names ...probes.ProbeFuncName) bool {
	progs, err := m.GetPrograms()
	require.NoError(t, err)
	for _, name := range names {
		if _, ok := progs[string(name)]; ok {
			return true
		}
	}
	return false
}

// TestFentryLoadFailureFallsBackToKprobe loads the real fentry tracer, forces it to fail after
// eBPF telemetry instruction patching has run, and checks that the real kprobe tracer still
// loads. A failed fentry load must not leave state behind that breaks the fallback.
func TestFentryLoadFailureFallsBackToKprobe(t *testing.T) {
	// system-probe initializes the eBPF errors collector at startup; without it the telemetry
	// modifier never fills its maps, which hides failures that only happen in production
	ebpftelemetry.NewEBPFErrorsCollector()

	prevFentryLoader := fentryTracerLoader
	t.Cleanup(func() { fentryTracerLoader = prevFentryLoader })
	var fentryErr error
	fentryTracerLoader = func(c *config.Config, o manager.Options, h *perf.EventHandler) (*ddebpf.Manager, func(), error) {
		// an invalid map size fails inside the manager's collection load, after patching
		o.MapSpecEditors = maps.Clone(o.MapSpecEditors)
		o.MapSpecEditors[probes.ConnMap] = manager.MapSpecEditor{MaxEntries: 0, EditorFlag: manager.EditMaxEntries}
		var m *ddebpf.Manager
		var closeFn func()
		m, closeFn, fentryErr = fentry.LoadTracer(c, o, h)
		return m, closeFn, fentryErr
	}

	cfg := config.New()
	// the SK tracer is tried first; if the environment enables it, the fentry loader never runs
	cfg.EnableSKTracer = false
	cfg.EnableFentry = true
	cfg.AllowKprobeFallback = true
	tr, err := newEbpfTracer(cfg, nil, options{})
	if tr != nil {
		t.Cleanup(tr.Stop)
	}
	require.NoError(t, err, "kprobe fallback failed after a fentry load failure")
	assert.NotEqual(t, TracerTypeFentry, tr.Type())

	// on kernels without fentry support the fallback above ran, but the forced failure did not
	if errors.Is(fentryErr, fentry.ErrorUnsupported) {
		t.Logf("kprobe fallback verified; forced post-patching fentry failure not exercised, fentry not supported on this kernel: %v", fentryErr)
		return
	}
	require.ErrorContains(t, fentryErr, probes.ConnMap, "fentry tracer did not fail where the test forced it to")
}

func TestFentryKprobeFallback(t *testing.T) {
	prevFentryLoader := fentryTracerLoader
	prevKprobeLoader := kprobeTracerLoader
	t.Cleanup(func() {
		fentryTracerLoader = prevFentryLoader
		kprobeTracerLoader = prevKprobeLoader
	})

	verifierErr := &ebpf.VerifierError{Cause: assert.AnError, Log: []string{"invalid access to map value"}}
	// wrapped the same way fentry.LoadTracer wraps it
	unsupportedErr := fmt.Errorf("%w: %s", fentry.ErrorUnsupported, "tcp_recvmsg attach probe failed")
	kprobeErr := errors.New("kprobe load error")

	tests := []struct {
		name          string
		fentryErr     error
		kprobeErr     error
		allowFallback bool
		wantType      TracerType
		wantKprobe    bool
		// errors the returned error must wrap; empty means the load must succeed
		wantErrIs    []error
		wantNotErrIs []error
	}{
		{
			name:          "fentry succeeds",
			allowFallback: true,
			wantType:      TracerTypeFentry,
		},
		{
			// fallback disallowed, to show that disabled fentry bypasses the setting
			name:       "fentry disabled loads kprobe",
			fentryErr:  fentry.ErrorDisabled,
			wantType:   TracerTypeKProbeCORE,
			wantKprobe: true,
		},
		{
			name:          "fentry error falls back to kprobe when allowed",
			fentryErr:     assert.AnError,
			allowFallback: true,
			wantType:      TracerTypeKProbeCORE,
			wantKprobe:    true,
		},
		{
			name:      "fentry error is a hard failure when fallback disallowed",
			fentryErr: assert.AnError,
			wantErrIs: []error{assert.AnError},
		},
		{
			name:          "fentry verifier error falls back to kprobe when allowed",
			fentryErr:     verifierErr,
			allowFallback: true,
			wantType:      TracerTypeKProbeCORE,
			wantKprobe:    true,
		},
		{
			name:      "fentry verifier error is a hard failure when fallback disallowed",
			fentryErr: verifierErr,
			wantErrIs: []error{verifierErr},
		},
		{
			name:          "fentry unsupported falls back to kprobe when allowed",
			fentryErr:     unsupportedErr,
			allowFallback: true,
			wantType:      TracerTypeKProbeCORE,
			wantKprobe:    true,
		},
		{
			name:      "fentry unsupported is a hard failure when fallback disallowed",
			fentryErr: unsupportedErr,
			wantErrIs: []error{fentry.ErrorUnsupported},
		},
		{
			name:          "kprobe failure after a fentry failure reports both causes",
			fentryErr:     assert.AnError,
			kprobeErr:     kprobeErr,
			allowFallback: true,
			wantKprobe:    true,
			wantErrIs:     []error{kprobeErr, assert.AnError},
		},
		{
			name:         "kprobe failure with fentry disabled reports only the kprobe cause",
			fentryErr:    fentry.ErrorDisabled,
			kprobeErr:    kprobeErr,
			wantKprobe:   true,
			wantErrIs:    []error{kprobeErr},
			wantNotErrIs: []error{fentry.ErrorDisabled},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fentryMgr, kprobeMgr := &ddebpf.Manager{}, &ddebpf.Manager{}
			var fentryClosed, kprobeClosed, kprobeCalled bool
			fentryTracerLoader = func(*config.Config, manager.Options, *perf.EventHandler) (*ddebpf.Manager, func(), error) {
				if tt.fentryErr != nil {
					return nil, nil, tt.fentryErr
				}
				return fentryMgr, func() { fentryClosed = true }, nil
			}
			kprobeTracerLoader = func(*config.Config, manager.Options, *perf.EventHandler) (*ddebpf.Manager, func(), kprobe.TracerType, error) {
				kprobeCalled = true
				if tt.kprobeErr != nil {
					return nil, nil, kprobe.TracerTypeCORE, tt.kprobeErr
				}
				return kprobeMgr, func() { kprobeClosed = true }, kprobe.TracerTypeCORE, nil
			}

			m, closeFn, tracerType, err := loadFentryOrKprobeTracer(&config.Config{AllowKprobeFallback: tt.allowFallback}, manager.Options{}, nil)
			assert.Equal(t, tt.wantKprobe, kprobeCalled, "whether the kprobe loader was called")

			if len(tt.wantErrIs) > 0 {
				require.Error(t, err)
				for _, target := range tt.wantErrIs {
					assert.ErrorIs(t, err, target)
				}
				for _, target := range tt.wantNotErrIs {
					assert.NotErrorIs(t, err, target)
				}
				assert.Nil(t, m)
				assert.Nil(t, closeFn)
				return
			}

			require.NoError(t, err)
			assert.Equal(t, tt.wantType, tracerType)
			require.NotNil(t, closeFn)
			closeFn()
			if tt.wantType == TracerTypeFentry {
				assert.Same(t, fentryMgr, m)
				assert.True(t, fentryClosed, "returned close func should be the fentry loader's")
			} else {
				assert.Same(t, kprobeMgr, m)
				assert.True(t, kprobeClosed, "returned close func should be the kprobe loader's")
			}
		})
	}
}

func TestConntrackNATMapUnsharedBeforeKprobeFallback(t *testing.T) {
	prevFentryLoader := fentryTracerLoader
	prevKprobeLoader := kprobeTracerLoader
	t.Cleanup(func() {
		fentryTracerLoader = prevFentryLoader
		kprobeTracerLoader = prevKprobeLoader
	})

	unsupportedErr := fmt.Errorf("%w: %s", fentry.ErrorUnsupported, "tcp_recvmsg attach probe failed")
	// errs are what each load returns while the map is shared, and once it's unshared
	type errs struct{ shared, unshared error }
	tests := []struct {
		name          string
		fentry        errs
		kprobe        errs
		allowFallback bool
		wantCalls     []string
		wantType      TracerType
		wantErr       bool
	}{
		{
			name:          "fentry retried unshared before kprobe",
			fentry:        errs{assert.AnError, nil},
			allowFallback: true,
			wantCalls:     []string{"fentry/shared", "fentry/unshared"},
			wantType:      TracerTypeFentry,
		},
		{
			name:          "kprobe loads shared when fentry fails both ways",
			fentry:        errs{assert.AnError, assert.AnError},
			allowFallback: true,
			wantCalls:     []string{"fentry/shared", "fentry/unshared", "kprobe/shared"},
			wantType:      TracerTypeKProbeCORE,
		},
		{
			name:          "kprobe retried unshared after fentry fails both ways",
			fentry:        errs{assert.AnError, assert.AnError},
			kprobe:        errs{assert.AnError, nil},
			allowFallback: true,
			wantCalls:     []string{"fentry/shared", "fentry/unshared", "kprobe/shared", "kprobe/unshared"},
			wantType:      TracerTypeKProbeCORE,
		},
		{
			name:          "both tracers fail both ways",
			fentry:        errs{assert.AnError, assert.AnError},
			kprobe:        errs{assert.AnError, assert.AnError},
			allowFallback: true,
			wantCalls:     []string{"fentry/shared", "fentry/unshared", "kprobe/shared", "kprobe/unshared"},
			wantErr:       true,
		},
		{
			name:      "fentry retried unshared without kprobe fallback",
			fentry:    errs{assert.AnError, assert.AnError},
			wantCalls: []string{"fentry/shared", "fentry/unshared"},
			wantErr:   true,
		},
		{
			name:      "disabled fentry isn't retried, kprobe is",
			fentry:    errs{fentry.ErrorDisabled, fentry.ErrorDisabled},
			kprobe:    errs{assert.AnError, nil},
			wantCalls: []string{"fentry/shared", "kprobe/shared", "kprobe/unshared"},
			wantType:  TracerTypeKProbeCORE,
		},
		{
			name:          "unsupported fentry isn't retried",
			fentry:        errs{unsupportedErr, unsupportedErr},
			allowFallback: true,
			wantCalls:     []string{"fentry/shared", "kprobe/shared"},
			wantType:      TracerTypeKProbeCORE,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := &config.Config{AllowKprobeFallback: tt.allowFallback, MaxTrackedConnections: 1024}
			var calls []string
			// records the call, checking the map, its lookup mode and the skb cache size agree
			record := func(name string, o manager.Options, e errs) error {
				shared := o.MapEditors[probes.ConntrackMap] != nil
				mode, skbEntries := natLookupSKBCache, cfg.MaxTrackedConnections
				if shared {
					mode, skbEntries = natLookupConntrack, 1
				}
				assert.Contains(t, o.ConstantEditors, manager.ConstantEditor{Name: "nat_lookup_mode", Value: mode}, name)
				assert.Equal(t, skbEntries, o.MapSpecEditors[probes.ConnectionTupleToSocketSKBConnMap].MaxEntries, name)
				if shared {
					calls = append(calls, name+"/shared")
					return e.shared
				}
				calls = append(calls, name+"/unshared")
				return e.unshared
			}
			fentryTracerLoader = func(_ *config.Config, o manager.Options, _ *perf.EventHandler) (*ddebpf.Manager, func(), error) {
				if err := record("fentry", o, tt.fentry); err != nil {
					return nil, nil, err
				}
				return &ddebpf.Manager{}, func() {}, nil
			}
			kprobeTracerLoader = func(_ *config.Config, o manager.Options, _ *perf.EventHandler) (*ddebpf.Manager, func(), kprobe.TracerType, error) {
				if err := record("kprobe", o, tt.kprobe); err != nil {
					return nil, nil, kprobe.TracerTypeCORE, err
				}
				return &ddebpf.Manager{}, func() {}, kprobe.TracerTypeCORE, nil
			}

			o := manager.Options{MapSpecEditors: map[string]manager.MapSpecEditor{}}
			setNATLookupMode(&o, natLookupSKBCache)
			// the loaders are fakes, so the map is never used
			shareConntrackNATMap(&o, &ebpf.Map{})
			_, _, tracerType, err := loadFentryOrKprobeTracer(cfg, o, nil)
			assert.Equal(t, tt.wantCalls, calls)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantType, tracerType)
		})
	}
}

func TestTLSContinuationExpired(t *testing.T) {
	now := 10 * tlsHandshakeContinuationTTL
	for _, tt := range []struct {
		name    string
		started int64
		expired bool
	}{
		{"older-than-ttl", now - tlsHandshakeContinuationTTL - 1, true},
		{"at-ttl", now - tlsHandshakeContinuationTTL, false},
		{"fresh", now - 1, false},
		{"no-start-time", 0, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			val := netebpf.TLSHandshakeContinuation{Started: uint64(tt.started)}
			assert.Equal(t, tt.expired, tlsContinuationExpired(now, val))
		})
	}
}

// TestLookupCertOnce checks that a connections check refreshes each cert once, on its first lookup
func TestLookupCertOnce(t *testing.T) {
	type call struct {
		certID  uint64
		refresh bool
	}
	var calls []call
	lookup := func(certID uint64, refresh bool) unique.Handle[network.CertInfo] {
		calls = append(calls, call{certID, refresh})
		if certID == 3 {
			// not in the map
			return unique.Handle[network.CertInfo]{}
		}
		return unique.Make(network.CertInfo{SerialNumber: strconv.FormatUint(certID, 16)})
	}

	seen := map[uint64]unique.Handle[network.CertInfo]{}

	// ID 0 is a connection without a cert
	assert.Equal(t, unique.Handle[network.CertInfo]{}, lookupCertOnce(0, seen, lookup))
	assert.Empty(t, calls)
	assert.Empty(t, seen)
	// so is CertIDNone, a handshake whose leaf couldn't be parsed
	assert.Equal(t, unique.Handle[network.CertInfo]{}, lookupCertOnce(netebpf.CertIDNone, seen, lookup))
	assert.Empty(t, calls)
	assert.Empty(t, seen)

	// each ID is looked up and refreshed once per check, then served from the cache, misses included
	assert.Equal(t, "1", lookupCertOnce(1, seen, lookup).Value().SerialNumber)
	assert.Equal(t, "1", lookupCertOnce(1, seen, lookup).Value().SerialNumber)
	assert.Equal(t, "2", lookupCertOnce(2, seen, lookup).Value().SerialNumber)
	assert.Equal(t, unique.Handle[network.CertInfo]{}, lookupCertOnce(3, seen, lookup))
	assert.Equal(t, unique.Handle[network.CertInfo]{}, lookupCertOnce(3, seen, lookup))
	assert.Equal(t, []call{{1, true}, {2, true}, {3, true}}, calls)

	// the next check looks up and refreshes again
	calls = nil
	seen = map[uint64]unique.Handle[network.CertInfo]{}
	lookupCertOnce(1, seen, lookup)
	assert.Equal(t, []call{{1, true}}, calls)
}

// TestClosedConnHandlerCerts checks that a closed connection takes each slot's cert from its own ID
func TestClosedConnHandlerCerts(t *testing.T) {
	lookup := func(certID uint64, refresh bool) unique.Handle[network.CertInfo] {
		assert.False(t, refresh, "a closed connection must not refresh its cert")
		return unique.Make(network.CertInfo{SerialNumber: strconv.FormatUint(certID, 16)})
	}
	var got *network.ConnectionStats
	handler := closedConnHandler(lookup, func(c *network.ConnectionStats) { got = c }, ddsync.NewDefaultTypedPool[network.ConnectionStats]())

	var ct netebpf.Conn
	ct.Conn_stats.Cert_id = 0xa
	ct.Conn_stats.Peer_cert_id = 0xb
	handler(unsafe.Slice((*byte)(unsafe.Pointer(&ct)), netebpf.SizeofConn))

	require.NotNil(t, got)
	assert.Equal(t, "a", got.CertInfo.Value().SerialNumber)
	assert.Equal(t, "b", got.PeerCertInfo.Value().SerialNumber)
}

// TestRefreshCertTimestamp checks that a refresh writes only the last-seen map, never the cert entry
// the uprobes publish
func TestRefreshCertTimestamp(t *testing.T) {
	m, err := ebpf.NewMap(&ebpf.MapSpec{Type: ebpf.Hash, KeySize: 8, ValueSize: 8, MaxEntries: 4})
	require.NoError(t, err)
	t.Cleanup(func() { m.Close() })
	lastSeenMap, err := ebpfmaps.Map[uint64, uint64](m)
	require.NoError(t, err)

	// without an ssl_cert_info map, a write to it would panic
	tr := &ebpfTracer{sslCertLastSeenMap: lastSeenMap}

	before, err := ddebpf.NowNanoseconds()
	require.NoError(t, err)
	require.NoError(t, tr.refreshCertTimestamp(7))
	after, err := ddebpf.NowNanoseconds()
	require.NoError(t, err)

	var lastSeen uint64
	certID := uint64(7)
	require.NoError(t, lastSeenMap.Lookup(&certID, &lastSeen))
	assert.GreaterOrEqual(t, lastSeen, uint64(before))
	assert.LessOrEqual(t, lastSeen, uint64(after))

	// a tracer without the map, as when cert collection is off, does nothing
	require.NoError(t, (&ebpfTracer{}).refreshCertTimestamp(7))
}

func TestLookupSSLCertItemNoCert(t *testing.T) {
	m, err := ebpf.NewMap(&ebpf.MapSpec{Type: ebpf.Hash, KeySize: 8, ValueSize: uint32(unsafe.Sizeof(netebpf.CertItem{})), MaxEntries: 4})
	require.NoError(t, err)
	t.Cleanup(func() { m.Close() })
	certInfoMap, err := ebpfmaps.Map[uint64, netebpf.CertItem](m)
	require.NoError(t, err)
	tr := &ebpfTracer{sslCertInfoMap: certInfoMap}

	// entries at the no-cert IDs, so only the ID check keeps the lookup from returning them
	for _, id := range []uint64{0, netebpf.CertIDNone} {
		item := netebpf.CertItem{Timestamp: 1}
		require.NoError(t, certInfoMap.Put(&id, &item))
	}
	missed := EbpfTracerTelemetry.sslCertMissed.WithValues()
	before := missed.Get()
	for _, id := range []uint64{0, netebpf.CertIDNone} {
		item, err := tr.lookupSSLCertItem(id)
		require.NoError(t, err)
		assert.Nil(t, item, "cert ID %x", id)
	}
	assert.Equal(t, before, missed.Get(), "a connection without a cert isn't a missed cert")

	// a cert ID that isn't in the map is a miss
	item, err := tr.lookupSSLCertItem(5)
	require.NoError(t, err)
	assert.Nil(t, item)
	assert.Equal(t, before+1, missed.Get())
}

// A kernel whose verifier rejects the QUIC program still gets the tracer, loaded without it.
func TestQUICRejectionLoadsWithoutQUIC(t *testing.T) {
	prevFentryLoader := fentryTracerLoader
	prevKprobeLoader := kprobeTracerLoader
	t.Cleanup(func() {
		fentryTracerLoader = prevFentryLoader
		kprobeTracerLoader = prevKprobeLoader
	})

	rejection := fmt.Errorf("program %s: %w", probes.ProtocolClassifierQUICSocketFilter, &ebpf.VerifierError{Cause: unix.EINVAL})
	var loads []string
	var fentryErr func(*config.Config) error
	fentryTracerLoader = func(c *config.Config, _ manager.Options, _ *perf.EventHandler) (*ddebpf.Manager, func(), error) {
		loads = append(loads, fmt.Sprintf("fentry quic=%t", c.EnableQUICTLSTags))
		if err := fentryErr(c); err != nil {
			return nil, nil, err
		}
		return &ddebpf.Manager{}, func() {}, nil
	}
	kprobeTracerLoader = func(c *config.Config, _ manager.Options, _ *perf.EventHandler) (*ddebpf.Manager, func(), kprobe.TracerType, error) {
		loads = append(loads, fmt.Sprintf("kprobe quic=%t", c.EnableQUICTLSTags))
		return &ddebpf.Manager{}, func() {}, kprobe.TracerTypeCORE, nil
	}

	// fentry stays the tracer type, without QUIC
	loads = nil
	fentryErr = func(c *config.Config) error {
		if c.EnableQUICTLSTags {
			return rejection
		}
		return nil
	}
	cfg := &config.Config{EnableQUICTLSTags: true, AllowKprobeFallback: true}
	_, _, tracerType, err := loadFentryOrKprobeTracer(cfg, manager.Options{}, nil)
	require.NoError(t, err)
	assert.Equal(t, TracerTypeFentry, tracerType)
	assert.Equal(t, []string{"fentry quic=true", "fentry quic=false"}, loads)
	assert.False(t, cfg.EnableQUICTLSTags)

	// a failure without QUIC too lets the next tracer type try with it
	loads = nil
	fentryErr = func(*config.Config) error { return assert.AnError }
	cfg = &config.Config{EnableQUICTLSTags: true, AllowKprobeFallback: true}
	_, _, tracerType, err = loadFentryOrKprobeTracer(cfg, manager.Options{}, nil)
	require.NoError(t, err)
	assert.Equal(t, TracerType(kprobe.TracerTypeCORE), tracerType)
	assert.Equal(t, []string{"fentry quic=true", "fentry quic=false", "kprobe quic=true"}, loads)
	assert.True(t, cfg.EnableQUICTLSTags)

	// fentry being unavailable isn't a load failure
	loads = nil
	fentryErr = func(*config.Config) error { return fentry.ErrorDisabled }
	_, _, _, err = loadFentryOrKprobeTracer(cfg, manager.Options{}, nil)
	require.NoError(t, err)
	assert.Equal(t, []string{"fentry quic=true", "kprobe quic=true"}, loads)
}

// A kernel whose verifier rejects the TLS server flight walk program still gets the fentry tracer, loaded without it,
// and one that also rejects the QUIC program gets it without both.
func TestTLSServerFlightRejectionLoadsWithoutWalk(t *testing.T) {
	prevFentryLoader := fentryTracerLoader
	prevKprobeLoader := kprobeTracerLoader
	t.Cleanup(func() {
		fentryTracerLoader = prevFentryLoader
		kprobeTracerLoader = prevKprobeLoader
	})

	walkRejection := fmt.Errorf("program %s: %w", probes.ProtocolClassifierTLSServerFlightSocketFilter, &ebpf.VerifierError{Cause: unix.E2BIG})
	quicRejection := fmt.Errorf("program %s: %w", probes.ProtocolClassifierQUICSocketFilter, &ebpf.VerifierError{Cause: unix.EINVAL})
	var loads []string
	var fentryErr func(*config.Config) error
	fentryTracerLoader = func(c *config.Config, _ manager.Options, _ *perf.EventHandler) (*ddebpf.Manager, func(), error) {
		loads = append(loads, fmt.Sprintf("fentry quic=%t walk=%t", c.EnableQUICTLSTags, c.EnableTLSServerKeyExchange))
		if err := fentryErr(c); err != nil {
			return nil, nil, err
		}
		return &ddebpf.Manager{}, func() {}, nil
	}
	kprobeTracerLoader = func(c *config.Config, _ manager.Options, _ *perf.EventHandler) (*ddebpf.Manager, func(), kprobe.TracerType, error) {
		loads = append(loads, fmt.Sprintf("kprobe quic=%t walk=%t", c.EnableQUICTLSTags, c.EnableTLSServerKeyExchange))
		return &ddebpf.Manager{}, func() {}, kprobe.TracerTypeCORE, nil
	}
	newConfig := func(quic bool) *config.Config {
		cfg := config.New()
		require.True(t, cfg.EnableTLSServerKeyExchange, "the walk is on by default")
		cfg.EnableQUICTLSTags = quic
		cfg.AllowKprobeFallback = true
		return cfg
	}

	t.Run("Walk-Rejected", func(t *testing.T) {
		loads = nil
		fentryErr = func(c *config.Config) error {
			if c.EnableTLSServerKeyExchange {
				return walkRejection
			}
			return nil
		}
		cfg := newConfig(false)
		_, _, tracerType, err := loadFentryOrKprobeTracer(cfg, manager.Options{}, nil)
		require.NoError(t, err)
		assert.Equal(t, TracerTypeFentry, tracerType)
		assert.Equal(t, []string{"fentry quic=false walk=true", "fentry quic=false walk=false"}, loads)
		assert.False(t, cfg.EnableTLSServerKeyExchange)
	})

	t.Run("QUIC-And-Walk-Rejected", func(t *testing.T) {
		loads = nil
		fentryErr = func(c *config.Config) error {
			if c.EnableQUICTLSTags {
				return quicRejection
			}
			if c.EnableTLSServerKeyExchange {
				return walkRejection
			}
			return nil
		}
		cfg := newConfig(true)
		_, _, tracerType, err := loadFentryOrKprobeTracer(cfg, manager.Options{}, nil)
		require.NoError(t, err)
		assert.Equal(t, TracerTypeFentry, tracerType)
		assert.Equal(t, []string{
			"fentry quic=true walk=true", "fentry quic=true walk=false",
			"fentry quic=false walk=true", "fentry quic=false walk=false",
		}, loads)
		assert.False(t, cfg.EnableQUICTLSTags)
		assert.False(t, cfg.EnableTLSServerKeyExchange)
	})

	t.Run("Unrelated-Failure-Is-Not-Retried", func(t *testing.T) {
		loads = nil
		fentryErr = func(*config.Config) error { return assert.AnError }
		cfg := newConfig(false)
		_, _, tracerType, err := loadFentryOrKprobeTracer(cfg, manager.Options{}, nil)
		require.NoError(t, err)
		assert.Equal(t, TracerType(kprobe.TracerTypeCORE), tracerType)
		assert.Equal(t, []string{"fentry quic=false walk=true", "kprobe quic=false walk=true"}, loads)
		assert.True(t, cfg.EnableTLSServerKeyExchange)
	})
}

// The manager installs tail calls in Start, so a tracer whose QUIC monitor failed must clear the QUIC slot after it.
func TestQUICTailCallRemovedWithoutMonitor(t *testing.T) {
	quicSlot := func(t *testing.T, dropMonitor bool) bool {
		cfg := config.New()
		cfg.EnableQUICTLSTags = true
		tr, err := newEbpfTracer(cfg, nil, options{})
		require.NoError(t, err)
		et := tr.(*ebpfTracer)
		if !quicLoaded(et.ebpfTracerType, et.config) {
			tr.Stop()
			t.Skip("QUIC isn't supported by this tracer")
		}
		require.NotNil(t, et.quicMonitor)
		if dropMonitor {
			et.quicMonitor.Stop()
			et.quicMonitor = nil
		}
		require.NoError(t, tr.Start(func(*network.ConnectionStats) {}))
		defer tr.Stop()
		progs, ok, err := et.m.GetMap(probes.ClassificationProgsMap)
		require.NoError(t, err)
		require.True(t, ok)
		var fd uint32
		err = progs.Lookup(uint32(netebpf.ClassificationQUIC), &fd)
		if errors.Is(err, ebpf.ErrKeyNotExist) {
			return false
		}
		require.NoError(t, err)
		return true
	}
	require.True(t, quicSlot(t, false), "the QUIC tail call is installed with a monitor")
	require.False(t, quicSlot(t, true), "the QUIC tail call is removed without one")
}
