// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build test && zlib

package serializer

import (
	"bytes"
	cryptorand "crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"

	jsoniter "github.com/json-iterator/go"
	"github.com/protocolbuffers/protoscope"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	logmock "github.com/DataDog/datadog-agent/comp/core/log/mock"
	telemetryimpl "github.com/DataDog/datadog-agent/comp/core/telemetry/impl"
	"github.com/DataDog/datadog-agent/comp/forwarder/defaultforwarder/endpoints"
	forwarder "github.com/DataDog/datadog-agent/comp/forwarder/defaultforwarder/impl"
	"github.com/DataDog/datadog-agent/comp/forwarder/defaultforwarder/resolver"
	"github.com/DataDog/datadog-agent/comp/forwarder/defaultforwarder/transaction"
	metricscompression "github.com/DataDog/datadog-agent/comp/serializer/metricscompression/def"
	metricscompressionimpl "github.com/DataDog/datadog-agent/comp/serializer/metricscompression/impl"
	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	configutils "github.com/DataDog/datadog-agent/pkg/config/utils"
	"github.com/DataDog/datadog-agent/pkg/metrics"
	"github.com/DataDog/datadog-agent/pkg/metrics/event"
	"github.com/DataDog/datadog-agent/pkg/metrics/servicecheck"
	metricsserializer "github.com/DataDog/datadog-agent/pkg/serializer/internal/metrics"
	"github.com/DataDog/datadog-agent/pkg/serializer/marshaler"
	"github.com/DataDog/datadog-agent/pkg/serializer/split"
	"github.com/DataDog/datadog-agent/pkg/tagset"
	"github.com/DataDog/datadog-agent/pkg/util/compression"
	pkglog "github.com/DataDog/datadog-agent/pkg/util/log"
	"github.com/DataDog/datadog-agent/pkg/version"
)

func TestInitExtraHeadersNoopCompression(t *testing.T) {
	mockConfig := configmock.New(t)
	mockConfig.SetInTest("serializer_compressor_kind", "blah")

	compressor := metricscompressionimpl.NewComponent(metricscompressionimpl.Requires{Cfg: mockConfig}).Comp
	s := NewSerializer(nil, nil, compressor, mockConfig, logmock.New(t), "testhost")
	initExtraHeaders(s)

	expected := make(http.Header)
	expected.Set("Content-Type", jsonContentType)
	assert.Equal(t, expected, s.jsonExtraHeaders)

	expected = make(http.Header)
	expected.Set(payloadVersionHTTPHeader, version.AgentPayloadVersion)
	expected.Set("Content-Type", protobufContentType)
	assert.Equal(t, expected, s.protobufExtraHeaders)

	// No "Content-Encoding" header
	expected = make(http.Header)
	expected.Set("Content-Type", jsonContentType)
	expected.Set("Content-Encoding", "identity")
	assert.Equal(t, expected, s.jsonExtraHeadersWithCompression)

	expected = make(http.Header)
	expected.Set("Content-Type", protobufContentType)
	expected.Set("Content-Encoding", "identity")
	expected.Set(payloadVersionHTTPHeader, version.AgentPayloadVersion)
	assert.Equal(t, expected, s.protobufExtraHeadersWithCompression)
}

