// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package network

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestStatCountersCongestionByState(t *testing.T) {
	prev := StatCounters{
		TCPSegsOutByState: [TCPCAStateCount]uint32{0, 100, 5, 0, 1, 0},
		TCPRetransByState: [TCPCAStateCount]uint32{0, 1, 0, 0, 2, 0},
	}
	cur := StatCounters{
		TCPSegsOutByState: [TCPCAStateCount]uint32{0, 150, 5, 0, 31, 4},
		TCPRetransByState: [TCPCAStateCount]uint32{0, 1, 0, 0, 7, 3},
	}

	delta, underflow := cur.Sub(prev)
	require.False(t, underflow)
	assert.Equal(t, [TCPCAStateCount]uint32{0, 50, 0, 0, 30, 4}, delta.TCPSegsOutByState)
	assert.Equal(t, [TCPCAStateCount]uint32{0, 0, 0, 0, 5, 3}, delta.TCPRetransByState)

	// A counter that goes backwards is an underflow, like the other monotonic counters.
	_, underflow = prev.Sub(cur)
	assert.True(t, underflow)

	sum := prev.Add(delta)
	assert.Equal(t, cur.TCPSegsOutByState, sum.TCPSegsOutByState)
	assert.Equal(t, cur.TCPRetransByState, sum.TCPRetransByState)
	assert.Equal(t, cur.TCPSegsOutByState, prev.Max(cur).TCPSegsOutByState)
}

// Zero must mean unknown: counters from an agent with the option off stay zero through Sub.
func TestStatCountersCongestionUnsetStaysZero(t *testing.T) {
	delta, underflow := StatCounters{SentBytes: 10}.Sub(StatCounters{SentBytes: 4})
	require.False(t, underflow)
	assert.Equal(t, [TCPCAStateCount]uint32{}, delta.TCPSegsOutByState)
	assert.Equal(t, [TCPCAStateCount]uint32{}, delta.TCPRetransByState)
}
