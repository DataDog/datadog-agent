// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package client

import (
	_ "embed"
	"strconv"
	"time"

	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/agent-payload/v5/agentdiscovery"
	"github.com/DataDog/agent-payload/v5/healthplatform"
	"github.com/DataDog/datadog-agent/pkg/proto/pbgo/genresources"
	"github.com/DataDog/datadog-agent/pkg/proto/pbgo/sds"
	"github.com/DataDog/datadog-agent/test/fakeintake/aggregator"
	"github.com/DataDog/datadog-agent/test/fakeintake/api"
	"github.com/DataDog/datadog-agent/test/fakeintake/fixtures"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

//go:embed fixtures/api_v2_series_response
var apiV2SeriesResponse []byte

//go:embed fixtures/api_v1_check_run_response
var apiV1CheckRunResponse []byte

//go:embed fixtures/api_v2_logs_response
var apiV2LogsResponse []byte

//go:embed fixtures/api_support_flare_response
var supportFlareResponse []byte

//go:embed fixtures/api_v2_contimage_response
var apiV2ContainerImage []byte

//go:embed fixtures/api_v2_contlcycle_response
var apiV2ContainerLifecycle []byte

//go:embed fixtures/api_v2_sbom_response
var apiV2SBOM []byte

//go:embed fixtures/api_v02_trace_response
var apiV02Trace []byte

//go:embed fixtures/api_v02_apm_stats_response
var apiV02APMStats []byte

//go:embed fixtures/api_v1_metadata_response
var apiV1Metadata []byte

//go:embed fixtures/api_v2_ndm_response
var apiV2NDM []byte

//go:embed fixtures/api_v2_ndmflow_response
var apiV2NDMFlow []byte

//go:embed fixtures/api_v2_netpath_response
var apiV2Netpath []byte

//go:embed fixtures/api_v2_agenthealth_response
var apiV2AgentHealth []byte

func NewServer(handler http.Handler) *httptest.Server {
	handlerWitHeader := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Fakeintake-ID", "20000000-0000-0000-0000-000000000000")
		handler.ServeHTTP(w, r)
	})

	return httptest.NewServer(handlerWitHeader)
}

func TestGetRawPayloadPage(t *testing.T) {
	endpoint, cursor := "/custom?label=a&b", "cursor+/="
	want := api.PayloadPage{
		Payloads: []api.Payload{{Data: []byte{0, 1, 255}, Encoding: "zstd", Request: &api.RequestMetadata{
			Headers: http.Header{"X-Values": {"a", "b"}},
		}}},
		NextCursor: "next", HasMore: true,
	}
	srv := NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		assert.Equal(t, "/fakeintake/payloads/page", req.URL.Path)
		assert.Equal(t, endpoint, req.URL.Query().Get("endpoint"))
		assert.Equal(t, cursor, req.URL.Query().Get("cursor"))
		assert.Equal(t, "2", req.URL.Query().Get("limit"))
		if cursor == "expired" {
			http.Error(w, "payload cursor expired", http.StatusGone)
			return
		}
		assert.NoError(t, json.NewEncoder(w).Encode(want))
	}))
	t.Cleanup(srv.Close)
	c := NewClient(srv.URL, WithGetBackoffRetries(1))
	got, err := c.GetRawPayloadPage(endpoint, cursor, 2)
	require.NoError(t, err)
	require.Equal(t, want, got)
	cursor = "expired"
	_, err = c.GetRawPayloadPage(endpoint, cursor, 2)
	require.ErrorContains(t, err, "410")
}

// newSeriesServer answers each series endpoint with its own body. getMetric fetches
// /api/v1/series, /api/v2/series and /api/intake/metrics/v3/series in a single call, and each
// aggregator only understands its own wire format, so a server that replies with one shared
// body would hand two of the three something they cannot parse.
func newSeriesServer(byEndpoint map[string][]byte) *httptest.Server {
	return NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if body, ok := byEndpoint[r.URL.Query().Get("endpoint")]; ok {
			w.Write(body)
			return
		}
		w.Write([]byte(`{"payloads":[]}`))
	}))
}

// newRawPayloadsResponse renders one uncompressed payload as a /fakeintake/payloads response.
func newRawPayloadsResponse(t *testing.T, contentType string, data []byte) []byte {
	t.Helper()

	response, err := json.Marshal(api.APIFakeIntakePayloadsRawGETResponse{
		Payloads: []api.Payload{{
			Timestamp:   time.Now(),
			Data:        data,
			ContentType: contentType,
		}},
	})
	require.NoError(t, err)
	return response
}

func newAgentDiscoveryPayloadData(t *testing.T, payloads ...*agentdiscovery.AgentDiscoveryPayload) []byte {
	t.Helper()

	data, err := proto.Marshal(&agentdiscovery.AgentDiscoveryPayloadBatch{
		Payloads: payloads,
		HostId:   "test-host",
	})
	require.NoError(t, err)
	return data
}