func TestInitExtraHeadersWithCompression(t *testing.T) {
	tests := map[string]struct {
		kind             string
		expectedEncoding string
	}{
		"zlib": {kind: compression.ZlibKind, expectedEncoding: compression.ZlibEncoding},
		"zstd": {kind: compression.ZstdKind, expectedEncoding: compression.ZstdEncoding},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			mockConfig := configmock.New(t)
			mockConfig.SetInTest("serializer_compressor_kind", tc.kind)
			compressor := metricscompressionimpl.NewComponent(metricscompressionimpl.Requires{Cfg: mockConfig}).Comp
			s := NewSerializer(nil, nil, compressor, mockConfig, logmock.New(t), "testhost")
			initExtraHeaders(s)

			expected := make(http.Header)
			expected.Set("Content-Type", jsonContentType)
			assert.Equal(t, expected, s.jsonExtraHeaders)

			expected = make(http.Header)
			expected.Set("Content-Type", protobufContentType)
			expected.Set(payloadVersionHTTPHeader, version.AgentPayloadVersion)
			assert.Equal(t, expected, s.protobufExtraHeaders)

			// "Content-Encoding" header present with correct value
			expected = make(http.Header)
			expected.Set("Content-Type", jsonContentType)
			expected.Set("Content-Encoding", tc.expectedEncoding)
			assert.Equal(t, expected, s.jsonExtraHeadersWithCompression)

			expected = make(http.Header)
			expected.Set("Content-Type", protobufContentType)
			expected.Set("Content-Encoding", tc.expectedEncoding)
			expected.Set(payloadVersionHTTPHeader, version.AgentPayloadVersion)
			assert.Equal(t, expected, s.protobufExtraHeadersWithCompression)
		})

	}
}

func TestAgentPayloadVersion(t *testing.T) {
	assert.NotEmpty(t, version.AgentPayloadVersion, "version.AgentPayloadVersion is empty, indicates that the package was not built correctly")
}

var (
	jsonHeader     = []byte("{")
	jsonFooter     = []byte("}")
	jsonItem       = []byte("TO JSON")
	jsonString     = []byte("{TO JSON}")
	protobufString = []byte("TO PROTOBUF")
)

type testPayload struct {
	compressor metricscompression.Component
}

func (p *testPayload) MarshalJSON() ([]byte, error) { return jsonString, nil }

func (p *testPayload) PayloadType() marshaler.MetadataPayloadType {
	return marshaler.MetadataPayloadTypeAgent
}

func (p *testPayload) Marshal() ([]byte, error) { return protobufString, nil }

func (p *testPayload) MarshalSplitCompress(_ *marshaler.BufferContext) (transaction.BytesPayloads, error) {
	payloads := transaction.BytesPayloads{}
	payload, err := p.compressor.Compress(protobufString)
	if err != nil {
		return nil, err
	}
	payloads = append(payloads, transaction.NewBytesPayloadWithoutMetaData(payload))
	return payloads, nil
}

func (p *testPayload) WriteHeader(stream *jsoniter.Stream) error {
	_, err := stream.Write(jsonHeader)
	return err
}

func (p *testPayload) WriteFooter(stream *jsoniter.Stream) error {
	_, err := stream.Write(jsonFooter)
	return err
}

func (p *testPayload) WriteItem(stream *jsoniter.Stream, _ int) error {
	_, err := stream.Write(jsonItem)
	return err
}

func (p *testPayload) Len() int { return 1 }

func (p *testPayload) DescribeItem(_ int) string { return "description" }

type testErrorPayload struct{}

func (p *testErrorPayload) MarshalJSON() ([]byte, error) { return nil, errors.New("some error") }

func (p *testErrorPayload) PayloadType() marshaler.MetadataPayloadType {
	return marshaler.MetadataPayloadTypeAgent
}

func (p *testErrorPayload) Marshal() ([]byte, error) { return nil, errors.New("some error") }

func (p *testErrorPayload) WriteHeader(stream *jsoniter.Stream) error {
	_, err := stream.Write(jsonHeader)
	return err
}

func (p *testErrorPayload) WriteFooter(stream *jsoniter.Stream) error {
	_, err := stream.Write(jsonFooter)
	return err
}

func (p *testErrorPayload) WriteItem(_ *jsoniter.Stream, _ int) error {
	return errors.New("some error")
}
func (p *testErrorPayload) Len() int { return 1 }

func (p *testErrorPayload) DescribeItem(_ int) string { return "description" }

func mkPayloads(payload []byte, compress bool, s *Serializer) (transaction.BytesPayloads, error) {
	payloads := transaction.BytesPayloads{}
	var err error
	if compress {
		payload, err = s.Strategy.Compress(payload)
		if err != nil {
			return nil, err
		}
	}
	payloads = append(payloads, transaction.NewBytesPayloadWithoutMetaData(payload))
	return payloads, nil
}

