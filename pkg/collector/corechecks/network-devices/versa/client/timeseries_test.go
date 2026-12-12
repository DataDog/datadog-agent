// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

//go:build test

package client

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/network-devices/versa/client/fixtures"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestTimeseriesLayoutsMatchTableData pins the contract that makes the flatten approach
// work: for an endpoint that supports timeseries, the tableData drill key must split into
// drillKeyParts parts (or drillKeyFields when that is zero), and the parser's expected row
// width must be the drill key plus drillKeyFields name parts plus one column per
// requested metric.
func TestTimeseriesLayoutsMatchTableData(t *testing.T) {
	tests := []struct {
		name        string
		fixture     string
		layout      *timeseriesLayout
		metricCount int
		parserWidth int
	}{
		{name: "sla", fixture: fixtures.GetSLAMetrics, layout: slaTimeseriesLayout, metricCount: 6, parserWidth: 12},
		{name: "path qos", fixture: fixtures.GetPathQoSMetrics, layout: pathQoSTimeseriesLayout, metricCount: 16, parserWidth: 19},
		{name: "circuit qos", fixture: fixtures.GetCircuitQoSMetrics, layout: circuitQoSTimeseriesLayout, metricCount: 16, parserWidth: 19},
		{name: "interface", fixture: fixtures.GetAnalyticsInterfaceMetrics, layout: interfaceTimeseriesLayout, metricCount: 8, parserWidth: 12},
		{name: "link usage", fixture: fixtures.GetLinkUsageMetrics, layout: linkUsageTimeseriesLayout, metricCount: 4, parserWidth: 13},
		{name: "dia", fixture: fixtures.GetDIAMetrics, layout: diaTimeseriesLayout, metricCount: 4, parserWidth: 8},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var resp AnalyticsMetricsResponse
			require.NoError(t, json.Unmarshal([]byte(tt.fixture), &resp))
			require.NotEmpty(t, resp.AaData)

			drillKey, ok := resp.AaData[0][0].(string)
			require.True(t, ok, "column zero must be the drill key")
			keyParts := tt.layout.drillKeyFields
			if tt.layout.drillKeyParts > 0 {
				keyParts = tt.layout.drillKeyParts
			}
			assert.Len(t, strings.Split(drillKey, ","), keyParts)

			assert.Equal(t, tt.parserWidth, len(resp.AaData[0]), "tableData row width")
			assert.Equal(t, tt.parserWidth, 1+tt.layout.drillKeyFields+tt.metricCount,
				"flattened row width must match what the parser expects")
		})
	}
}

func series(name, metric string, points ...[]interface{}) AnalyticsTimeseries {
	return AnalyticsTimeseries{Name: name, Metric: metric, Data: points}
}

func point(ts int64, value interface{}) []interface{} {
	return []interface{}{float64(ts), value}
}

func TestFlattenTimeseries(t *testing.T) {
	const name = "branch-1,hub-1,INET-1,INET-1,fc_nc"
	rows, counts := flattenTimeseries([]AnalyticsTimeseries{
		// Deliberately newest first, to show the output does not depend on input order.
		series(name, "delay", point(1700001800000, 97.0), point(1700000900000, 101.0), point(1700000000000, 99.0)),
		series(name, "fwdLossRatio", point(1700000000000, 0.0), point(1700000900000, 0.5), point(1700001800000, 0.0)),
	}, []string{"delay", "fwdLossRatio"}, 5)

	// Three buckets in, two out: the newest is held back as still filling.
	require.Equal(t, 1, counts.total())
	require.Len(t, rows, 2)

	assert.Equal(t, int64(1700000000000), rows[0].timestamp)
	assert.Equal(t, []interface{}{
		name, "branch-1", "hub-1", "INET-1", "INET-1", "fc_nc",
		float64(99), float64(0),
	}, rows[0].row)

	assert.Equal(t, int64(1700000900000), rows[1].timestamp)
	assert.Equal(t, []interface{}{
		name, "branch-1", "hub-1", "INET-1", "INET-1", "fc_nc",
		float64(101), float64(0.5),
	}, rows[1].row)
}

