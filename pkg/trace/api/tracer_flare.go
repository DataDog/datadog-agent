// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2023-present Datadog, Inc.

package api

import (
	stdlog "log"
	"net/http"
	"net/http/httputil"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/DataDog/datadog-agent/pkg/trace/log"
)

const (
	serverlessFlareEndpointPath = "/api/ui/support/serverless/flare"
)

var ddURLRegexp = regexp.MustCompile(`^app(\.[a-z]{2,}\d{1,2})?\.(datad(oghq|0g)\.(com|eu)|ddog-gov\.com)$`)
var ddBareSiteRegexp = regexp.MustCompile(`^([a-z]{2,}\d{1,2}\.)?(datad(oghq|0g)\.(com|eu)|ddog-gov\.com)$`)
var versionNumsddURLRegexp = regexp.MustCompile(`(\d+)\.(\d+)\.(\d+)`)

type endpointGetter func(url *url.URL, agentVersion string) *url.URL

// tracerFlareTransport forwards request to tracer flare endpoint.
type tracerFlareTransport struct {
	rt           http.RoundTripper
	getEndpoint  endpointGetter
	agentVersion string
	site         string
}

func getServerlessFlareEndpoint(u *url.URL, agentVersion string) *url.URL {
	// Prepend app. to bare Datadog sites (e.g. datadoghq.com, us7.datadoghq.com) so they
	// go through the same versioned flare host rewrite as app.<site> inputs.
	if u.Host == "" {
		normalizedPath := strings.TrimSuffix(strings.ToLower(u.Path), ".")
		switch {
		case ddBareSiteRegexp.MatchString(normalizedPath):
			u.Host = "app." + normalizedPath
		case ddURLRegexp.MatchString(normalizedPath):
			u.Host = normalizedPath
		}
	}

	normalizedHost := strings.TrimSuffix(strings.ToLower(u.Host), ".")
	if ddURLRegexp.MatchString(normalizedHost) {
		// Following existing logic to prefix the domain with the agent version.
		// https://github.com/DataDog/datadog-agent/blob/e9056abe94e8dbddd51bbc901036e7362442f02e/pkg/config/utils/endpoints.go#L129
		if matches := versionNumsddURLRegexp.FindStringSubmatch(agentVersion); len(matches) > 1 {
			versionNums := strings.Join(matches[1:], "-")
			newSubdomain := versionNums + "-flare"
			u.Host = newSubdomain + "." + strings.TrimPrefix(normalizedHost, "app.")
		} else {
			u.Host = normalizedHost
		}
	}

	u.Scheme = "https"
	u.Path = serverlessFlareEndpointPath

	return u
}

func (m *tracerFlareTransport) RoundTrip(req *http.Request) (rresp *http.Response, rerr error) {
	u, err := url.Parse(strings.TrimSpace(m.site))
	if err != nil {
		return nil, err
	}

	req.URL = m.getEndpoint(u, m.agentVersion)
	req.Host = req.URL.Host
	return m.rt.RoundTrip(req)
}

func (r *HTTPReceiver) tracerFlareHandler() http.Handler {
	apiKey := r.conf.APIKey()
	site := r.conf.Site

	rewrite := func(req *httputil.ProxyRequest) {
		req.SetXForwarded()
		req.Out.Header.Set("DD-API-KEY", apiKey)
	}

	logger := log.NewThrottled(5, 10*time.Second) // limit to 5 messages every 10 seconds
	transport := r.conf.NewHTTPTransport()
	agentVersion := r.conf.AgentVersion
	return &httputil.ReverseProxy{
		Rewrite:   rewrite,
		ErrorLog:  stdlog.New(logger, "tracer_flare.Proxy: ", 0),
		Transport: &tracerFlareTransport{transport, getServerlessFlareEndpoint, agentVersion, site},
	}
}