func createJSONPayloadMatcher(prefix string, s *Serializer) interface{} {
	return mock.MatchedBy(func(payloads transaction.BytesPayloads) bool {
		return doPayloadsMatch(payloads, prefix, s)
	})
}

func doPayloadsMatch(payloads transaction.BytesPayloads, prefix string, s *Serializer) bool {
	for _, compressedPayload := range payloads {
		if payload, err := s.Strategy.Decompress(compressedPayload.GetContent()); err != nil {
			return false
		} else { //nolint:revive // TODO(AML) Fix revive linter
			if strings.HasPrefix(string(payload), prefix) {
				return true
			}
			fmt.Printf("Payload:  %q\nExpected: %q\n", string(payload), prefix)
		}
	}
	return false
}

func createProtoscopeMatcher(t *testing.T, protoscopeDef string, s *Serializer) interface{} {
	return mock.MatchedBy(func(txn *transaction.HTTPTransaction) bool {
		payload, err := s.Strategy.Decompress(txn.Payload.GetContent())
		if err != nil {
			return false
		}
		res, err := protoscope.NewScanner(protoscopeDef).Exec()
		if err != nil {
			return false
		}
		if !reflect.DeepEqual(res, payload) {
			fmt.Printf("Did not match. Payload was\n%x and protoscope compilation was\n%x\n", payload, res)
			return false
		}
		if !assert.Subset(t, txn.Headers, s.protobufExtraHeadersWithCompression) {
			return false
		}
		return true
	})
}

func TestSendV1EventsNew(t *testing.T) {
	tests := map[string]struct {
		kind string
	}{
		"zlib": {kind: compression.ZlibKind},
		"zstd": {kind: compression.ZstdKind},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			mockConfig := configmock.New(t)
			mockConfig.SetInTest("serializer_compressor_kind", tc.kind)
			f := &forwarder.MockedForwarder{}

			compressor := metricscompressionimpl.NewComponent(metricscompressionimpl.Requires{Cfg: mockConfig}).Comp
			s := NewSerializer(f, nil, compressor, mockConfig, logmock.New(t), "testhost")
			matcher := createJSONPayloadMatcher(`{"apiKey":"","events":{"api":[{"msg_title":"","msg_text":"","timestamp":0,"host":""}]},"internalHostname"`, s)
			f.On("SubmitV1Intake", matcher, s.jsonExtraHeadersWithCompression).Return(nil).Times(1)

			err := s.SendEvents([]*event.Event{{}})
			require.Nil(t, err)
			f.AssertExpectations(t)
		})
	}
}

func TestSendAgentShutdownEvent(t *testing.T) {
	mockConfig := configmock.New(t)
	mockConfig.SetInTest("serializer_compressor_kind", compression.ZlibKind)
	f := &forwarder.MockedForwarder{}

	compressor := metricscompressionimpl.NewComponent(metricscompressionimpl.Requires{Cfg: mockConfig}).Comp
	s := NewSerializer(f, nil, compressor, mockConfig, logmock.New(t), "testhost")
	matcher := createJSONPayloadMatcher(`{"apiKey":"","events":{"System":[{"msg_title":"","msg_text":"Version 7.0.0","timestamp":0,"host":"testhost","source_type_name":"System","event_type":"Agent Shutdown"}]},"internalHostname"`, s)
	f.On("SubmitV1IntakeDirect", mock.Anything, matcher, mock.MatchedBy(func(kind transaction.Kind) bool {
		return kind == transaction.Events
	}), s.jsonExtraHeadersWithCompression).Return(nil).Once()

	err := s.SendAgentShutdownEvent(t.Context(), &event.Event{
		Text:           "Version 7.0.0",
		SourceTypeName: "System",
		Host:           "testhost",
		EventType:      "Agent Shutdown",
	})
	require.NoError(t, err)
	f.AssertExpectations(t)
}