func TestClient(t *testing.T) {
	t.Run("getFakePayloads should properly format the request", func(t *testing.T) {
		ts := NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// allow requests only to "/foo/bar"
			routes := r.URL.Query()["endpoint"]

			payloads := []api.Payload{
				{
					Data: []byte(r.URL.Path),
				},
				{
					Data: []byte(strconv.Itoa(len(routes))),
				},
				{
					Data: []byte(routes[0]),
				},
			}
			// create fake response
			resp, err := json.Marshal(api.APIFakeIntakePayloadsRawGETResponse{
				Payloads: payloads,
			})
			require.NoError(t, err)
			w.Write(resp)
		}))
		defer ts.Close()

		client := NewClient(ts.URL)
		payloads, err := client.getFakePayloads("/foo/bar")
		require.NoError(t, err, "Error getting payloads")
		assert.Equal(t, 3, len(payloads))
		assert.Equal(t, "/fakeintake/payloads", string(payloads[0].Data))
		assert.Nil(t, payloads[0].Request, "older payload JSON without request metadata remains supported")
		assert.Equal(t, "1", string(payloads[1].Data))
		assert.Equal(t, "/foo/bar", string(payloads[2].Data))
	})

	t.Run("getFakePayloads should handle response with errors", func(t *testing.T) {
		ts := NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusBadRequest)
		}))
		defer ts.Close()

		// Reduce backoff values to not spend 20s waiting in the test
		client := NewClient(ts.URL, WithGetBackoffRetries(1), WithGetBackoffDelay(10*time.Millisecond))
		payloads, err := client.getFakePayloads("/foo/bar")
		assert.Error(t, err, "Expecting error")
		assert.Nil(t, payloads)
	})

	t.Run("getFakePayloads should time out a hung request", func(t *testing.T) {
		ts := NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			<-r.Context().Done()
		}))
		defer ts.Close()

		client := NewClient(ts.URL, WithGetBackoffRetries(1), WithGetTimeout(10*time.Millisecond))
		payloads, err := client.getFakePayloads("/foo/bar")
		require.Error(t, err)
		assert.Nil(t, payloads)
	})

	t.Run("getMetrics", func(t *testing.T) {
		ts := NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Write(apiV2SeriesResponse)
		}))
		defer ts.Close()

		client := NewClient(ts.URL)
		err := client.getMetrics()
		require.NoError(t, err)
		assert.True(t, client.metricAggregator.ContainsPayloadName("system.load.1"))
		assert.False(t, client.metricAggregator.ContainsPayloadName("totoro"))
		assert.True(t, client.metricAggregator.ContainsPayloadNameAndTags("snmp.ifAdminStatus", []string{"interface:lo", "snmp_profile:generic-router"}))
		assert.False(t, client.metricAggregator.ContainsPayloadNameAndTags("snmp.ifAdminStatus", []string{"totoro"}))
	})

	t.Run("getMetric", func(t *testing.T) {
		ts := newSeriesServer(map[string][]byte{metricsEndpoint: apiV2SeriesResponse})
		defer ts.Close()

		client := NewClient(ts.URL)
		metrics, err := client.getMetric("snmp.ifAdminStatus")
		require.NoError(t, err)
		assert.NotEmpty(t, aggregator.FilterByTags(metrics, []string{"interface:lo", "snmp_profile:generic-router"}))
		assert.Empty(t, aggregator.FilterByTags(metrics, []string{"totoro"}))
	})

	t.Run("getMetric merges the v1 series endpoint", func(t *testing.T) {
		body := `{"series":[{"metric":"e2e.v1.gauge","points":[[1697177070,3]],"tags":["version:7.46.0"],"host":"my-host","type":"gauge","interval":10}]}`
		ts := newSeriesServer(map[string][]byte{
			metricsV1Endpoint: newRawPayloadsResponse(t, "application/json", []byte(body)),
		})
		defer ts.Close()

		client := NewClient(ts.URL)
		metrics, err := client.getMetric("e2e.v1.gauge")
		require.NoError(t, err)
		require.Len(t, metrics, 1)
		assert.NotEmpty(t, aggregator.FilterByTags(metrics, []string{"version:7.46.0"}))
	})

	t.Run("FilterMetrics", func(t *testing.T) {
		ts := newSeriesServer(map[string][]byte{metricsEndpoint: apiV2SeriesResponse})
		defer ts.Close()

		client := NewClient(ts.URL)
		metrics, err := client.FilterMetrics("snmp.sysUpTimeInstance",
			WithTags[*aggregator.MetricSeries]([]string{"snmp_device:172.25.0.3", "snmp_profile:generic-router"}),
			WithMetricValueHigherThan(4226040),
			WithMetricValueLowerThan(4226042),
			WithMetricValueInRange(4226000, 4226050))
		require.NoError(t, err)
		assert.NotEmpty(t, metrics)
	})

	t.Run("getCheckRun", func(t *testing.T) {
		ts := NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Write(apiV1CheckRunResponse)
		}))
		defer ts.Close()

		client := NewClient(ts.URL)
		err := client.getCheckRuns()
		require.NoError(t, err)
		assert.True(t, client.checkRunAggregator.ContainsPayloadName("snmp.can_check"))
		assert.False(t, client.checkRunAggregator.ContainsPayloadName("totoro"))
		assert.True(t, client.checkRunAggregator.ContainsPayloadNameAndTags("datadog.agent.check_status", []string{"check:snmp"}))
		assert.False(t, client.checkRunAggregator.ContainsPayloadNameAndTags("datadog.agent.check_status", []string{"totoro"}))
	})

	t.Run("GetCheckRun", func(t *testing.T) {
		ts := NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Write(apiV1CheckRunResponse)
		}))
		defer ts.Close()

		client := NewClient(ts.URL)
		checks, err := client.GetCheckRun("datadog.agent.check_status")
		require.NoError(t, err)
		assert.NotEmpty(t, aggregator.FilterByTags(checks, []string{"check:snmp"}))
		assert.Empty(t, aggregator.FilterByTags(checks, []string{"totoro"}))
	})

	t.Run("getLogs", func(t *testing.T) {
		ts := NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Write(apiV2LogsResponse)
		}))
		defer ts.Close()

		client := NewClient(ts.URL)
		err := client.getLogs()
		require.NoError(t, err)
		assert.True(t, client.logAggregator.ContainsPayloadName("testapp"))
		assert.False(t, client.logAggregator.ContainsPayloadName("totoro"))
	})

	t.Run("getLog", func(t *testing.T) {
		ts := NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Write(apiV2LogsResponse)
		}))
		defer ts.Close()

		client := NewClient(ts.URL)
		logs, err := client.getLog("testapp")
		require.NoError(t, err)
		assert.Equal(t, 2, len(logs))
		assert.Equal(t, "hello there, can you hear me", logs[0].Message)
		assert.Equal(t, "info", logs[0].Status)
		assert.Equal(t, "a new line of logs", logs[1].Message)
	})

	t.Run("FilterLogs", func(t *testing.T) {
		ts := NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Write(apiV2LogsResponse)
		}))
		defer ts.Close()

		client := NewClient(ts.URL)
		logs, err := client.FilterLogs("testapp", WithMessageMatching(`^hello.*`), WithMessageContaining("hello there, can you hear"))
		require.NoError(t, err)
		assert.Equal(t, 1, len(logs))
	})

	t.Run("GetServerHealth", func(t *testing.T) {
		ts := NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/fakeintake/health" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			w.WriteHeader(http.StatusOK)
		}))
		defer ts.Close()

		client := NewClient(ts.URL)
		err := client.GetServerHealth()
		require.NoError(t, err)
	})

	t.Run("FlushPayloads", func(t *testing.T) {
		ts := NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/fakeintake/flushPayloads" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			w.WriteHeader(http.StatusOK)
		}))
		defer ts.Close()

		client := NewClient(ts.URL)
		err := client.FlushServerAndResetAggregators()
		require.NoError(t, err)
	})

	t.Run("ConfigureOverride", func(t *testing.T) {
		ts := NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/fakeintake/configure/override" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			w.WriteHeader(http.StatusOK)
		}))
		defer ts.Close()

		client := NewClient(ts.URL)
		err := client.ConfigureOverride(api.ResponseOverride{
			StatusCode:  http.StatusOK,
			ContentType: "text/plain",
			Body:        []byte("totoro"),
		})
		require.NoError(t, err)
	})

	t.Run("GetLatestFlare", func(t *testing.T) {
		ts := NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Write(supportFlareResponse)
		}))
		defer ts.Close()

		client := NewClient(ts.URL)
		flare, err := client.GetLatestFlare()
		require.NoError(t, err)
		assert.Equal(t, flare.GetEmail(), "test")
		assert.Equal(t, flare.GetAgentVersion(), "7.45.1+commit.102cdaf")
		assert.Equal(t, flare.GetHostname(), "test-hostname")
	})

	t.Run("getProcesses", func(t *testing.T) {
		payload := fixtures.CollectorProcPayload(t)
		response := fmt.Sprintf(
			`{
				"payloads": [
					{
						"timestamp": "2023-07-12T11:05:20.847091908Z",
						"data": "%s",
						"encoding": "protobuf"
					}
				]
			}`, base64.StdEncoding.EncodeToString(payload))

		ts := NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Write([]byte(response))
		}))
		defer ts.Close()

		client := NewClient(ts.URL)
		err := client.getProcesses()
		require.NoError(t, err)
		assert.True(t, client.processAggregator.ContainsPayloadName("i-078e212"))
		assert.False(t, client.processAggregator.ContainsPayloadName("totoro"))
	})

	t.Run("getContainers", func(t *testing.T) {
		payload := fixtures.CollectorContainerPayload(t)
		response := fmt.Sprintf(
			`{
				"payloads": [
					{
						"timestamp": "2023-07-12T11:05:20.847091908Z",
						"data": "%s",
						"encoding": "protobuf"
					}
				]
			}`, base64.StdEncoding.EncodeToString(payload))

		ts := NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Write([]byte(response))
		}))
		defer ts.Close()

		client := NewClient(ts.URL)
		err := client.getContainers()
		require.NoError(t, err)
		assert.True(t, client.containerAggregator.ContainsPayloadName("i-078e212"))
		assert.False(t, client.containerAggregator.ContainsPayloadName("totoro"))
	})

	t.Run("getProcessDiscoveries", func(t *testing.T) {
		payload := fixtures.CollectorProcDiscoveryPayload(t)
		response := fmt.Sprintf(
			`{
				"payloads": [
					{
						"timestamp": "2023-07-12T11:05:20.847091908Z",
						"data": "%s",
						"encoding": "protobuf"
					}
				]
			}`, base64.StdEncoding.EncodeToString(payload))

		ts := NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Write([]byte(response))
		}))
		defer ts.Close()

		client := NewClient(ts.URL)
		err := client.getProcessDiscoveries()
		require.NoError(t, err)
		assert.True(t, client.processDiscoveryAggregator.ContainsPayloadName("i-078e212"))
		assert.False(t, client.processDiscoveryAggregator.ContainsPayloadName("totoro"))
	})

	t.Run("getContainerImages", func(t *testing.T) {
		ts := NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Write(apiV2ContainerImage)
		}))
		defer ts.Close()

		client := NewClient(ts.URL)
		err := client.getContainerImages()
		require.NoError(t, err)
		assert.True(t, client.containerImageAggregator.ContainsPayloadName("gcr.io/datadoghq/agent"))
		assert.False(t, client.containerImageAggregator.ContainsPayloadName("totoro"))
		assert.True(t, client.containerImageAggregator.ContainsPayloadNameAndTags("gcr.io/datadoghq/agent", []string{"git.repository_url:https://github.com/DataDog/datadog-agent"}))
		assert.False(t, client.containerImageAggregator.ContainsPayloadNameAndTags("gcr.io/datadoghq/agent", []string{"totoro"}))
	})

	t.Run("getContainerImage", func(t *testing.T) {
		ts := NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Write(apiV2ContainerImage)
		}))
		defer ts.Close()

		client := NewClient(ts.URL)
		images, err := client.getContainerImage("gcr.io/datadoghq/agent")
		require.NoError(t, err)
		assert.NotEmpty(t, aggregator.FilterByTags(images, []string{"git.repository_url:https://github.com/DataDog/datadog-agent"}))
		assert.Empty(t, aggregator.FilterByTags(images, []string{"totoro"}))
	})

	t.Run("FilterContainerImages", func(t *testing.T) {
		ts := NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Write(apiV2ContainerImage)
		}))
		defer ts.Close()

		client := NewClient(ts.URL)
		images, err := client.FilterContainerImages("gcr.io/datadoghq/agent",
			WithTags[*aggregator.ContainerImagePayload]([]string{"git.repository_url:https://github.com/DataDog/datadog-agent"}))
		require.NoError(t, err)
		assert.NotEmpty(t, images)
	})

	t.Run("getContainerLifecycleEvents", func(t *testing.T) {
		ts := NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Write(apiV2ContainerLifecycle)
		}))
		defer ts.Close()

		client := NewClient(ts.URL)
		err := client.getContainerLifecycleEvents()
		require.NoError(t, err)
		assert.True(t, client.containerLifecycleAggregator.ContainsPayloadName("container_id://67c96c4c78279a06731198908090eb48bc0b3341d569951e1c4df6d2173cb967"))
		assert.True(t, client.containerLifecycleAggregator.ContainsPayloadName("kubernetes_pod_uid://a530f36b-a60d-4d24-ada1-fcdd0d148976"))
		assert.False(t, client.containerLifecycleAggregator.ContainsPayloadName("totoro"))
	})

	t.Run("GetContainerLifecycleEvents", func(t *testing.T) {
		ts := NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Write(apiV2ContainerLifecycle)
		}))
		defer ts.Close()

		client := NewClient(ts.URL)
		events, err := client.GetContainerLifecycleEvents()
		require.NoError(t, err)
		assert.NotEmpty(t, events)
	})

	t.Run("getSBOMs", func(t *testing.T) {
		ts := NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Write(apiV2SBOM)
		}))
		defer ts.Close()

		client := NewClient(ts.URL)
		err := client.getSBOMs()
		require.NoError(t, err)
		assert.True(t, client.sbomAggregator.ContainsPayloadName("gcr.io/datadoghq/agent@sha256:c08324052945874a0a5fb1ba5d4d5d1d3b8ff1a87b7b3e46810c8cf476ea4c3d"))
		assert.False(t, client.sbomAggregator.ContainsPayloadName("totoro"))
		assert.True(t, client.sbomAggregator.ContainsPayloadNameAndTags("gcr.io/datadoghq/agent@sha256:c08324052945874a0a5fb1ba5d4d5d1d3b8ff1a87b7b3e46810c8cf476ea4c3d", []string{"git.repository_url:https://github.com/DataDog/datadog-agent"}))
		assert.False(t, client.sbomAggregator.ContainsPayloadNameAndTags("gcr.io/datadoghq/agent@sha256:c08324052945874a0a5fb1ba5d4d5d1d3b8ff1a87b7b3e46810c8cf476ea4c3d", []string{"totoro"}))
	})

	t.Run("getSBOM", func(t *testing.T) {
		ts := NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Write(apiV2SBOM)
		}))
		defer ts.Close()

		client := NewClient(ts.URL)
		sboms, err := client.getSBOM("gcr.io/datadoghq/agent@sha256:c08324052945874a0a5fb1ba5d4d5d1d3b8ff1a87b7b3e46810c8cf476ea4c3d")
		require.NoError(t, err)
		assert.NotEmpty(t, aggregator.FilterByTags(sboms, []string{"git.repository_url:https://github.com/DataDog/datadog-agent"}))
		assert.Empty(t, aggregator.FilterByTags(sboms, []string{"totoro"}))
	})

	t.Run("FilterSBOMs", func(t *testing.T) {
		ts := NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Write(apiV2SBOM)
		}))
		defer ts.Close()

		client := NewClient(ts.URL)
		sboms, err := client.FilterSBOMs("gcr.io/datadoghq/agent@sha256:c08324052945874a0a5fb1ba5d4d5d1d3b8ff1a87b7b3e46810c8cf476ea4c3d",
			WithTags[*aggregator.SBOMPayload]([]string{"git.repository_url:https://github.com/DataDog/datadog-agent"}))
		require.NoError(t, err)
		assert.NotEmpty(t, sboms)
	})

	t.Run("getTraces", func(t *testing.T) {
		ts := NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Write(apiV02Trace)
		}))
		defer ts.Close()
		client := NewClient(ts.URL)
		err := client.getTraces()
		require.NoError(t, err)
		assert.True(t, client.traceAggregator.ContainsPayloadName("dev.host"))
		assert.False(t, client.traceAggregator.ContainsPayloadName("not.found"))
	})

	t.Run("getAPMStats", func(t *testing.T) {
		ts := NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Write(apiV02APMStats)
		}))
		defer ts.Close()
		client := NewClient(ts.URL)
		err := client.getAPMStats()
		require.NoError(t, err)
		assert.True(t, client.apmStatsAggregator.ContainsPayloadName("dev.host"))
		assert.False(t, client.apmStatsAggregator.ContainsPayloadName("not.found"))
	})

	t.Run("GetMetadata", func(t *testing.T) {
		ts := NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Write(apiV1Metadata)
		}))
		defer ts.Close()
		client := NewClient(ts.URL)
		payloads, err := client.GetMetadata()
		require.NoError(t, err)
		const expectedHostname = "i-0473fb6c2bd4591b4"
		assert.NotEmpty(t, payloads)
		assert.Len(t, payloads, 3)
		for _, p := range payloads {
			assert.Equal(t, expectedHostname, p.Hostname)
		}
	})

	t.Run("getNDMPayloads", func(t *testing.T) {
		ts := NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Write(apiV2NDM)
		}))
		defer ts.Close()

		client := NewClient(ts.URL)
		err := client.getNDMPayloads()
		require.NoError(t, err)
		assert.True(t, client.ndmAggregator.ContainsPayloadName("default: integration:snmp"))
	})

	t.Run("GetNDMPayloads", func(t *testing.T) {
		ts := NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Write(apiV2NDM)
		}))
		defer ts.Close()

		client := NewClient(ts.URL)
		ndmPayloads, err := client.GetNDMPayloads()
		require.NoError(t, err)
		fmt.Println(len(ndmPayloads))
		assert.Equal(t, 61, len(ndmPayloads))

		ndmPayload := ndmPayloads[0]
		assert.Equal(t, "default", ndmPayload.Namespace)
		assert.Equal(t, "snmp", ndmPayload.Integration)
		assert.Equal(t, "default:127.0.0.1", ndmPayload.Devices[0].ID)
		assert.Contains(t, ndmPayload.Devices[0].IDTags, "snmp_device:127.0.0.1")
		assert.Contains(t, ndmPayload.Devices[0].IDTags, "device_namespace:default")
		assert.Contains(t, ndmPayload.Devices[0].Tags, "snmp_profile:cisco-nexus")
		assert.Contains(t, ndmPayload.Devices[0].Tags, "device_vendor:cisco")
		assert.Contains(t, ndmPayload.Devices[0].Tags, "snmp_device:127.0.0.1")
		assert.Contains(t, ndmPayload.Devices[0].Tags, "device_namespace:default")
		assert.Equal(t, "127.0.0.1", ndmPayload.Devices[0].IPAddress)
		assert.Equal(t, int32(1), ndmPayload.Devices[0].Status)
		assert.Equal(t, "Nexus-eu1.companyname.managed", ndmPayload.Devices[0].Name)
		assert.Equal(t, "oxen acted but acted kept", ndmPayload.Devices[0].Description)
		assert.Equal(t, "1.3.6.1.4.1.9.12.3.1.3.1.2", ndmPayload.Devices[0].SysObjectID)
		assert.Equal(t, "but kept Jaded their but kept quaintly driving their", ndmPayload.Devices[0].Location)
		assert.Equal(t, "cisco-nexus", ndmPayload.Devices[0].Profile)
		assert.Equal(t, "cisco", ndmPayload.Devices[0].Vendor)
		assert.Equal(t, "switch", ndmPayload.Devices[0].DeviceType)
		assert.Equal(t, 8, len(ndmPayload.Interfaces))
		assert.Equal(t, "default:127.0.0.1", ndmPayload.Diagnoses[0].ResourceID)
		assert.Equal(t, "device", ndmPayload.Diagnoses[0].ResourceType)
		assert.Equal(t, int64(1743497402), ndmPayload.CollectTimestamp)
		assert.Empty(t, ndmPayload.Subnet)
	})

	t.Run("getAgentDiscoveryPayloads", func(t *testing.T) {
		ts := NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			payloads := []api.Payload{
				{
					Data: newAgentDiscoveryPayloadData(t, &agentdiscovery.AgentDiscoveryPayload{
						Integration: "redisdb",
						Runtime:     "docker",
						RuntimeId:   "abc123",
						ConfigFiles: []*agentdiscovery.AgentDiscoveryConfigFile{
							{
								Path:          "/usr/local/etc/redis/redis.conf",
								Content:       []byte("port 6379\n"),
								PayloadFormat: agentdiscovery.AgentDiscoveryConfigFilePayloadFormat_PAYLOAD_FORMAT_REDIS_CONF,
							},
						},
					}),
				},
			}
			resp, err := json.Marshal(api.APIFakeIntakePayloadsRawGETResponse{
				Payloads: payloads,
			})
			require.NoError(t, err)
			w.Write(resp)
		}))
		defer ts.Close()

		client := NewClient(ts.URL)
		err := client.getAgentDiscoveryPayloads()
		require.NoError(t, err)
		assert.True(t, client.agentDiscoveryAggregator.ContainsPayloadName("redisdb:docker:abc123"))
	})

	t.Run("GetAgentDiscoveryPayloads", func(t *testing.T) {
		ingestionTime := time.Unix(1_723_456_789, 123_000_000).UTC()
		ts := NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			payloads := []api.Payload{
				{
					Data:        []byte("{}"),
					Encoding:    "application/json",
					ContentType: "application/json",
				},
				{
					Data: newAgentDiscoveryPayloadData(t, &agentdiscovery.AgentDiscoveryPayload{
						Integration:        "redisdb",
						Runtime:            "docker",
						RuntimeId:          "abc123",
						IngestionTimestamp: timestamppb.New(ingestionTime),
						ConfigFiles: []*agentdiscovery.AgentDiscoveryConfigFile{
							{
								Path:          "/usr/local/etc/redis/redis.conf",
								Content:       []byte("port 6379\n"),
								PayloadFormat: agentdiscovery.AgentDiscoveryConfigFilePayloadFormat_PAYLOAD_FORMAT_REDIS_CONF,
							},
						},
					}),
				},
			}
			resp, err := json.Marshal(api.APIFakeIntakePayloadsRawGETResponse{
				Payloads: payloads,
			})
			require.NoError(t, err)
			w.Write(resp)
		}))
		defer ts.Close()

		client := NewClient(ts.URL)
		payloads, err := client.GetAgentDiscoveryPayloads()
		require.NoError(t, err)
		require.Len(t, payloads, 1)
		assert.Equal(t, "redisdb", payloads[0].Integration)
		assert.Equal(t, "test-host", payloads[0].HostID)
		assert.Equal(t, "abc123", payloads[0].RuntimeID)
		assert.Equal(t, ingestionTime, payloads[0].IngestionTimestamp)
		require.Len(t, payloads[0].ConfigFiles, 1)
		assert.Equal(t, "/usr/local/etc/redis/redis.conf", payloads[0].ConfigFiles[0].Path)
		assert.Equal(t, agentdiscovery.AgentDiscoveryConfigFilePayloadFormat_PAYLOAD_FORMAT_REDIS_CONF, payloads[0].ConfigFiles[0].PayloadFormat)
	})

	t.Run("GetSDSResults", func(t *testing.T) {
		collectedTime := time.Unix(1_700_000_000, 0).UTC()
		msg := &sds.SdsResultPayload{
			Timestamp: 1_700_000_000_000,
			Resource: &sds.SdsResultPayload_Resource{
				Type: "postgres_table",
				Name: "inst.app.public.users",
			},
			RuleIds: []string{"email"},
			ScanResults: []*sds.SdsResultPayload_ScanResult{{
				ScanMetadata: &sds.SdsResultPayload_ScanMetadata{
					ScanTaskMetadata: &sds.SdsResultPayload_ScanMetadata_ScanTaskMetadata{
						TaskId:    "task-1",
						SubTaskId: "sub-1",
						Status:    sds.SdsResultPayload_ScanMetadata_ScanTaskMetadata_SUCCESS,
					},
				},
			}},
		}
		data, err := proto.Marshal(msg)
		require.NoError(t, err)

		ts := NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			payloads := []api.Payload{
				{
					Data:        []byte("{}"),
					Encoding:    "application/json",
					ContentType: "application/json",
				},
				{Data: data, Timestamp: collectedTime},
			}
			resp, err := json.Marshal(api.APIFakeIntakePayloadsRawGETResponse{
				Payloads: payloads,
			})
			require.NoError(t, err)
			w.Write(resp)
		}))
		defer ts.Close()

		client := NewClient(ts.URL)
		payloads, err := client.GetSDSResults()
		require.NoError(t, err)
		require.Len(t, payloads, 1)
		assert.True(t, client.sdsResultAggregator.ContainsPayloadName("task-1:sub-1"))
		assert.Empty(t, payloads[0].GetTags())
		assert.Equal(t, collectedTime, payloads[0].GetCollectedTime())
		require.True(t, proto.Equal(msg, &payloads[0].SdsResultPayload))
	})

	t.Run("getNDMFlows", func(t *testing.T) {
		ts := NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Write(apiV2NDMFlow)
		}))
		defer ts.Close()

		client := NewClient(ts.URL)
		err := client.getNDMFlows()
		require.NoError(t, err)
		assert.True(t, client.ndmflowAggregator.ContainsPayloadName("i-028cd2a4530c36887"))
	})

	t.Run("GetNDMFlows", func(t *testing.T) {
		ts := NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Write(apiV2NDMFlow)
		}))
		defer ts.Close()

		client := NewClient(ts.URL)
		ndmflows, err := client.GetNDMFlows()
		require.NoError(t, err)
		assert.Equal(t, len(ndmflows), 992)
		const expectedHostname = "i-028cd2a4530c36887"
		for _, n := range ndmflows {
			assert.Equal(t, expectedHostname, n.Host)
		}

		t.Logf("%+v", ndmflows[0])
		assert.Equal(t, int64(1710375648197), ndmflows[0].FlushTimestamp)
		assert.Equal(t, "netflow5", ndmflows[0].FlowType)
		assert.Equal(t, uint64(0), ndmflows[0].SamplingRate)
		assert.Equal(t, "ingress", ndmflows[0].Direction)
		assert.Equal(t, uint64(1710375646), ndmflows[0].Start)
		assert.Equal(t, uint64(1710375648), ndmflows[0].End)
		assert.Equal(t, uint64(2070), ndmflows[0].Bytes)
		assert.Equal(t, uint64(1884), ndmflows[0].Packets)
		assert.Equal(t, "IPv4", ndmflows[0].EtherType)
		assert.Equal(t, "TCP", ndmflows[0].IPProtocol)
		assert.Equal(t, "default", ndmflows[0].Device.Namespace)
		assert.Equal(t, "172.18.0.3", ndmflows[0].Exporter.IP)
		assert.Equal(t, "192.168.20.10", ndmflows[0].Source.IP)
		assert.Equal(t, "40", ndmflows[0].Source.Port)
		assert.Equal(t, "00:00:00:00:00:00", ndmflows[0].Source.Mac)
		assert.Equal(t, "192.0.0.0/5", ndmflows[0].Source.Mask)
		assert.Equal(t, "202.12.190.10", ndmflows[0].Destination.IP)
		assert.Equal(t, "443", ndmflows[0].Destination.Port)
		assert.Equal(t, "00:00:00:00:00:00", ndmflows[0].Destination.Mac)
		assert.Equal(t, "202.12.188.0/22", ndmflows[0].Destination.Mask)
		assert.Equal(t, uint32(0), ndmflows[0].Ingress.Interface.Index)
		assert.Equal(t, uint32(0), ndmflows[0].Egress.Interface.Index)
		assert.Equal(t, "i-028cd2a4530c36887", ndmflows[0].Host)
		assert.Empty(t, ndmflows[0].TCPFlags)
		assert.Equal(t, "172.199.15.1", ndmflows[0].NextHop.IP)
		assert.Empty(t, ndmflows[0].AdditionalFields)
	})

	t.Run("getNetpathEvents", func(t *testing.T) {
		// Serve the fixture payload twice so all and latest events differ.
		var resp struct {
			Payloads []json.RawMessage `json:"payloads"`
		}
		require.NoError(t, json.Unmarshal(apiV2Netpath, &resp))
		resp.Payloads = append(resp.Payloads, resp.Payloads[0])
		body, err := json.Marshal(resp)
		require.NoError(t, err)
		ts := NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Write(body)
		}))
		defer ts.Close()

		client := NewClient(ts.URL)
		err = client.getNetpathEvents()
		require.NoError(t, err)
		assert.True(t, client.netpathAggregator.ContainsPayloadName("api.datadoghq.eu:443 TCP"))

		netpaths, err := client.GetNetpathEvents()
		require.NoError(t, err)
		assert.Len(t, netpaths, 2)

		latest, err := client.GetLatestNetpathEvents()
		require.NoError(t, err)
		assert.Len(t, latest, 1)
	})

	t.Run("test strict fakeintakeid check mode", func(t *testing.T) {
		defer func() {
			if r := recover(); r != nil {
				assert.Equal(t, "expected fakeintakeID 20000000-0000-0000-0000-000000000000 got 10000000-0000-0000-0000-000000000000: The fakeintake probably restarted during your test", r)
			}
		}()
		ts := NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/fakeintake/health" {
				w.Header().Set("Fakeintake-ID", "10000000-0000-0000-0000-000000000000")
				w.WriteHeader(http.StatusOK)
				return
			}
			w.Header().Set("Fakeintake-ID", "20000000-0000-0000-0000-000000000000")

		}))
		defer ts.Close()

		client := NewClient(ts.URL)

		_, err := client.get("fakeintake/toto")
		require.NoError(t, err)
		_, err = client.get("fakeintake/hello")
		require.NoError(t, err)
		client.get("fakeintake/health")
		// should never be called because we expect previous call to panic
		t.Fail()
	})

	t.Run("test non-strict fakeintakeid check mode", func(t *testing.T) {
		ts := NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/fakeintake/health" {
				w.Header().Set("Fakeintake-ID", "10000000-0000-0000-0000-000000000000")
				w.WriteHeader(http.StatusOK)
				return
			}
			w.Header().Set("Fakeintake-ID", "20000000-0000-0000-0000-000000000000")

		}))
		defer ts.Close()

		client := NewClient(ts.URL, WithoutStrictFakeintakeIDCheck())

		_, err := client.get("fakeintake/toto")
		require.NoError(t, err)
		_, err = client.get("fakeintake/hello")
		require.NoError(t, err)
		_, err = client.get("fakeintake/health")
		require.NoError(t, err)
	})

	t.Run("getAgentHealth", func(t *testing.T) {
		ts := NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Write(apiV2AgentHealth)
		}))
		defer ts.Close()

		client := NewClient(ts.URL)
		err := client.getAgentHealth()
		require.NoError(t, err)
		assert.True(t, client.agentHealthAggregator.ContainsPayloadName("test-hostname"))
		assert.False(t, client.agentHealthAggregator.ContainsPayloadName("totoro"))
	})

	t.Run("GetAgentHealth", func(t *testing.T) {
		ts := NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Write(apiV2AgentHealth)
		}))
		defer ts.Close()

		client := NewClient(ts.URL)
		healthPayloads, err := client.GetAgentHealth()
		require.NoError(t, err)
		require.Len(t, healthPayloads, 1)

		payload := healthPayloads[0]
		assert.Equal(t, "test-hostname", payload.Host.Hostname)
		assert.Equal(t, "7.50.0", payload.Host.GetAgentVersion())
		assert.Equal(t, "agent-health-issues", payload.EventType)
		assert.Len(t, payload.Issues, 1)

		issue, ok := payload.Issues["check-id-123"]
		require.True(t, ok)
		assert.Equal(t, "docker-permissions-issue", issue.Id)
		assert.Equal(t, "Docker Permissions Issue", issue.IssueName)
		assert.Equal(t, "Docker socket permissions error", issue.Title)
		assert.Equal(t, "permissions", issue.Category)
		assert.Equal(t, healthplatform.IssueSeverity_ISSUE_SEVERITY_HIGH, issue.Severity)
		assert.Contains(t, issue.Tags, "os:linux")
		assert.Contains(t, issue.Tags, "docker:installed")
	})

	t.Run("getAgentTelemetryLogs", func(t *testing.T) {
		payload := `{"request_type":"agent-logs","payload":{"logs":[{"level":"ERROR","stack_trace":"main.main()","tracer_time":1234567890,"count":3,"is_crash":false,"message":""}]}}`
		response, err := json.Marshal(api.APIFakeIntakePayloadsRawGETResponse{
			Payloads: []api.Payload{
				{Data: []byte(payload), Encoding: "application/json"},
			},
		})
		require.NoError(t, err)

		ts := NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Write(response)
		}))
		defer ts.Close()

		client := NewClient(ts.URL)
		err = client.getAgentTelemetryLogs()
		require.NoError(t, err)
		assert.True(t, client.agentTelemetryLogAggregator.ContainsPayloadName("agent-errortracking"))
		assert.False(t, client.agentTelemetryLogAggregator.ContainsPayloadName("totoro"))
	})

	t.Run("GetAgentTelemetryLogs", func(t *testing.T) {
		payload := `{"request_type":"agent-logs","payload":{"logs":[{"level":"ERROR","stack_trace":"main.main()","tracer_time":1234567890,"count":3,"is_crash":false,"message":""}]}}`
		response, err := json.Marshal(api.APIFakeIntakePayloadsRawGETResponse{
			Payloads: []api.Payload{
				{Data: []byte(payload), Encoding: "application/json"},
			},
		})
		require.NoError(t, err)

		ts := NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Write(response)
		}))
		defer ts.Close()

		client := NewClient(ts.URL)
		logs, err := client.GetAgentTelemetryLogs()
		require.NoError(t, err)
		require.Len(t, logs, 1)
		assert.Equal(t, "ERROR", logs[0].Level)
		assert.Equal(t, "main.main()", logs[0].StackTrace)
		assert.Equal(t, int64(1234567890), logs[0].TracerTime)
		assert.Equal(t, 3, logs[0].Count)
		assert.False(t, logs[0].IsCrash)
		assert.Empty(t, logs[0].Message)
	})

}

