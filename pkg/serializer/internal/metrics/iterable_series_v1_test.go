// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build test

package metrics

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/comp/core/config"
	logmock "github.com/DataDog/datadog-agent/comp/core/log/mock"
	"github.com/DataDog/datadog-agent/comp/forwarder/defaultforwarder/transaction"
	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	"github.com/DataDog/datadog-agent/pkg/metrics"
	"github.com/DataDog/datadog-agent/pkg/serializer/internal/stream"
	"github.com/DataDog/datadog-agent/pkg/tagset"
	noopimpl "github.com/DataDog/datadog-agent/pkg/util/compression/impl-noop"
)

func v1TestSeries() metrics.Series {
	return metrics.Series{
		{
			Name:           "full",
			MType:          metrics.APIGaugeType,
			Host:           "host-a",
			Device:         "sda",
			Tags:           tagset.NewCompositeTags([]string{"a:1"}, []string{"b:2", "dd.internal.resource:ook:eek"}),
			Points:         []metrics.Point{{Ts: 1759241515, Value: 3.14}, {Ts: 1759241525, Value: 2.71}},
			SourceTypeName: "System",
			Unit:           "byte",
			Interval:       10,
		},
		{
			Name:   "hostless.<html>&\"quoted\"",
			MType:  metrics.APICountType,
			Tags:   tagset.CompositeTagsFromSlice([]string{"device:sdb"}),
			Points: []metrics.Point{{Ts: 1759241515, Value: 1}},
		},
		{
			Name:    "not.indexed",
			MType:   metrics.APIRateType,
			Points:  []metrics.Point{{Ts: 1759241515, Value: 5}},
			NoIndex: true,
		},
	}
}

func marshalV1(t *testing.T, series metrics.Series, filter Filter) transaction.BytesPayloads {
	t.Helper()
	return marshalV1WithConfig(t, configmock.New(t), series, filter)
}

func marshalV1WithConfig(t *testing.T, cfg config.Component, series metrics.Series, filter Filter) transaction.BytesPayloads {
	t.Helper()
	pipelines := PipelineSet{}
	pipelines.Add(PipelineConfig{Filter: filter, Format: FormatV1}, PipelineDestination{})
	err := CreateIterableSeries(CreateSerieSource(series)).MarshalSplitCompressPipelines(cfg, noopimpl.New(), pipelines)
	require.NoError(t, err)
	return pipelines.GetPayloads()
}

func decodeV1Names(t *testing.T, payloads transaction.BytesPayloads) []string {
	t.Helper()
	var names []string
	for _, p := range payloads {
		var decoded struct {
			Series []struct {
				Metric string `json:"metric"`
			} `json:"series"`
		}
		require.NoError(t, json.Unmarshal(p.GetContent(), &decoded), string(p.GetContent()))
		for _, s := range decoded.Series {
			names = append(names, s.Metric)
		}
	}
	return names
}

func TestSeriesV1MatchesJSONPayloadBuilder(t *testing.T) {
	cfg := configmock.New(t)
	builder := stream.NewJSONPayloadBuilder(false, cfg, noopimpl.New(), logmock.New(t))
	want, err := builder.BuildWithOnErrItemTooBigPolicy(CreateIterableSeries(CreateSerieSource(v1TestSeries())), stream.DropItemOnErrItemTooBig)
	require.NoError(t, err)
	require.Len(t, want, 1)

	got := marshalV1(t, v1TestSeries(), AllowAllFilter{})
	require.Len(t, got, 1)

	assert.Equal(t, string(want[0].GetContent()), string(got[0].GetContent()))
	assert.Equal(t, want[0].GetPointCount(), got[0].GetPointCount())
	assert.Equal(t, 3, got[0].GetPointCount())
}

func TestSeriesV1Split(t *testing.T) {
	cfg := configmock.New(t)
	cfg.SetInTest("serializer_max_payload_size", 400)
	cfg.SetInTest("serializer_max_uncompressed_payload_size", 400)

	var series metrics.Series
	var want []string
	for i := range 20 {
		name := fmt.Sprintf("split.metric.%d", i)
		want = append(want, name)
		series = append(series, &metrics.Serie{
			Name:   name,
			MType:  metrics.APIGaugeType,
			Host:   "host",
			Points: []metrics.Point{{Ts: 1, Value: 1}, {Ts: 2, Value: 2}},
		})
	}

	payloads := marshalV1WithConfig(t, cfg, series, AllowAllFilter{})
	require.Greater(t, len(payloads), 1)

	points := 0
	for _, p := range payloads {
		assert.LessOrEqual(t, len(p.GetContent()), 400)
		points += p.GetPointCount()
	}
	assert.Equal(t, 40, points)
	assert.Equal(t, want, decodeV1Names(t, payloads))
}

func TestSeriesV1DropsItemTooBig(t *testing.T) {
	cfg := configmock.New(t)
	cfg.SetInTest("serializer_max_payload_size", 400)
	cfg.SetInTest("serializer_max_uncompressed_payload_size", 400)

	bigPoints := make([]metrics.Point, 100)
	series := metrics.Series{
		{Name: "before", MType: metrics.APIGaugeType, Points: []metrics.Point{{Ts: 1, Value: 1}}},
		{Name: "too.big", MType: metrics.APIGaugeType, Points: bigPoints},
		{Name: "after", MType: metrics.APIGaugeType, Points: []metrics.Point{{Ts: 1, Value: 1}}},
	}

	payloads := marshalV1WithConfig(t, cfg, series, AllowAllFilter{})
	assert.Equal(t, []string{"before", "after"}, decodeV1Names(t, payloads))
}

func TestSeriesV1Filter(t *testing.T) {
	payloads := marshalV1(t, v1TestSeries(), NewMapFilter(map[string]struct{}{"full": {}, "not.indexed": {}}))
	assert.Equal(t, []string{"full"}, decodeV1Names(t, payloads))
}

func TestSeriesV1NoEmptyPayload(t *testing.T) {
	payloads := marshalV1(t, v1TestSeries(), NewMapFilter(map[string]struct{}{"not.indexed": {}}))
	assert.Empty(t, payloads)
}

func TestSeriesV1HTMLNotEscaped(t *testing.T) {
	payloads := marshalV1(t, v1TestSeries(), AllowAllFilter{})
	require.Len(t, payloads, 1)
	assert.Contains(t, string(payloads[0].GetContent()), `"hostless.<html>&\"quoted\""`)
}
