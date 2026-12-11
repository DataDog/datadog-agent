// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package decoder

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	corrTestPid = uint32(9921)
	us          = uint64(1_000)
	ms          = 1_000 * us
)

// --- L7 tuple fallback ---

func l7Req(tsNs uint64) *L7Record {
	return &L7Record{
		Protocol: ProtocolHTTP1,
		Method:   "GET",
		Host:     "sb2-server:8080",
		Path:     "/echo",
		TsNs:     tsNs,
	}
}

func l7In(c *waypointL7Correlator, tid uint32, tsNs uint64, src string) {
	c.recordInbound(corrTestPid, tid, l7Req(tsNs), src)
}

func l7Out(t *testing.T, c *waypointL7Correlator, tid uint32, tsNs uint64) string {
	t.Helper()
	src, _, ok := c.matchOutbound(corrTestPid, tid, l7Req(tsNs))
	if !ok {
		return ""
	}
	return src
}

func TestWaypointL7TupleFIFOSameTID(t *testing.T) {
	c := newWaypointL7Correlator()
	l7In(c, 10, 0, "A")
	l7In(c, 10, 250*us, "B")

	// outA is closer in time to inB than to inA; FIFO must still pick inA.
	assert.Equal(t, "A", l7Out(t, c, 10, 440*us))
	assert.Equal(t, "B", l7Out(t, c, 10, 490*us))
}

func TestWaypointL7TupleFIFOTwoTIDsInterleaved(t *testing.T) {
	c := newWaypointL7Correlator()
	base := uint64(1_000_000)
	l7In(c, 10, base, "A10")
	l7In(c, 20, base, "A20")
	l7In(c, 10, base+250*us, "B10")
	l7In(c, 20, base+250*us, "B20")

	assert.Equal(t, "A20", l7Out(t, c, 20, base+440*us))
	assert.Equal(t, "A10", l7Out(t, c, 10, base+440*us))
	assert.Equal(t, "B10", l7Out(t, c, 10, base+490*us))
	assert.Equal(t, "B20", l7Out(t, c, 20, base+490*us))
}

func TestWaypointL7TupleIgnoresLaterInbound(t *testing.T) {
	c := newWaypointL7Correlator()
	base := uint64(1_000_000)
	l7In(c, 10, base+100*us, "later")

	// Only a later inbound exists: no match, and the entry stays available.
	assert.Equal(t, "", l7Out(t, c, 10, base))

	// A later same-TID entry must not beat an earlier other-TID entry.
	l7In(c, 20, base+50*us, "earlier-other-tid")
	assert.Equal(t, "earlier-other-tid", l7Out(t, c, 10, base+80*us))

	// The later entry is still there for an outbound that follows it.
	assert.Equal(t, "later", l7Out(t, c, 10, base+200*us))
}

func TestWaypointL7TupleTTL(t *testing.T) {
	c := newWaypointL7Correlator()
	base := uint64(10_000_000_000)
	l7In(c, 10, base, "expired")
	l7In(c, 10, base+waypointCorrTTLNs, "live")

	// At base+TTL+1, the first entry is past the TTL and must be skipped even though it is older.
	assert.Equal(t, "live", l7Out(t, c, 10, base+waypointCorrTTLNs+1))
	assert.Equal(t, "", l7Out(t, c, 10, base+waypointCorrTTLNs+2))
}

// An inbound that never gets its outbound must not shift every later pair by one.
func TestWaypointL7TupleOrphanDoesNotCascade(t *testing.T) {
	c := newWaypointL7Correlator()
	base := uint64(1_000_000_000)
	l7In(c, 10, base, "orphan")

	start := base + 60*ms
	for i := 0; i < 20; i++ {
		in := start + uint64(i)*5*ms
		src := fmt.Sprintf("req-%d", i)
		l7In(c, 10, in, src)
		assert.Equal(t, src, l7Out(t, c, 10, in+400*us), "outbound %d", i)
	}
}

// --- L4 fingerprint ---

var l4Payload = []byte("ping 0\n")

func l4In(c *waypointL4Correlator, tid uint32, tsNs uint64, src string) {
	c.recordInbound(corrTestPid, tid, 8078, tsNs, tunnelKey{}, &TunnelRecord{OriginalSource: src}, l4Payload)
}

func l4Out(t *testing.T, c *waypointL4Correlator, tid uint32, tsNs uint64) string {
	t.Helper()
	e, ok := c.matchOutbound(corrTestPid, tid, 8078, tsNs, l4Payload)
	if !ok {
		return ""
	}
	return e.originalSource
}

func TestWaypointL4FIFOSameTID(t *testing.T) {
	c := newWaypointL4Correlator()
	l4In(c, 10, 0, "A")
	l4In(c, 10, 250*us, "B")

	assert.Equal(t, "A", l4Out(t, c, 10, 440*us))
	assert.Equal(t, "B", l4Out(t, c, 10, 490*us))
	assert.Equal(t, 0, c.count)
}

func TestWaypointL4FIFOTwoTIDsInterleaved(t *testing.T) {
	c := newWaypointL4Correlator()
	base := uint64(1_000_000)
	l4In(c, 10, base, "A10")
	l4In(c, 20, base, "A20")
	l4In(c, 10, base+250*us, "B10")
	l4In(c, 20, base+250*us, "B20")

	assert.Equal(t, "A20", l4Out(t, c, 20, base+440*us))
	assert.Equal(t, "A10", l4Out(t, c, 10, base+440*us))
	assert.Equal(t, "B10", l4Out(t, c, 10, base+490*us))
	assert.Equal(t, "B20", l4Out(t, c, 20, base+490*us))
}

func TestWaypointL4IgnoresLaterInbound(t *testing.T) {
	c := newWaypointL4Correlator()
	base := uint64(1_000_000)
	l4In(c, 10, base+100*us, "later")

	assert.Equal(t, "", l4Out(t, c, 10, base))
	require.Equal(t, 1, c.count)

	l4In(c, 20, base+50*us, "earlier-other-tid")
	assert.Equal(t, "earlier-other-tid", l4Out(t, c, 10, base+80*us))
	assert.Equal(t, "later", l4Out(t, c, 10, base+200*us))
	assert.Equal(t, 0, c.count)
}

func TestWaypointL4OrphanDoesNotCascade(t *testing.T) {
	c := newWaypointL4Correlator()
	base := uint64(1_000_000_000)
	l4In(c, 10, base, "orphan")

	start := base + 60*ms
	for i := 0; i < 20; i++ {
		in := start + uint64(i)*5*ms
		src := fmt.Sprintf("req-%d", i)
		l4In(c, 10, in, src)
		assert.Equal(t, src, l4Out(t, c, 10, in+400*us), "outbound %d", i)
	}
	// The orphan is left for the TTL to prune.
	assert.Equal(t, 1, c.count)
}

func TestWaypointL4TTL(t *testing.T) {
	c := newWaypointL4Correlator()
	base := uint64(10_000_000_000)
	l4In(c, 10, base, "expired")
	l4In(c, 10, base+waypointCorrTTLNs, "live")

	assert.Equal(t, "live", l4Out(t, c, 10, base+waypointCorrTTLNs+1))
	assert.Equal(t, "", l4Out(t, c, 10, base+waypointCorrTTLNs+2))
	assert.Equal(t, 0, c.count)
}
