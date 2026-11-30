// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package api

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/trace/config"

	"github.com/DataDog/datadog-go/v5/statsd"
)

func TestPipelineStatsProxy(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		slurp, err := io.ReadAll(req.Body)
		req.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		if body := string(slurp); body != "body" {
			t.Fatalf("invalid request body: %q", body)
		}
		if v := req.Header.Get("DD-API-KEY"); v != "123" {
			t.Fatalf("got invalid API key: %q", v)
		}
		if v := req.Header.Get("X-Datadog-Additional-Tags"); v != "key:val" {
			t.Fatalf("got invalid X-Datadog-Additional-Tags: %q", v)
		}
		_, err = w.Write([]byte("OK"))
		if err != nil {
			t.Fatal(err)
		}
	}))
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest("POST", "dummy.com/path", strings.NewReader("body"))
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	c := &config.AgentConfig{ContainerIDFromOriginInfo: config.NoopContainerIDFromOriginInfoFunc}
	newPipelineStatsProxy(c, []*url.URL{u}, staticAPIKeys("123"), nil, "key:val", &statsd.NoOpClient{}).ServeHTTP(rec, req)
	result := rec.Result()
	slurp, err := io.ReadAll(result.Body)
	result.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if string(slurp) != "OK" {
		t.Fatal("did not proxy")
	}
}

func TestPipelineStatsEndpoint(t *testing.T) {
	var cfg config.AgentConfig
	cfg.Endpoints = []*config.Endpoint{
		{Host: "https://trace.agent.datadoghq.com", APIKey: "test_api_key"},
		{Host: "https://trace.agent.datadoghq.eu", APIKey: "test_api_key_2"},
	}
	urls, credentials, mrf, err := pipelineStatsEndpoints(&cfg)
	keys := snapshotAPIKeys(credentials)
	assert.NoError(t, err)
	assert.Equal(t, urls[0].String(), "https://trace.agent.datadoghq.com/api/v0.1/pipeline_stats")
	assert.Equal(t, urls[1].String(), "https://trace.agent.datadoghq.eu/api/v0.1/pipeline_stats")
	assert.Equal(t, keys, []string{"test_api_key", "test_api_key_2"})
	assert.Equal(t, mrf, []bool{false, false})

	cfg.Endpoints = []*config.Endpoint{{Host: "trace.agent.datadoghq.com", APIKey: "test_api_key"}}
	urls, credentials, _, err = pipelineStatsEndpoints(&cfg)
	keys = snapshotAPIKeys(credentials)
	assert.NoError(t, err)
	assert.Equal(t, urls[0].String(), "trace.agent.datadoghq.com/api/v0.1/pipeline_stats")
	assert.Equal(t, keys[0], "test_api_key")

	cfg.Endpoints = []*config.Endpoint{
		{Host: "https://trace.agent.datadoghq.com", APIKey: "test_api_key"},
		{Host: "https://trace.agent.mrf.datadoghq.eu", APIKey: "test_api_key_mrf", IsMRF: true},
	}
	_, credentials, mrf, err = pipelineStatsEndpoints(&cfg)
	assert.NoError(t, err)
	assert.Equal(t, snapshotAPIKeys(credentials), []string{"test_api_key", "test_api_key_mrf"})
	assert.Equal(t, mrf, []bool{false, true})
}

func TestPipelineStatsProxyMRF(t *testing.T) {
	for _, tc := range []struct {
		name        string
		failoverAPM bool
		wantMRFHits int32
	}{
		{name: "failover off", failoverAPM: false, wantMRFHits: 0},
		{name: "failover on", failoverAPM: true, wantMRFHits: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var hits [2]atomic.Int32
			var urls []*url.URL
			for i := range hits {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
					slurp, err := io.ReadAll(req.Body)
					assert.NoError(t, err)
					assert.Equal(t, "body", string(slurp))
					hits[i].Add(1)
					w.WriteHeader(http.StatusAccepted)
				}))
				t.Cleanup(srv.Close)
				u, err := url.Parse(srv.URL)
				if err != nil {
					t.Fatal(err)
				}
				urls = append(urls, u)
			}
			c := &config.AgentConfig{
				ContainerIDFromOriginInfo: config.NoopContainerIDFromOriginInfoFunc,
				MaxRequestBytes:           1024,
				MRFFailoverAPMDefault:     tc.failoverAPM,
			}
			proxy := httptest.NewServer(newPipelineStatsProxy(c, urls, staticAPIKeys("key1", "key2"), []bool{false, true}, "key:val", &statsd.NoOpClient{}))
			t.Cleanup(proxy.Close)

			resp, err := http.Post(proxy.URL, "application/msgpack", strings.NewReader("body"))
			if !assert.NoError(t, err) {
				return
			}
			resp.Body.Close()
			assert.Equal(t, http.StatusAccepted, resp.StatusCode)
			assert.EqualValues(t, 1, hits[0].Load())
			assert.EqualValues(t, tc.wantMRFHits, hits[1].Load())
		})
	}
}