func TestFlattenTimeseriesHoldsBackTheNewestBucket(t *testing.T) {
	rows, counts := flattenTimeseries([]AnalyticsTimeseries{
		series("branch-1,hub-1", "delay", point(1700000000000, 99.0), point(1700000900000, 98.0)),
		series("branch-2,hub-1", "delay", point(1700000000000, 50.0), point(1700000900000, 51.0)),
	}, []string{"delay"}, 2)

	// Both entities reported into the filling bucket, so both have one held back.
	require.Equal(t, 2, counts.total())
	require.Len(t, rows, 2)
	assert.Equal(t, "branch-1,hub-1", rows[0].row[0])
	assert.Equal(t, int64(1700000000000), rows[0].timestamp)
	assert.Equal(t, "branch-2,hub-1", rows[1].row[0])
	assert.Equal(t, int64(1700000000000), rows[1].timestamp)
}

// An entity that stops reporting keeps its last bucket as its own newest on every later
// collection. Holding that bucket back per entity would discard it until it left the
// lookback window, so the holdback is by bucket time: only the bucket Versa is still
// filling is held, and the stalled entity's final bucket is published.
func TestFlattenTimeseriesPublishesTheFinalBucketOfAStalledEntity(t *testing.T) {
	rows, counts := flattenTimeseries([]AnalyticsTimeseries{
		series("branch-1,hub-1", "delay",
			point(1700000000000, 99.0), point(1700000900000, 98.0), point(1700001800000, 97.0)),
		// Stopped reporting two buckets ago.
		series("branch-2,hub-1", "delay", point(1700000000000, 50.0)),
	}, []string{"delay"}, 2)

	// Only branch-1's bucket at the newest time is held back.
	require.Equal(t, 1, counts.total())
	require.Len(t, rows, 3)
	assert.Equal(t, "branch-1,hub-1", rows[0].row[0])
	assert.Equal(t, int64(1700000000000), rows[0].timestamp)
	assert.Equal(t, "branch-1,hub-1", rows[1].row[0])
	assert.Equal(t, int64(1700000900000), rows[1].timestamp)
	assert.Equal(t, "branch-2,hub-1", rows[2].row[0])
	assert.Equal(t, int64(1700000000000), rows[2].timestamp)
}

func TestFlattenTimeseriesDropsIncompleteBuckets(t *testing.T) {
	rows, counts := flattenTimeseries([]AnalyticsTimeseries{
		series("branch-1,hub-1", "delay",
			point(1700000000000, 99.0), point(1700000900000, 101.0), point(1700001800000, 97.0)),
		series("branch-1,hub-1", "fwdLossRatio",
			// Versa reports null for a bucket the entity did not report in. Emitting a row
			// for it would shift the remaining columns, so the bucket is dropped.
			point(1700000000000, 0.0), point(1700000900000, nil), point(1700001800000, 0.0)),
	}, []string{"delay", "fwdLossRatio"}, 2)

	// The incomplete middle bucket plus the newest one held back.
	require.Equal(t, 2, counts.total())
	require.Len(t, rows, 1)
	assert.Equal(t, int64(1700000000000), rows[0].timestamp)
}

func TestFlattenTimeseriesIgnoresUnrequestedMetrics(t *testing.T) {
	rows, counts := flattenTimeseries([]AnalyticsTimeseries{
		series("branch-1,hub-1", "delay", point(1700000000000, 99.0), point(1700000900000, 98.0)),
		series("branch-1,hub-1", "somethingElse", point(1700000000000, 7.0), point(1700000900000, 7.0)),
	}, []string{"delay"}, 2)

	require.Equal(t, 1, counts.total())
	require.Len(t, rows, 1)
	assert.Equal(t, []interface{}{"branch-1,hub-1", "branch-1", "hub-1", float64(99)}, rows[0].row)
}

func TestFlattenTimeseriesDropsUnsplittableNames(t *testing.T) {
	// The layout says three fields but the drill key only splits into two, so there is no
	// way to tell which value belongs in which column.
	rows, counts := flattenTimeseries([]AnalyticsTimeseries{
		series("branch-1,hub-1", "delay", point(1700000000000, 99.0), point(1700000900000, 98.0)),
	}, []string{"delay"}, 3)

	assert.Empty(t, rows)
	assert.Equal(t, 2, counts.total())
}