func TestSendV1EventsNewNoEmpty(t *testing.T) {
	tests := map[string]struct {
		kind string
	}{
		"zlib": {kind: compression.ZlibKind},
		"zstd": {kind: compression.ZstdKind},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			mockConfig := configmock.New(t)
			mockConfig.SetInTest("serializer_compressor_kind", tc.kind)
			f := &forwarder.MockedForwarder{}

			compressor := metricscompressionimpl.NewComponent(metricscompressionimpl.Requires{Cfg: mockConfig}).Comp
			s := NewSerializer(f, nil, compressor, mockConfig, logmock.New(t), "testhost")
			err := s.SendEvents([]*event.Event{})
			require.Nil(t, err)
			f.AssertNotCalled(t, "SubmitV1Events")
		})
	}
}

func TestSendV1ServiceChecks(t *testing.T) {
	tests := map[string]struct {
		kind string
	}{
		"zlib": {kind: compression.ZlibKind},
		"zstd": {kind: compression.ZstdKind},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			f := &forwarder.MockedForwarder{}
			mockConfig := configmock.New(t)
			mockConfig.SetInTest("serializer_compressor_kind", tc.kind)

			compressor := metricscompressionimpl.NewComponent(metricscompressionimpl.Requires{Cfg: mockConfig}).Comp
			s := NewSerializer(f, nil, compressor, mockConfig, logmock.New(t), "testhost")
			matcher := createJSONPayloadMatcher(`[{"check":"","host_name":"","timestamp":0,"status":0,"message":"","tags":null}]`, s)
			f.On("SubmitV1CheckRuns", matcher, s.jsonExtraHeadersWithCompression).Return(nil).Times(1)

			err := s.SendServiceChecks(servicecheck.ServiceChecks{&servicecheck.ServiceCheck{}})
			require.Nil(t, err)
			f.AssertExpectations(t)
		})
	}
}

func TestSendV1Series(t *testing.T) {
	tests := map[string]struct {
		kind string
	}{
		"zlib": {kind: compression.ZlibKind},
		"zstd": {kind: compression.ZstdKind},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			f := setupMockForwarder(t)
			mockConfig := configmock.New(t)
			mockConfig.SetInTest("use_v2_api.series", false)
			mockConfig.SetInTest("use_v3_api.series.enabled", "true") // ignored for v1
			mockConfig.SetInTest("serializer_compressor_kind", tc.kind)

			compressor := metricscompressionimpl.NewComponent(metricscompressionimpl.Requires{Cfg: mockConfig}).Comp
			s := NewSerializer(f, nil, compressor, mockConfig, logmock.New(t), "testhost")
			matcher := mock.MatchedBy(func(txn *transaction.HTTPTransaction) bool {
				payload, err := s.Strategy.Decompress(txn.Payload.GetContent())
				if err != nil {
					return false
				}
				return assert.Equal(t, endpoints.V1SeriesEndpoint, txn.Endpoint) &&
					assert.Subset(t, txn.Headers, s.jsonExtraHeadersWithCompression) &&
					assert.Equal(t, 2, txn.Payload.GetPointCount()) &&
					assert.Equal(t,
						`{"series":[{"metric":"foo","points":[[1759241515,3.14],[1759241525,2.71]],`+
							`"tags":["bar","baz"],"host":"localhost","device":"sda","type":"gauge",`+
							`"interval":10,"source_type_name":"System"}]}`, string(payload))
			})
			f.On("SubmitTransaction", matcher).Return(nil).Times(1)

			err := s.SendIterableSeries(metricsserializer.CreateSerieSource(metrics.Series{
				&metrics.Serie{
					Name:   "foo",
					MType:  metrics.APIGaugeType,
					Device: "sda",
					Tags: tagset.NewCompositeTags(
						[]string{"bar"},
						[]string{"baz", "dd.internal.resource:ook:eek"},
					),
					Points: []metrics.Point{
						{Ts: 1759241515, Value: 3.14},
						{Ts: 1759241525, Value: 2.71},
					},
					Host:           "localhost",
					SourceTypeName: "System",
					Interval:       10,
				},
				&metrics.Serie{
					Name:    "not.indexed",
					MType:   metrics.APIGaugeType,
					Points:  []metrics.Point{{Ts: 1759241515, Value: 1}},
					NoIndex: true,
				},
			}))
			require.Nil(t, err)
			f.AssertExpectations(t)
			f.AssertNotCalled(t, "SubmitV1Series", mock.Anything, mock.Anything)
		})
	}
}

