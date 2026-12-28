// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package serverimpl

import (
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/comp/core/tagger/origindetection"
	"github.com/DataDog/datadog-agent/comp/core/tagger/types"
	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	pkgconfigmodel "github.com/DataDog/datadog-agent/pkg/config/model"
	"github.com/DataDog/datadog-agent/pkg/metrics"
	"github.com/DataDog/datadog-agent/pkg/metrics/event"
	"github.com/DataDog/datadog-agent/pkg/metrics/metricname"
	"github.com/DataDog/datadog-agent/pkg/metrics/servicecheck"
	taggertypes "github.com/DataDog/datadog-agent/pkg/tagger/types"
	"github.com/DataDog/datadog-agent/pkg/util/infratags"
)

var (
	// All types except set
	symbolToType = map[string]metrics.MetricType{
		"g":  metrics.GaugeType,
		"c":  metrics.CounterType,
		"h":  metrics.HistogramType,
		"ms": metrics.HistogramType,
		"d":  metrics.DistributionType,
	}
)

func parseAndEnrichSingleMetricMessage(t *testing.T, message []byte, conf enrichConfig) (metrics.MetricSample, error) {
	deps := newServerDeps(t)
	stringInternerTelemetry := newSiTelemetry(false, deps.Telemetry)
	parser := newParser(deps.Config, newFloat64ListPool(deps.Config, deps.Telemetry), 1, deps.WMeta, stringInternerTelemetry, newInputLogLimit())
	parsed, err := parser.parseMetricSample(message)
	if err != nil {
		return metrics.MetricSample{}, err
	}

	samples := []metrics.MetricSample{}
	samples = enrichMetricSample(samples, parsed, "", 0, "", conf, nil)
	if len(samples) != 1 {
		return metrics.MetricSample{}, errors.New("wrong number of metrics parsed")
	}
	return samples[0], nil
}

func parseAndEnrichMultipleMetricMessage(t *testing.T, message []byte, conf enrichConfig) ([]metrics.MetricSample, error) {
	deps := newServerDeps(t)
	stringInternerTelemetry := newSiTelemetry(false, deps.Telemetry)
	parser := newParser(deps.Config, newFloat64ListPool(deps.Config, deps.Telemetry), 1, deps.WMeta, stringInternerTelemetry, newInputLogLimit())
	parsed, err := parser.parseMetricSample(message)
	if err != nil {
		return []metrics.MetricSample{}, err
	}

	samples := []metrics.MetricSample{}
	return enrichMetricSample(samples, parsed, "", 0, "", conf, nil), nil
}

func parseAndEnrichServiceCheckMessage(t *testing.T, message []byte, conf enrichConfig) (*servicecheck.ServiceCheck, error) {
	deps := newServerDeps(t)
	stringInternerTelemetry := newSiTelemetry(false, deps.Telemetry)
	parser := newParser(deps.Config, newFloat64ListPool(deps.Config, deps.Telemetry), 1, deps.WMeta, stringInternerTelemetry, newInputLogLimit())
	parsed, err := parser.parseServiceCheck(message)
	if err != nil {
		return nil, err
	}
	return enrichServiceCheck(parsed, "", 0, conf), nil
}

func parseAndEnrichEventMessage(t *testing.T, message []byte, conf enrichConfig) (*event.Event, error) {
	deps := newServerDeps(t)
	stringInternerTelemetry := newSiTelemetry(false, deps.Telemetry)
	parser := newParser(deps.Config, newFloat64ListPool(deps.Config, deps.Telemetry), 1, deps.WMeta, stringInternerTelemetry, newInputLogLimit())
	parsed, err := parser.parseEvent(message)
	if err != nil {
		return nil, err
	}
	return enrichEvent(parsed, "", 0, conf), nil
}

func TestConvertParseMultiple(t *testing.T) {
	conf := enrichConfig{
		defaultHostname: "default-hostname",
	}

	for metricSymbol, metricType := range symbolToType {

		parsed, err := parseAndEnrichMultipleMetricMessage(t, []byte("daemon:666:777.5|"+metricSymbol), conf)
		assert.NoError(t, err)
		require.Len(t, parsed, 2)

		assert.Equal(t, "daemon", parsed[0].Name)
		assert.InEpsilon(t, 666.0, parsed[0].Value, epsilon)
		assert.Equal(t, metricType, parsed[0].Mtype)
		assert.Equal(t, 0, len(parsed[0].Tags))
		assert.Equal(t, "default-hostname", parsed[0].Host)
		assert.Equal(t, "", parsed[0].OriginInfo.ContainerIDFromSocket)
		assert.Equal(t, "", parsed[0].OriginInfo.LocalData.PodUID)
		assert.Equal(t, "", parsed[0].OriginInfo.LocalData.ContainerID)
		assert.InEpsilon(t, 1.0, parsed[0].SampleRate, epsilon)

		assert.Equal(t, "daemon", parsed[1].Name)
		assert.InEpsilon(t, 777.5, parsed[1].Value, epsilon)
		assert.Equal(t, metricType, parsed[1].Mtype)
		assert.Equal(t, 0, len(parsed[1].Tags))
		assert.Equal(t, "default-hostname", parsed[1].Host)
		assert.Equal(t, "", parsed[0].OriginInfo.ContainerIDFromSocket)
		assert.Equal(t, "", parsed[0].OriginInfo.LocalData.PodUID)
		assert.Equal(t, "", parsed[0].OriginInfo.LocalData.ContainerID)
		assert.InEpsilon(t, 1.0, parsed[1].SampleRate, epsilon)
	}
}

func TestConvertParseSingle(t *testing.T) {
	conf := enrichConfig{
		defaultHostname: "default-hostname",
	}

	for metricSymbol, metricType := range symbolToType {

		parsed, err := parseAndEnrichMultipleMetricMessage(t, []byte("daemon:666|"+metricSymbol), conf)

		assert.NoError(t, err)
		require.Len(t, parsed, 1)

		assert.Equal(t, "daemon", parsed[0].Name)
		assert.InEpsilon(t, 666.0, parsed[0].Value, epsilon)
		assert.Equal(t, metricType, parsed[0].Mtype)
		assert.Equal(t, 0, len(parsed[0].Tags))
		assert.Equal(t, "default-hostname", parsed[0].Host)
		assert.Equal(t, "", parsed[0].OriginInfo.ContainerIDFromSocket)
		assert.Equal(t, "", parsed[0].OriginInfo.LocalData.PodUID)
		assert.Equal(t, "", parsed[0].OriginInfo.LocalData.ContainerID)
		assert.InEpsilon(t, 1.0, parsed[0].SampleRate, epsilon)
	}
}

func TestConvertParseSingleWithTags(t *testing.T) {
	conf := enrichConfig{
		defaultHostname: "default-hostname",
	}

	for metricSymbol, metricType := range symbolToType {

		parsed, err := parseAndEnrichMultipleMetricMessage(t, []byte("daemon:666|"+metricSymbol+"|#protocol:http,bench"), conf)

		assert.NoError(t, err)
		require.Len(t, parsed, 1)

		assert.Equal(t, "daemon", parsed[0].Name)
		assert.InEpsilon(t, 666.0, parsed[0].Value, epsilon)
		assert.Equal(t, metricType, parsed[0].Mtype)
		assert.Equal(t, 2, len(parsed[0].Tags))
		assert.Equal(t, "protocol:http", parsed[0].Tags[0])
		assert.Equal(t, "bench", parsed[0].Tags[1])
		assert.Equal(t, "default-hostname", parsed[0].Host)
		assert.Equal(t, "", parsed[0].OriginInfo.ContainerIDFromSocket)
		assert.Equal(t, "", parsed[0].OriginInfo.LocalData.PodUID)
		assert.Equal(t, "", parsed[0].OriginInfo.LocalData.ContainerID)
		assert.InEpsilon(t, 1.0, parsed[0].SampleRate, epsilon)
	}
}

func TestConvertParseSingleWithHostTags(t *testing.T) {
	conf := enrichConfig{
		defaultHostname: "default-hostname",
	}

	for metricSymbol, metricType := range symbolToType {

		parsed, err := parseAndEnrichMultipleMetricMessage(t, []byte("daemon:666|"+metricSymbol+"|#protocol:http,host:custom-host,bench"), conf)

		assert.NoError(t, err)
		require.Len(t, parsed, 1)

		assert.Equal(t, "daemon", parsed[0].Name)
		assert.InEpsilon(t, 666.0, parsed[0].Value, epsilon)
		assert.Equal(t, metricType, parsed[0].Mtype)
		assert.Equal(t, 2, len(parsed[0].Tags))
		assert.Equal(t, "protocol:http", parsed[0].Tags[0])
		assert.Equal(t, "bench", parsed[0].Tags[1])
		assert.Equal(t, "custom-host", parsed[0].Host)
		assert.Equal(t, "", parsed[0].OriginInfo.ContainerIDFromSocket)
		assert.Equal(t, "", parsed[0].OriginInfo.LocalData.PodUID)
		assert.Equal(t, "", parsed[0].OriginInfo.LocalData.ContainerID)
		assert.InEpsilon(t, 1.0, parsed[0].SampleRate, epsilon)
	}
}

func TestConvertParseSingleWithEmptyHostTags(t *testing.T) {
	conf := enrichConfig{
		defaultHostname: "default-hostname",
	}

	for metricSymbol, metricType := range symbolToType {

		parsed, err := parseAndEnrichMultipleMetricMessage(t, []byte("daemon:666|"+metricSymbol+"|#protocol:http,host:,bench"), conf)

		assert.NoError(t, err)
		require.Len(t, parsed, 1)

		assert.Equal(t, "daemon", parsed[0].Name)
		assert.InEpsilon(t, 666.0, parsed[0].Value, epsilon)
		assert.Equal(t, metricType, parsed[0].Mtype)
		assert.Equal(t, 2, len(parsed[0].Tags))
		assert.Equal(t, "protocol:http", parsed[0].Tags[0])
		assert.Equal(t, "bench", parsed[0].Tags[1])
		assert.Equal(t, "", parsed[0].Host)
		assert.Equal(t, "", parsed[0].OriginInfo.ContainerIDFromSocket)
		assert.Equal(t, "", parsed[0].OriginInfo.LocalData.PodUID)
		assert.Equal(t, "", parsed[0].OriginInfo.LocalData.ContainerID)
		assert.InEpsilon(t, 1.0, parsed[0].SampleRate, epsilon)
	}
}