func TestFlattenTimeseriesRepeatedSeriesDoesNotDoubleCount(t *testing.T) {
	rows, counts := flattenTimeseries([]AnalyticsTimeseries{
		series("branch-1,hub-1", "delay", point(1700000000000, 99.0), point(1700000900000, 98.0)),
		series("branch-1,hub-1", "delay", point(1700000000000, 42.0)),
	}, []string{"delay"}, 2)

	require.Equal(t, 1, counts.total())
	require.Len(t, rows, 1)
	// The later series wins rather than widening the row or emitting it twice.
	assert.Equal(t, float64(42), rows[0].row[3])
}

// TestFlattenTimeseriesRealShape runs a response shaped like a real Director reply (many
// paths, sixteen buckets, all six SLA metrics, one null) through flatten and the SLA
// parser, pinning row count, row width and the holdback.
func TestFlattenTimeseriesRealShape(t *testing.T) {
	var resp AnalyticsTimeseriesResponse
	require.NoError(t, json.Unmarshal([]byte(fixtures.GetSLAMetricsTimeseriesRealShape), &resp))
	metrics := []string{"delay", "fwdDelayVar", "revDelayVar", "fwdLossRatio", "revLossRatio", "pduLossRatio"}
	require.Len(t, resp.Data, 6*len(metrics))

	rows, counts := flattenTimeseries(resp.Data, metrics, slaTimeseriesLayout.drillKeyFields)

	// Six newest buckets held back (one per path) plus the bucket with the null.
	assert.Equal(t, 7, counts.total())
	require.Len(t, rows, 6*16-7)

	const newest = int64(1793966400000 + 15*900000)
	perPath := map[string]int{}
	for _, r := range rows {
		assert.Len(t, r.row, 12, "row width must match parseSLAMetrics")
		assert.NotEqual(t, newest, r.timestamp, "the still filling bucket must be held back")
		perPath[r.row[0].(string)]++
	}
	require.Len(t, perPath, 6)
	for name, n := range perPath {
		if name == "site-002,hub-002,circuit-a,circuit-b,fc_be" {
			assert.Equal(t, 14, n, name)
		} else {
			assert.Equal(t, 15, n, name)
		}
	}

	data := make([][]interface{}, len(rows))
	for i, r := range rows {
		data[i] = r.row
	}
	parsed, err := parseSLAMetrics(data)
	require.NoError(t, err)
	require.Len(t, parsed, len(rows))
	assert.Equal(t, "site-001", parsed[0].LocalSite)
	assert.Equal(t, "fc_ef", parsed[0].ForwardingClass)
	assert.Equal(t, 20.0, parsed[0].Delay)
	assert.Equal(t, 22.5, parsed[0].PDULossRatio)
}

// A still filling bucket can come back with only null values. It is still the response's
// newest bucket, so it is held back and the complete bucket before it is published.
func TestFlattenTimeseriesNullOnlyNewestBucketIsHeldBack(t *testing.T) {
	rows, counts := flattenTimeseries([]AnalyticsTimeseries{
		series("branch-1,hub-1", "delay", point(1700000000000, 99.0), point(1700000900000, nil)),
		series("branch-1,hub-1", "fwdLossRatio", point(1700000000000, 0.5), point(1700000900000, nil)),
	}, []string{"delay", "fwdLossRatio"}, 2)

	require.Len(t, rows, 1)
	assert.Equal(t, int64(1700000000000), rows[0].timestamp)
	assert.Zero(t, counts.total())
}

