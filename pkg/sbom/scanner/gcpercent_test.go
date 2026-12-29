// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build test

package scanner

import (
	"context"
	"runtime/debug"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"

	"github.com/DataDog/datadog-agent/pkg/sbom"
	"github.com/DataDog/datadog-agent/pkg/sbom/collectors"
)

// setGCPercent sets the GC percent for the test, and restores it after.
func setGCPercent(t *testing.T, percent int) {
	previous := debug.SetGCPercent(percent)
	t.Cleanup(func() { debug.SetGCPercent(previous) })
}

func TestLowerGCPercent(t *testing.T) {
	tests := []struct {
		name   string
		before int
		want   int
	}{
		{name: "default", before: 100, want: 25},
		{name: "higher", before: 400, want: 25},
		{name: "same", before: 25, want: 25},
		{name: "lower", before: 10, want: 10},
		{name: "off", before: -1, want: -1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			setGCPercent(t, tt.before)
			restore := lowerGCPercent(25)
			assert.Equal(t, tt.want, gcPercent())
			restore()
			assert.Equal(t, tt.before, gcPercent())
		})
	}
}

// TestPerformScanGCPercent checks that a scan runs at scanGCPercent, and that
// the GC percent goes back to its value once the scan returns.
func TestPerformScanGCPercent(t *testing.T) {
	setGCPercent(t, 100)
	var during int
	collector := collectors.NewMockCollector()
	collector.On("Scan", mock.Anything, mock.Anything).Run(func(mock.Arguments) {
		during = gcPercent()
	}).Return(sbom.ScanResult{})

	(&Scanner{}).performScan(context.Background(), &scanRequest{id: "id"}, collector)

	assert.Equal(t, scanGCPercent, during)
	assert.Equal(t, 100, gcPercent())
}
