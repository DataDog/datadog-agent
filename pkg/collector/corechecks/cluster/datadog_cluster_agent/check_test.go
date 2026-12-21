// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package datadogclusteragent

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/integration"
	"github.com/DataDog/datadog-agent/pkg/aggregator/sender"
	"github.com/DataDog/datadog-agent/pkg/collector/check"
	checkid "github.com/DataDog/datadog-agent/pkg/collector/check/id"
	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	configmodel "github.com/DataDog/datadog-agent/pkg/config/model"
	"github.com/DataDog/datadog-agent/pkg/metrics/servicecheck"
	"github.com/DataDog/datadog-agent/pkg/version"
)

// Keep datadog_requests ahead of leader_election_is_leader, as in the upstream
// DCA fixture. It uses the previous scrape's leader label on a leadership change.
const scrapeFixture = `# TYPE datadog_requests counter
datadog_requests{join_leader="true",status="success"} %d
# TYPE leader_election_is_leader gauge
leader_election_is_leader{is_leader="%s",join_leader="true"} 1
# TYPE go_goroutines gauge
go_goroutines 27
# TYPE go_threads gauge
go_threads{component="cluster-agent",source="runtime"} 5
# TYPE go_memstats_alloc_bytes gauge
go_memstats_alloc_bytes 19164000
# TYPE go_memstats_alloc_bytes_total counter
go_memstats_alloc_bytes_total 59788048
# TYPE external_metrics_api_elapsed histogram
external_metrics_api_elapsed_bucket{le="0.00001"} 1
external_metrics_api_elapsed_bucket{le="1"} 2
external_metrics_api_elapsed_bucket{le="1e16"} 3
external_metrics_api_elapsed_bucket{le="+Inf"} 3
external_metrics_api_elapsed_sum 4.5
external_metrics_api_elapsed_count 3
# TYPE external_metrics_delay_seconds summary
external_metrics_delay_seconds{quantile="0.005"} 2
external_metrics_delay_seconds_sum 4.5
external_metrics_delay_seconds_count 3
# TYPE unrelated gauge
unrelated 99
`

func TestRunPreservesClusterAgentMetricsAcrossLeadershipChange(t *testing.T) {
	type scrape struct {
		total         int
		leader        string
		counterLeader string
		wantDelta     float64
	}
	scrapes := []scrape{
		{total: 13006, leader: "false"},
		{total: 13006, leader: "false", counterLeader: "false", wantDelta: 13006},
		{total: 13010, leader: "true", counterLeader: "false", wantDelta: 4},
		{total: 13010, leader: "true", counterLeader: "true", wantDelta: 0},
		{total: 10, leader: "true", counterLeader: "true", wantDelta: 10},
	}
	agentVersion := version.AgentVersion
	version.AgentVersion = "7.99.1-rc.2"
	t.Cleanup(func() { version.AgentVersion = agentVersion })
	var request atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/metrics" || r.Header.Get("Accept") != "text/plain" ||
			r.Header.Get("User-Agent") != "Datadog Agent/7.99.1" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		i := int(request.Add(1)) - 1
		if i >= len(scrapes) {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = fmt.Fprintf(w, scrapeFixture, scrapes[i].total, scrapes[i].leader)
	}))
	t.Cleanup(ts.Close)

	configmock.New(t)
	chk := newCheck(t)
	s := &recordingSender{}
	endpoint := ts.URL + "/metrics"
	instance := integration.Data("prometheus_url: " + endpoint + "\ntags: [kube_namespace:datadog]")
	require.NoError(t, chk.Configure(s, integration.FakeConfigHash, instance, nil, "file", "file"))
	require.Equal(t, []string{"kube_namespace:datadog"}, s.customTags)

	for i, scrape := range scrapes {
		s.metrics = nil
		require.NoError(t, chk.Run())
		require.Equal(t, submittedHealth{"datadog.cluster_agent.prometheus.health",
			servicecheck.ServiceCheckOK, []string{"endpoint:" + endpoint}}, s.health)

		if i == 0 {
			// The first scrape emits only health and builds the join.
			require.Empty(t, s.metrics)
			continue
		}

		leader := "is_leader:" + scrape.leader
		smallBucket, bucket, count, sum := 0.0, 0.0, 0.0, 0.0
		if i == 1 {
			smallBucket, bucket, count, sum = 1, 2, 3, 4.5
		}
		want := []submittedMetric{
			{"Count", "datadog.cluster_agent.datadog.requests", scrape.wantDelta,
				[]string{"join_leader:true", "status:success", "is_leader:" + scrape.counterLeader}},
			{"Gauge", "datadog.cluster_agent.go.goroutines", 27, []string{leader}},
			{"Gauge", "datadog.cluster_agent.go.threads", 5, []string{"component:cluster-agent", "source:runtime", leader}},
			{"Gauge", "datadog.cluster_agent.go.memstats.alloc_bytes", 19164000, []string{leader}},
			{"Count", "datadog.cluster_agent.external_metrics.api_elapsed.count", smallBucket, []string{"upper_bound:1e-05", leader}},
			{"Count", "datadog.cluster_agent.external_metrics.api_elapsed.count", bucket, []string{"upper_bound:1.0", leader}},
			{"Count", "datadog.cluster_agent.external_metrics.api_elapsed.count", count, []string{"upper_bound:1e+16", leader}},
			{"Count", "datadog.cluster_agent.external_metrics.api_elapsed.count", count, []string{"upper_bound:none", leader}},
			{"Count", "datadog.cluster_agent.external_metrics.api_elapsed.sum", sum, []string{leader}},
			{"Gauge", "datadog.cluster_agent.external_metrics.delay_seconds.quantile", 2, []string{"quantile:0.005", leader}},
			{"Count", "datadog.cluster_agent.external_metrics.delay_seconds.count", count, []string{leader}},
			{"Count", "datadog.cluster_agent.external_metrics.delay_seconds.sum", sum, []string{leader}},
		}
		for _, metrics := range [][]submittedMetric{want, s.metrics} {
			for _, metric := range metrics {
				slices.Sort(metric.Tags)
			}
		}
		require.ElementsMatch(t, want, s.metrics)
	}

	s.metrics = nil
	require.ErrorContains(t, chk.Run(), "503")
	require.Equal(t, servicecheck.ServiceCheckCritical, s.health.status)
	require.Empty(t, s.metrics)
}

