// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package dogstatsdtop

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func dump(t *testing.T, records ...record) *Counts {
	t.Helper()
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	for _, r := range records {
		require.NoError(t, enc.Encode(r))
	}
	c, err := Read(&buf)
	require.NoError(t, err)
	return c
}

func fixture(t *testing.T) *Counts {
	return dump(t,
		record{Name: "req", MetricTags: []string{"env:prod", "pod:a", "az:1"}},
		record{Name: "req", MetricTags: []string{"env:prod", "pod:b", "az:1"}},
		record{Name: "req", MetricTags: []string{"env:prod", "pod:c", "az:2"}},
		record{Name: "lat", MetricTags: []string{"env:prod", "pod:a"}},
		record{Name: "lat", MetricTags: []string{"env:prod", "pod:b"}},
		record{Name: "up", MetricTags: []string{"bare"}},
		record{Name: "gc"},
	)
}

func TestSummarizeOrdersAndCounts(t *testing.T) {
	s := fixture(t).Summarize(Options{NumMetrics: 10, NumTags: 5})

	require.Equal(t, uint64(7), s.TotalContexts)
	require.Equal(t, 4, s.TotalMetrics)
	require.Nil(t, s.OtherMetrics)
	require.Equal(t, []Metric{
		{Name: "req", Contexts: 3, Tags: []Tag{{"pod", 3}, {"az", 2}, {"env", 1}}},
		{Name: "lat", Contexts: 2, Tags: []Tag{{"pod", 2}, {"env", 1}}},
		{Name: "gc", Contexts: 1, Tags: []Tag{}},
		{Name: "up", Contexts: 1, Tags: []Tag{{"bare", 1}}},
	}, s.Metrics)
}

func TestSummarizeStrictTruncatesAtLimit(t *testing.T) {
	s := fixture(t).Summarize(Options{NumMetrics: 3, NumTags: 2, Strict: true})

	require.Len(t, s.Metrics, 3)
	require.Equal(t, &Remainder{Count: 1, Total: 1}, s.OtherMetrics)
	require.Equal(t, []Tag{{"pod", 3}, {"az", 2}}, s.Metrics[0].Tags)
	require.Equal(t, &Remainder{Count: 1, Total: 1}, s.Metrics[0].OtherTags)
}

func TestSummarizeLenientShowsSingleOverflow(t *testing.T) {
	s := fixture(t).Summarize(Options{NumMetrics: 3, NumTags: 2})

	require.Len(t, s.Metrics, 4)
	require.Nil(t, s.OtherMetrics)
	require.Len(t, s.Metrics[0].Tags, 3)
	require.Nil(t, s.Metrics[0].OtherTags)
}

func TestWriteText(t *testing.T) {
	var out strings.Builder
	fixture(t).Summarize(Options{NumMetrics: 1, NumTags: 1}).WriteText(&out)

	require.Equal(t,
		"   Contexts\tMetric name\t(number of unique values for each tag)\n"+
			"          3\treq\t(3 pod, 3 values in 2 other tags)\n"+
			"          4\t(other 3 metrics)\n",
		out.String())
}

func TestReadRejectsInvalidJSON(t *testing.T) {
	_, err := Read(strings.NewReader("{not json"))
	require.Error(t, err)
}