func TestConvertParseSingleWithSampleRate(t *testing.T) {
	conf := enrichConfig{
		defaultHostname: "default-hostname",
	}

	for metricSymbol, metricType := range symbolToType {

		parsed, err := parseAndEnrichMultipleMetricMessage(t, []byte("daemon:666|"+metricSymbol+"|@0.21"), conf)

		assert.NoError(t, err)
		require.Len(t, parsed, 1)

		assert.Equal(t, "daemon", parsed[0].Name)
		assert.InEpsilon(t, 666.0, parsed[0].Value, epsilon)
		assert.Equal(t, metricType, parsed[0].Mtype)
		assert.Equal(t, 0, len(parsed[0].Tags))
		assert.Equal(t, "default-hostname", parsed[0].Host)
		assert.Equal(t, "", parsed[0].OriginInfo.ContainerIDFromSocket)
		assert.Equal(t, "", parsed[0].OriginInfo.LocalData.PodUID)
		assert.Equal(t, "", parsed[0].OriginInfo.LocalData.ContainerID)
		assert.InEpsilon(t, 0.21, parsed[0].SampleRate, epsilon)
	}
}

func TestConvertParseSet(t *testing.T) {
	conf := enrichConfig{
		defaultHostname: "default-hostname",
	}

	parsed, err := parseAndEnrichSingleMetricMessage(t, []byte("daemon:abc:def|s"), conf)

	assert.NoError(t, err)

	assert.Equal(t, "daemon", parsed.Name)
	assert.Equal(t, "abc:def", parsed.RawValue)
	assert.Equal(t, metrics.SetType, parsed.Mtype)
	assert.Equal(t, 0, len(parsed.Tags))
	assert.Equal(t, "default-hostname", parsed.Host)
	assert.Equal(t, "", parsed.OriginInfo.ContainerIDFromSocket)
	assert.Equal(t, "", parsed.OriginInfo.LocalData.PodUID)
	assert.Equal(t, "", parsed.OriginInfo.LocalData.ContainerID)
	assert.InEpsilon(t, 1.0, parsed.SampleRate, epsilon)
}

func TestConvertParseSetUnicode(t *testing.T) {
	conf := enrichConfig{
		defaultHostname: "default-hostname",
	}

	parsed, err := parseAndEnrichSingleMetricMessage(t, []byte("daemon:♬†øU†øU¥ºuT0♪|s"), conf)

	assert.NoError(t, err)

	assert.Equal(t, "daemon", parsed.Name)
	assert.Equal(t, "♬†øU†øU¥ºuT0♪", parsed.RawValue)
	assert.Equal(t, metrics.SetType, parsed.Mtype)
	assert.Equal(t, 0, len(parsed.Tags))
	assert.Equal(t, "default-hostname", parsed.Host)
	assert.Equal(t, "", parsed.OriginInfo.ContainerIDFromSocket)
	assert.Equal(t, "", parsed.OriginInfo.LocalData.PodUID)
	assert.Equal(t, "", parsed.OriginInfo.LocalData.ContainerID)
	assert.InEpsilon(t, 1.0, parsed.SampleRate, epsilon)
}

func TestConvertParseGaugeWithPoundOnly(t *testing.T) {
	conf := enrichConfig{
		defaultHostname: "default-hostname",
	}

	parsed, err := parseAndEnrichSingleMetricMessage(t, []byte("daemon:666|g|#"), conf)

	assert.NoError(t, err)

	assert.Equal(t, "daemon", parsed.Name)
	assert.InEpsilon(t, 666.0, parsed.Value, epsilon)
	assert.Equal(t, metrics.GaugeType, parsed.Mtype)
	assert.Equal(t, 0, len(parsed.Tags))
	assert.Equal(t, "default-hostname", parsed.Host)
	assert.Equal(t, "", parsed.OriginInfo.ContainerIDFromSocket)
	assert.Equal(t, "", parsed.OriginInfo.LocalData.PodUID)
	assert.Equal(t, "", parsed.OriginInfo.LocalData.ContainerID)
	assert.InEpsilon(t, 1.0, parsed.SampleRate, epsilon)
}

func TestConvertParseGaugeWithUnicode(t *testing.T) {
	conf := enrichConfig{
		defaultHostname: "default-hostname",
	}

	parsed, err := parseAndEnrichSingleMetricMessage(t, []byte("♬†øU†øU¥ºuT0♪:666|g|#intitulé:T0µ"), conf)

	assert.NoError(t, err)

	assert.Equal(t, "♬†øU†øU¥ºuT0♪", parsed.Name)
	assert.InEpsilon(t, 666.0, parsed.Value, epsilon)
	assert.Equal(t, metrics.GaugeType, parsed.Mtype)
	require.Equal(t, 1, len(parsed.Tags))
	assert.Equal(t, "intitulé:T0µ", parsed.Tags[0])
	assert.Equal(t, "default-hostname", parsed.Host)
	assert.Equal(t, "", parsed.OriginInfo.ContainerIDFromSocket)
	assert.Equal(t, "", parsed.OriginInfo.LocalData.PodUID)
	assert.Equal(t, "", parsed.OriginInfo.LocalData.ContainerID)
	assert.InEpsilon(t, 1.0, parsed.SampleRate, epsilon)
}

func TestConvertParseMetricError(t *testing.T) {
	conf := enrichConfig{
		defaultHostname: "default-hostname",
	}

	// not enough information
	_, err := parseAndEnrichSingleMetricMessage(t, []byte("daemon:666"), conf)
	assert.Error(t, err)

	_, err = parseAndEnrichSingleMetricMessage(t, []byte("daemon:666|"), conf)
	assert.Error(t, err)

	_, err = parseAndEnrichSingleMetricMessage(t, []byte("daemon:|g"), conf)
	assert.Error(t, err)

	_, err = parseAndEnrichSingleMetricMessage(t, []byte(":666|g"), conf)
	assert.Error(t, err)

	// unknown metadata prefix
	_, err = parseAndEnrichSingleMetricMessage(t, []byte("daemon:666|g|m:test"), conf)
	assert.NoError(t, err)

	// invalid value
	_, err = parseAndEnrichSingleMetricMessage(t, []byte("daemon:abc|g"), conf)
	assert.Error(t, err)

	// invalid metric type
	_, err = parseAndEnrichSingleMetricMessage(t, []byte("daemon:666|unknown"), conf)
	assert.Error(t, err)

	// invalid sample rate
	_, err = parseAndEnrichSingleMetricMessage(t, []byte("daemon:666|g|@abc"), conf)
	assert.Error(t, err)
}

func TestConvertParseMonokeyBatching(_ *testing.T) {
	// TODO: not implemented
	// parsed, err := parseAndEnrichSingleMetricMessage(t, []byte("test_gauge:1.5|g|#tag1:one,tag2:two:2.3|g|#tag3:three:3|g"), "default-hostname")
}

func TestConvertEnsureUTF8(t *testing.T) {
	assert.Equal(t, 1, 1)
}

func TestConvertMagicTags(t *testing.T) { // ie host:test-b
	assert.Equal(t, 1, 1)
}

func TestConvertScientificNotation(t *testing.T) {
	assert.Equal(t, 1, 1)
}

func TestConvertPacketStringEndings(t *testing.T) {
	assert.Equal(t, 1, 1)
}

func TestConvertServiceCheckMinimal(t *testing.T) {
	conf := enrichConfig{
		defaultHostname: "default-hostname",
	}

	sc, err := parseAndEnrichServiceCheckMessage(t, []byte("_sc|agent.up|0"), conf)

	assert.Nil(t, err)
	assert.Equal(t, "agent.up", sc.CheckName)
	assert.Equal(t, "default-hostname", sc.Host)
	assert.Equal(t, int64(0), sc.Ts)
	assert.Equal(t, servicecheck.ServiceCheckOK, sc.Status)
	assert.Equal(t, "", sc.Message)
	assert.Equal(t, "", sc.OriginInfo.ContainerIDFromSocket)
	assert.Equal(t, "", sc.OriginInfo.LocalData.PodUID)
	assert.Equal(t, "", sc.OriginInfo.LocalData.ContainerID)
	assert.Equal(t, []string(nil), sc.Tags)
}

func TestConvertServiceCheckError(t *testing.T) {
	conf := enrichConfig{
		defaultHostname: "default-hostname",
	}

	// not enough information
	_, err := parseAndEnrichServiceCheckMessage(t, []byte("_sc|agent.up"), conf)
	assert.Error(t, err)

	_, err = parseAndEnrichServiceCheckMessage(t, []byte("_sc|agent.up|"), conf)
	assert.Error(t, err)

	// not invalid status
	_, err = parseAndEnrichServiceCheckMessage(t, []byte("_sc|agent.up|OK"), conf)
	assert.Error(t, err)

	// not unknown status
	_, err = parseAndEnrichServiceCheckMessage(t, []byte("_sc|agent.up|21"), conf)
	assert.Error(t, err)

	// invalid timestamp
	_, err = parseAndEnrichServiceCheckMessage(t, []byte("_sc|agent.up|0|d:some_time"), conf)
	assert.NoError(t, err)

	// unknown metadata
	_, err = parseAndEnrichServiceCheckMessage(t, []byte("_sc|agent.up|0|u:unknown"), conf)
	assert.NoError(t, err)
}