func TestRunCounterExpiry(t *testing.T) {
	configmock.New(t)
	synctest.Test(t, func(t *testing.T) {
		chk := newCheck(t)
		s := &recordingSender{}
		instance := integration.Data("prometheus_url: http://cluster-agent:5000/metrics")
		require.NoError(t, chk.Configure(s, integration.FakeConfigHash, instance, nil, "file", "file"))
		var value int64
		// A real socket is not durably blocking, so it would stall the bubble's clock.
		chk.client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
			body := fmt.Sprintf("# TYPE datadog_requests counter\ndatadog_requests %d\n", value)
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
		})

		require.NoError(t, chk.Run())
		require.Empty(t, s.metrics)

		for _, step := range []struct {
			advance time.Duration
			value   int64
			want    float64
		}{
			{value: 10, want: 10},
			{advance: 24 * time.Hour, value: 15, want: 5},
			{advance: 25*time.Hour + time.Minute, value: 20, want: 20},
		} {
			time.Sleep(step.advance)
			value = step.value
			s.metrics = nil
			require.NoError(t, chk.Run())
			require.Equal(t, []submittedMetric{{"Count", "datadog.cluster_agent.datadog.requests", step.want, []string{}}}, s.metrics)
		}
	})
}

func TestRunRejectsHTTPSRedirect(t *testing.T) {
	cfg := configmock.New(t)
	cfg.Set("skip_ssl_validation", true, configmodel.SourceAgentRuntime)
	var requests atomic.Int32
	tlsServer := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		requests.Add(1)
	}))
	t.Cleanup(tlsServer.Close)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, tlsServer.URL, http.StatusFound)
	}))
	t.Cleanup(ts.Close)

	chk := newCheck(t)
	instance := integration.Data("prometheus_url: " + ts.URL + "/metrics")
	require.NoError(t, chk.Configure(&recordingSender{}, integration.FakeConfigHash, instance, nil, "file", "file"))
	require.ErrorContains(t, chk.Run(), "redirect to https is unsupported")
	require.Zero(t, requests.Load())
}

