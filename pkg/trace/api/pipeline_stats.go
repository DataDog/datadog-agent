// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package api

import (
	"errors"
	"fmt"
	"io"
	stdlog "log"
	"net/http"
	"net/http/httputil"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/DataDog/datadog-agent/pkg/trace/config"
	"github.com/DataDog/datadog-agent/pkg/trace/log"
	"github.com/DataDog/datadog-go/v5/statsd"
)

const (
	pipelineStatsURLSuffix = "/api/v0.1/pipeline_stats"
)

// pipelineStatsEndpoint returns the pipeline intake url and the corresponding API key.
func pipelineStatsEndpoints(cfg *config.AgentConfig) (urls []*url.URL, apiKeys []*config.Endpoint, mrf []bool, err error) {
	if e := cfg.Endpoints; len(e) == 0 || e[0].Host == "" || e[0].APIKey == "" {
		return nil, nil, nil, errors.New("config was not properly validated")
	}
	for _, e := range cfg.Endpoints {
		urlStr := e.Host + pipelineStatsURLSuffix
		log.Debugf("[pipeline_stats] Intake URL %s", urlStr)
		url, err := url.Parse(urlStr)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("error parsing pipeline stats intake URL %q: %v", urlStr, err)
		}
		urls = append(urls, url)
		endpoint := *e
		apiKeys = append(apiKeys, &endpoint)
		mrf = append(mrf, e.IsMRF)
	}
	return urls, apiKeys, mrf, nil
}

// pipelineStatsProxyHandler returns a new HTTP handler which will proxy requests to the pipeline stats intake.
func (r *HTTPReceiver) pipelineStatsProxyHandler() http.Handler {
	log.Debug("[pipeline_stats] Creating proxy handler")
	urls, apiKeys, mrf, err := pipelineStatsEndpoints(r.conf)
	if err != nil {
		log.Errorf("[pipeline_stats] Failed to start pipeline stats proxy handler: %v", err)
		return pipelineStatsErrorHandler(err)
	}
	tags := fmt.Sprintf("host:%s,default_env:%s,agent_version:%s", r.conf.Hostname, r.conf.DefaultEnv, r.conf.AgentVersion)
	if orch := r.conf.FargateOrchestrator; orch != config.OrchestratorUnknown {
		tag := "orchestrator:fargate_" + strings.ToLower(string(orch))
		tags = tags + "," + tag
	}
	return newPipelineStatsProxy(r.conf, urls, apiKeys, mrf, tags, r.statsd)
}

func pipelineStatsErrorHandler(err error) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		msg := fmt.Sprintf("Pipeline stats forwarder is OFF: %v", err)
		http.Error(w, msg, http.StatusInternalServerError)
	})
}

// newPipelineStatsProxy creates an http.ReverseProxy which forwards requests to the pipeline stats intake.
// The tags will be added as a header to all proxied requests.
func newPipelineStatsProxy(conf *config.AgentConfig, urls []*url.URL, apiKeys []*config.Endpoint, mrf []bool, tags string, statsd statsd.ClientInterface) *httputil.ReverseProxy {
	log.Debug("[pipeline_stats] Creating reverse proxy")
	cidProvider := NewContainerIDProviderFromConfig(conf)
	rewrite := func(req *httputil.ProxyRequest) {
		req.SetXForwarded()
		req.Out.Header.Set("Via", "trace-agent "+conf.AgentVersion)
		containerID := cidProvider.GetContainerID(req.In.Context(), req.In.Header)
		if ctags := getContainerTags(conf.ContainerTags, containerID); ctags != "" {
			ctagsHeader := normalizeHTTPHeader(ctags)
			req.Out.Header.Set("X-Datadog-Container-Tags", ctagsHeader)
			log.Debugf("Setting header X-Datadog-Container-Tags=%s for pipeline stats proxy", ctagsHeader)
		}
		req.Out.Header.Set("X-Datadog-Additional-Tags", tags)
		log.Debugf("Setting header X-Datadog-Additional-Tags=%s for pipeline stats proxy", tags)
		_ = statsd.Count("datadog.trace_agent.pipelines_stats", 1, nil, 1)
	}
	logger := log.NewThrottled(5, 10*time.Second) // limit to 5 messages every 10 seconds
	return &httputil.ReverseProxy{
		Rewrite:   rewrite,
		ErrorLog:  stdlog.New(logger, "pipeline_stats.Proxy: ", 0),
		Transport: &multiDataStreamsTransport{rt: conf.NewHTTPTransport(), targets: urls, keys: apiKeys, mrf: mrf, failoverAPM: conf.MRFFailoverAPM, maxRequestBytes: conf.MaxRequestBytes},
	}
}