func TestConvertServiceCheckMetadataTimestamp(t *testing.T) {
	conf := enrichConfig{
		defaultHostname: "default-hostname",
	}
	sc, err := parseAndEnrichServiceCheckMessage(t, []byte("_sc|agent.up|0|d:21"), conf)

	require.Nil(t, err)
	assert.Equal(t, "agent.up", sc.CheckName)
	assert.Equal(t, "default-hostname", sc.Host)
	assert.Equal(t, int64(21), sc.Ts)
	assert.Equal(t, servicecheck.ServiceCheckOK, sc.Status)
	assert.Equal(t, "", sc.Message)
	assert.Equal(t, "", sc.OriginInfo.ContainerIDFromSocket)
	assert.Equal(t, "", sc.OriginInfo.LocalData.PodUID)
	assert.Equal(t, "", sc.OriginInfo.LocalData.ContainerID)
	assert.Equal(t, []string(nil), sc.Tags)
}

func TestConvertServiceCheckMetadataHostname(t *testing.T) {
	conf := enrichConfig{
		defaultHostname: "default-hostname",
	}
	sc, err := parseAndEnrichServiceCheckMessage(t, []byte("_sc|agent.up|0|h:localhost"), conf)

	require.Nil(t, err)
	assert.Equal(t, "agent.up", sc.CheckName)
	assert.Equal(t, "localhost", sc.Host)
	assert.Equal(t, int64(0), sc.Ts)
	assert.Equal(t, servicecheck.ServiceCheckOK, sc.Status)
	assert.Equal(t, "", sc.Message)
	assert.Equal(t, "", sc.OriginInfo.ContainerIDFromSocket)
	assert.Equal(t, "", sc.OriginInfo.LocalData.PodUID)
	assert.Equal(t, "", sc.OriginInfo.LocalData.ContainerID)
	assert.Equal(t, []string(nil), sc.Tags)
}

func TestConvertServiceCheckMetadataHostnameInTag(t *testing.T) {
	conf := enrichConfig{
		defaultHostname: "default-hostname",
	}
	sc, err := parseAndEnrichServiceCheckMessage(t, []byte("_sc|agent.up|0|#host:localhost"), conf)

	require.Nil(t, err)
	assert.Equal(t, "agent.up", sc.CheckName)
	assert.Equal(t, "localhost", sc.Host)
	assert.Equal(t, int64(0), sc.Ts)
	assert.Equal(t, servicecheck.ServiceCheckOK, sc.Status)
	assert.Equal(t, "", sc.Message)
	assert.Equal(t, "", sc.OriginInfo.ContainerIDFromSocket)
	assert.Equal(t, "", sc.OriginInfo.LocalData.PodUID)
	assert.Equal(t, "", sc.OriginInfo.LocalData.ContainerID)
	assert.Equal(t, []string{}, sc.Tags)
}

func TestConvertServiceCheckMetadataEmptyHostTag(t *testing.T) {
	conf := enrichConfig{
		defaultHostname: "default-hostname",
	}
	sc, err := parseAndEnrichServiceCheckMessage(t, []byte("_sc|agent.up|0|#host:,other:tag"), conf)

	require.Nil(t, err)
	assert.Equal(t, "agent.up", sc.CheckName)
	assert.Equal(t, "", sc.Host)
	assert.Equal(t, int64(0), sc.Ts)
	assert.Equal(t, servicecheck.ServiceCheckOK, sc.Status)
	assert.Equal(t, "", sc.Message)
	assert.Equal(t, "", sc.OriginInfo.ContainerIDFromSocket)
	assert.Equal(t, "", sc.OriginInfo.LocalData.PodUID)
	assert.Equal(t, "", sc.OriginInfo.LocalData.ContainerID)
	assert.Equal(t, []string{"other:tag"}, sc.Tags)
}

func TestConvertServiceCheckMetadataTags(t *testing.T) {
	conf := enrichConfig{
		defaultHostname: "default-hostname",
	}
	sc, err := parseAndEnrichServiceCheckMessage(t, []byte("_sc|agent.up|0|#tag1,tag2:test,tag3"), conf)

	require.Nil(t, err)
	assert.Equal(t, "agent.up", sc.CheckName)
	assert.Equal(t, "default-hostname", sc.Host)
	assert.Equal(t, int64(0), sc.Ts)
	assert.Equal(t, servicecheck.ServiceCheckOK, sc.Status)
	assert.Equal(t, "", sc.Message)
	assert.Equal(t, "", sc.OriginInfo.ContainerIDFromSocket)
	assert.Equal(t, "", sc.OriginInfo.LocalData.PodUID)
	assert.Equal(t, "", sc.OriginInfo.LocalData.ContainerID)
	assert.Equal(t, []string{"tag1", "tag2:test", "tag3"}, sc.Tags)
}

func TestConvertServiceCheckMetadataMessage(t *testing.T) {
	conf := enrichConfig{
		defaultHostname: "default-hostname",
	}
	sc, err := parseAndEnrichServiceCheckMessage(t, []byte("_sc|agent.up|0|m:this is fine"), conf)

	require.Nil(t, err)
	assert.Equal(t, "agent.up", sc.CheckName)
	assert.Equal(t, "default-hostname", sc.Host)
	assert.Equal(t, int64(0), sc.Ts)
	assert.Equal(t, servicecheck.ServiceCheckOK, sc.Status)
	assert.Equal(t, "this is fine", sc.Message)
	assert.Equal(t, "", sc.OriginInfo.ContainerIDFromSocket)
	assert.Equal(t, "", sc.OriginInfo.LocalData.PodUID)
	assert.Equal(t, "", sc.OriginInfo.LocalData.ContainerID)
	assert.Equal(t, []string(nil), sc.Tags)
}

func TestConvertServiceCheckMetadataMultiple(t *testing.T) {
	conf := enrichConfig{
		defaultHostname: "default-hostname",
	}
	// all type
	sc, err := parseAndEnrichServiceCheckMessage(t, []byte("_sc|agent.up|0|d:21|h:localhost|#tag1:test,tag2|m:this is fine"), conf)
	require.Nil(t, err)
	assert.Equal(t, "agent.up", sc.CheckName)
	assert.Equal(t, "localhost", sc.Host)
	assert.Equal(t, int64(21), sc.Ts)
	assert.Equal(t, servicecheck.ServiceCheckOK, sc.Status)
	assert.Equal(t, "this is fine", sc.Message)
	assert.Equal(t, "", sc.OriginInfo.ContainerIDFromSocket)
	assert.Equal(t, "", sc.OriginInfo.LocalData.PodUID)
	assert.Equal(t, "", sc.OriginInfo.LocalData.ContainerID)
	assert.Equal(t, []string{"tag1:test", "tag2"}, sc.Tags)

	// multiple time the same tag
	sc, err = parseAndEnrichServiceCheckMessage(t, []byte("_sc|agent.up|0|d:21|h:localhost|h:localhost2|d:22"), conf)
	require.Nil(t, err)
	assert.Equal(t, "agent.up", sc.CheckName)
	assert.Equal(t, "localhost2", sc.Host)
	assert.Equal(t, int64(22), sc.Ts)
	assert.Equal(t, servicecheck.ServiceCheckOK, sc.Status)
	assert.Equal(t, "", sc.Message)
	assert.Equal(t, "", sc.OriginInfo.ContainerIDFromSocket)
	assert.Equal(t, "", sc.OriginInfo.LocalData.PodUID)
	assert.Equal(t, "", sc.OriginInfo.LocalData.ContainerID)
	assert.Equal(t, []string(nil), sc.Tags)
}

func TestServiceCheckOriginTag(t *testing.T) {
	conf := enrichConfig{
		defaultHostname: "default-hostname",
	}
	sc, err := parseAndEnrichServiceCheckMessage(t, []byte("_sc|agent.up|0|d:21|h:localhost|#tag1:test,tag2,dd.internal.entity_id:testID|m:this is fine"), conf)
	require.Nil(t, err)
	assert.Equal(t, "agent.up", sc.CheckName)
	assert.Equal(t, "localhost", sc.Host)
	assert.Equal(t, int64(21), sc.Ts)
	assert.Equal(t, servicecheck.ServiceCheckOK, sc.Status)
	assert.Equal(t, "this is fine", sc.Message)
	assert.Equal(t, "", sc.OriginInfo.ContainerIDFromSocket)
	assert.Equal(t, "testID", sc.OriginInfo.LocalData.PodUID)
	assert.Equal(t, "", sc.OriginInfo.LocalData.ContainerID)
	assert.Equal(t, []string{"tag1:test", "tag2"}, sc.Tags)
}

func TestConvertEventMinimal(t *testing.T) {
	conf := enrichConfig{
		defaultHostname: "default-hostname",
	}
	e, err := parseAndEnrichEventMessage(t, []byte("_e{10,9}:test title|test text"), conf)

	require.Nil(t, err)
	assert.Equal(t, "test title", e.Title)
	assert.Equal(t, "test text", e.Text)
	assert.Equal(t, int64(0), e.Ts)
	assert.Equal(t, event.PriorityNormal, e.Priority)
	assert.Equal(t, "default-hostname", e.Host)
	assert.Equal(t, []string(nil), e.Tags)
	assert.Equal(t, event.AlertTypeInfo, e.AlertType)
	assert.Equal(t, "", e.AggregationKey)
	assert.Equal(t, "", e.SourceTypeName)
	assert.Equal(t, "", e.EventType)
	assert.Equal(t, "", e.OriginInfo.ContainerIDFromSocket)
	assert.Equal(t, "", e.OriginInfo.LocalData.PodUID)
	assert.Equal(t, "", e.OriginInfo.LocalData.ContainerID)
}

func TestConvertEventMultilinesText(t *testing.T) {
	conf := enrichConfig{
		defaultHostname: "default-hostname",
	}
	e, err := parseAndEnrichEventMessage(t, []byte("_e{10,24}:test title|test\\line1\\nline2\\nline3"), conf)

	require.Nil(t, err)
	assert.Equal(t, "test title", e.Title)
	assert.Equal(t, "test\\line1\nline2\nline3", e.Text)
	assert.Equal(t, int64(0), e.Ts)
	assert.Equal(t, event.PriorityNormal, e.Priority)
	assert.Equal(t, "default-hostname", e.Host)
	assert.Equal(t, []string(nil), e.Tags)
	assert.Equal(t, event.AlertTypeInfo, e.AlertType)
	assert.Equal(t, "", e.AggregationKey)
	assert.Equal(t, "", e.SourceTypeName)
	assert.Equal(t, "", e.EventType)
	assert.Equal(t, "", e.OriginInfo.ContainerIDFromSocket)
	assert.Equal(t, "", e.OriginInfo.LocalData.PodUID)
	assert.Equal(t, "", e.OriginInfo.LocalData.ContainerID)
}