func setupMockForwarder(t *testing.T) *forwarder.MockedForwarder {
	r, err := resolver.NewSingleDomainResolver("https://localhost", []configutils.APIKeys{
		configutils.NewAPIKeys("api_key", "foobar"),
	})
	require.NoError(t, err)

	f := &forwarder.MockedForwarder{}
	f.On("GetDomainResolvers").Return([]resolver.DomainResolver{r})
	return f
}

func TestSendSeries(t *testing.T) {
	tests := map[string]struct {
		kind string
	}{
		"zlib": {kind: compression.ZlibKind},
		"zstd": {kind: compression.ZstdKind},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			f := setupMockForwarder(t)
			mockConfig := configmock.New(t)
			mockConfig.SetInTest("use_v2_api.series", true) // default value, but just to be sure
			mockConfig.SetInTest("use_v3_api.series.enabled", "false")
			mockConfig.SetInTest("serializer_compressor_kind", tc.kind)

			compressor := metricscompressionimpl.NewComponent(metricscompressionimpl.Requires{Cfg: mockConfig}).Comp
			s := NewSerializer(f, nil, compressor, mockConfig, logmock.New(t), "testhost")
			matcher := createProtoscopeMatcher(t, `1: {
		1: { 1: {"host"} 2: {"localhost"} }
        1: { 1: {"device"} 2: {"sda"} }
        1: { 1: {"ook" } 2: {"eek"} }
        2: {"foo"}
        3: {"bar"} 3:{"baz"}
		5: 3
        7: {"System"}
        8: 10
        4: { 2: 1759241515 1: 3.14 }
        4: { 2: 1759241525 1: 2.71 }
		9: { 1: { 4: 10 }}
	  }`, s)
			f.On("SubmitTransaction", matcher).Return(nil).Times(1)

			err := s.SendIterableSeries(metricsserializer.CreateSerieSource(metrics.Series{&metrics.Serie{
				Name:   "foo",
				MType:  metrics.APIGaugeType,
				Device: "sda",
				Tags: tagset.NewCompositeTags(
					[]string{"bar"},
					[]string{"baz", "dd.internal.resource:ook:eek"},
				),
				Points: []metrics.Point{
					{Ts: 1759241515, Value: 3.14},
					{Ts: 1759241525, Value: 2.71},
				},
				Host:           "localhost",
				SourceTypeName: "System",
				Interval:       10,
			}}))
			require.Nil(t, err)
			f.AssertExpectations(t)
		})
	}
}

func TestSendSketch(t *testing.T) {
	tests := map[string]struct {
		kind string
	}{
		"zlib": {kind: compression.ZlibKind},
		"zstd": {kind: compression.ZstdKind},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			f := setupMockForwarder(t)
			mockConfig := configmock.New(t)
			mockConfig.SetInTest("use_v2_api.series", true) // default value, but just to be sure
			mockConfig.SetInTest("serializer_compressor_kind", tc.kind)

			compressor := metricscompressionimpl.NewComponent(metricscompressionimpl.Requires{Cfg: mockConfig}).Comp
			s := NewSerializer(f, nil, compressor, mockConfig, logmock.New(t), "testhost")
			matcher := createProtoscopeMatcher(t, `
		1: { 1: {"fakename"} 2: {"fakehost"} 8: { 1: { 4: 10 }}}
		2: {}
		`, s)
			f.On("SubmitTransaction", matcher).Return(nil).Times(1)

			err := s.SendSketch(metrics.NewSketchesSourceTestWithSketch())
			require.Nil(t, err)
			f.AssertExpectations(t)
		})
	}

}

