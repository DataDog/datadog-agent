// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux && ebpf_bindata && pcap && cgo

// Package tests holds tests related files
package tests

import (
	"fmt"
	"testing"
	"time"

	"github.com/cilium/ebpf"
	"github.com/cilium/ebpf/asm"
	"github.com/safchain/baloum/pkg/baloum"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/security/ebpf/probes"
	"github.com/DataDog/datadog-agent/pkg/security/ebpf/probes/rawpacket"
	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
)

const (
	// in kernel instructions, a map pointer load counting as two
	// Len tailCallInsts: 5
	// Len headerInsts: 15
	// Len filterInsts: 36
	// Len footerInsts: 9
	instLen = 65
)

func testRawPacketFilter(t *testing.T, filters []rawpacket.Filter, progName string, expRetCode int64, expProgNum int, opts rawpacket.ProgOpts, catchCompilerError bool) {
	testRawPacketFilterOnVM(t, newVM(t), filters, progName, expRetCode, expProgNum, opts, catchCompilerError)
}

func testRawPacketFilterOnVM(t *testing.T, vm *baloum.VM, filters []rawpacket.Filter, progName string, expRetCode int64, expProgNum int, opts rawpacket.ProgOpts, catchCompilerError bool) {
	var ctx baloum.StdContext

	rawPacketEventMap, err := vm.LoadMap("raw_packet_event")
	assert.Nil(t, err, "map not found")

	selMap, err := vm.LoadMap("raw_packet_router_sel")
	assert.Nil(t, err, "map not found")
	_, err = selMap.Update(uint32(0), uint32(0), baloum.BPF_ANY)
	assert.Nil(t, err, "selector map update")

	inactiveName := "raw_packet_classifier_router_0"
	routerMap, err := vm.LoadMap(inactiveName)

	progSpecs, err := rawpacket.FiltersToProgramSpecs(rawPacketEventMap.FD(), routerMap.FD(), filters, opts)
	if err != nil {
		if catchCompilerError {
			t.Fatal(err)
		} else {
			t.Log(err)
		}
	}

	assert.Equal(t, expProgNum, len(progSpecs), "number of expected programs")

	for i, progSpec := range progSpecs {
		fd := vm.AddProgram(progSpec)

		_, err := routerMap.Update(probes.TCRawPacketFilterKey+uint32(i), fd, baloum.BPF_ANY)
		assert.Nil(t, err, "map update error")
	}

	// override the TCRawPacketParserSenderKey program with a test program
	sendProgSpec := ebpf.ProgramSpec{
		Type: ebpf.SchedCLS,
		Instructions: asm.Instructions{
			asm.Mov.Imm(asm.R0, 255), // put 2 as a success return value
			asm.Return(),
		},
		License: "GPL",
	}
	sendProgFD := vm.AddProgram(&sendProgSpec)

	_, err = routerMap.Update(probes.TCRawPacketSenderKey, sendProgFD, baloum.BPF_ANY)
	assert.Nil(t, err, "map update error")

	code, err := vm.RunProgram(&ctx, progName, ebpf.SchedCLS)
	if expRetCode != -1 {
		assert.Nil(t, err, "program execution error")
	}
	assert.Equal(t, expRetCode, code, "return code error: %v, please check the kernel structure offset of raw_packet_event", err)
}