func TestConvertEventPipeInTitle(t *testing.T) {
	conf := enrichConfig{
		defaultHostname: "default-hostname",
	}
	e, err := parseAndEnrichEventMessage(t, []byte("_e{10,24}:test|title|test\\line1\\nline2\\nline3"), conf)

	require.Nil(t, err)
	assert.Equal(t, "test|title", e.Title)
	assert.Equal(t, "test\\line1\nline2\nline3", e.Text)
	assert.Equal(t, int64(0), e.Ts)
	assert.Equal(t, event.PriorityNormal, e.Priority)
	assert.Equal(t, "default-hostname", e.Host)
	assert.Equal(t, []string(nil), e.Tags)
	assert.Equal(t, event.AlertTypeInfo, e.AlertType)
	assert.Equal(t, "", e.AggregationKey)
	assert.Equal(t, "", e.SourceTypeName)
	assert.Equal(t, "", e.EventType)
	assert.Equal(t, "", e.OriginInfo.ContainerIDFromSocket)
	assert.Equal(t, "", e.OriginInfo.LocalData.PodUID)
	assert.Equal(t, "", e.OriginInfo.LocalData.ContainerID)
}

func TestConvertEventError(t *testing.T) {
	conf := enrichConfig{
		defaultHostname: "default-hostname",
	}
	// missing length header
	_, err := parseAndEnrichEventMessage(t, []byte("_e:title|text"), conf)
	assert.Error(t, err)

	// greater length than packet
	_, err = parseAndEnrichEventMessage(t, []byte("_e{10,10}:title|text"), conf)
	assert.Error(t, err)

	// zero length
	_, err = parseAndEnrichEventMessage(t, []byte("_e{0,0}:a|a"), conf)
	assert.Error(t, err)

	// missing title or text length
	_, err = parseAndEnrichEventMessage(t, []byte("_e{5555:title|text"), conf)
	assert.Error(t, err)

	// missing wrong len format
	_, err = parseAndEnrichEventMessage(t, []byte("_e{a,1}:title|text"), conf)
	assert.Error(t, err)

	_, err = parseAndEnrichEventMessage(t, []byte("_e{1,a}:title|text"), conf)
	assert.Error(t, err)

	// missing title or text length
	_, err = parseAndEnrichEventMessage(t, []byte("_e{5,}:title|text"), conf)
	assert.Error(t, err)

	_, err = parseAndEnrichEventMessage(t, []byte("_e{,4}:title|text"), conf)
	assert.Error(t, err)

	_, err = parseAndEnrichEventMessage(t, []byte("_e{}:title|text"), conf)
	assert.Error(t, err)

	_, err = parseAndEnrichEventMessage(t, []byte("_e{,}:title|text"), conf)
	assert.Error(t, err)

	// not enough information
	_, err = parseAndEnrichEventMessage(t, []byte("_e|text"), conf)
	assert.Error(t, err)

	_, err = parseAndEnrichEventMessage(t, []byte("_e:|text"), conf)
	assert.Error(t, err)

	// invalid timestamp
	_, err = parseAndEnrichEventMessage(t, []byte("_e{5,4}:title|text|d:abc"), conf)
	assert.NoError(t, err)

	// invalid priority
	_, err = parseAndEnrichEventMessage(t, []byte("_e{5,4}:title|text|p:urgent"), conf)
	assert.NoError(t, err)

	// invalid priority
	_, err = parseAndEnrichEventMessage(t, []byte("_e{5,4}:title|text|p:urgent"), conf)
	assert.NoError(t, err)

	// invalid alert type
	_, err = parseAndEnrichEventMessage(t, []byte("_e{5,4}:title|text|t:test"), conf)
	assert.NoError(t, err)

	// unknown metadata
	_, err = parseAndEnrichEventMessage(t, []byte("_e{5,4}:title|text|x:1234"), conf)
	assert.NoError(t, err)
}

func TestConvertEventMetadataTimestamp(t *testing.T) {
	conf := enrichConfig{
		defaultHostname: "default-hostname",
	}
	e, err := parseAndEnrichEventMessage(t, []byte("_e{10,9}:test title|test text|d:21"), conf)

	require.Nil(t, err)
	assert.Equal(t, "test title", e.Title)
	assert.Equal(t, "test text", e.Text)
	assert.Equal(t, int64(21), e.Ts)
	assert.Equal(t, event.PriorityNormal, e.Priority)
	assert.Equal(t, "default-hostname", e.Host)
	assert.Equal(t, []string(nil), e.Tags)
	assert.Equal(t, event.AlertTypeInfo, e.AlertType)
	assert.Equal(t, "", e.AggregationKey)
	assert.Equal(t, "", e.SourceTypeName)
	assert.Equal(t, "", e.EventType)
	assert.Equal(t, "", e.OriginInfo.ContainerIDFromSocket)
	assert.Equal(t, "", e.OriginInfo.LocalData.PodUID)
	assert.Equal(t, "", e.OriginInfo.LocalData.ContainerID)
}

func TestConvertEventMetadataPriority(t *testing.T) {
	conf := enrichConfig{
		defaultHostname: "default-hostname",
	}
	e, err := parseAndEnrichEventMessage(t, []byte("_e{10,9}:test title|test text|p:low"), conf)

	require.Nil(t, err)
	assert.Equal(t, "test title", e.Title)
	assert.Equal(t, "test text", e.Text)
	assert.Equal(t, int64(0), e.Ts)
	assert.Equal(t, event.PriorityLow, e.Priority)
	assert.Equal(t, "default-hostname", e.Host)
	assert.Equal(t, []string(nil), e.Tags)
	assert.Equal(t, event.AlertTypeInfo, e.AlertType)
	assert.Equal(t, "", e.AggregationKey)
	assert.Equal(t, "", e.SourceTypeName)
	assert.Equal(t, "", e.EventType)
	assert.Equal(t, "", e.OriginInfo.ContainerIDFromSocket)
	assert.Equal(t, "", e.OriginInfo.LocalData.PodUID)
	assert.Equal(t, "", e.OriginInfo.LocalData.ContainerID)
}

func TestConvertEventMetadataHostname(t *testing.T) {
	conf := enrichConfig{
		defaultHostname: "default-hostname",
	}
	e, err := parseAndEnrichEventMessage(t, []byte("_e{10,9}:test title|test text|h:localhost"), conf)

	require.Nil(t, err)
	assert.Equal(t, "test title", e.Title)
	assert.Equal(t, "test text", e.Text)
	assert.Equal(t, int64(0), e.Ts)
	assert.Equal(t, event.PriorityNormal, e.Priority)
	assert.Equal(t, "localhost", e.Host)
	assert.Equal(t, []string(nil), e.Tags)
	assert.Equal(t, event.AlertTypeInfo, e.AlertType)
	assert.Equal(t, "", e.AggregationKey)
	assert.Equal(t, "", e.SourceTypeName)
	assert.Equal(t, "", e.EventType)
	assert.Equal(t, "", e.OriginInfo.ContainerIDFromSocket)
	assert.Equal(t, "", e.OriginInfo.LocalData.PodUID)
	assert.Equal(t, "", e.OriginInfo.LocalData.ContainerID)
}

func TestConvertEventMetadataHostnameInTag(t *testing.T) {
	conf := enrichConfig{
		defaultHostname: "default-hostname",
	}
	e, err := parseAndEnrichEventMessage(t, []byte("_e{10,9}:test title|test text|#host:localhost"), conf)

	require.Nil(t, err)
	assert.Equal(t, "test title", e.Title)
	assert.Equal(t, "test text", e.Text)
	assert.Equal(t, int64(0), e.Ts)
	assert.Equal(t, event.PriorityNormal, e.Priority)
	assert.Equal(t, "localhost", e.Host)
	assert.Equal(t, []string{}, e.Tags)
	assert.Equal(t, event.AlertTypeInfo, e.AlertType)
	assert.Equal(t, "", e.AggregationKey)
	assert.Equal(t, "", e.SourceTypeName)
	assert.Equal(t, "", e.EventType)
	assert.Equal(t, "", e.OriginInfo.ContainerIDFromSocket)
	assert.Equal(t, "", e.OriginInfo.LocalData.PodUID)
	assert.Equal(t, "", e.OriginInfo.LocalData.ContainerID)
}

func TestConvertEventMetadataEmptyHostTag(t *testing.T) {
	conf := enrichConfig{
		defaultHostname: "default-hostname",
	}
	e, err := parseAndEnrichEventMessage(t, []byte("_e{10,9}:test title|test text|#host:,other:tag"), conf)

	require.Nil(t, err)
	assert.Equal(t, "test title", e.Title)
	assert.Equal(t, "test text", e.Text)
	assert.Equal(t, int64(0), e.Ts)
	assert.Equal(t, event.PriorityNormal, e.Priority)
	assert.Equal(t, "", e.Host)
	assert.Equal(t, []string{"other:tag"}, e.Tags)
	assert.Equal(t, event.AlertTypeInfo, e.AlertType)
	assert.Equal(t, "", e.AggregationKey)
	assert.Equal(t, "", e.SourceTypeName)
	assert.Equal(t, "", e.EventType)
	assert.Equal(t, "", e.OriginInfo.ContainerIDFromSocket)
	assert.Equal(t, "", e.OriginInfo.LocalData.PodUID)
	assert.Equal(t, "", e.OriginInfo.LocalData.ContainerID)
}

