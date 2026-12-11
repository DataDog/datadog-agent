// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package gds

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func parseFixture(t *testing.T, name string) *Stats {
	t.Helper()
	f, err := os.Open(filepath.Join("testdata", name))
	require.NoError(t, err)
	defer f.Close()
	stats, err := Parse(f)
	require.NoError(t, err)
	return stats
}

func value(t *testing.T, s *Stats, section, key string) uint64 {
	t.Helper()
	v, ok := s.Value(section, key)
	require.Truef(t, ok, "missing %s %s", section, key)
	return v
}

// Captured on a GB200 node, driver 2.30.2, default module parameters.
func TestParseShortFormV230(t *testing.T) {
	s := parseFixture(t, "v2.30-short-idle.txt")

	assert.Equal(t, "1.19.1.25", s.GDSVersion, "trailing space must be trimmed")
	assert.Equal(t, "4.0", s.StatsVersion)
	assert.Equal(t, "2.30.2", s.DriverVersion)
	assert.False(t, s.RWStatsEnabled)
	assertPeerStats(t, s, false)
	require.NotNil(t, s.ShadowBufferMiB)
	require.NotNil(t, s.ActiveProcesses)

	// Short form: Reads/Writes only carry error counters, no Batches line.
	_, hasN := s.Value(SectionReads, "n")
	assert.False(t, hasN)
	assert.Equal(t, uint64(0), value(t, s, SectionReads, "err"))
	assert.Equal(t, uint64(0), value(t, s, SectionWrites, "pg-cache-eio"))
	_, hasBatches := s.Sections[SectionBatches]
	assert.False(t, hasBatches)
	assert.Equal(t, uint64(0), value(t, s, SectionBar1Map, "callbacks"))
	assert.Equal(t, uint64(0), value(t, s, SectionError, "dma-ref"))
	assert.Empty(t, s.GPUs, "no GPU has done GDS IO yet")
}

// Captured on AWS g6 (L4), driver 2.31.5, default module parameters.
func TestParseShortFormV231(t *testing.T) {
	s := parseFixture(t, "v2.31-short-idle.txt")
	assert.Equal(t, "2.31.5", s.DriverVersion)
	assert.False(t, s.RWStatsEnabled)
	assert.Equal(t, uint64(0), value(t, s, SectionSparseReads, "holes"))
}

func TestParseLongFormIdle(t *testing.T) {
	s := parseFixture(t, "v2.31-long-idle.txt")
	assert.True(t, s.RWStatsEnabled)
	assertPeerStats(t, s, true)
	assert.Equal(t, uint64(0), value(t, s, SectionBatches, "n"))
	assert.Equal(t, uint64(0), value(t, s, SectionReads, "n"))
}

// Captured during GDS reads in nvidia-fs mode (AWS g6, linux-nvidia kernel).
func TestParseLongFormActive(t *testing.T) {
	s := parseFixture(t, "v2.31-long-active.txt")

	assert.True(t, s.RWStatsEnabled)
	assertPeerStats(t, s, true)
	require.NotNil(t, s.ShadowBufferMiB)
	assert.Equal(t, uint64(4), *s.ShadowBufferMiB)
	require.NotNil(t, s.ActiveProcesses)
	assert.Equal(t, uint64(1), *s.ActiveProcesses)

	// The two Reads lines are merged.
	assert.Equal(t, uint64(654694), value(t, s, SectionReads, "n"))
	assert.Equal(t, uint64(654692), value(t, s, SectionReads, "ok"))
	assert.Equal(t, uint64(654692), value(t, s, SectionReads, "readMiB"))
	assert.Equal(t, uint64(66655), value(t, s, SectionReads, "Bandwidth(MiB/s)"))
	assert.Equal(t, uint64(42), value(t, s, SectionReads, "Avg-Latency(usec)"))

	assert.Equal(t, uint64(4), value(t, s, SectionWrites, "io_state_err"))
	assert.Equal(t, uint64(654692), value(t, s, SectionSparseReads, "holes"))
	assert.Equal(t, uint64(4), value(t, s, SectionBar1Map, "active"))
	assert.Equal(t, uint64(2), value(t, s, SectionOps, "Read"))

	require.Len(t, s.GPUs, 1)
	gpu := s.GPUs[0]
	assert.Equal(t, "0000:31:00.0", gpu.BusID)
	assert.Equal(t, "b9d836e2-27b9-2749-e00e-794cd8c80451", gpu.UUID)
	assert.Equal(t, uint64(4), gpu.Fields["Registered_MiB"])
	assert.Equal(t, uint64(0), gpu.Fields["Cache_MiB"])
	assert.Equal(t, uint64(4), gpu.Fields["max_pinned_MiB"])
	assert.Equal(t, uint64(100), gpu.Fields["cross_root_port(%)"])
}

func TestParseLongFormErrors(t *testing.T) {
	s := parseFixture(t, "v2.31-long-errors.txt")
	assert.Equal(t, uint64(4), value(t, s, SectionReads, "io_state_err"))
}