func testRawPacketDropAction(t *testing.T, filters []rawpacket.Filter, progName string, expRetCode int64, expProgNum int, opts rawpacket.ProgOpts, catchCompilerError bool, withDropStats bool) {
	var ctx baloum.StdContext

	vm := newVM(t)

	rawPacketEventMap, err := vm.LoadMap("raw_packet_event")
	assert.Nil(t, err, "map not found")

	selMap, err := vm.LoadMap("raw_packet_router_sel")
	assert.Nil(t, err, "map not found")
	_, err = selMap.Update(uint32(0), uint32(0), baloum.BPF_ANY)
	assert.Nil(t, err, "selector map update")

	inactiveName := "raw_packet_classifier_router_0"
	routerMap, err := vm.LoadMap(inactiveName)
	assert.Nil(t, err, "map not found")

	if withDropStats {
		droppedPacketsMap, err := vm.LoadMap("dropped_packets")
		assert.Nil(t, err, "dropped_packets map not found")
		opts.WithDropStatsMapFd(droppedPacketsMap.FD())
	}

	progSpecs, err := rawpacket.DropActionsToProgramSpecs(rawPacketEventMap.FD(), routerMap.FD(), filters, opts)
	if err != nil {
		if catchCompilerError {
			t.Fatal(err)
		} else {
			t.Log(err)
		}
	}

	assert.Equal(t, expProgNum, len(progSpecs), "number of expected programs")

	for i, progSpec := range progSpecs {
		fd := vm.AddProgram(progSpec)

		_, err := routerMap.Update(probes.TCRawPacketDropActionKey+uint32(i), fd, baloum.BPF_ANY)
		assert.Nil(t, err, "map update error")
	}

	// override the TCRawPacketParserSenderKey program with a test program
	shotProgSpec := ebpf.ProgramSpec{
		Type: ebpf.SchedCLS,
		Instructions: asm.Instructions{
			asm.Mov.Imm(asm.R0, 255), // put 2 as a success return value
			asm.Return(),
		},
		License: "GPL",
	}
	shotProgFD := vm.AddProgram(&shotProgSpec)

	_, err = routerMap.Update(probes.TCRawPacketDropActionShotKey, shotProgFD, baloum.BPF_ANY)
	assert.Nil(t, err, "map update error")

	code, err := vm.RunProgram(&ctx, progName, ebpf.SchedCLS)
	if expRetCode != -1 {
		assert.Nil(t, err, "program execution error")
	}
	assert.Equal(t, expRetCode, code, "return code error: %v", err)
}

