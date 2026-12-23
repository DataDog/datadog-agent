// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux && !(pcap && cgo)

// Package rawpacket holds raw_packet related files
package rawpacket

import (
	"errors"

	"github.com/cilium/ebpf"
	"github.com/cilium/ebpf/asm"
)

// ProgOpts defines options
type ProgOpts struct {
	// MaxTailCalls maximun number of tail calls generated
	MaxTailCalls int
	// number of instructions
	MaxProgSize int
	// Number of nop instruction inserted in each program
	NopInstLen int
}

// DefaultProgOpts default options
func DefaultProgOpts() ProgOpts {
	return ProgOpts{}
}

// WithProgPrefix sets the prefix for the program name
func (opts *ProgOpts) WithProgPrefix(_ string) *ProgOpts {
	return opts
}

// WithGetCurrentCgroupID sets if the program should use the get_current_cgroup_id function
func (opts *ProgOpts) WithGetCurrentCgroupID(_ bool) *ProgOpts {
	return opts
}

// WithDropStatsMapFd sets the map fd used to count dropped packets per filter index.
func (opts *ProgOpts) WithDropStatsMapFd(_ int) *ProgOpts {
	return opts
}

// WithRateLimiter limits the packets each rule sends per second, using one slot of the rate limiter map per rule.
func (opts *ProgOpts) WithRateLimiter(_ int, _ int) *ProgOpts {
	return opts
}

// FilterToInsts compile a bpf filter expression
func FilterToInsts(_ int, _ Filter, _ ProgOpts) (asm.Instructions, error) {
	return asm.Instructions{}, errors.New("not supported")
}

// FiltersToProgramSpecs returns list of program spec from raw packet filters definitions
func FiltersToProgramSpecs(_, _ int, _ []Filter, _ ProgOpts) ([]*ebpf.ProgramSpec, error) {
	return nil, errors.New("not supported")
}

// DropActionsToProgramSpecs returns list of program spec from raw packet filters definitions
func DropActionsToProgramSpecs(_, _ int, _ []Filter, _ ProgOpts) ([]*ebpf.ProgramSpec, error) {
	return nil, errors.New("not supported")
}