func TestParseBatchIOUnderflow(t *testing.T) {
	s := parseFixture(t, "batchio-underflow.txt")
	// The parser reports the raw value; callers decide to drop it.
	assert.Equal(t, uint64(4294967295), value(t, s, SectionOps, "BatchIO"))
	assert.Equal(t, uint64(7), value(t, s, SectionBatches, "Avg-Submit-Latency(usec)"))
	assert.True(t, s.RWStatsEnabled)
	assertPeerStats(t, s, false)
}

func TestParseUnknownContentIsSkipped(t *testing.T) {
	s := parseFixture(t, "unknown-lines.txt")

	assert.Equal(t, "9.9.9", s.GDSVersion)
	assert.Equal(t, uint64(1), value(t, s, "Brand New Section", "alpha"))
	_, hasBeta := s.Value("Brand New Section", "beta")
	assert.False(t, hasBeta, "non-numeric values are skipped")
	assert.Equal(t, uint64(2), value(t, s, SectionReads, "err"))
	assert.Equal(t, uint64(9), value(t, s, SectionReads, "future_key"))

	require.Len(t, s.GPUs, 1, "the GPU line without ' : ' is skipped")
	assert.Equal(t, "aabbccdd-0011-2233-4455-66778899aabb", s.GPUs[0].UUID, "UUID is lowercased")
	_, hasRegistered := s.GPUs[0].Fields["Registered_MiB"]
	assert.False(t, hasRegistered)
	assert.Equal(t, uint64(1), s.GPUs[0].Fields["Cache_MiB"])
}

func TestParseOldSpelling(t *testing.T) {
	s := parseFixture(t, "old-format.txt")
	// No "IO stats:" header: rw stats are inferred from the presence of "n",
	// peer stats from the GPU lines, which have no cross_root_port(%).
	assert.True(t, s.RWStatsEnabled)
	assertPeerStats(t, s, false)

	v, ok := s.Value(SectionReads, "readMiB", "readmb")
	require.True(t, ok)
	assert.Equal(t, uint64(20), v)

	// Colon-separated driver version and "(MB)" shadow buffer of older drivers.
	assert.Equal(t, "2.7.47", s.DriverVersion)
	require.NotNil(t, s.ShadowBufferMiB)
	assert.Equal(t, uint64(3), *s.ShadowBufferMiB)

	require.Len(t, s.GPUs, 2)
	v, ok = s.GPUs[0].Value("Registered_MiB", "Registered_MB", "pinned_MB")
	require.True(t, ok)
	assert.Equal(t, uint64(8), v)
	v, ok = s.GPUs[1].Value("Registered_MiB", "Registered_MB", "pinned_MB")
	require.True(t, ok)
	assert.Equal(t, uint64(5), v)
}

func TestParseInfersPeerStatsWithoutHeader(t *testing.T) {
	s, err := Parse(strings.NewReader("GPU 0000:41:00.0  uuid:aabbccdd-0011-2233-4455-66778899aabb : Registered_MiB=1 cross_root_port(%)=7\n"))
	require.NoError(t, err)
	assertPeerStats(t, s, true)

	s, err = Parse(strings.NewReader("Reads : err=0 io_state_err=0\n"))
	require.NoError(t, err)
	assert.Nil(t, s.PeerStatsEnabled, "no header and no GPU line: unknown")
	assert.False(t, s.RWStatsEnabled)
}

// A header without the "peer IO stats:" part leaves peer stats to the GPU lines.
func TestParseHeaderWithoutPeerPart(t *testing.T) {
	s, err := Parse(strings.NewReader("IO stats: Enabled\nReads : n=1 ok=1 err=0 readMiB=0 io_state_err=0\n" +
		"GPU 0000:41:00.0  uuid:aabbccdd-0011-2233-4455-66778899aabb : Registered_MiB=1 cross_root_port(%)=7\n"))
	require.NoError(t, err)
	assert.True(t, s.RWStatsEnabled)
	assertPeerStats(t, s, true)

	s, err = Parse(strings.NewReader("IO stats: Disabled\n"))
	require.NoError(t, err)
	assert.False(t, s.RWStatsEnabled)
	assert.Nil(t, s.PeerStatsEnabled, "no peer part and no GPU line: unknown")
}

func assertPeerStats(t *testing.T, s *Stats, enabled bool) {
	t.Helper()
	require.NotNil(t, s.PeerStatsEnabled, "peer stats should be known")
	assert.Equal(t, enabled, *s.PeerStatsEnabled)
}

func TestParseEmpty(t *testing.T) {
	s, err := Parse(strings.NewReader(""))
	require.NoError(t, err)
	assert.Empty(t, s.Sections)
	assert.Empty(t, s.GPUs)
	assert.False(t, s.RWStatsEnabled)
}

func FuzzParse(f *testing.F) {
	entries, err := os.ReadDir("testdata")
	if err != nil {
		f.Fatal(err)
	}
	for _, entry := range entries {
		data, err := os.ReadFile(filepath.Join("testdata", entry.Name()))
		if err != nil {
			f.Fatal(err)
		}
		f.Add(data)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		stats, err := Parse(bytes.NewReader(data))
		if err == nil && stats == nil {
			t.Fatal("nil stats without error")
		}
	})
}
