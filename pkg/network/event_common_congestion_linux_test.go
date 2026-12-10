// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && bpf

package network

import (
	"testing"

	"github.com/stretchr/testify/assert"

	netebpf "github.com/DataDog/datadog-agent/pkg/network/ebpf"
)

func TestFromTCPStatsCongestionContext(t *testing.T) {
	var c ConnectionStats
	c.Type = TCP
	c.FromTCPStats(&netebpf.TCPStats{
		Ca_flavor: uint8(TCPCongestionControlBBR),
		Mss:       1448,
		Cwnd:      10,
		Ssthresh:  2,
	})
	c.FromTCPEventStats(&netebpf.TCPEventStats{
		Segs_out_by_state: [TCPCAStateCount]uint32{0, 90, 0, 0, 8, 2},
		Retrans_by_state:  [TCPCAStateCount]uint32{0, 0, 0, 0, 6, 2},
	})
	assert.Equal(t, TCPCongestionControlBBR, c.TCPCongestionControl)
	assert.EqualValues(t, 1448, c.TCPMSS)
	assert.EqualValues(t, 10, c.TCPCwnd)
	assert.EqualValues(t, 2, c.TCPSsthresh)
	assert.Equal(t, [TCPCAStateCount]uint32{0, 90, 0, 0, 8, 2}, c.Monotonic.TCPSegsOutByState)
	assert.Equal(t, [TCPCAStateCount]uint32{0, 0, 0, 0, 6, 2}, c.Monotonic.TCPRetransByState)

	// An agent with the option off sends zeros: everything stays unknown.
	var off ConnectionStats
	off.Type = TCP
	off.FromTCPStats(&netebpf.TCPStats{})
	off.FromTCPEventStats(&netebpf.TCPEventStats{})
	assert.Equal(t, TCPCongestionControlUnknown, off.TCPCongestionControl)
	assert.Zero(t, off.TCPMSS)
	assert.True(t, off.Monotonic.IsZero())
}
