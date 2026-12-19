// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && bpf

package fentry

import (
	"errors"
	"fmt"
	"io/fs"
	"syscall"
	"testing"

	manager "github.com/DataDog/ebpf-manager"
	"github.com/cilium/ebpf"
	"github.com/cilium/ebpf/btf"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	ddebpf "github.com/DataDog/datadog-agent/pkg/ebpf"
	ddbtf "github.com/DataDog/datadog-agent/pkg/ebpf/btf"
	"github.com/DataDog/datadog-agent/pkg/ebpf/bytecode"
	ddfeatures "github.com/DataDog/datadog-agent/pkg/ebpf/features"
	"github.com/DataDog/datadog-agent/pkg/network/config"
	"github.com/DataDog/datadog-agent/pkg/network/tracer/connection/util"
	"github.com/DataDog/datadog-agent/pkg/util/kernel"
)

func TestSelectTCPRecvMsgReturn(t *testing.T) {
	tests := []struct {
		paramCount int
		expected   string
	}{
		{6, tcpRecvMsgPre5190Return},
		{5, tcpRecvMsgReturn},
		{4, tcpRecvMsgNoAddrLenReturn},
		{3, ""},
		{7, ""},
	}

	for _, tt := range tests {
		t.Run(fmt.Sprintf("%d params", tt.paramCount), func(t *testing.T) {
			probe, err := selectTCPRecvMsgReturn(tt.paramCount)
			if tt.expected == "" {
				require.ErrorIs(t, err, ErrorUnsupported)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.expected, probe)
		})
	}
}

// filterEnabled returns the names, in order, that are in enabled.
func filterEnabled(enabled map[string]struct{}, names ...string) []string {
	var found []string
	for _, n := range names {
		if _, ok := enabled[n]; ok {
			found = append(found, n)
		}
	}
	return found
}

func TestEnabledProgramsTCPRecvMsgExit(t *testing.T) {
	// Only skip kernels without usable BTF (e.g. CentOS 7): fentry can't run
	// there, so production never reaches enabledPrograms. Availability is
	// checked separately so that errors from the tcp_recvmsg lookup itself still
	// fail the test.
	//
	// This deliberately doesn't gate on ebpftest.SupportedBuildModes() including
	// Fentry: that also excludes BTF kernels with the fentry detach deadlock
	// (most 5.4-5.15 KMT kernels), which are the only CI kernels with the 6-arg
	// pre-5.19 tcp_recvmsg. enabledPrograms only reads BTF and the kernel version,
	// it doesn't load or attach anything, so it is safe to run there.
	spec, err := ddbtf.GetKernelSpec()
	if err != nil {
		t.Skipf("no usable kernel BTF, fentry is unsupported: %s", err)
	}

	cfg := config.New()
	cfg.CollectTCPv4Conns = true
	cfg.CollectTCPv6Conns = true
	cfg.CollectUDPv4Conns = false
	cfg.CollectUDPv6Conns = false

	n, err := ddbtf.GetKernelFuncArgCount(spec, "tcp_recvmsg")
	require.NoError(t, err)
	expected, err := selectTCPRecvMsgReturn(n)
	require.NoError(t, err)

	enabled, err := enabledPrograms(cfg, false, false)
	require.NoError(t, err)

	found := filterEnabled(enabled, tcpRecvMsgReturn, tcpRecvMsgNoAddrLenReturn, tcpRecvMsgPre5190Return)
	assert.Equal(t, []string{expected}, found, "tcp_recvmsg has %d parameters", n)
	t.Logf("tcp_recvmsg has %d parameters, enabled exit program: %v", n, found)
}

