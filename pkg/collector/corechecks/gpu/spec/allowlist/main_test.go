// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package main

import (
	"slices"
	"testing"
)

func TestUpdateAllowlistEntriesAddsClusterMetrics(t *testing.T) {
	entries, err := updateAllowlistEntries(nil)
	if err != nil {
		t.Fatalf("updateAllowlistEntries() returned an error: %v", err)
	}

	prefixes := make([]string, 0, len(entries))
	for _, entry := range entries {
		prefixes = append(prefixes, entry.Prefix)
	}
	for _, want := range []string{
		"gpu.device.total",
		"gpu.scheduling.topology.free",
		"gpu.scheduling.topology.domain.gpus",
		"gpu.scheduling.topology.largest_free_slots",
		"gpu.scheduling.topology.nodes",
	} {
		if !slices.Contains(prefixes, want) {
			t.Errorf("the allowlist misses %s", want)
		}
	}
}