func TestRunHealthEndpointTagAndRedirectLimit(t *testing.T) {
	configmock.New(t)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if left, _ := strconv.Atoi(r.URL.Query().Get("redirects")); left > 0 {
			http.Redirect(w, r, "/metrics?redirects="+strconv.Itoa(left-1), http.StatusFound)
		}
	}))
	t.Cleanup(ts.Close)
	for _, tc := range []struct {
		name      string
		endpoint  string
		wantError string
		status    servicecheck.ServiceCheckStatus
	}{
		{"configured URL in tag", "HTTP" + strings.TrimPrefix(ts.URL, "http") + "/metrics", "", servicecheck.ServiceCheckOK},
		{"30 redirects", ts.URL + "/metrics?redirects=30", "", servicecheck.ServiceCheckOK},
		{"31 redirects", ts.URL + "/metrics?redirects=31", "stopped after 30 redirects", servicecheck.ServiceCheckCritical},
	} {
		t.Run(tc.name, func(t *testing.T) {
			chk := newCheck(t)
			s := &recordingSender{}
			instance := integration.Data("prometheus_url: " + tc.endpoint)
			require.NoError(t, chk.Configure(s, integration.FakeConfigHash, instance, nil, "file", "file"))
			if err := chk.Run(); tc.wantError == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.wantError)
			}
			require.Equal(t, submittedHealth{"datadog.cluster_agent.prometheus.health", tc.status,
				[]string{"endpoint:" + tc.endpoint}}, s.health)
		})
	}
}

func TestRunKeepsHealthOKForInvalidResponseBodies(t *testing.T) {
	configmock.New(t)
	for _, tc := range []struct {
		name          string
		body          string
		contentLength string
		wantError     string
	}{
		{"parse error", "# TYPE invalid unsupported\ninvalid 1\n", "", "parse prometheus metrics"},
		{"read error", "# TYPE go_goroutines gauge\n", "64", "read response body"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if tc.contentLength != "" {
					w.Header().Set("Content-Length", tc.contentLength)
				}
				_, _ = fmt.Fprint(w, tc.body)
			}))
			t.Cleanup(ts.Close)
			chk := newCheck(t)
			s := &recordingSender{}
			endpoint := ts.URL + "/metrics"
			instance := integration.Data("prometheus_url: " + endpoint)
			require.NoError(t, chk.Configure(s, integration.FakeConfigHash, instance, nil, "file", "file"))
			require.ErrorContains(t, chk.Run(), tc.wantError)
			require.Equal(t, submittedHealth{"datadog.cluster_agent.prometheus.health",
				servicecheck.ServiceCheckOK, []string{"endpoint:" + endpoint}}, s.health)
			require.Empty(t, s.metrics)
		})
	}
}

const defaultInstance = "prometheus_url: http://localhost:5000/metrics"

func TestConfigureFallsBackForCustomOpenMetricsOptions(t *testing.T) {
	configmock.New(t)
	for _, tc := range []struct {
		name       string
		instance   string
		initConfig string
	}{
		{"custom metric mappings", defaultInstance + "\nmetrics: [extra]", ""},
		{"instance authentication", defaultInstance + "\nbearer_token_auth: true", ""},
		{"init config options", defaultInstance, "timeout: 30"},
		{"https", "prometheus_url: https://localhost:5000/metrics", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := newCheck(t).Configure(nil, integration.FakeConfigHash,
				[]byte(tc.instance), []byte(tc.initConfig), "file", "file")
			require.ErrorIs(t, err, check.ErrSkipCheckInstance)
		})
	}
}

func TestConfigureIgnoresHTTPSOnlyProxy(t *testing.T) {
	cfg := configmock.New(t)
	cfg.Set("proxy.http", "", configmodel.SourceAgentRuntime)
	cfg.Set("proxy.https", "http://proxy.example:3128", configmodel.SourceAgentRuntime)
	chk := newCheck(t)
	instance := integration.Data("prometheus_url: http://10.1.2.3:5000/metrics")
	require.NoError(t, chk.Configure(&recordingSender{}, integration.FakeConfigHash, instance, nil, "file", "file"))

	transport, ok := chk.client.Transport.(*http.Transport)
	require.True(t, ok)
	require.NotNil(t, transport.Proxy)
	proxyURL, err := transport.Proxy(chk.request)
	require.NoError(t, err)
	require.Nil(t, proxyURL)
}