func TestConvertEventMetadataAlertType(t *testing.T) {
	conf := enrichConfig{
		defaultHostname: "default-hostname",
	}
	e, err := parseAndEnrichEventMessage(t, []byte("_e{10,9}:test title|test text|t:warning"), conf)

	require.Nil(t, err)
	assert.Equal(t, "test title", e.Title)
	assert.Equal(t, "test text", e.Text)
	assert.Equal(t, int64(0), e.Ts)
	assert.Equal(t, event.PriorityNormal, e.Priority)
	assert.Equal(t, "default-hostname", e.Host)
	assert.Equal(t, []string(nil), e.Tags)
	assert.Equal(t, event.AlertTypeWarning, e.AlertType)
	assert.Equal(t, "", e.AggregationKey)
	assert.Equal(t, "", e.SourceTypeName)
	assert.Equal(t, "", e.EventType)
	assert.Equal(t, "", e.OriginInfo.ContainerIDFromSocket)
	assert.Equal(t, "", e.OriginInfo.LocalData.PodUID)
	assert.Equal(t, "", e.OriginInfo.LocalData.ContainerID)
}

func TestConvertEventMetadataAggregatioKey(t *testing.T) {
	conf := enrichConfig{
		defaultHostname: "default-hostname",
	}
	e, err := parseAndEnrichEventMessage(t, []byte("_e{10,9}:test title|test text|k:some aggregation key"), conf)

	require.Nil(t, err)
	assert.Equal(t, "test title", e.Title)
	assert.Equal(t, "test text", e.Text)
	assert.Equal(t, int64(0), e.Ts)
	assert.Equal(t, event.PriorityNormal, e.Priority)
	assert.Equal(t, "default-hostname", e.Host)
	assert.Equal(t, []string(nil), e.Tags)
	assert.Equal(t, event.AlertTypeInfo, e.AlertType)
	assert.Equal(t, "some aggregation key", e.AggregationKey)
	assert.Equal(t, "", e.SourceTypeName)
	assert.Equal(t, "", e.EventType)
	assert.Equal(t, "", e.OriginInfo.ContainerIDFromSocket)
	assert.Equal(t, "", e.OriginInfo.LocalData.PodUID)
	assert.Equal(t, "", e.OriginInfo.LocalData.ContainerID)
}

func TestConvertEventMetadataSourceType(t *testing.T) {
	conf := enrichConfig{
		defaultHostname: "default-hostname",
	}
	e, err := parseAndEnrichEventMessage(t, []byte("_e{10,9}:test title|test text|s:this is the source"), conf)

	require.Nil(t, err)
	assert.Equal(t, "test title", e.Title)
	assert.Equal(t, "test text", e.Text)
	assert.Equal(t, int64(0), e.Ts)
	assert.Equal(t, event.PriorityNormal, e.Priority)
	assert.Equal(t, "default-hostname", e.Host)
	assert.Equal(t, []string(nil), e.Tags)
	assert.Equal(t, event.AlertTypeInfo, e.AlertType)
	assert.Equal(t, "", e.AggregationKey)
	assert.Equal(t, "this is the source", e.SourceTypeName)
	assert.Equal(t, "", e.EventType)
	assert.Equal(t, "", e.OriginInfo.ContainerIDFromSocket)
	assert.Equal(t, "", e.OriginInfo.LocalData.PodUID)
	assert.Equal(t, "", e.OriginInfo.LocalData.ContainerID)
}

func TestConvertEventMetadataTags(t *testing.T) {
	conf := enrichConfig{
		defaultHostname: "default-hostname",
	}
	e, err := parseAndEnrichEventMessage(t, []byte("_e{10,9}:test title|test text|#tag1,tag2:test"), conf)

	require.Nil(t, err)
	assert.Equal(t, "test title", e.Title)
	assert.Equal(t, "test text", e.Text)
	assert.Equal(t, int64(0), e.Ts)
	assert.Equal(t, event.PriorityNormal, e.Priority)
	assert.Equal(t, "default-hostname", e.Host)
	assert.Equal(t, []string{"tag1", "tag2:test"}, e.Tags)
	assert.Equal(t, event.AlertTypeInfo, e.AlertType)
	assert.Equal(t, "", e.AggregationKey)
	assert.Equal(t, "", e.SourceTypeName)
	assert.Equal(t, "", e.EventType)
	assert.Equal(t, "", e.OriginInfo.ContainerIDFromSocket)
	assert.Equal(t, "", e.OriginInfo.LocalData.PodUID)
	assert.Equal(t, "", e.OriginInfo.LocalData.ContainerID)
}

func TestConvertEventMetadataMultiple(t *testing.T) {
	conf := enrichConfig{
		defaultHostname: "default-hostname",
	}
	e, err := parseAndEnrichEventMessage(t, []byte("_e{10,9}:test title|test text|t:warning|d:12345|p:low|h:some.host|k:aggKey|s:source test|#tag1,tag2:test"), conf)

	require.Nil(t, err)
	assert.Equal(t, "test title", e.Title)
	assert.Equal(t, "test text", e.Text)
	assert.Equal(t, int64(12345), e.Ts)
	assert.Equal(t, event.PriorityLow, e.Priority)
	assert.Equal(t, "some.host", e.Host)
	assert.Equal(t, []string{"tag1", "tag2:test"}, e.Tags)
	assert.Equal(t, event.AlertTypeWarning, e.AlertType)
	assert.Equal(t, "aggKey", e.AggregationKey)
	assert.Equal(t, "source test", e.SourceTypeName)
	assert.Equal(t, "", e.EventType)
	assert.Equal(t, "", e.OriginInfo.ContainerIDFromSocket)
	assert.Equal(t, "", e.OriginInfo.LocalData.PodUID)
	assert.Equal(t, "", e.OriginInfo.LocalData.ContainerID)
}

func TestEventOriginTag(t *testing.T) {
	conf := enrichConfig{
		defaultHostname: "default-hostname",
	}
	e, err := parseAndEnrichEventMessage(t, []byte("_e{10,9}:test title|test text|t:warning|d:12345|p:low|h:some.host|k:aggKey|s:source test|#tag1,tag2:test,dd.internal.entity_id:testID"), conf)

	require.Nil(t, err)
	assert.Equal(t, "test title", e.Title)
	assert.Equal(t, "test text", e.Text)
	assert.Equal(t, int64(12345), e.Ts)
	assert.Equal(t, event.PriorityLow, e.Priority)
	assert.Equal(t, "some.host", e.Host)
	assert.Equal(t, []string{"tag1", "tag2:test"}, e.Tags)
	assert.Equal(t, event.AlertTypeWarning, e.AlertType)
	assert.Equal(t, "aggKey", e.AggregationKey)
	assert.Equal(t, "source test", e.SourceTypeName)
	assert.Equal(t, "", e.EventType)
	assert.Equal(t, "", e.OriginInfo.ContainerIDFromSocket)
	assert.Equal(t, "testID", e.OriginInfo.LocalData.PodUID)
	assert.Equal(t, "", e.OriginInfo.LocalData.ContainerID)

}
func TestConvertNamespace(t *testing.T) {
	conf := enrichConfig{
		metricPrefix:    "testNamespace.",
		defaultHostname: "default-hostname",
	}
	parsed, err := parseAndEnrichSingleMetricMessage(t, []byte("daemon:21|ms"), conf)

	assert.NoError(t, err)

	assert.Equal(t, "testNamespace.daemon", parsed.Name)
	assert.Equal(t, "default-hostname", parsed.Host)
}

func TestConvertNamespaceBlacklist(t *testing.T) {
	conf := enrichConfig{
		metricPrefix:          "testNamespace.",
		metricPrefixBlacklist: []string{"datadog.agent"},
		defaultHostname:       "default-hostname",
	}

	parsed, err := parseAndEnrichSingleMetricMessage(t, []byte("datadog.agent.daemon:21|ms"), conf)

	assert.NoError(t, err)

	assert.Equal(t, "datadog.agent.daemon", parsed.Name)
	assert.Equal(t, "default-hostname", parsed.Host)
}

func TestMetricFilterListShouldBlock(t *testing.T) {
	message := []byte("custom.metric.a:21|ms")
	filter := metricname.NewMatcher([]string{"custom.metric.a", "custom.metric.b"}, false)
	conf := enrichConfig{
		defaultHostname: "default",
	}

	deps := newServerDeps(t)
	stringInternerTelemetry := newSiTelemetry(false, deps.Telemetry)
	parser := newParser(deps.Config, newFloat64ListPool(deps.Config, deps.Telemetry), 1, deps.WMeta, stringInternerTelemetry, newInputLogLimit())
	parsed, err := parser.parseMetricSample(message)
	assert.NoError(t, err)
	samples := []metrics.MetricSample{}
	samples = enrichMetricSample(samples, parsed, "", 0, "", conf, &filter)

	assert.Equal(t, 0, len(samples))
}

func TestMetricFilterListPrefixEntry(t *testing.T) {
	filter, dropped := metricname.NewMatcherWithPrefixRules(
		[]string{"other.metric"},
		false,
		[]metricname.PrefixRule{{Prefix: "custom.metric."}},
	)
	assert.Empty(t, dropped)
	conf := enrichConfig{
		defaultHostname: "default",
	}

	deps := newServerDeps(t)
	stringInternerTelemetry := newSiTelemetry(false, deps.Telemetry)
	parser := newParser(deps.Config, newFloat64ListPool(deps.Config, deps.Telemetry), 1, deps.WMeta, stringInternerTelemetry, newInputLogLimit())

	enrich := func(t *testing.T, message string) []metrics.MetricSample {
		t.Helper()
		parsed, err := parser.parseMetricSample([]byte(message))
		assert.NoError(t, err)
		return enrichMetricSample([]metrics.MetricSample{}, parsed, "", 0, "", conf, &filter)
	}

	assert.Empty(t, enrich(t, "custom.metric.a:21|ms"), "prefix entry should block")
	assert.Empty(t, enrich(t, "custom.metric.:21|ms"), "prefix entry should block the prefix itself")
	assert.Empty(t, enrich(t, "other.metric:21|ms"), "exact entry should block")
	assert.Len(t, enrich(t, "custom.metric:21|ms"), 1, "shorter than the prefix, should not block")
	assert.Len(t, enrich(t, "other.metric.a:21|ms"), 1, "exact entry should not block by prefix")
}