func TestPipelineStatsProxyMRFMaxRequestBytes(t *testing.T) {
	var hits [2]atomic.Int32
	var urls []*url.URL
	for i := range hits {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			hits[i].Add(1)
			w.WriteHeader(http.StatusAccepted)
		}))
		t.Cleanup(srv.Close)
		u, err := url.Parse(srv.URL)
		if err != nil {
			t.Fatal(err)
		}
		urls = append(urls, u)
	}
	c := &config.AgentConfig{
		ContainerIDFromOriginInfo: config.NoopContainerIDFromOriginInfoFunc,
		MaxRequestBytes:           2,
	}
	proxy := httptest.NewServer(newPipelineStatsProxy(c, urls, staticAPIKeys("key1", "key2"), []bool{false, true}, "key:val", &statsd.NoOpClient{}))
	t.Cleanup(proxy.Close)

	resp, err := http.Post(proxy.URL, "application/msgpack", strings.NewReader("body"))
	if !assert.NoError(t, err) {
		return
	}
	resp.Body.Close()
	assert.Equal(t, http.StatusBadGateway, resp.StatusCode)
	assert.EqualValues(t, 0, hits[0].Load())
	assert.EqualValues(t, 0, hits[1].Load())
}

func TestPipelineStatsProxyHandlerMRFRemoteConfigToggle(t *testing.T) {
	var hits [2]atomic.Int32
	conf := newTestReceiverConfig()
	conf.Endpoints = nil
	for i := range hits {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			hits[i].Add(1)
			w.WriteHeader(http.StatusAccepted)
		}))
		t.Cleanup(srv.Close)
		conf.Endpoints = append(conf.Endpoints, &config.Endpoint{Host: srv.URL, APIKey: "test", IsMRF: i == 1})
	}
	handler := newTestReceiverFromConfig(conf).pipelineStatsProxyHandler()
	send := func() {
		req := httptest.NewRequest(http.MethodPost, "/some/path", strings.NewReader("body"))
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusAccepted, rec.Code)
	}

	send()
	assert.EqualValues(t, 1, hits[0].Load())
	assert.EqualValues(t, 0, hits[1].Load())

	// Remote Config turns failover on without rebuilding the handler.
	failover := true
	conf.MRFFailoverAPMRC = &failover
	send()
	assert.EqualValues(t, 2, hits[0].Load())
	assert.EqualValues(t, 1, hits[1].Load())

	failover = false
	send()
	assert.EqualValues(t, 3, hits[0].Load())
	assert.EqualValues(t, 1, hits[1].Load())
}

func TestPipelineStatsProxyMRFPendingCredential(t *testing.T) {
	var hits [2]atomic.Int32
	var urls []*url.URL
	for i := range hits {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			hits[i].Add(1)
			w.WriteHeader(http.StatusAccepted)
		}))
		t.Cleanup(srv.Close)
		u, err := url.Parse(srv.URL)
		require.NoError(t, err)
		urls = append(urls, u)
	}
	c := &config.AgentConfig{
		ContainerIDFromOriginInfo: config.NoopContainerIDFromOriginInfoFunc,
		MaxRequestBytes:           1024,
		MRFFailoverAPMDefault:     true,
	}
	// Failover is on, but the MRF endpoint is still waiting on its delegated key.
	keys := []*config.Endpoint{{APIKey: "main"}, {HasPendingDelegatedAuth: true}}
	proxy := httptest.NewServer(newPipelineStatsProxy(c, urls, keys, []bool{false, true}, "key:val", &statsd.NoOpClient{}))
	t.Cleanup(proxy.Close)

	resp, err := http.Post(proxy.URL, "application/msgpack", strings.NewReader("body"))
	require.NoError(t, err)
	resp.Body.Close()
	assert.Equal(t, http.StatusAccepted, resp.StatusCode)
	assert.EqualValues(t, 1, hits[0].Load())
	assert.EqualValues(t, 0, hits[1].Load())
}