func TestConfigureFallsBackForAgentSettings(t *testing.T) {
	t.Run("proxy with CIDR bypass", func(t *testing.T) {
		cfg := configmock.New(t)
		cfg.Set("proxy.http", "http://proxy.example:3128", configmodel.SourceAgentRuntime)
		cfg.Set("proxy.no_proxy", []string{"10.0.0.0/8", ".svc", ".cluster.local"}, configmodel.SourceAgentRuntime)
		cfg.Set("no_proxy_nonexact_match", false, configmodel.SourceAgentRuntime)
		err := newCheck(t).Configure(nil, integration.FakeConfigHash,
			[]byte("prometheus_url: http://10.1.2.3:5000/metrics"), nil, "file", "file")
		require.ErrorIs(t, err, check.ErrSkipCheckInstance)
		require.ErrorContains(t, err, "Agent HTTP proxy")
	})
	t.Run("core loader disabled", func(t *testing.T) {
		cfg := configmock.New(t)
		cfg.Set("datadog_cluster_agent.use_core_loader", false, configmodel.SourceAgentRuntime)
		err := newCheck(t).Configure(nil, integration.FakeConfigHash, []byte(defaultInstance), nil, "file", "file")
		require.ErrorIs(t, err, check.ErrSkipCheckInstance)
		require.ErrorContains(t, err, "Go check is disabled")
	})
}

func TestConfigureAcceptsLoaderAndShadowMetadata(t *testing.T) {
	configmock.New(t)
	for _, tc := range []struct {
		name       string
		instance   string
		initConfig string
	}{
		{"core loader in init config", defaultInstance, "loader: core"},
		{"instance overrides init loader", defaultInstance + "\nloader: core", "loader: python"},
		{"shadow metadata", defaultInstance + "\n_datadog:\n  execution_mode: shadow", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := newCheck(t).Configure(&recordingSender{}, integration.FakeConfigHash,
				[]byte(tc.instance), []byte(tc.initConfig), "file", "file")
			require.NoError(t, err)
		})
	}
}

func TestConfigureReportsUnsupportedOptionsWithExplicitCoreLoader(t *testing.T) {
	configmock.New(t)
	for _, tc := range []struct {
		name       string
		instance   string
		initConfig string
	}{
		{"core loader in init config", defaultInstance + "\nmetrics: [extra]", "loader: core"},
		{"instance overrides init loader", defaultInstance + "\nloader: core\nmetrics: [extra]", "loader: python"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := newCheck(t).Configure(nil, integration.FakeConfigHash,
				[]byte(tc.instance), []byte(tc.initConfig), "file", "file")
			require.ErrorContains(t, err, "unsupported Cluster Agent instance options")
			require.NotErrorIs(t, err, check.ErrSkipCheckInstance)
		})
	}
}

func newCheck(t *testing.T) *Check {
	t.Helper()
	factoryOption := Factory()
	factory, ok := factoryOption.Get()
	require.True(t, ok)
	chk, ok := factory().(*Check)
	require.True(t, ok)
	t.Cleanup(chk.Cancel)
	return chk
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

type submittedMetric struct {
	Method string
	Name   string
	Value  float64
	Tags   []string
}

type submittedHealth struct {
	name   string
	status servicecheck.ServiceCheckStatus
	tags   []string
}

type recordingSender struct {
	sender.Sender
	sender.SenderManager
	metrics    []submittedMetric
	health     submittedHealth
	customTags []string
}

func (s *recordingSender) GetSender(checkid.ID) (sender.Sender, error) {
	return s, nil
}

func (*recordingSender) FinalizeCheckServiceTag() {}
func (*recordingSender) Commit()                  {}

func (s *recordingSender) SetCheckCustomTags(tags []string) {
	s.customTags = tags
}

func (s *recordingSender) Gauge(name string, value float64, _ string, tags []string) {
	s.metrics = append(s.metrics, submittedMetric{"Gauge", name, value, tags})
}

func (s *recordingSender) Count(name string, value float64, _ string, tags []string) {
	s.metrics = append(s.metrics, submittedMetric{"Count", name, value, tags})
}

func (s *recordingSender) ServiceCheck(name string, status servicecheck.ServiceCheckStatus, _ string, tags []string, _ string) {
	s.health = submittedHealth{name, status, tags}
}