func TestRawPacketFilters(t *testing.T) {
	t.Run("syn-port-std-ok", func(t *testing.T) {
		filters := []rawpacket.Filter{
			{
				RuleID:    "ok",
				BPFFilter: "tcp dst port 5555 and tcp[tcpflags] == tcp-syn",
			},
		}
		testRawPacketFilter(t, filters, "test/raw_packet_tail_calls", 255, 1, rawpacket.DefaultProgOpts(), true)
	})

	t.Run("syn-port-std-ko", func(t *testing.T) {
		filters := []rawpacket.Filter{
			{
				RuleID:    "ko",
				BPFFilter: "tcp dst port 6666 and tcp[tcpflags] == tcp-syn",
			},
		}
		testRawPacketFilter(t, filters, "test/raw_packet_tail_calls", probes.TCActUnspec, 1, rawpacket.DefaultProgOpts(), true)
	})

	t.Run("syn-port-std-limit-ko", func(t *testing.T) {
		filters := []rawpacket.Filter{
			{
				RuleID:    "ko",
				BPFFilter: "tcp dst port 5555 and tcp[tcpflags] == tcp-syn",
			},
		}

		opts := rawpacket.DefaultProgOpts()
		opts.NopInstLen = opts.MaxProgSize

		testRawPacketFilter(t, filters, "test/raw_packet_tail_calls", probes.TCActUnspec, 0, opts, false)
	})

	t.Run("syn-port-std-syntax-err", func(t *testing.T) {
		filters := []rawpacket.Filter{
			{
				RuleID:    "ok",
				BPFFilter: "tcp dst port number and tcp[tcpflags] == tcp-syn",
			},
		}
		testRawPacketFilter(t, filters, "test/raw_packet_tail_calls", probes.TCActUnspec, 0, rawpacket.DefaultProgOpts(), false)
	})

	t.Run("syn-port-multi-ok", func(t *testing.T) {
		filters := []rawpacket.Filter{
			{
				RuleID:    "ko",
				BPFFilter: "tcp dst port 6666 and tcp[tcpflags] == tcp-syn",
			},
			{
				RuleID:    "ok",
				BPFFilter: "tcp dst port 5555 and tcp[tcpflags] == tcp-syn",
			},
		}

		opts := rawpacket.DefaultProgOpts()
		opts.NopInstLen = opts.MaxProgSize - instLen

		testRawPacketFilter(t, filters, "test/raw_packet_tail_calls", 255, 2, opts, true)
	})

	t.Run("syn-port-multi-ko", func(t *testing.T) {
		filters := []rawpacket.Filter{
			{
				RuleID:    "ko1",
				BPFFilter: "tcp dst port 6666 and tcp[tcpflags] == tcp-syn",
			},
			{
				RuleID:    "ko2",
				BPFFilter: "tcp dst port 7777 and tcp[tcpflags] == tcp-syn",
			},
		}

		opts := rawpacket.DefaultProgOpts()
		opts.NopInstLen = opts.MaxProgSize - instLen

		testRawPacketFilter(t, filters, "test/raw_packet_tail_calls", probes.TCActUnspec, 2, opts, true)
	})

	t.Run("syn-port-multi-syntax-err", func(t *testing.T) {
		filters := []rawpacket.Filter{
			{
				RuleID:    "ko",
				BPFFilter: "tcp dst port number and tcp[tcpflags] == tcp-syn",
			},
			{
				RuleID:    "ok",
				BPFFilter: "tcp dst port 5555 and tcp[tcpflags] == tcp-syn",
			},
		}

		opts := rawpacket.DefaultProgOpts()
		opts.NopInstLen = opts.MaxProgSize - instLen

		testRawPacketFilter(t, filters, "test/raw_packet_tail_calls", 255, 1, opts, false)
	})

	t.Run("syn-port-multi-limit-ok", func(t *testing.T) {
		filters := []rawpacket.Filter{
			{
				RuleID:    "ok",
				BPFFilter: "tcp dst port 5555 and tcp[tcpflags] == tcp-syn",
			},
			{
				RuleID:    "ko1",
				BPFFilter: "tcp dst port number and tcp[tcpflags] == tcp-syn",
			},
			{
				RuleID:    "ko2",
				BPFFilter: "tcp dst port 7777 and tcp[tcpflags] == tcp-syn",
			},
		}

		opts := rawpacket.DefaultProgOpts()
		opts.MaxTailCalls = 0
		opts.NopInstLen = opts.MaxProgSize - instLen

		testRawPacketFilter(t, filters, "test/raw_packet_tail_calls", 255, 2, opts, false)
	})

	t.Run("tcp-elf-magic-number", func(t *testing.T) {
		filters := []rawpacket.Filter{
			{
				RuleID:    "ok",
				BPFFilter: "tcp[((tcp[12] & 0xf0) >> 2):4] = 0x7f454c46",
			},
		}
		testRawPacketFilter(t, filters, "test/raw_packet_tail_calls", probes.TCActUnspec, 1, rawpacket.DefaultProgOpts(), true)
	})

	t.Run("tcp-bpfdoor-magic-number", func(t *testing.T) {
		filters := []rawpacket.Filter{
			{
				RuleID:    "ok",
				BPFFilter: "udp[8:2]=0x7255 or (icmp[8:2]=0x7255 and icmp[icmptype] == icmp-echo) or tcp[((tcp[12]&0xf0)>>2):2]=0x5293 or tcp[((tcp[12]&0xf0)>>2)+26:4]=0x39393939",
			},
		}
		testRawPacketFilter(t, filters, "test/raw_packet_bpfdoor_magic_number", 255, 1, rawpacket.DefaultProgOpts(), true)
	})
}

