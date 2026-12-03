// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

// Package gds parses the statistics file of the NVIDIA GPUDirect Storage
// kernel driver (nvidia-fs), /proc/driver/nvidia-fs/stats.
//
// The format is produced by nvfs_stats_show in the driver source
// (github.com/NVIDIA/gds-nvidia-fs, src/nvfs-stat.c). It is plain text made of
// a few "Key: value" header lines, "Section : key=value ..." lines and one
// "GPU <bdf>  uuid:<uuid> : key=value ..." line per GPU that has done GDS IO.
// The parser is lenient: unknown lines and keys are kept or skipped, never an
// error, because the layout varies across driver versions.
package gds

import (
	"bufio"
	"io"
	"strconv"
	"strings"
)

// Section names as printed by the driver.
const (
	SectionBatches     = "Batches"
	SectionReads       = "Reads"
	SectionSparseReads = "Sparse Reads"
	SectionWrites      = "Writes"
	SectionMmap        = "Mmap"
	SectionBar1Map     = "Bar1-map"
	SectionError       = "Error"
	SectionOps         = "Ops"
)

// Stats is the parsed content of the nvidia-fs stats file.
type Stats struct {
	// GDSVersion is the "GDS Version" header, e.g. "1.20.0.109".
	GDSVersion string
	// StatsVersion is the "NVFS statistics(ver: X)" header, e.g. "4.0".
	StatsVersion string
	// DriverVersion is the "NVFS Driver(version: X)" header, e.g. "2.31.5".
	// Older drivers print it colon-separated ("2:7:47"); it is normalized to dots.
	DriverVersion string

	// RWStatsEnabled reports whether the driver counts read/write/batch IO
	// (module parameter rw_stats_enabled). When it is off, the Reads/Writes
	// lines only carry error counters and the Batches line is absent.
	RWStatsEnabled bool
	// PeerStatsEnabled reports whether the driver tracks peer traffic
	// (module parameter peer_stats_enabled), which adds cross_root_port(%) to
	// the per-GPU lines.
	PeerStatsEnabled bool
	// IOStatsHeaderFound is true when the "IO stats: ..., peer IO stats: ..."
	// header was present. Without it, both settings are inferred from the data.
	IOStatsHeaderFound bool
	// PeerStatsKnown is false when PeerStatsEnabled cannot be determined: no
	// "IO stats" header and no GPU line to infer it from.
	PeerStatsKnown bool

	// ShadowBufferMiB is "Active Shadow-Buffer (MiB)" ("(MB)" on older drivers).
	ShadowBufferMiB uint64
	// HasShadowBuffer is true when ShadowBufferMiB was present.
	HasShadowBuffer bool
	// ActiveProcesses is "Active Process".
	ActiveProcesses uint64
	// HasActiveProcesses is true when ActiveProcesses was present.
	HasActiveProcesses bool

	// Sections maps a section name (see the Section* constants) to its
	// key=value counters. Sections printed on two lines (Reads and Writes when
	// rw_stats_enabled is on) are merged.
	Sections map[string]map[string]uint64

	// GPUs holds one entry per "GPU ..." line, in file order.
	GPUs []GPU
}

// GPU is one per-GPU line of the stats file.
type GPU struct {
	// BusID is the PCI address, e.g. "0000:31:00.0".
	BusID string
	// UUID is the GPU UUID as printed by the driver: lowercase and without the
	// "GPU-" prefix NVML uses.
	UUID string
	// Fields holds the key=value counters, e.g. "Registered_MiB" or
	// "cross_root_port(%)".
	Fields map[string]uint64
}

// Value returns a section counter and whether it was present.
func (s *Stats) Value(section, key string) (uint64, bool) {
	fields, ok := s.Sections[section]
	if !ok {
		return 0, false
	}
	v, ok := fields[key]
	return v, ok
}

// FirstValue returns the first present key of a section, to accept spelling
// variants across driver versions.
func (s *Stats) FirstValue(section string, keys ...string) (uint64, bool) {
	for _, key := range keys {
		if v, ok := s.Value(section, key); ok {
			return v, true
		}
	}
	return 0, false
}

// FirstField returns the first present key of a GPU line.
func (g *GPU) FirstField(keys ...string) (uint64, bool) {
	for _, key := range keys {
		if v, ok := g.Fields[key]; ok {
			return v, true
		}
	}
	return 0, false
}