func TestSendMetadata(t *testing.T) {

	tests := map[string]struct {
		kind string
	}{
		"zlib": {kind: compression.ZlibKind},
		"zstd": {kind: compression.ZstdKind},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			f := &forwarder.MockedForwarder{}
			mockConfig := configmock.New(t)
			mockConfig.SetInTest("serializer_compressor_kind", tc.kind)

			compressor := metricscompressionimpl.NewComponent(metricscompressionimpl.Requires{Cfg: mockConfig}).Comp
			s := NewSerializer(f, nil, compressor, mockConfig, logmock.New(t), "testhost")
			jsonPayloads, _ := mkPayloads(jsonString, true, s)
			expectedHeaders := s.jsonExtraHeadersWithCompression.Clone()
			expectedHeaders.Set("DD-Payload-Type", "agent_metadata")
			f.On("SubmitMetadata", jsonPayloads, expectedHeaders).Return(nil).Times(1)

			payload := &testPayload{compressor: compressor}
			err := s.SendMetadata(payload)
			require.Nil(t, err)
			f.AssertExpectations(t)

			f.On("SubmitMetadata", jsonPayloads, expectedHeaders).Return(errors.New("some error")).Times(1)
			err = s.SendMetadata(payload)
			require.NotNil(t, err)
			f.AssertExpectations(t)

			errPayload := &testErrorPayload{}
			err = s.SendMetadata(errPayload)
			require.NotNil(t, err)
		})
	}
}

type typedTestPayload struct {
	testPayload
	payloadType marshaler.MetadataPayloadType
}

func (p *typedTestPayload) PayloadType() marshaler.MetadataPayloadType { return p.payloadType }

func TestSendMetadataPayloadTypeHeader(t *testing.T) {
	tests := []struct {
		name   string
		submit string
		send   func(s *Serializer, m marshaler.JSONMarshaler) error
		typ    marshaler.MetadataPayloadType
		// want is the literal header value intake expects, so that a typo in a constant fails the test
		want string
	}{
		{"metadata", "SubmitMetadata", (*Serializer).SendMetadata, marshaler.MetadataPayloadTypeCheck, "check_metadata"},
		{"host", "SubmitHostMetadata", (*Serializer).SendHostMetadata, marshaler.MetadataPayloadTypeHostV5, "host_v5"},
		{"agentchecks", "SubmitAgentChecksMetadata", (*Serializer).SendAgentchecksMetadata, marshaler.MetadataPayloadTypeAgentChecks, "agent_checks"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mockConfig := configmock.New(t)
			f := &forwarder.MockedForwarder{}
			compressor := metricscompressionimpl.NewComponent(metricscompressionimpl.Requires{Cfg: mockConfig}).Comp
			s := NewSerializer(f, nil, compressor, mockConfig, logmock.New(t), "testhost")

			f.On(tc.submit, mock.Anything, mock.MatchedBy(func(h http.Header) bool {
				return h.Get("DD-Payload-Type") == tc.want
			})).Return(nil).Times(1)

			payload := &typedTestPayload{testPayload: testPayload{compressor: compressor}, payloadType: tc.typ}
			require.NoError(t, tc.send(s, payload))
			f.AssertExpectations(t)
			// the shared headers must not be mutated
			assert.Empty(t, s.jsonExtraHeadersWithCompression.Get("DD-Payload-Type"))
		})
	}
}

// untypedTestPayload does not implement marshaler.TypedJSONMarshaler, like payloads built outside this repository.
type untypedTestPayload struct{}

func (p *untypedTestPayload) MarshalJSON() ([]byte, error) { return jsonString, nil }

func TestSendMetadataWithoutPayloadType(t *testing.T) {
	mockConfig := configmock.New(t)
	f := &forwarder.MockedForwarder{}
	compressor := metricscompressionimpl.NewComponent(metricscompressionimpl.Requires{Cfg: mockConfig}).Comp
	s := NewSerializer(f, nil, compressor, mockConfig, logmock.New(t), "testhost")

	f.On("SubmitMetadata", mock.Anything, mock.MatchedBy(func(h http.Header) bool {
		_, ok := h[http.CanonicalHeaderKey("DD-Payload-Type")]
		return !ok
	})).Return(nil).Times(1)

	require.NoError(t, s.SendMetadata(&untypedTestPayload{}))
	f.AssertExpectations(t)
}

