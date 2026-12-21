// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package benchmark

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// testSeries returns a timeseries of a point per minute from the start of window, of values.
func testSeries(window Window, values ...float64) []Point {
	points := make([]Point, len(values))
	for i, value := range values {
		points[i] = Point{Timestamp: window.From.Add(time.Duration(i) * time.Minute), Value: value}
	}
	return points
}

func TestInstanceSpread(t *testing.T) {
	outside := Point{Timestamp: testWindow.To, Value: 1000}
	phases := [][][]Point{
		// 3 instances: means 10, 20 and 40; the point at the end of the window is outside of it
		{
			testSeries(testWindow, 8, 12),
			append(testSeries(testWindow, 20), outside),
			testSeries(testWindow, 40, 40, 40),
		},
		// 4 instances, one without points within the window: means 20, 30 and 60
		{
			testSeries(testSwappedWindow, 30),
			testSeries(testSwappedWindow, 20),
			testSeries(testSwappedWindow, 60),
			{{Timestamp: testSwappedWindow.From.Add(-time.Minute), Value: 1}},
		},
	}

	spread, err := InstanceSpread(phases, []Window{testWindow, testSwappedWindow})
	require.NoError(t, err)
	assert.Equal(t, 3, spread.Instances)
	assert.InDelta(t, 15, spread.Min, 1e-9)    // (10 + 20) / 2
	assert.InDelta(t, 25, spread.Median, 1e-9) // (20 + 30) / 2
	assert.InDelta(t, 50, spread.Max, 1e-9)    // (40 + 60) / 2
}

func TestInstanceSpreadEvenMedian(t *testing.T) {
	spread, err := InstanceSpread([][][]Point{{
		testSeries(testWindow, 4), testSeries(testWindow, 1), testSeries(testWindow, 2), testSeries(testWindow, 10),
	}}, []Window{testWindow})
	require.NoError(t, err)
	assert.Equal(t, Spread{Instances: 4, Min: 1, Median: 3, Max: 10}, spread)
}

func TestInstanceSpreadErrors(t *testing.T) {
	_, err := InstanceSpread(nil, nil)
	assert.Error(t, err)

	_, err = InstanceSpread([][][]Point{{testSeries(testWindow, 1)}}, []Window{testWindow, testSwappedWindow})
	assert.Error(t, err)

	// A phase without data is never taken for a spread of the other phases alone
	_, err = InstanceSpread([][][]Point{{testSeries(testWindow, 1)}, {}}, []Window{testWindow, testSwappedWindow})
	assert.ErrorContains(t, err, "phase 2: no data")
}