// The listener sees a histogram under its base name, but the stored series
// are the aggregates (`.avg`, `.max`, ...). An except_prefix naming the
// histogram's own family (`custom.histogram.`) cannot match the base name, so
// the listener must leave histograms to the time sampler, which filters the
// aggregate names. Otherwise every aggregate the exception allows is dropped.
func TestMetricFilterListPrefixEntryExceptHistogramAggregates(t *testing.T) {
	filter, dropped := metricname.NewMatcherWithPrefixRules(
		nil,
		false,
		[]metricname.PrefixRule{{
			Prefix:       "custom.",
			ExceptPrefix: []string{"custom.histogram."},
		}},
	)
	assert.Empty(t, dropped)
	conf := enrichConfig{
		defaultHostname: "default",
	}

	deps := newServerDeps(t)
	stringInternerTelemetry := newSiTelemetry(false, deps.Telemetry)
	parser := newParser(deps.Config, newFloat64ListPool(deps.Config, deps.Telemetry), 1, deps.WMeta, stringInternerTelemetry, newInputLogLimit())

	enrich := func(t *testing.T, message string) []metrics.MetricSample {
		t.Helper()
		parsed, err := parser.parseMetricSample([]byte(message))
		require.NoError(t, err)
		return enrichMetricSample([]metrics.MetricSample{}, parsed, "", 0, "", conf, &filter)
	}

	assert.Len(t, enrich(t, "custom.histogram:21|h"), 1, "histogram aggregates are excepted, should not block")
	assert.Len(t, enrich(t, "custom.histogram:21|ms"), 1, "timing aggregates are excepted, should not block")
	assert.Empty(t, enrich(t, "custom.histogram:21|d"), "distributions are stored under their own name, should block")
	assert.Empty(t, enrich(t, "custom.histogram:21|g"), "gauges are stored under their own name, should block")
	assert.Len(t, enrich(t, "custom.histogram.a:21|g"), 1, "excepted by prefix, should not block")
}

func TestServerlessModeShouldSetEmptyHostname(t *testing.T) {
	conf := enrichConfig{
		serverlessMode:  true,
		defaultHostname: "default",
	}

	message := []byte("custom.metric.a:21|ms")
	deps := newServerDeps(t)
	stringInternerTelemetry := newSiTelemetry(false, deps.Telemetry)
	parser := newParser(deps.Config, newFloat64ListPool(deps.Config, deps.Telemetry), 1, deps.WMeta, stringInternerTelemetry, newInputLogLimit())
	parsed, err := parser.parseMetricSample(message)
	assert.NoError(t, err)
	samples := []metrics.MetricSample{}
	samples = enrichMetricSample(samples, parsed, "", 0, "", conf, nil)

	assert.Equal(t, 1, len(samples))
	assert.Equal(t, "", samples[0].Host)
}

func TestMetricFilterListShouldNotBlock(t *testing.T) {
	message := []byte("custom.metric.a:21|ms")
	filterList := metricname.NewMatcher([]string{"custom.metric.b", "custom.metric.c"}, false)
	conf := enrichConfig{
		defaultHostname: "default",
	}
	deps := newServerDeps(t)
	stringInternerTelemetry := newSiTelemetry(false, deps.Telemetry)
	parser := newParser(deps.Config, newFloat64ListPool(deps.Config, deps.Telemetry), 1, deps.WMeta, stringInternerTelemetry, newInputLogLimit())
	parsed, err := parser.parseMetricSample(message)
	assert.NoError(t, err)
	samples := []metrics.MetricSample{}
	samples = enrichMetricSample(samples, parsed, "", 0, "", conf, &filterList)

	assert.Equal(t, 1, len(samples))
}

func TestConvertEntityOriginDetectionNoTags(t *testing.T) {
	conf := enrichConfig{
		defaultHostname: "default-hostname",
	}
	parsed, err := parseAndEnrichSingleMetricMessage(t, []byte("daemon:666|g|#sometag1:somevalue1,host:my-hostname,dd.internal.entity_id:foo,sometag2:somevalue2"), conf)
	assert.NoError(t, err)

	assert.Equal(t, "daemon", parsed.Name)
	assert.InEpsilon(t, 666.0, parsed.Value, epsilon)
	assert.Equal(t, metrics.GaugeType, parsed.Mtype)
	require.Equal(t, 2, len(parsed.Tags))
	assert.Equal(t, "sometag1:somevalue1", parsed.Tags[0])
	assert.Equal(t, "sometag2:somevalue2", parsed.Tags[1])
	assert.Equal(t, "my-hostname", parsed.Host)
	assert.Equal(t, "", parsed.OriginInfo.ContainerIDFromSocket)
	assert.Equal(t, "foo", parsed.OriginInfo.LocalData.PodUID)
	assert.Equal(t, "", parsed.OriginInfo.LocalData.ContainerID)
	assert.InEpsilon(t, 1.0, parsed.SampleRate, epsilon)
}

func TestConvertEntityOriginDetectionTags(t *testing.T) {
	conf := enrichConfig{
		defaultHostname: "default-hostname",
	}
	parsed, err := parseAndEnrichSingleMetricMessage(t, []byte("daemon:666|g|#sometag1:somevalue1,host:my-hostname,dd.internal.entity_id:foo,sometag2:somevalue2"), conf)
	assert.NoError(t, err)

	assert.Equal(t, "daemon", parsed.Name)
	assert.InEpsilon(t, 666.0, parsed.Value, epsilon)
	assert.Equal(t, metrics.GaugeType, parsed.Mtype)
	require.Equal(t, 2, len(parsed.Tags))
	assert.ElementsMatch(t, []string{"sometag1:somevalue1", "sometag2:somevalue2"}, parsed.Tags)
	assert.Equal(t, "my-hostname", parsed.Host)
	assert.Equal(t, "", parsed.OriginInfo.ContainerIDFromSocket)
	assert.Equal(t, "foo", parsed.OriginInfo.LocalData.PodUID)
	assert.Equal(t, "", parsed.OriginInfo.LocalData.ContainerID)
	assert.InEpsilon(t, 1.0, parsed.SampleRate, epsilon)
}

func TestConvertEntityOriginDetectionTagsError(t *testing.T) {
	conf := enrichConfig{
		defaultHostname: "default-hostname",
	}
	parsed, err := parseAndEnrichSingleMetricMessage(t, []byte("daemon:666|g|#sometag1:somevalue1,host:my-hostname,dd.internal.entity_id:foo,sometag2:somevalue2"), conf)
	assert.NoError(t, err)

	assert.Equal(t, "daemon", parsed.Name)
	assert.InEpsilon(t, 666.0, parsed.Value, epsilon)
	assert.Equal(t, metrics.GaugeType, parsed.Mtype)
	require.Equal(t, 2, len(parsed.Tags))
	assert.Equal(t, "sometag1:somevalue1", parsed.Tags[0])
	assert.Equal(t, "sometag2:somevalue2", parsed.Tags[1])
	assert.Equal(t, "my-hostname", parsed.Host)
	assert.Equal(t, "", parsed.OriginInfo.ContainerIDFromSocket)
	assert.Equal(t, "foo", parsed.OriginInfo.LocalData.PodUID)
	assert.Equal(t, "", parsed.OriginInfo.LocalData.ContainerID)
	assert.InEpsilon(t, 1.0, parsed.SampleRate, epsilon)
}