func TestEnabledProgramsUDPRecvMsgExit(t *testing.T) {
	// Like TestEnabledProgramsTCPRecvMsgExit, this only reads BTF and the kernel version, so it runs on every BTF
	// kernel, including those where fentry itself is disabled.
	spec, err := ddbtf.GetKernelSpec()
	if err != nil {
		t.Skipf("no usable kernel BTF, fentry is unsupported: %s", err)
	}
	kv, err := kernel.HostVersion()
	require.NoError(t, err)

	cfg := config.New()
	cfg.CollectTCPv4Conns = false
	cfg.CollectTCPv6Conns = false
	cfg.CollectUDPv4Conns = true
	cfg.CollectUDPv6Conns = true

	enabled, err := enabledPrograms(cfg, false, false)
	require.NoError(t, err)

	tests := []struct {
		funcName, module        string
		current, noAddrLen, pre udpRecvMsgVariants
	}{
		{
			funcName:  "udp_recvmsg",
			current:   udpRecvMsgVariants{udpRecvMsg, udpRecvMsgReturn},
			noAddrLen: udpRecvMsgVariants{udpRecvMsg, udpRecvMsgNoAddrLenReturn},
			pre:       udpRecvMsgVariants{udpRecvMsgPre5190, udpRecvMsgPre5190Return},
		},
		{
			// in the ipv6 module's BTF when IPv6 isn't built into the kernel
			funcName:  "udpv6_recvmsg",
			module:    "ipv6",
			current:   udpRecvMsgVariants{udpv6RecvMsg, udpv6RecvMsgReturn},
			noAddrLen: udpRecvMsgVariants{udpv6RecvMsg, udpv6RecvMsgNoAddrLenReturn},
			pre:       udpRecvMsgVariants{udpv6RecvMsgPre5190, udpv6RecvMsgPre5190Return},
		},
	}
	for _, tt := range tests {
		t.Run(tt.funcName, func(t *testing.T) {
			// the expected variant comes from the BTF parameter count directly, not from selectUDPRecvMsg
			n, err := ddbtf.GetKernelFuncArgCount(spec, tt.funcName)
			if errors.Is(err, btf.ErrNotFound) && tt.module != "" {
				modSpec, modErr := ddbtf.Cache().Module(tt.module)
				if modErr == nil {
					n, err = ddbtf.GetKernelFuncArgCount(modSpec, tt.funcName)
				}
			}

			var expected udpRecvMsgVariants
			switch {
			case errors.Is(err, btf.ErrNotFound):
				// no BTF entry: production decides by kernel version
				t.Logf("no BTF entry for %s, expecting the kernel version to decide", tt.funcName)
				expected = tt.current
				if kv < kernel.VersionCode(5, 19, 0) {
					expected = tt.pre
				}
			case err != nil:
				require.NoError(t, err)
			case n == 6:
				expected = tt.pre
			case n == 5:
				expected = tt.current
			case n == 4:
				expected = tt.noAddrLen
			default:
				require.Failf(t, "unexpected parameter count", "%s has %d parameters", tt.funcName, n)
			}

			exits := filterEnabled(enabled, tt.current.exit, tt.noAddrLen.exit, tt.pre.exit)
			assert.Equal(t, []string{expected.exit}, exits, "%s has %d parameters", tt.funcName, n)
			entries := filterEnabled(enabled, tt.current.entry, tt.pre.entry)
			assert.Equal(t, []string{expected.entry}, entries, "%s has %d parameters", tt.funcName, n)
			t.Logf("%s has %d parameters, enabled programs: %v %v", tt.funcName, n, entries, exits)
		})
	}
}

func TestSelectInetCskAcceptReturn(t *testing.T) {
	tests := []struct {
		paramCount int
		expected   string
	}{
		{4, inetCskAcceptReturnPre6100},
		{2, inetCskAcceptReturn},
		{3, ""},
		{5, ""},
	}

	for _, tt := range tests {
		t.Run(fmt.Sprintf("%d params", tt.paramCount), func(t *testing.T) {
			probe, err := selectInetCskAcceptReturn(tt.paramCount)
			if tt.expected == "" {
				require.ErrorIs(t, err, ErrorUnsupported)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.expected, probe)
		})
	}
}