func TestRawPacketRuleRateLimit(t *testing.T) {
	const (
		rate = 3
		// returned by the test sender
		sent    = 255
		notSent = probes.TCActUnspec
	)

	newLimitedVM := func(t *testing.T) (*baloum.VM, *baloum.Map, rawpacket.ProgOpts) {
		vm := newVM(t)
		// the first map gets fd 0, which the generator takes as no rate limiter
		_, err := vm.LoadMap("raw_packet_event")
		require.NoError(t, err)
		limiters, err := vm.LoadMap("raw_packet_filter_rate_limiters")
		require.NoError(t, err)

		opts := rawpacket.DefaultProgOpts()
		opts.WithRateLimiter(limiters.FD(), rate)
		return vm, limiters, opts
	}
	limiter := func(t *testing.T, limiters *baloum.Map, slot uint32) uint64 {
		var data uint64
		require.NoError(t, limiters.Lookup(slot, &data))
		return data
	}
	// as struct rate_limiter_ctx, the period start and the counter
	setLimiter := func(t *testing.T, limiters *baloum.Map, slot uint32, data uint64) {
		_, err := limiters.Update(slot, data, baloum.BPF_ANY)
		require.NoError(t, err)
	}

	// both filters match the test packet
	filters := []rawpacket.Filter{
		{
			RuleID:    "port",
			BPFFilter: "tcp dst port 5555",
		},
		{
			RuleID:    "syn",
			BPFFilter: "tcp[tcpflags] == tcp-syn",
		},
	}

	t.Run("next-rule", func(t *testing.T) {
		vm, limiters, opts := newLimitedVM(t)

		testRawPacketFilterOnVM(t, vm, filters, "test/raw_packet_tail_calls", sent, 1, opts, true)
		// the test VM clock doesn't move
		period := limiter(t, limiters, 0) &^ 0xffff
		assert.Equal(t, period|1, limiter(t, limiters, 0), "first rule not counted")
		assert.Zero(t, limiter(t, limiters, 1), "second rule counted")

		// half a second into the period, the path most production packets take
		start := (period - uint64(500*time.Millisecond)) &^ 0xffff
		setLimiter(t, limiters, 0, start|1)
		for range rate - 1 {
			testRawPacketFilterOnVM(t, vm, filters, "test/raw_packet_tail_calls", sent, 1, opts, true)
		}
		assert.Equal(t, start|rate, limiter(t, limiters, 0), "first rule not counted")
		assert.Zero(t, limiter(t, limiters, 1), "second rule counted")

		testRawPacketFilterOnVM(t, vm, filters, "test/raw_packet_tail_calls", sent, 1, opts, true)
		assert.Equal(t, start|rate, limiter(t, limiters, 0), "first rule counted over its rate")
		assert.Equal(t, period|1, limiter(t, limiters, 1), "second rule not counted")

		setLimiter(t, limiters, 1, period|rate)
		testRawPacketFilterOnVM(t, vm, filters, "test/raw_packet_tail_calls", notSent, 1, opts, true)
	})

	t.Run("shared-by-rule-filters", func(t *testing.T) {
		vm, limiters, opts := newLimitedVM(t)

		filters := []rawpacket.Filter{filters[0], filters[1]}
		filters[1].RuleID = filters[0].RuleID

		testRawPacketFilterOnVM(t, vm, filters, "test/raw_packet_tail_calls", sent, 1, opts, true)
		period := limiter(t, limiters, 0) &^ 0xffff

		setLimiter(t, limiters, 0, period|rate)
		testRawPacketFilterOnVM(t, vm, filters, "test/raw_packet_tail_calls", notSent, 1, opts, true)
		assert.Zero(t, limiter(t, limiters, 1), "second filter got its own budget")
	})

	t.Run("new-period", func(t *testing.T) {
		vm, limiters, opts := newLimitedVM(t)

		testRawPacketFilterOnVM(t, vm, filters, "test/raw_packet_tail_calls", sent, 1, opts, true)
		period := limiter(t, limiters, 0) &^ 0xffff

		setLimiter(t, limiters, 0, (period-uint64(2*time.Second))&^0xffff|rate)
		testRawPacketFilterOnVM(t, vm, filters, "test/raw_packet_tail_calls", sent, 1, opts, true)
		assert.Equal(t, period|1, limiter(t, limiters, 0), "period not reset")
		assert.Zero(t, limiter(t, limiters, 1), "second rule counted")
	})

	t.Run("next-program", func(t *testing.T) {
		vm, limiters, opts := newLimitedVM(t)
		// one filter per program
		opts.NopInstLen = opts.MaxProgSize / 2

		testRawPacketFilterOnVM(t, vm, filters, "test/raw_packet_tail_calls", sent, 2, opts, true)
		period := limiter(t, limiters, 0) &^ 0xffff

		setLimiter(t, limiters, 0, period|rate)
		testRawPacketFilterOnVM(t, vm, filters, "test/raw_packet_tail_calls", sent, 2, opts, true)
		assert.Equal(t, period|1, limiter(t, limiters, 1), "second rule not counted")
	})
}

func TestRawPacketMaxProgSize(t *testing.T) {
	var filters []rawpacket.Filter
	for i := range rawpacket.MaxDropActionFilters {
		filters = append(filters, rawpacket.Filter{
			RuleID:    fmt.Sprintf("rule_%d", i),
			BPFFilter: "greater 100",
		})
	}

	// small filters, each with its rate limiter map pointer load, pack the most two-slot instructions in a program
	opts := rawpacket.DefaultProgOpts()
	opts.WithRateLimiter(4, 10)

	progSpecs, err := rawpacket.FiltersToProgramSpecs(1, 2, filters, opts)
	require.NoError(t, err)

	for _, progSpec := range progSpecs {
		assert.LessOrEqual(t, int(progSpec.Instructions.Size()/asm.InstructionSize), opts.MaxProgSize, progSpec.Name)
	}
}