func TestPipelineStatsProxyMRFFilteredBeforeReadiness(t *testing.T) {
	var hits [3]atomic.Int32
	var urls []*url.URL
	for i := range hits {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			hits[i].Add(1)
			w.WriteHeader(http.StatusAccepted)
		}))
		t.Cleanup(srv.Close)
		u, err := url.Parse(srv.URL)
		require.NoError(t, err)
		urls = append(urls, u)
	}
	c := &config.AgentConfig{
		ContainerIDFromOriginInfo: config.NoopContainerIDFromOriginInfoFunc,
		MaxRequestBytes:           1024,
	}
	// A pending key ahead of the MRF slot must not shift the MRF mask onto the wrong target.
	keys := []*config.Endpoint{{APIKey: "main"}, {HasPendingDelegatedAuth: true}, {APIKey: "mrf"}}
	proxy := httptest.NewServer(newPipelineStatsProxy(c, urls, keys, []bool{false, false, true}, "key:val", &statsd.NoOpClient{}))
	t.Cleanup(proxy.Close)

	resp, err := http.Post(proxy.URL, "application/msgpack", strings.NewReader("body"))
	require.NoError(t, err)
	resp.Body.Close()
	assert.Equal(t, http.StatusAccepted, resp.StatusCode)
	assert.EqualValues(t, 1, hits[0].Load())
	assert.EqualValues(t, 0, hits[1].Load())
	assert.EqualValues(t, 0, hits[2].Load())
}

func TestPipelineStatsEndpointCredentialSnapshot(t *testing.T) {
	var additionalKey atomic.Value
	additionalKey.Store("initial-additional")
	cfg := config.New()
	cfg.Endpoints = []*config.Endpoint{{Host: "https://main.datadoghq.com", APIKey: "initial-main"}}
	cfg.ReadAdditionalEndpointKey = func(_, _ string, _ int) (string, bool) {
		return additionalKey.Load().(string), true
	}
	cfg.Endpoints = append(cfg.Endpoints, cfg.AdditionalEndpoint("apm_config.additional_endpoints", "https://secondary.datadoghq.com", "initial-additional", 0))
	_, endpoints, _, err := pipelineStatsEndpoints(cfg)
	require.NoError(t, err)

	cfg.UpdateAPIKey("rotated-main")
	additionalKey.Store("rotated-additional")
	assert.Equal(t, []string{"initial-main", "rotated-additional"}, snapshotAPIKeys(endpoints))

	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 1000; i++ {
			cfg.UpdateAPIKey("rotated-main")
		}
	}()
	for i := 0; i < 1000; i++ {
		key, ready := endpoints[0].GetAPIKeyIfReady()
		assert.True(t, ready)
		assert.Equal(t, "initial-main", key)
	}
	<-done
}