func TestSelectUDPRecvMsg(t *testing.T) {
	current := udpRecvMsgVariants{udpRecvMsg, udpRecvMsgReturn}
	noAddrLen := udpRecvMsgVariants{udpRecvMsg, udpRecvMsgNoAddrLenReturn}
	pre5190 := udpRecvMsgVariants{udpRecvMsgPre5190, udpRecvMsgPre5190Return}
	kv5140 := kernel.VersionCode(5, 14, 0)
	kv6100 := kernel.VersionCode(6, 10, 0)

	// wrapped the way ddbtf.GetKernelFuncArgCount wraps it
	notFound := fmt.Errorf("error finding BTF for udp_recvmsg: %w", btf.ErrNotFound)

	tests := []struct {
		name       string
		paramCount int
		lookupErr  error
		kv         kernel.Version
		expected   udpRecvMsgVariants
		wantErrIs  error // nil means the selection must succeed
	}{
		{name: "pre-5.19 signature", paramCount: 6, kv: kv5140, expected: pre5190},
		// a distribution kernel that backported the noblock removal
		{name: "backported signature on 5.14", paramCount: 5, kv: kv5140, expected: current},
		{name: "current signature", paramCount: 5, kv: kv6100, expected: current},
		// addr_len dropped from struct proto's recvmsg: the current entry program, which reads only
		// sk and flags, with an exit program declaring the 4 parameters
		{name: "no addr_len signature", paramCount: 4, kv: kv6100, expected: noAddrLen},
		{name: "unknown signature, 3 params", paramCount: 3, kv: kv6100, wantErrIs: ErrorUnsupported},
		{name: "unknown signature, 7 params", paramCount: 7, kv: kv6100, wantErrIs: ErrorUnsupported},
		// a missing BTF entry still selects by kernel version, as before
		{name: "no BTF entry, old kernel", lookupErr: notFound, kv: kv5140, expected: pre5190},
		{name: "no BTF entry, new kernel", lookupErr: notFound, kv: kv6100, expected: current},
		// any other lookup failure is not evidence the function is missing, so it doesn't
		// silently bring back the version-based choice
		{name: "ambiguous BTF entry", lookupErr: btf.ErrMultipleMatches, kv: kv5140, wantErrIs: ErrorUnsupported},
		{name: "kernel BTF unavailable", lookupErr: errors.New("BTF not found on this system"), kv: kv6100, wantErrIs: ErrorUnsupported},
	}

	prev := kernelFuncArgCount
	t.Cleanup(func() { kernelFuncArgCount = prev })
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			kernelFuncArgCount = func(string, string) (int, error) { return tt.paramCount, tt.lookupErr }
			entry, exit, err := selectUDPRecvMsg("udp_recvmsg", "", tt.kv, current, noAddrLen, pre5190)
			if tt.wantErrIs != nil {
				require.ErrorIs(t, err, tt.wantErrIs)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.expected, udpRecvMsgVariants{entry, exit})
		})
	}
}