func TestSendMetadataDoesNotLogPayload(t *testing.T) {
	var logs bytes.Buffer
	logger, err := pkglog.LoggerFromWriterWithMinLevelAndFullFormat(&logs, pkglog.DebugLvl)
	require.NoError(t, err)
	pkglog.SetupLogger(logger, pkglog.DebugStr)
	t.Cleanup(func() {
		pkglog.SetupLogger(pkglog.Default(), pkglog.DebugStr)
		logger.Close()
	})

	f := &forwarder.MockedForwarder{}
	mockConfig := configmock.New(t)
	compressor := metricscompressionimpl.NewComponent(metricscompressionimpl.Requires{Cfg: mockConfig}).Comp
	s := NewSerializer(f, nil, compressor, mockConfig, pkglog.NewWrapper(2), "testhost")
	f.On("SubmitMetadata", mock.Anything, mock.Anything).Return(nil).Times(1)

	payload := rawJSONPayload(`{"agent_metadata":{"enc_info":{"handles":["my_key"],"hash_secret_id":{"my_key":"234c1d086201f04697450c7bcbe1e75a927ff021529b3a9eb785b40e9e0339fa"}}}}`)
	require.NoError(t, s.SendMetadata(payload))
	f.AssertExpectations(t)
	logger.Flush()

	assert.Contains(t, logs.String(), "Sending metadata payload")
	assert.NotContains(t, logs.String(), "enc_info")
	assert.NotContains(t, logs.String(), "my_key")
	assert.NotContains(t, logs.String(), "234c1d086201f04697450c7bcbe1e75a927ff021529b3a9eb785b40e9e0339fa")
}

func TestSendProcessesMetadata(t *testing.T) {
	tests := map[string]struct {
		kind string
	}{
		"zlib": {kind: compression.ZlibKind},
		"zstd": {kind: compression.ZstdKind},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			f := &forwarder.MockedForwarder{}
			payload := []byte("\"test\"")
			mockConfig := configmock.New(t)
			mockConfig.SetInTest("serializer_compressor_kind", tc.kind)

			compressor := metricscompressionimpl.NewComponent(metricscompressionimpl.Requires{Cfg: mockConfig}).Comp
			s := NewSerializer(f, nil, compressor, mockConfig, logmock.New(t), "testhost")
			payloads, _ := mkPayloads(payload, true, s)
			f.On("SubmitV1Intake", payloads, s.jsonExtraHeadersWithCompression).Return(nil).Times(1)

			err := s.SendProcessesMetadata("test")
			require.Nil(t, err)
			f.AssertExpectations(t)

			f.On("SubmitV1Intake", payloads, s.jsonExtraHeadersWithCompression).Return(errors.New("some error")).Times(1)
			err = s.SendProcessesMetadata("test")
			require.NotNil(t, err)
			f.AssertExpectations(t)

			errPayload := &testErrorPayload{}
			err = s.SendProcessesMetadata(errPayload)
			require.NotNil(t, err)
		})
	}
}

