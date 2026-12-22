// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package main

import "testing"

func TestMetadataMetricType(t *testing.T) {
	tests := map[string]struct {
		input string
		want  string
	}{
		"gauge":           {input: "gauge", want: "gauge"},
		"rate":            {input: "rate", want: "gauge"},
		"count":           {input: "count", want: "count"},
		"monotonic count": {input: "monotonic_count", want: "count"},
		"counter":         {input: "counter", want: "rate"},
		"histogram":       {input: "histogram", want: "rate"},
		"historate":       {input: "historate", want: "rate"},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			got, err := metadataMetricType(test.input)
			if err != nil {
				t.Fatalf("metadataMetricType(%q) returned an error: %v", test.input, err)
			}
			if got != test.want {
				t.Errorf("metadataMetricType(%q) = %q, want %q", test.input, got, test.want)
			}
		})
	}
}

func TestMetadataMetricTypeRejectsUnknownType(t *testing.T) {
	_, err := metadataMetricType("distribution")
	if err == nil {
		t.Fatal("metadataMetricType() returned nil error, want error")
	}
}

func TestUpdateMetadataEntriesAddsClusterMetricsWithoutInterval(t *testing.T) {
	entries, err := updateMetadataEntries(map[string]metadataEntry{}, config{defaultInterval: 16})
	if err != nil {
		t.Fatalf("updateMetadataEntries() returned an error: %v", err)
	}

	cluster, found := entries["gpu.scheduling.topology.free"]
	if !found {
		t.Fatal("the cluster metric gpu.scheduling.topology.free is missing")
	}
	if cluster.Interval != "" {
		t.Errorf("cluster metric interval = %q, want empty", cluster.Interval)
	}
	if cluster.UnitName != "item" || cluster.MetricType != "gauge" || cluster.Integration != "gpu" {
		t.Errorf("cluster metric entry = %+v, want an item gauge of the gpu integration", cluster)
	}

	device, found := entries["gpu.device.total"]
	if !found {
		t.Fatal("the device metric gpu.device.total is missing")
	}
	if device.Interval != "16" {
		t.Errorf("device metric interval = %q, want 16", device.Interval)
	}
}