func TestKernelFuncArgCount(t *testing.T) {
	prevVmlinux, prevModule := vmlinuxFuncArgCount, moduleFuncArgCount
	t.Cleanup(func() { vmlinuxFuncArgCount, moduleFuncArgCount = prevVmlinux, prevModule })

	notFound := fmt.Errorf("error finding BTF for udpv6_recvmsg: %w", btf.ErrNotFound)
	moduleNotLoaded := fmt.Errorf("open /sys/kernel/btf/ipv6: %w", fs.ErrNotExist)

	tests := []struct {
		name       string
		module     string
		vmlinuxN   int
		vmlinuxErr error
		moduleN    int
		moduleErr  error
		wantN      int
		wantErrIs  error
		wantModule bool // whether the module spec must be searched
	}{
		{name: "in vmlinux", vmlinuxN: 5, wantN: 5},
		// CONFIG_IPV6=m: the function lives in the ipv6 module's BTF, which the fexit
		// program is verified against
		{name: "in module", module: "ipv6", vmlinuxErr: notFound, moduleN: 5, wantN: 5, wantModule: true},
		// not in either spec: the caller decides by kernel version
		{name: "in neither", module: "ipv6", vmlinuxErr: notFound, moduleErr: notFound, wantErrIs: btf.ErrNotFound, wantModule: true},
		// the module isn't loaded, so its BTF file doesn't exist
		{name: "module not loaded", module: "ipv6", vmlinuxErr: notFound, moduleErr: moduleNotLoaded, wantErrIs: btf.ErrNotFound, wantModule: true},
		// an ambiguous module entry is a real failure, not a missing entry
		{name: "ambiguous in module", module: "ipv6", vmlinuxErr: notFound, moduleErr: btf.ErrMultipleMatches, wantErrIs: btf.ErrMultipleMatches, wantModule: true},
		// a vmlinux failure other than not-found skips the module entirely
		{name: "ambiguous in vmlinux", module: "ipv6", vmlinuxErr: btf.ErrMultipleMatches, wantErrIs: btf.ErrMultipleMatches},
		// no module to search: not-found falls through to the caller
		{name: "no module searched", vmlinuxErr: notFound, wantErrIs: btf.ErrNotFound},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var moduleCalled bool
			vmlinuxFuncArgCount = func(string) (int, error) { return tt.vmlinuxN, tt.vmlinuxErr }
			moduleFuncArgCount = func(moduleName, funcName string) (int, error) {
				moduleCalled = true
				assert.Equal(t, tt.module, moduleName)
				assert.Equal(t, "udpv6_recvmsg", funcName)
				return tt.moduleN, tt.moduleErr
			}

			n, err := kernelFuncArgCount("udpv6_recvmsg", tt.module)
			assert.Equal(t, tt.wantModule, moduleCalled, "whether the module spec was searched")
			if tt.wantErrIs != nil {
				assert.ErrorIs(t, err, tt.wantErrIs)
				return
			}
			assert.NoError(t, err)
			assert.Equal(t, tt.wantN, n)
		})
	}
}

func TestEnabledProgramsBTFLookupFailures(t *testing.T) {
	prev := vmlinuxFuncArgCount
	t.Cleanup(func() { vmlinuxFuncArgCount = prev })

	cfg := config.New()
	cfg.CollectTCPv4Conns = true
	cfg.CollectTCPv6Conns = true
	cfg.CollectUDPv4Conns = false
	cfg.CollectUDPv6Conns = false

	tests := []struct {
		name    string
		failFor string
	}{
		{name: "tcp_recvmsg lookup failure", failFor: "tcp_recvmsg"},
		{name: "inet_csk_accept lookup failure", failFor: "inet_csk_accept"},
		{name: "kernel BTF unavailable", failFor: "both"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			vmlinuxFuncArgCount = func(funcName string) (int, error) {
				if tt.failFor == "both" || funcName == tt.failFor {
					return 0, btf.ErrMultipleMatches
				}
				return 5, nil
			}
			_, err := enabledPrograms(cfg, false, false)
			// ErrorUnsupported so the load isn't retried unshared and the kprobe
			// fallback logs at info instead of warning
			require.ErrorIs(t, err, ErrorUnsupported)
		})
	}
}

func TestEnabledProgramsInetCskAcceptExit(t *testing.T) {
	spec, err := ddbtf.GetKernelSpec()
	if err != nil {
		t.Skipf("no usable kernel BTF, fentry is unsupported: %s", err)
	}

	cfg := config.New()
	cfg.CollectTCPv4Conns = true
	cfg.CollectTCPv6Conns = true
	cfg.CollectUDPv4Conns = false
	cfg.CollectUDPv6Conns = false

	n, err := ddbtf.GetKernelFuncArgCount(spec, "inet_csk_accept")
	require.NoError(t, err)
	expected, err := selectInetCskAcceptReturn(n)
	require.NoError(t, err)

	enabled, err := enabledPrograms(cfg, false, false)
	require.NoError(t, err)

	_, newEnabled := enabled[inetCskAcceptReturn]
	_, oldEnabled := enabled[inetCskAcceptReturnPre6100]
	assert.Equal(t, expected == inetCskAcceptReturn, newEnabled, "inet_csk_accept has %d parameters", n)
	assert.Equal(t, expected == inetCskAcceptReturnPre6100, oldEnabled, "inet_csk_accept has %d parameters", n)
}