func TestSendWithDisabledKind(t *testing.T) {
	tests := map[string]struct {
		kind string
	}{
		"zlib": {kind: compression.ZlibKind},
		"zstd": {kind: compression.ZstdKind},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			mockConfig := configmock.New(t)

			mockConfig.SetInTest("enable_payloads.events", false)
			mockConfig.SetInTest("enable_payloads.series", false)
			mockConfig.SetInTest("enable_payloads.service_checks", false)
			mockConfig.SetInTest("enable_payloads.sketches", false)
			mockConfig.SetInTest("enable_payloads.json_to_v1_intake", false)
			mockConfig.SetInTest("serializer_compressor_kind", tc.kind)

			f := &forwarder.MockedForwarder{}

			compressor := metricscompressionimpl.NewComponent(metricscompressionimpl.Requires{Cfg: mockConfig}).Comp
			s := NewSerializer(f, nil, compressor, mockConfig, logmock.New(t), "testhost")

			jsonPayloads, _ := mkPayloads(jsonString, true, s)
			payload := &testPayload{}

			s.SendEvents(make(event.Events, 0))
			s.SendAgentShutdownEvent(t.Context(), &event.Event{})
			s.SendIterableSeries(metricsserializer.CreateSerieSource(metrics.Series{}))
			s.SendSketch(metrics.NewSketchesSourceTest())
			s.SendServiceChecks(make(servicecheck.ServiceChecks, 0))
			s.SendProcessesMetadata("test")

			f.AssertNotCalled(t, "SubmitV1IntakeDirect")
			f.AssertNotCalled(t, "SubmitMetadata")
			f.AssertNotCalled(t, "SubmitV1CheckRuns")
			f.AssertNotCalled(t, "SubmitV1Series")
			f.AssertNotCalled(t, "SubmitSketchSeries")

			// We never disable metadata
			f.On("SubmitMetadata", jsonPayloads, mock.Anything).Return(nil).Times(1)
			s.SendMetadata(payload)
			f.AssertNumberOfCalls(t, "SubmitMetadata", 1) // called once for the metadata
		})
	}
}

type rawJSONPayload []byte

func (p rawJSONPayload) MarshalJSON() ([]byte, error) { return p, nil }

func (p rawJSONPayload) PayloadType() marshaler.MetadataPayloadType {
	return marshaler.MetadataPayloadTypeAgent
}

func TestSendMetadataTooBig(t *testing.T) {
	f := &forwarder.MockedForwarder{}
	mockConfig := configmock.New(t)
	mockConfig.SetInTest("serializer_compressor_kind", compression.ZstdKind)

	compressor := metricscompressionimpl.NewComponent(metricscompressionimpl.Requires{Cfg: mockConfig}).Comp
	s := NewSerializer(f, nil, compressor, mockConfig, logmock.New(t), "testhost")
	dropMetrics := newMetadataDropMetrics(telemetryimpl.NewMock(t))
	s.metadataDropMetrics = dropMetrics

	// random bytes don't compress, so the payload exceeds the 2MiB compressed limit
	raw := make([]byte, 3<<20)
	_, err := cryptorand.Read(raw)
	require.NoError(t, err)
	payload, err := json.Marshal(base64.StdEncoding.EncodeToString(raw))
	require.NoError(t, err)

	err = s.SendMetadata(rawJSONPayload(payload))
	require.ErrorContains(t, err, "metadata payload was too big to send")
	f.AssertNotCalled(t, "SubmitMetadata", mock.Anything, mock.Anything)

	assert.Equal(t, float64(1), dropMetrics.payloads.WithValues(split.CompressedLimit.String(), "agent_metadata").Get())
	assert.Zero(t, dropMetrics.payloads.WithValues(split.UncompressedLimit.String(), "agent_metadata").Get())

	compressed := dropMetrics.bytes.WithValues("compressed", "agent_metadata").Get()
	assert.Equal(t, uint64(1), compressed.Count)
	assert.Greater(t, compressed.Sum, float64(2<<20))
	uncompressed := dropMetrics.bytes.WithValues("uncompressed", "agent_metadata").Get()
	assert.Equal(t, uint64(1), uncompressed.Count)
	assert.Equal(t, float64(len(payload)), uncompressed.Sum)

	// payloads that don't report a type are attributed to "unknown"
	err = s.SendMetadata(untypedRawJSONPayload(payload))
	require.ErrorContains(t, err, "metadata payload was too big to send")
	assert.Equal(t, float64(1), dropMetrics.payloads.WithValues(split.CompressedLimit.String(), "unknown").Get())
	assert.Equal(t, uint64(1), dropMetrics.bytes.WithValues("compressed", "unknown").Get().Count)
}

// untypedRawJSONPayload does not implement marshaler.TypedJSONMarshaler, like payloads built outside this repository.
type untypedRawJSONPayload []byte

func (p untypedRawJSONPayload) MarshalJSON() ([]byte, error) { return p, nil }