// closedAt comes from each series' own cadence: the smallest gap between its points, null
// points included, added to the bucket start. A series with one point has no known cadence
// and its bucket gets no close time.
func TestFlattenTimeseriesClosedAt(t *testing.T) {
	const m = int64(60000)
	const t0 = int64(1704067200000)
	pt := func(ts int64, v any) []interface{} { return []interface{}{float64(ts), v} }
	closes := func(series ...AnalyticsTimeseries) map[string]map[int64]int64 {
		rows, _ := flattenTimeseries(series, []string{"m"}, 1)
		out := map[string]map[int64]int64{}
		for _, r := range rows {
			name := r.row[0].(string)
			if out[name] == nil {
				out[name] = map[int64]int64{}
			}
			out[name][r.timestamp] = r.closedAt
		}
		return out
	}
	s := func(name string, points ...[]interface{}) AnalyticsTimeseries {
		return AnalyticsTimeseries{Name: name, Metric: "m", Data: points}
	}

	t.Run("dense consecutive", func(t *testing.T) {
		got := closes(s("a", pt(t0, 1.0), pt(t0+15*m, 2.0), pt(t0+30*m, 3.0)))
		assert.Equal(t, map[int64]int64{t0: t0 + 15*m, t0 + 15*m: t0 + 30*m}, got["a"])
	})
	t.Run("null boundary", func(t *testing.T) {
		got := closes(s("a", pt(t0, 1.0), pt(t0+15*m, nil), pt(t0+30*m, 3.0), pt(t0+45*m, 4.0)))
		assert.Equal(t, map[int64]int64{t0: t0 + 15*m, t0 + 30*m: t0 + 45*m}, got["a"])
	})
	t.Run("omitted point", func(t *testing.T) {
		// 12:15 is missing; the 12:00 bucket still closes at 12:15, not 12:30.
		got := closes(s("a", pt(t0, 1.0), pt(t0+30*m, 2.0), pt(t0+45*m, 3.0), pt(t0+60*m, 4.0)))
		assert.Equal(t, t0+15*m, got["a"][t0])
	})
	t.Run("mixed cadences", func(t *testing.T) {
		got := closes(
			s("fast", pt(t0, 1.0), pt(t0+5*m, 2.0), pt(t0+10*m, 3.0), pt(t0+15*m, 4.0), pt(t0+20*m, 5.0)),
			s("slow", pt(t0, 1.0), pt(t0+15*m, 2.0), pt(t0+30*m, 3.0)))
		assert.Equal(t, t0+5*m, got["fast"][t0])
		assert.Equal(t, t0+15*m, got["slow"][t0], "a 5 minute boundary does not close a 15 minute bucket")
		assert.Equal(t, t0+30*m, got["slow"][t0+15*m])
	})
	t.Run("single point", func(t *testing.T) {
		got := closes(s("one", pt(t0, 1.0)), s("other", pt(t0, 1.0), pt(t0+15*m, 2.0)))
		assert.Equal(t, map[int64]int64{t0: 0}, got["one"])
	})
	t.Run("sparse series overestimates", func(t *testing.T) {
		// Deliberate (see seriesCadence): 15 minute data with only 12:00 and 12:30 gives
		// a 30 minute cadence, so the 12:00 bucket closes at 12:30 instead of 12:15 and,
		// at 12:33, is still re-sent. An extra re-send overwrites with the same value.
		got := closes(s("a", pt(t0, 1.0), pt(t0+30*m, 2.0)))
		assert.Equal(t, t0+30*m, got["a"][t0])
	})
	t.Run("singleton series keeps a row's known close", func(t *testing.T) {
		rows, _ := flattenTimeseries([]AnalyticsTimeseries{
			{Name: "a", Metric: "x", Data: [][]interface{}{pt(t0, 1.0), pt(t0+15*m, 2.0)}},
			{Name: "a", Metric: "y", Data: [][]interface{}{pt(t0, 1.0)}},
		}, []string{"x", "y"}, 1)
		require.Len(t, rows, 1)
		assert.Equal(t, t0+15*m, rows[0].closedAt)
	})
	t.Run("latest close across a row's series", func(t *testing.T) {
		rows, _ := flattenTimeseries([]AnalyticsTimeseries{
			{Name: "a", Metric: "x", Data: [][]interface{}{pt(t0, 1.0), pt(t0+5*m, 2.0)}},
			{Name: "a", Metric: "y", Data: [][]interface{}{pt(t0, 1.0), pt(t0+15*m, 2.0)}},
		}, []string{"x", "y"}, 1)
		require.Len(t, rows, 1)
		assert.Equal(t, t0+15*m, rows[0].closedAt)
	})
}
