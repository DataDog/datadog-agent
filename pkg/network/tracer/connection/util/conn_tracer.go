// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux && bpf

// Package util contains common helpers used for kernel network tracing
package util

import (
	"math"
	"os"

	manager "github.com/DataDog/ebpf-manager"
	cebpf "github.com/cilium/ebpf"

	"github.com/DataDog/datadog-agent/pkg/network"
	netebpf "github.com/DataDog/datadog-agent/pkg/network/ebpf"
	"github.com/DataDog/datadog-agent/pkg/network/ebpf/probes"
	"github.com/DataDog/datadog-agent/pkg/process/util"
)

// toPowerOf2 converts a number to its nearest power of 2
func toPowerOf2(x int) int {
	log2 := math.Log2(float64(x))
	return int(math.Pow(2, math.Round(log2)))
}

// ComputeDefaultClosedConnRingBufferSize is the default buffer size of the ring buffer for closed connection events.
// Must be a power of 2 and a multiple of the page size
func ComputeDefaultClosedConnRingBufferSize() int {
	numCPUs, err := cebpf.PossibleCPU()
	if err != nil {
		numCPUs = 1
	}
	return 8 * toPowerOf2(numCPUs) * os.Getpagesize()
}

// ComputeDefaultClosedConnPerfBufferSize is the default buffer size of the perf buffer for closed connection events.
// Must be a multiple of the page size
func ComputeDefaultClosedConnPerfBufferSize() int {
	return 8 * os.Getpagesize()
}

// AddBoolConst modifies the options to include a constant editor for a boolean value
func AddBoolConst(options *manager.Options, name string, flag bool) {
	val := uint64(1)
	if !flag {
		val = uint64(0)
	}

	options.ConstantEditors = append(options.ConstantEditors,
		manager.ConstantEditor{
			Name:  name,
			Value: val,
		},
	)
}

// ConnTupleToEBPFTuple converts a ConnectionTuple to an eBPF ConnTuple
func ConnTupleToEBPFTuple(c *network.ConnectionTuple, tup *netebpf.ConnTuple) {
	tup.Sport = c.SPort
	tup.Dport = c.DPort
	tup.Netns = c.NetNS
	tup.Pid = c.Pid
	if c.Family == network.AFINET {
		tup.SetFamily(netebpf.IPv4)
	} else {
		tup.SetFamily(netebpf.IPv6)
	}
	if c.Type == network.TCP {
		tup.SetType(netebpf.TCP)
	} else {
		tup.SetType(netebpf.UDP)
	}
	if c.Source.IsValid() {
		tup.Saddr_l, tup.Saddr_h = util.ToLowHigh(c.Source)
	}
	if c.Dest.IsValid() {
		tup.Daddr_l, tup.Daddr_h = util.ToLowHigh(c.Dest)
	}
}

// SharesConntrackNATMap says whether the map editors replace the tracer's placeholder with the eBPF conntracker's map
// of NAT'd connections, single or per-NUMA-node, in which case the net_dev_queue probe isn't needed
func SharesConntrackNATMap(editors map[string]*cebpf.Map) bool {
	return editors[probes.ConntrackMap] != nil || editors[probes.ConntrackNUMAMap] != nil
}