func TestLoadTracerRetriesWithoutTPBTF(t *testing.T) {
	if err := ddfeatures.SupportsFentry("tcp_recvmsg"); err != nil {
		t.Skipf("fentry not supported: %s", err)
	}
	prevInit := fentryTracerInit
	t.Cleanup(func() {
		fentryTracerInit = prevInit
		util.NetDevQueueTPBTFRejected.Store(false)
	})
	util.NetDevQueueTPBTFRejected.Store(false)

	var managers []*ddebpf.Manager
	var rejectedOnRetry bool
	fentryTracerInit = func(_ bytecode.AssetReader, _ manager.Options, _ *config.Config, m *ddebpf.Manager) (func(), error) {
		managers = append(managers, m)
		if len(managers) == 1 {
			return nil, fmt.Errorf("failed to init ebpf manager: %w",
				fmt.Errorf("program %s: load program: %w", netDevQueueTPBTF, &ebpf.VerifierError{Cause: syscall.EACCES}))
		}
		rejectedOnRetry = util.NetDevQueueTPBTFRejected.Load()
		return nil, nil
	}

	cfg := config.New()
	cfg.EnableFentry = true
	m, _, err := LoadTracer(cfg, manager.Options{}, nil)
	require.NoError(t, err)
	require.Len(t, managers, 2)
	assert.True(t, rejectedOnRetry)
	assert.NotSame(t, managers[0], managers[1], "the retry uses a new manager")
	assert.Same(t, managers[1], m)
	// a recovered rejection is not a CO-RE verifier failure
	assert.NotEqual(t, int32(ddebpf.VerifierError), ddebpf.GetCORETelemetryByAsset()["tracer-fentry"])
}

func TestEnabledProgramsSkipsRejectedTPBTF(t *testing.T) {
	if _, err := ddbtf.GetKernelSpec(); err != nil {
		t.Skipf("no usable kernel BTF, fentry is unsupported: %s", err)
	}
	prev := netDevQueueTPBTFSupported
	t.Cleanup(func() {
		netDevQueueTPBTFSupported = prev
		util.NetDevQueueTPBTFRejected.Store(false)
	})
	netDevQueueTPBTFSupported = func() bool { return true }

	cfg := config.New()
	cfg.CollectUDPv4Conns = false
	cfg.CollectUDPv6Conns = false
	for _, rejected := range []bool{false, true} {
		util.NetDevQueueTPBTFRejected.Store(rejected)
		enabled, err := enabledPrograms(cfg, true, false)
		require.NoError(t, err)
		_, tpBTF := enabled[netDevQueueTPBTF]
		_, rawTP := enabled[netDevQueueRawTracepoint]
		assert.Equal(t, !rejected, tpBTF, "rejected=%v", rejected)
		assert.Equal(t, rejected, rawTP, "rejected=%v", rejected)

		// with the conntracker's map, neither net_dev_queue program is enabled
		enabled, err = enabledPrograms(cfg, true, true)
		require.NoError(t, err)
		_, tpBTF = enabled[netDevQueueTPBTF]
		_, rawTP = enabled[netDevQueueRawTracepoint]
		assert.False(t, tpBTF, "rejected=%v", rejected)
		assert.False(t, rawTP, "rejected=%v", rejected)
	}
}

func TestEnabledProgramsTLSServerFlight(t *testing.T) {
	if _, err := ddbtf.GetKernelSpec(); err != nil {
		t.Skipf("no usable kernel BTF, fentry is unsupported: %s", err)
	}
	cfg := config.New()
	cfg.CollectUDPv4Conns = false
	cfg.CollectUDPv6Conns = false
	for _, walk := range []bool{true, false} {
		cfg.EnableTLSServerKeyExchange = walk
		enabled, err := enabledPrograms(cfg, true, false)
		require.NoError(t, err)
		_, ok := enabled[protocolClassifierTLSServerFlight]
		assert.Equal(t, walk, ok, "enable_tls_server_key_exchange: %v", walk)
	}
}