func TestGenResources(t *testing.T) {
	var raw []api.Payload
	for _, resource := range []*genresources.GenericResource{
		{Type: "gpu_device", Key: "one"},
		{Type: "gpu_device", Key: "two"},
		{Type: "other", Key: "one"},
	} {
		data, err := proto.Marshal(&genresources.GenericResourceEvent{Resource: resource})
		require.NoError(t, err)
		raw = append(raw, api.Payload{Data: data})
	}

	ts := NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/fakeintake/flushPayloads" {
			w.WriteHeader(http.StatusOK)
			return
		}
		assert.Equal(t, "/api/v2/genresources", r.URL.Query().Get("endpoint"))
		assert.NoError(t, json.NewEncoder(w).Encode(api.APIFakeIntakePayloadsRawGETResponse{Payloads: raw}))
	}))
	defer ts.Close()

	cl := NewClient(ts.URL)
	resources, err := cl.GetGenResources()
	require.NoError(t, err)
	require.Len(t, resources, 3)

	filtered, err := cl.FilterGenResources("gpu_device", func(payload *aggregator.GenResourcePayload) (bool, error) {
		return payload.GetResource().GetKey() == "one", nil
	})
	require.NoError(t, err)
	require.Len(t, filtered, 1)
	assert.Equal(t, "gpu_device", filtered[0].GetResource().GetType())
	assert.Equal(t, "one", filtered[0].GetResource().GetKey())
	require.NoError(t, cl.FlushServerAndResetAggregators())
	assert.Empty(t, cl.genResourcesAggregator.GetNames())
}