func TestRawPacketDropAction(t *testing.T) {
	t.Run("syn-port-std-pid-ok", func(t *testing.T) {
		filters := []rawpacket.Filter{
			{
				RuleID:    "ok",
				BPFFilter: "tcp dst port 5555 and tcp[tcpflags] == tcp-syn",
				Policy:    rawpacket.PolicyDrop,
				Pid:       123,
			},
		}
		testRawPacketDropAction(t, filters, "test/raw_packet_drop_action", 255, 1, rawpacket.DefaultProgOpts(), true, false)
	})

	t.Run("syn-port-std-pid-ko", func(t *testing.T) {
		filters := []rawpacket.Filter{
			{
				RuleID:    "ko",
				BPFFilter: "tcp dst port 5555 and tcp[tcpflags] == tcp-syn",
				Policy:    rawpacket.PolicyDrop,
				Pid:       999,
			},
		}
		testRawPacketDropAction(t, filters, "test/raw_packet_drop_action", probes.TCActUnspec, 1, rawpacket.DefaultProgOpts(), true, false)
	})

	t.Run("syn-port-std-cgroup-ok", func(t *testing.T) {
		filters := []rawpacket.Filter{
			{
				RuleID:    "ok",
				BPFFilter: "tcp dst port 5555 and tcp[tcpflags] == tcp-syn",
				Policy:    rawpacket.PolicyDrop,
				CGroupPathKey: model.PathKey{
					Inode: 456,
				},
			},
		}
		testRawPacketDropAction(t, filters, "test/raw_packet_drop_action", 255, 1, rawpacket.DefaultProgOpts(), true, false)
	})

	t.Run("syn-port-std-cgroup-ko", func(t *testing.T) {
		filters := []rawpacket.Filter{
			{
				RuleID:    "ko",
				BPFFilter: "tcp dst port 5555 and tcp[tcpflags] == tcp-syn",
				Policy:    rawpacket.PolicyDrop,
				CGroupPathKey: model.PathKey{
					Inode: 999,
				},
			},
		}
		testRawPacketDropAction(t, filters, "test/raw_packet_drop_action", probes.TCActUnspec, 1, rawpacket.DefaultProgOpts(), true, false)
	})

	t.Run("syn-port-std-drop-stats", func(t *testing.T) {
		filters := []rawpacket.Filter{
			{
				RuleID:    "ok",
				BPFFilter: "tcp dst port 5555 and tcp[tcpflags] == tcp-syn",
				Policy:    rawpacket.PolicyDrop,
				Pid:       123,
			},
		}
		testRawPacketDropAction(t, filters, "test/raw_packet_drop_action", 255, 1, rawpacket.DefaultProgOpts(), true, true)
	})
}

// TestRawPacketActionWithInvalidFilter ensures that when a set of filters contains an
// invalid BPF expression alongside a valid one, the invalid filter is skipped while the
// valid filter is still compiled into a program (the number of generated programs is not 0).
func TestRawPacketActionWithInvalidFilter(t *testing.T) {
	filters := []rawpacket.Filter{
		{
			RuleID:    "invalid",
			BPFFilter: "((( invalid bpf syntax",
			Policy:    rawpacket.PolicyDrop,
			CGroupPathKey: model.PathKey{
				Inode: 456,
			},
		},
		{
			RuleID:    "valid",
			BPFFilter: "tcp dst port 5555 and tcp[tcpflags] == tcp-syn",
			Policy:    rawpacket.PolicyDrop,
			CGroupPathKey: model.PathKey{
				Inode: 456,
			},
		},
	}

	// catchCompilerError is false: the invalid filter is expected to fail compilation and
	// be skipped, but the valid filter should still produce a single program (and match).
	testRawPacketDropAction(t, filters, "test/raw_packet_drop_action", 255, 1, rawpacket.DefaultProgOpts(), false, false)
}