// Parse reads an nvidia-fs stats file. It only returns an error when reading
// fails; malformed or unknown content is skipped.
func Parse(r io.Reader) (*Stats, error) {
	stats := &Stats{Sections: make(map[string]map[string]uint64)}

	scanner := bufio.NewScanner(r)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		parseLine(stats, line)
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}

	if stats.IOStatsHeaderFound {
		stats.PeerStatsKnown = true
	} else {
		// Older or unknown layouts: the request count is only printed when
		// read/write stats are enabled, and cross_root_port(%) only when peer
		// stats are, which a GPU line tells.
		_, stats.RWStatsEnabled = stats.Value(SectionReads, "n")
		for i := range stats.GPUs {
			stats.PeerStatsKnown = true
			if _, ok := stats.GPUs[i].Fields["cross_root_port(%)"]; ok {
				stats.PeerStatsEnabled = true
			}
		}
	}
	return stats, nil
}

func parseLine(stats *Stats, line string) {
	if strings.HasPrefix(line, "GPU ") {
		if gpu, ok := parseGPULine(line); ok {
			stats.GPUs = append(stats.GPUs, gpu)
		}
		return
	}

	switch {
	case strings.HasPrefix(line, "GDS Version:"):
		stats.GDSVersion = strings.TrimSpace(strings.TrimPrefix(line, "GDS Version:"))
		return
	case strings.HasPrefix(line, "NVFS statistics(ver:"):
		stats.StatsVersion = parenthesizedValue(line, "NVFS statistics(ver:")
		return
	case strings.HasPrefix(line, "NVFS Driver(version:"):
		stats.DriverVersion = strings.ReplaceAll(parenthesizedValue(line, "NVFS Driver(version:"), ":", ".")
		return
	case strings.HasPrefix(line, "IO stats:"):
		parseIOStatsHeader(stats, line)
		return
	}

	name, rest, found := strings.Cut(line, ":")
	if !found {
		return
	}
	name = strings.TrimSpace(name)
	rest = strings.TrimSpace(rest)

	if !strings.Contains(rest, "=") {
		// "Key: value" header line.
		switch name {
		case "Active Shadow-Buffer (MiB)", "Active Shadow-Buffer (MB)":
			if v, err := strconv.ParseUint(rest, 10, 64); err == nil {
				stats.ShadowBufferMiB, stats.HasShadowBuffer = v, true
			}
		case "Active Process":
			if v, err := strconv.ParseUint(rest, 10, 64); err == nil {
				stats.ActiveProcesses, stats.HasActiveProcesses = v, true
			}
		}
		return
	}

	fields := stats.Sections[name]
	if fields == nil {
		fields = make(map[string]uint64)
		stats.Sections[name] = fields
	}
	parseKeyValues(fields, rest)
}

// parseGPULine parses
// "GPU 0000:31:00.0  uuid:b9d836e2-... : Registered_MiB=4 Cache_MiB=0 max_pinned_MiB=4 cross_root_port(%)=100".
func parseGPULine(line string) (GPU, bool) {
	head, rest, found := strings.Cut(line, " : ")
	if !found {
		return GPU{}, false
	}
	gpu := GPU{Fields: make(map[string]uint64)}
	for _, token := range strings.Fields(strings.TrimPrefix(head, "GPU ")) {
		if uuid, ok := strings.CutPrefix(token, "uuid:"); ok {
			gpu.UUID = strings.ToLower(uuid)
		} else if gpu.BusID == "" {
			gpu.BusID = strings.ToLower(token)
		}
	}
	if gpu.UUID == "" {
		return GPU{}, false
	}
	parseKeyValues(gpu.Fields, rest)
	return gpu, true
}

func parseKeyValues(into map[string]uint64, s string) {
	for _, token := range strings.Fields(s) {
		key, value, found := strings.Cut(token, "=")
		if !found || key == "" {
			continue
		}
		v, err := strconv.ParseUint(value, 10, 64)
		if err != nil {
			continue
		}
		into[key] = v
	}
}

// parseIOStatsHeader parses "IO stats: Enabled, peer IO stats: Disabled".
func parseIOStatsHeader(stats *Stats, line string) {
	stats.IOStatsHeaderFound = true
	rw, peer, _ := strings.Cut(strings.TrimPrefix(line, "IO stats:"), ",")
	stats.RWStatsEnabled = strings.EqualFold(strings.TrimSpace(rw), "Enabled")
	if _, value, found := strings.Cut(peer, ":"); found {
		stats.PeerStatsEnabled = strings.EqualFold(strings.TrimSpace(value), "Enabled")
	}
}

// parenthesizedValue returns "4.0" for "NVFS statistics(ver: 4.0)".
func parenthesizedValue(line, prefix string) string {
	value := strings.TrimPrefix(line, prefix)
	value, _, _ = strings.Cut(value, ")")
	return strings.TrimSpace(value)
}