func TestEnrichTags(t *testing.T) {
	type args struct {
		tags          []string
		originFromUDS string
		originFromMsg []byte
		localData     origindetection.LocalData
		externalData  origindetection.ExternalData
		cardinality   string
		conf          enrichConfig
	}
	tests := []struct {
		name               string
		args               args
		wantedTags         []string
		wantedHost         string
		wantedOrigin       taggertypes.OriginInfo
		wantedMetricSource metrics.MetricSource
	}{
		{
			name: "empty tags, host=foo",
			args: args{
				originFromUDS: "",
				localData:     origindetection.LocalData{},
				externalData:  origindetection.ExternalData{},
				conf: enrichConfig{
					defaultHostname:           "foo",
					entityIDPrecedenceEnabled: true,
				},
			},
			wantedTags:         nil,
			wantedHost:         "foo",
			wantedOrigin:       taggertypes.OriginInfo{},
			wantedMetricSource: metrics.MetricSourceDogstatsd,
		},
		{
			name: "entityId not present, host=foo, should return origin tags",
			args: args{
				tags:          []string{"env:prod"},
				originFromUDS: "originID",
				localData:     origindetection.LocalData{},
				externalData:  origindetection.ExternalData{},
				conf: enrichConfig{
					defaultHostname:           "foo",
					entityIDPrecedenceEnabled: true,
				},
			},
			wantedTags:         []string{"env:prod"},
			wantedHost:         "foo",
			wantedOrigin:       taggertypes.OriginInfo{ContainerIDFromSocket: "originID"},
			wantedMetricSource: metrics.MetricSourceDogstatsd,
		},
		{
			name: "entityId not present, host=foo, empty tags list, should return origin tags",
			args: args{
				tags:          nil,
				originFromUDS: "originID",
				localData:     origindetection.LocalData{},
				externalData:  origindetection.ExternalData{},
				conf: enrichConfig{
					defaultHostname:           "foo",
					entityIDPrecedenceEnabled: true,
				},
			},
			wantedTags:         nil,
			wantedHost:         "foo",
			wantedOrigin:       taggertypes.OriginInfo{ContainerIDFromSocket: "originID"},
			wantedMetricSource: metrics.MetricSourceDogstatsd,
		},
		{
			name: "entityId present, host=foo, should not return origin tags",
			args: args{
				tags:          []string{"env:prod", fmt.Sprintf("%s%s", entityIDTagPrefix, "my-id")},
				originFromUDS: "originID",
				localData:     origindetection.LocalData{},
				externalData:  origindetection.ExternalData{},
				conf: enrichConfig{
					defaultHostname:           "foo",
					entityIDPrecedenceEnabled: true,
				},
			},
			wantedTags: []string{"env:prod"},
			wantedHost: "foo",
			wantedOrigin: taggertypes.OriginInfo{
				ContainerIDFromSocket: "originID",
				LocalData: origindetection.LocalData{
					PodUID: "my-id",
				},
			},
			wantedMetricSource: metrics.MetricSourceDogstatsd,
		},
		{
			name: "entityId=none present, host=foo, should not call the originFromUDSFunc()",
			args: args{
				tags:          []string{"env:prod", fmt.Sprintf("%s%s", entityIDTagPrefix, "none")},
				originFromUDS: "originID",
				localData:     origindetection.LocalData{},
				externalData:  origindetection.ExternalData{},
				conf: enrichConfig{
					defaultHostname:           "foo",
					entityIDPrecedenceEnabled: true,
				},
			},
			wantedTags: []string{"env:prod"},
			wantedHost: "foo",
			wantedOrigin: taggertypes.OriginInfo{
				ContainerIDFromSocket: "originID",
				LocalData: origindetection.LocalData{
					PodUID: "none",
				},
			},
			wantedMetricSource: metrics.MetricSourceDogstatsd,
		},
		{
			name: "entityId=42 present entityIDPrecendenceEnabled=false, host=foo, should call the originFromUDSFunc()",
			args: args{
				tags:          []string{"env:prod", fmt.Sprintf("%s%s", entityIDTagPrefix, "42")},
				originFromUDS: "originID",
				localData:     origindetection.LocalData{},
				externalData:  origindetection.ExternalData{},
				conf: enrichConfig{
					defaultHostname:           "foo",
					entityIDPrecedenceEnabled: false,
				},
			},
			wantedTags: []string{"env:prod"},
			wantedHost: "foo",
			wantedOrigin: taggertypes.OriginInfo{
				ContainerIDFromSocket: "originID",
				LocalData: origindetection.LocalData{
					PodUID: "42",
				},
			},
			wantedMetricSource: metrics.MetricSourceDogstatsd,
		},
		{
			name: "entityId=42 cardinality=high present entityIDPrecendenceEnabled=false, host=foo, should call the originFromUDSFunc()",
			args: args{
				tags:          []string{"env:prod", fmt.Sprintf("%s%s", entityIDTagPrefix, "42"), CardinalityTagPrefix + types.HighCardinalityString},
				originFromUDS: "originID",
				localData:     origindetection.LocalData{},
				externalData:  origindetection.ExternalData{},
				conf: enrichConfig{
					defaultHostname:           "foo",
					entityIDPrecedenceEnabled: false,
				},
			},
			wantedTags: []string{"env:prod"},
			wantedHost: "foo",
			wantedOrigin: taggertypes.OriginInfo{
				ContainerIDFromSocket: "originID",
				LocalData: origindetection.LocalData{
					PodUID: "42",
				},
				Cardinality: "high",
			},
			wantedMetricSource: metrics.MetricSourceDogstatsd,
		},
		{
			name: "entityId=42 cardinality=orchestrator present entityIDPrecendenceEnabled=false, host=foo, should call the originFromUDSFunc()",
			args: args{
				tags:          []string{"env:prod", fmt.Sprintf("%s%s", entityIDTagPrefix, "42"), CardinalityTagPrefix + types.OrchestratorCardinalityString},
				originFromUDS: "originID",
				localData:     origindetection.LocalData{},
				externalData:  origindetection.ExternalData{},
				conf: enrichConfig{
					defaultHostname:           "foo",
					entityIDPrecedenceEnabled: false,
				},
			},
			wantedTags: []string{"env:prod"},
			wantedHost: "foo",
			wantedOrigin: taggertypes.OriginInfo{
				ContainerIDFromSocket: "originID",
				LocalData: origindetection.LocalData{
					PodUID: "42",
				},
				Cardinality: "orchestrator",
			},
			wantedMetricSource: metrics.MetricSourceDogstatsd,
		},
		{
			name: "entityId=42 cardinality=low present entityIDPrecendenceEnabled=false, host=foo, should call the originFromUDSFunc()",
			args: args{
				tags:          []string{"env:prod", fmt.Sprintf("%s%s", entityIDTagPrefix, "42"), CardinalityTagPrefix + types.LowCardinalityString},
				originFromUDS: "originID",
				localData:     origindetection.LocalData{},
				externalData:  origindetection.ExternalData{},
				conf: enrichConfig{
					defaultHostname:           "foo",
					entityIDPrecedenceEnabled: false,
				},
			},
			wantedTags: []string{"env:prod"},
			wantedHost: "foo",
			wantedOrigin: taggertypes.OriginInfo{
				ContainerIDFromSocket: "originID",
				LocalData: origindetection.LocalData{
					PodUID: "42",
				},
				Cardinality: "low",
			},
			wantedMetricSource: metrics.MetricSourceDogstatsd,
		},
		{
			name: "entityId=42 cardinality=unknown present entityIDPrecendenceEnabled=false, host=foo, should call the originFromUDSFunc()",
			args: args{
				tags:          []string{"env:prod", fmt.Sprintf("%s%s", entityIDTagPrefix, "42"), CardinalityTagPrefix + types.UnknownCardinalityString},
				originFromUDS: "originID",
				localData:     origindetection.LocalData{},
				externalData:  origindetection.ExternalData{},
				conf: enrichConfig{
					defaultHostname:           "foo",
					entityIDPrecedenceEnabled: false,
				},
			},
			wantedTags: []string{"env:prod"},
			wantedHost: "foo",
			wantedOrigin: taggertypes.OriginInfo{
				ContainerIDFromSocket: "originID",
				LocalData: origindetection.LocalData{
					PodUID: "42",
				},
				Cardinality: "unknown",
			},
			wantedMetricSource: metrics.MetricSourceDogstatsd,
		},
		{
			name: "entityId=42 cardinality='' present entityIDPrecendenceEnabled=false, host=foo, should call the originFromUDSFunc()",
			args: args{
				tags:          []string{"env:prod", fmt.Sprintf("%s%s", entityIDTagPrefix, "42"), CardinalityTagPrefix},
				originFromUDS: "originID",
				localData:     origindetection.LocalData{},
				externalData:  origindetection.ExternalData{},
				conf: enrichConfig{
					defaultHostname:           "foo",
					entityIDPrecedenceEnabled: false,
				},
			},
			wantedTags: []string{"env:prod"},
			wantedHost: "foo",
			wantedOrigin: taggertypes.OriginInfo{
				ContainerIDFromSocket: "originID",
				LocalData: origindetection.LocalData{
					PodUID: "42",
				},
				Cardinality: "",
			},
			wantedMetricSource: metrics.MetricSourceDogstatsd,
		},
		{
			name: "entity_id=pod-uid, originFromMsg=container-id, should consider entity_id",
			args: args{
				tags:          []string{"env:prod", "dd.internal.entity_id:pod-uid"},
				originFromUDS: "originID",
				originFromMsg: []byte("container-id"),
				localData: origindetection.LocalData{
					ContainerID: "container-id",
				},
				externalData: origindetection.ExternalData{},
				conf: enrichConfig{
					defaultHostname: "foo",
				},
			},
			wantedTags: []string{"env:prod"},
			wantedHost: "foo",
			wantedOrigin: taggertypes.OriginInfo{
				ContainerIDFromSocket: "originID",
				LocalData: origindetection.LocalData{
					ContainerID: "container-id",
					PodUID:      "pod-uid",
				},
			},
			wantedMetricSource: metrics.MetricSourceDogstatsd,
		},
		{
			name: "no entity_id, originFromMsg=container-id, should consider originFromMsg",
			args: args{
				tags:          []string{"env:prod"},
				originFromUDS: "originID",
				originFromMsg: []byte("container-id"),
				localData: origindetection.LocalData{
					ContainerID: "container-id",
				},
				externalData: origindetection.ExternalData{},
				conf: enrichConfig{
					defaultHostname: "foo",
				},
			},
			wantedTags: []string{"env:prod"},
			wantedHost: "foo",
			wantedOrigin: taggertypes.OriginInfo{
				ContainerIDFromSocket: "originID",
				LocalData: origindetection.LocalData{
					ContainerID: "container-id",
				},
			},
			wantedMetricSource: metrics.MetricSourceDogstatsd,
		},
		{
			name: "only external data",
			args: args{
				tags:          []string{"env:prod"},
				originFromUDS: "",
				externalData: origindetection.ExternalData{
					Init:          false,
					ContainerName: "container_name",
					PodUID:        "pod_uid",
				},
				conf: enrichConfig{
					defaultHostname: "foo",
				},
			},
			wantedTags: []string{"env:prod"},
			wantedHost: "foo",
			wantedOrigin: taggertypes.OriginInfo{
				ExternalData: origindetection.ExternalData{
					Init:          false,
					ContainerName: "container_name",
					PodUID:        "pod_uid",
				}},
			wantedMetricSource: metrics.MetricSourceDogstatsd,
		},
		{
			name: "external data with entity_id=pod-uid and originFromMsg=container-id",
			args: args{
				tags:          []string{"env:prod", "dd.internal.entity_id:pod-uid"},
				originFromUDS: "originID",
				originFromMsg: []byte("container-id"),
				localData: origindetection.LocalData{
					ContainerID: "container-id",
				},
				externalData: origindetection.ExternalData{
					Init:          false,
					ContainerName: "container_name",
					PodUID:        "pod_uid",
				},
				conf: enrichConfig{
					defaultHostname: "foo",
				},
			},
			wantedTags: []string{"env:prod"},
			wantedHost: "foo",
			wantedOrigin: taggertypes.OriginInfo{
				ContainerIDFromSocket: "originID",
				LocalData: origindetection.LocalData{
					ContainerID: "container-id",
					PodUID:      "pod-uid",
				},
				ExternalData: origindetection.ExternalData{
					Init:          false,
					ContainerName: "container_name",
					PodUID:        "pod_uid",
				},
			},
			wantedMetricSource: metrics.MetricSourceDogstatsd,
		},
		{
			name: "cardinality field as none",
			args: args{
				cardinality: types.NoneCardinalityString,
			},
			wantedTags: nil,
			wantedOrigin: taggertypes.OriginInfo{
				Cardinality: "none",
			},
			wantedMetricSource: metrics.MetricSourceDogstatsd,
		},
		{
			name: "cardinality field as high",
			args: args{
				cardinality: types.HighCardinalityString,
			},
			wantedTags: nil,
			wantedOrigin: taggertypes.OriginInfo{
				Cardinality: "high",
			},
			wantedMetricSource: metrics.MetricSourceDogstatsd,
		},
		{
			name: "cardinality field with dd.internal.card",
			args: args{
				tags:        []string{"env:prod", "dd.internal.card:high"},
				cardinality: types.NoneCardinalityString,
			},
			wantedTags: []string{"env:prod", "dd.internal.card:high"},
			wantedOrigin: taggertypes.OriginInfo{
				Cardinality: "none",
			},
			wantedMetricSource: metrics.MetricSourceDogstatsd,
		},
	}
	for _, tt := range tests {
		tt.wantedOrigin.ProductOrigin = origindetection.ProductOriginDogStatsD

		t.Run(tt.name, func(t *testing.T) {
			tags, host, origin, metricSource, _ := extractTagsMetadata(tt.args.tags, tt.args.originFromUDS, 0, tt.args.localData, tt.args.externalData, tt.args.cardinality, tt.args.conf)
			assert.Equal(t, tt.wantedTags, tags)
			assert.Equal(t, tt.wantedHost, host)
			assert.Equal(t, tt.wantedOrigin, origin)
			assert.Equal(t, tt.wantedMetricSource, metricSource)
		})
	}
}

