// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package sizeguard

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	mib3 = 3 << 20
	mib6 = 6 << 20
)

func TestParseLimitHeader(t *testing.T) {
	for _, tc := range []struct {
		value string
		want  Limits
		ok    bool
	}{
		{"uncompressed=3145728, compressed=3200000, mode=enforce", Limits{mib3, 3200000, IntakeModeEnforce}, true},
		{"uncompressed=3145728,compressed=3200000,mode=report", Limits{mib3, 3200000, IntakeModeReport}, true},
		{"UNCOMPRESSED=3145728, Mode=Enforce", Limits{mib3, 0, IntakeModeEnforce}, true},
		{"uncompressed=3145728", Limits{mib3, 0, IntakeModeReport}, true},
		{"uncompressed=3145728, mode=dry-run", Limits{mib3, 0, IntakeModeReport}, true},
		{"uncompressed=3145728, future=1, mode=enforce", Limits{mib3, 0, IntakeModeEnforce}, true},
		{"uncompressed=3145728, ", Limits{mib3, 0, IntakeModeReport}, true},
		{"", Limits{}, false},
		{"compressed=3200000, mode=enforce", Limits{}, false},
		{"uncompressed=abc, mode=enforce", Limits{}, false},
		{"uncompressed=-1, mode=enforce", Limits{}, false},
		{"uncompressed=1000, mode=enforce", Limits{}, false},
		{"uncompressed=3145728, compressed=10, mode=enforce", Limits{}, false},
		{"uncompressed=3145728, uncompressed=6291456", Limits{}, false},
		{"uncompressed=3145728, mode=report, mode=enforce", Limits{}, false},
		{"uncompressed 3145728", Limits{}, false},
	} {
		t.Run(tc.value, func(t *testing.T) {
			got, ok := ParseLimitHeader(tc.value)
			assert.Equal(t, tc.ok, ok)
			if tc.ok {
				assert.Equal(t, tc.want, got)
			}
		})
	}
}

func header(value string) http.Header {
	h := http.Header{}
	if value != "" {
		h.Set(LimitHeader, value)
	}
	return h
}

func TestStore(t *testing.T) {
	s := NewStore(ModeReshape)
	assert.Equal(t, Effective{}, s.Effective(), "nothing advertised yet")

	assert.False(t, s.Observe("a", header("")), "a response without the header changes nothing")
	assert.False(t, s.Observe("a", header("uncompressed=10")), "an invalid header changes nothing")
	assert.Equal(t, Effective{}, s.Effective())

	assert.True(t, s.Observe("a", header("uncompressed=6291456, mode=report")))
	assert.Equal(t, Effective{Advertised: true, Mode: ModeReport, Target: mib6}, s.Effective())

	assert.True(t, s.Observe("b", header("uncompressed=3145728, compressed=3200000, mode=report")))
	assert.Equal(t, Effective{Advertised: true, Mode: ModeReport, Target: mib3, Compressed: 3200000}, s.Effective(),
		"report mode reports against the lowest limit")

	assert.True(t, s.Observe("a", header("uncompressed=6291456, mode=enforce")))
	assert.Equal(t, Effective{Advertised: true, Mode: ModeReshape, Target: mib6}, s.Effective(),
		"a destination in report mode doesn't lower the enforced target")

	assert.True(t, s.Observe("b", header("uncompressed=3145728, compressed=3200000, mode=enforce")))
	assert.Equal(t, Effective{Advertised: true, Mode: ModeReshape, Target: mib3, Compressed: 3200000}, s.Effective())

	s.Observe("b", header(""))
	assert.Equal(t, mib3, s.Effective().Target, "a response without the header keeps the last limit")

	s.Observe("a", header("uncompressed=6291456, mode=report"))
	s.Observe("b", header("uncompressed=3145728, mode=report"))
	assert.Equal(t, ModeReport, s.Effective().Mode, "switching every destination back to report stops enforcement")
}

func TestStoreAgentMode(t *testing.T) {
	t.Run("report", func(t *testing.T) {
		s := NewStore(ModeReport)
		s.Observe("a", header("uncompressed=3145728, mode=enforce"))
		assert.Equal(t, Effective{Advertised: true, Mode: ModeReport, Target: mib3}, s.Effective(),
			"the Agent only reports, whatever the destinations advertise")
		assert.False(t, s.ShouldResend(0, 0))
	})
	t.Run("drop_only", func(t *testing.T) {
		s := NewStore(ModeDropOnly)
		s.Observe("a", header("uncompressed=3145728, mode=enforce"))
		assert.Equal(t, Effective{Advertised: true, Mode: ModeDropOnly, Target: mib3}, s.Effective())
		assert.False(t, s.ShouldResend(0, 0), "a new payload would be dropped again: it isn't shaped")
	})
	t.Run("unknown", func(t *testing.T) {
		s := NewStore("enforce")
		s.Observe("a", header("uncompressed=3145728, mode=enforce"))
		assert.Equal(t, ModeReport, s.Effective().Mode, "an unknown mode only reports")
	})
}

func TestShouldResend(t *testing.T) {
	s := NewStore(ModeReshape)
	assert.False(t, s.ShouldResend(0, 0), "no limit advertised")

	s.Observe("a", header("uncompressed=6291456, mode=report"))
	assert.False(t, s.ShouldResend(0, 0), "report mode never resends")

	s.Observe("a", header("uncompressed=6291456, mode=enforce"))
	assert.True(t, s.ShouldResend(0, 0), "an unshaped payload is resent once a limit is enforced")
	assert.False(t, s.ShouldResend(mib6, 0), "the payload was already shaped to this limit")
	assert.True(t, s.ShouldResend(8<<20, 0), "the limit is now lower than the one the payload was shaped to")

	s.Observe("a", header("uncompressed=6291456, compressed=2097152, mode=enforce"))
	assert.True(t, s.ShouldResend(mib6, 0), "a compressed limit is now advertised")
	assert.True(t, s.ShouldResend(mib6, 4<<20), "the compressed limit is now lower than the one the payload was shaped to")
	assert.False(t, s.ShouldResend(mib6, 2<<20), "the payload was already shaped to both limits")
}

func TestObserveHeaderOnSeveralLines(t *testing.T) {
	s := NewStore(ModeReshape)
	h := http.Header{}
	h.Add(LimitHeader, "uncompressed=3145728")
	h.Add(LimitHeader, "mode=enforce")
	require.True(t, s.Observe("a", h))
	assert.Equal(t, Effective{Advertised: true, Mode: ModeReshape, Target: mib3}, s.Effective())

	h = http.Header{}
	h.Add(LimitHeader, "uncompressed=3145728")
	h.Add(LimitHeader, "uncompressed=6291456")
	assert.False(t, s.Observe("b", h), "a limit repeated on another line is invalid")
}