func TestPipelineStatsProxyHandler(t *testing.T) {
	t.Run("ok", func(t *testing.T) {
		var called bool
		srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, req *http.Request) {
			v := req.Header.Get("X-Datadog-Additional-Tags")
			tags := strings.Split(v, ",")
			m := make(map[string]string)
			for _, tag := range tags {
				kv := strings.Split(tag, ":")
				if strings.Contains(kv[0], "orchestrator") {
					t.Fatalf("non-fargate environment shouldn't contain '%s' tag : %q", kv[0], v)
				}
				m[kv[0]] = kv[1]
			}
			for _, tag := range []string{"host", "default_env", "agent_version"} {
				if _, ok := m[tag]; !ok {
					t.Fatalf("invalid X-Datadog-Additional-Tags header, should contain '%s': %q", tag, v)
				}
			}
			called = true
		}))
		req, err := http.NewRequest("POST", "/some/path", nil)
		if err != nil {
			t.Fatal(err)
		}
		conf := newTestReceiverConfig()
		conf.Endpoints[0].Host = srv.URL
		fmt.Println("srv url", srv.URL)
		receiver := newTestReceiverFromConfig(conf)
		receiver.pipelineStatsProxyHandler().ServeHTTP(httptest.NewRecorder(), req)
		if !called {
			t.Fatal("request not proxied")
		}
	})

	t.Run("proxy_code", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusAccepted)
		}))
		conf := newTestReceiverConfig()
		conf.Endpoints[0].Host = srv.URL
		req, _ := http.NewRequest("POST", "/some/path", nil)
		receiver := newTestReceiverFromConfig(conf)
		rec := httptest.NewRecorder()
		receiver.pipelineStatsProxyHandler().ServeHTTP(rec, req)
		resp := rec.Result()
		assert.Equal(t, http.StatusAccepted, resp.StatusCode)
		resp.Body.Close()
	})

	t.Run("ok_fargate", func(t *testing.T) {
		var called bool
		srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, req *http.Request) {
			v := req.Header.Get("X-Datadog-Additional-Tags")
			if !strings.Contains(v, "orchestrator:fargate_orchestrator") {
				t.Fatalf("invalid X-Datadog-Additional-Tags header, fargate env should contain '%s' tag: %q", "orchestrator", v)
			}
			called = true
		}))
		req, err := http.NewRequest("POST", "/some/path", nil)
		if err != nil {
			t.Fatal(err)
		}
		conf := newTestReceiverConfig()
		conf.Endpoints[0].Host = srv.URL
		conf.FargateOrchestrator = "orchestrator"
		receiver := newTestReceiverFromConfig(conf)
		receiver.pipelineStatsProxyHandler().ServeHTTP(httptest.NewRecorder(), req)
		if !called {
			t.Fatal("request not proxied")
		}
	})

	t.Run("error", func(t *testing.T) {
		req, err := http.NewRequest("POST", "/some/path", nil)
		if err != nil {
			t.Fatal(err)
		}
		rec := httptest.NewRecorder()
		conf := newTestReceiverConfig()
		conf.Endpoints[0].Host = ""
		conf.Site = "asd:\r\n"
		r := newTestReceiverFromConfig(conf)
		r.pipelineStatsProxyHandler().ServeHTTP(rec, req)
		res := rec.Result()
		if res.StatusCode != http.StatusInternalServerError {
			t.Fatalf("invalid response: %s", res.Status)
		}
		res.Body.Close()
		slurp, err := io.ReadAll(res.Body)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(slurp), "Pipeline stats forwarder is OFF") {
			t.Fatalf("invalid message: %q", slurp)
		}
	})
}

// assertEmptyBodyFansOut serves the proxy built by newProxy on a real HTTP
// server and sends it a POST with Content-Length: 0. httputil.ReverseProxy hands
// the transport a nil Body in that case, so this exercises the multi-target
// path with no body to read.
func assertEmptyBodyFansOut(t *testing.T, newProxy func(urls []*url.URL, keys []string) http.Handler) {
	t.Helper()
	var hits [2]atomic.Int32
	var urls []*url.URL
	for i := range hits {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			slurp, err := io.ReadAll(req.Body)
			assert.NoError(t, err)
			assert.Empty(t, slurp)
			hits[i].Add(1)
			w.WriteHeader(http.StatusAccepted)
		}))
		t.Cleanup(srv.Close)
		u, err := url.Parse(srv.URL)
		if err != nil {
			t.Fatal(err)
		}
		urls = append(urls, u)
	}

	proxy := httptest.NewServer(newProxy(urls, []string{"key1", "key2"}))
	t.Cleanup(proxy.Close)

	resp, err := http.Post(proxy.URL, "application/msgpack", http.NoBody)
	if !assert.NoError(t, err, "proxy dropped the connection on an empty-body request") {
		return
	}
	resp.Body.Close()
	assert.GreaterOrEqual(t, resp.StatusCode, 200)
	assert.Less(t, resp.StatusCode, 300)
	assert.EqualValues(t, 1, hits[0].Load(), "main endpoint not hit")
	assert.EqualValues(t, 1, hits[1].Load(), "additional endpoint not hit")
}

func TestPipelineStatsProxyMultipleEndpointsEmptyBody(t *testing.T) {
	assertEmptyBodyFansOut(t, func(urls []*url.URL, keys []string) http.Handler {
		c := &config.AgentConfig{ContainerIDFromOriginInfo: config.NoopContainerIDFromOriginInfoFunc, MaxRequestBytes: 1024}
		return newPipelineStatsProxy(c, urls, staticAPIKeys(keys...), nil, "key:val", &statsd.NoOpClient{})
	})
}