func TestEnrichTagsWithJMXCheckName(t *testing.T) {
	tests := []struct {
		name               string
		jmxCheckName       string
		tags               []string
		wantedTags         []string
		wantedMetricSource metrics.MetricSource
	}{
		{
			name:               "dd.internal.jmx_check_name:kafka, should give MetricSourceKafka",
			jmxCheckName:       "dd.internal.jmx_check_name:kafka",
			tags:               []string{"env:prod", "dd.internal.jmx_check_name:kafka"},
			wantedTags:         []string{"env:prod"},
			wantedMetricSource: metrics.MetricSourceKafka,
		},
		{
			name:               "dd.internal.jmx_check_name:cassandra, should give MetricSourceCassandra",
			jmxCheckName:       "dd.internal.jmx_check_name:cassandra",
			tags:               []string{"foo", "dd.internal.jmx_check_name:cassandra"},
			wantedTags:         []string{"foo"},
			wantedMetricSource: metrics.MetricSourceCassandra,
		},
		{
			name:               "dd.internal.jmx_check_name:tomcat, with jmx_domain tag should still set MetricSource",
			jmxCheckName:       "dd.internal.jmx_check_name:tomcat",
			tags:               []string{"foo", "jmx_domain:testdomain", "dd.internal.jmx_check_name:tomcat"},
			wantedTags:         []string{"foo", "jmx_domain:testdomain"},
			wantedMetricSource: metrics.MetricSourceTomcat,
		},
		{
			name:               "dd.internal.jmx_check_name:thisisacustomcheck, should give MetricSourceJmxCustom",
			jmxCheckName:       "dd.internal.jmx_check_name:thisisacustomcheck",
			tags:               []string{"env:prod", "dd.internal.jmx_check_name:thisisacustomcheck"},
			wantedTags:         []string{"env:prod"},
			wantedMetricSource: metrics.MetricSourceJmxCustom,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tags, _, _, metricSource, _ := extractTagsMetadata(tt.tags, "", 0, origindetection.LocalData{}, origindetection.ExternalData{}, "", enrichConfig{})
			assert.Equal(t, tt.wantedTags, tags)
			assert.Equal(t, tt.wantedMetricSource, metricSource)
			assert.NotContains(t, tags, tt.jmxCheckName)
		})

	}
}

func enrichConfigWithInfraTags(t *testing.T, cfg pkgconfigmodel.Reader) enrichConfig {
	t.Helper()
	return enrichConfig{defaultHostname: "h", infraTagger: infratags.NewMetricTagger(cfg)}
}

func TestEnrichMetricSampleJMXInfraTag(t *testing.T) {
	t.Run("tag JMX check in cloud_cost_only mode", func(t *testing.T) {
		cfg := configmock.New(t)
		cfg.Set("infrastructure_mode", "cloud_cost_only", pkgconfigmodel.SourceFile)
		s, err := parseAndEnrichSingleMetricMessage(t, []byte("jmx.test:1|g|#dd.internal.jmx_check_name:kafka,env:prod"), enrichConfigWithInfraTags(t, cfg))
		require.NoError(t, err)
		assert.Contains(t, s.Tags, "infra_mode:cloud_cost_only")
	})
	t.Run("no tag for plain DogStatsD in cloud_cost_only mode", func(t *testing.T) {
		cfg := configmock.New(t)
		cfg.Set("infrastructure_mode", "cloud_cost_only", pkgconfigmodel.SourceFile)
		s, err := parseAndEnrichSingleMetricMessage(t, []byte("app.custom:1|g|#env:prod"), enrichConfigWithInfraTags(t, cfg))
		require.NoError(t, err)
		assert.NotContains(t, s.Tags, "infra_mode:cloud_cost_only")
	})
	t.Run("no tag when not in a marked mode", func(t *testing.T) {
		cfg := configmock.New(t)
		cfg.Set("infrastructure_mode", "full", pkgconfigmodel.SourceFile)
		s, err := parseAndEnrichSingleMetricMessage(t, []byte("jmx.test:1|g|#dd.internal.jmx_check_name:kafka"), enrichConfigWithInfraTags(t, cfg))
		require.NoError(t, err)
		assert.NotContains(t, s.Tags, "infra_mode:cloud_cost_only")
	})
	t.Run("tag eligible JMX check in end_user_device mode", func(t *testing.T) {
		cfg := configmock.New(t)
		cfg.Set("infrastructure_mode", "end_user_device", pkgconfigmodel.SourceFile)
		s, err := parseAndEnrichSingleMetricMessage(t, []byte("jmx.test:1|g|#dd.internal.jmx_check_name:kafka,env:prod"), enrichConfigWithInfraTags(t, cfg))
		require.NoError(t, err)
		assert.Contains(t, s.Tags, "infra_mode:end_user_device")
	})
	t.Run("no tag for plain DogStatsD in end_user_device mode", func(t *testing.T) {
		cfg := configmock.New(t)
		cfg.Set("infrastructure_mode", "end_user_device", pkgconfigmodel.SourceFile)
		s, err := parseAndEnrichSingleMetricMessage(t, []byte("app.custom:1|g|#env:prod"), enrichConfigWithInfraTags(t, cfg))
		require.NoError(t, err)
		assert.NotContains(t, s.Tags, "infra_mode:end_user_device")
	})
}

// serverlessSourceCustomToRuntime runs on every metric sample in serverless mode;
// a missing case silently mis-attributes customer metrics.
func TestServerlessSourceCustomToRuntime(t *testing.T) {
	tests := []struct {
		name string
		in   metrics.MetricSource
		want metrics.MetricSource
	}{
		{"AWSMicroVMCustom remaps to runtime", metrics.MetricSourceAWSMicroVMCustom, metrics.MetricSourceAWSMicroVMRuntime},
		{"GoogleCloudRunCustom remaps to runtime", metrics.MetricSourceGoogleCloudRunCustom, metrics.MetricSourceGoogleCloudRunRuntime},
		{"AzureContainerAppCustom remaps to runtime", metrics.MetricSourceAzureContainerAppCustom, metrics.MetricSourceAzureContainerAppRuntime},
		{"AzureAppServiceCustom remaps to runtime", metrics.MetricSourceAzureAppServiceCustom, metrics.MetricSourceAzureAppServiceRuntime},
		{"AWSMicroVMRuntime is not double-remapped", metrics.MetricSourceAWSMicroVMRuntime, metrics.MetricSourceAWSMicroVMRuntime},
		{"non-serverless source is unchanged", metrics.MetricSourceJmxCustom, metrics.MetricSourceJmxCustom},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, serverlessSourceCustomToRuntime(tt.in))
		})
	}
}

func TestUnitFromMetricType(t *testing.T) {
	tests := []struct {
		name             string
		mt               metricType
		enableTimingUnit bool
		want             string
	}{
		{"timing", timingType, true, metrics.UnitMilliseconds},
		{"timing disabled", timingType, false, ""},
		{"histogram", histogramType, true, ""},
		{"gauge", gaugeType, true, ""},
		{"count", countType, true, ""},
		{"distribution disabled", distributionType, false, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, unitFromMetricType(tt.mt, tt.enableTimingUnit))
		})
	}
}

func TestEnrichTimingUnit(t *testing.T) {
	parsed, err := parseAndEnrichMultipleMetricMessage(t, []byte("daemon:1:2:3|ms"), enrichConfig{enableTimingUnit: true})
	require.NoError(t, err)
	require.Len(t, parsed, 3)
	for _, s := range parsed {
		assert.Equal(t, metrics.UnitMilliseconds, s.Unit)
	}

	parsed, err = parseAndEnrichMultipleMetricMessage(t, []byte("daemon:1:2:3|ms"), enrichConfig{enableTimingUnit: false})
	require.NoError(t, err)
	require.Len(t, parsed, 3)
	for _, s := range parsed {
		assert.Empty(t, s.Unit)
	}

	parsed, err = parseAndEnrichMultipleMetricMessage(t, []byte("daemon:666|h"), enrichConfig{enableTimingUnit: true})
	require.NoError(t, err)
	require.Len(t, parsed, 1)
	assert.Empty(t, parsed[0].Unit)
}