// multiDataStreamsTransport sends HTTP requests to multiple targets using an
// underlying http.RoundTripper. API keys are set separately for each target.
// When multiple endpoints are in use the response from the main endpoint
// is proxied back to the client, while for all additional endpoints the
// response is discarded. There is no de-duplication done between endpoint
// hosts or api keys.
type multiDataStreamsTransport struct {
	rt              http.RoundTripper
	targets         []*url.URL
	keys            []*config.Endpoint
	mrf             []bool
	failoverAPM     func() bool
	maxRequestBytes int64
}

func (m *multiDataStreamsTransport) activeTargets() ([]*url.URL, []*config.Endpoint) {
	if !slices.Contains(m.mrf, true) || m.failoverAPM() {
		return m.targets, m.keys
	}
	targets := make([]*url.URL, 0, len(m.targets))
	keys := make([]*config.Endpoint, 0, len(m.keys))
	for i, u := range m.targets {
		if !m.mrf[i] {
			targets = append(targets, u)
			keys = append(keys, m.keys[i])
		}
	}
	return targets, keys
}

func (m *multiDataStreamsTransport) RoundTrip(req *http.Request) (rresp *http.Response, rerr error) {
	targets, keys := readyProxyEndpoints(m.activeTargets())
	if len(targets) == 0 {
		if req.Body != nil {
			req.Body.Close()
		}
		return nil, errNoReadyProxyEndpoint
	}
	setTarget := func(r *http.Request, u *url.URL, apiKey string) {
		r.Host = u.Host
		r.URL = u
		r.Header.Set("DD-API-KEY", apiKey)
	}
	// Take the direct path only when a single endpoint is configured. When MRF
	// or credential filtering leaves one target, still go through
	// replayableBody so the MaxRequestBytes limit stays stable.
	if len(m.targets) == 1 {
		setTarget(req, targets[0], keys[0])
		rresp, rerr = m.rt.RoundTrip(req)
		if rerr != nil {
			log.Errorf("[pipeline_stats] RoundTrip failed: %v", rerr)
		} else {
			log.Debugf("[pipeline_stats] Returned status: %s, from host: %s, path: %s", rresp.Status, targets[0].Host, targets[0].Path)
		}

		return rresp, rerr
	}
	body, err := replayableBody(req, m.maxRequestBytes)
	if err != nil {
		return nil, err
	}
	for i, u := range targets {
		newreq := req.Clone(req.Context())
		newreq.Body = body()
		setTarget(newreq, u, keys[i])
		if i == 0 {
			// given the way we construct the list of targets the main endpoint
			// will be the first one called, we return its response and error
			rresp, rerr = m.rt.RoundTrip(newreq)
			if rerr != nil {
				log.Errorf("[pipeline_stats] RoundTrip failed: %v", rerr)
			} else {
				log.Debugf("[pipeline_stats] Returned status: %s, from host: %s, path: %s", rresp.Status, targets[0].Host, targets[0].Path)
			}
			continue
		}

		if resp, err := m.rt.RoundTrip(newreq); err == nil {
			// we discard responses for all subsequent requests
			io.Copy(io.Discard, resp.Body) //nolint:errcheck
			resp.Body.Close()
		} else {
			log.Errorf("[pipeline_stats] RoundTrip to additional endpoint %s failed: %v", u.Host, err)
		}
	}
	return rresp, rerr
}
