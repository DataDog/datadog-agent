// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2023-present Datadog, Inc.

package api

import (
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func getTraceFlareBody(multipartBoundary string) io.ReadCloser {
	bodyReader, bodyWriter := io.Pipe()

	writer := multipart.NewWriter(bodyWriter)
	writer.SetBoundary(multipartBoundary)

	go func() {
		defer bodyWriter.Close()
		defer writer.Close()

		archive, err := os.Create("flare.zip")
		if err != nil {
			bodyWriter.CloseWithError(err)
			return
		}
		archive.Close()
		defer os.Remove("flare.zip")

		p, err := writer.CreateFormFile("flare_file", filepath.Base("flare.zip"))
		if err != nil {
			bodyWriter.CloseWithError(err)
			return
		}
		file, err := os.Open("flare.zip")
		if err != nil {
			bodyWriter.CloseWithError(err)
			return
		}
		defer file.Close()

		_, err = io.Copy(p, file)

		if err != nil {
			bodyWriter.CloseWithError(err)
			return
		}

		writer.WriteField("case_id", "case_id")
		writer.WriteField("source", "tracer_go")
		writer.WriteField("email", "test@test.com")
		writer.WriteField("hostname", "hostname")
	}()

	return bodyReader

}

func mockGetServerlessFlareEndpoint(url *url.URL, _ string) *url.URL {
	url.Path = "/api/ui/support/serverless/flare"

	return url
}

func TestGetServerlessFlareEndpoint(t *testing.T) {
	const defaultAgentVersion = "7.50.0-devel+git.488.be5861b"

	tests := []struct {
		name         string
		site         string
		agentVersion string
		expected     string
	}{
		// Bare root and regional sites
		{
			name:         "bare root datadoghq.com",
			site:         "datadoghq.com",
			agentVersion: defaultAgentVersion,
			expected:     "https://7-50-0-flare.datadoghq.com/api/ui/support/serverless/flare",
		},
		{
			name:         "bare root datadoghq.eu",
			site:         "datadoghq.eu",
			agentVersion: defaultAgentVersion,
			expected:     "https://7-50-0-flare.datadoghq.eu/api/ui/support/serverless/flare",
		},
		{
			name:         "bare root ddog-gov.com",
			site:         "ddog-gov.com",
			agentVersion: defaultAgentVersion,
			expected:     "https://7-50-0-flare.ddog-gov.com/api/ui/support/serverless/flare",
		},
		{
			name:         "bare regional us3",
			site:         "us3.datadoghq.com",
			agentVersion: defaultAgentVersion,
			expected:     "https://7-50-0-flare.us3.datadoghq.com/api/ui/support/serverless/flare",
		},
		{
			name:         "bare regional us5",
			site:         "us5.datadoghq.com",
			agentVersion: defaultAgentVersion,
			expected:     "https://7-50-0-flare.us5.datadoghq.com/api/ui/support/serverless/flare",
		},
		{
			name:         "bare regional us7",
			site:         "us7.datadoghq.com",
			agentVersion: defaultAgentVersion,
			expected:     "https://7-50-0-flare.us7.datadoghq.com/api/ui/support/serverless/flare",
		},
		{
			name:         "bare regional ap1",
			site:         "ap1.datadoghq.com",
			agentVersion: defaultAgentVersion,
			expected:     "https://7-50-0-flare.ap1.datadoghq.com/api/ui/support/serverless/flare",
		},
		{
			name:         "bare regional ap2",
			site:         "ap2.datadoghq.com",
			agentVersion: defaultAgentVersion,
			expected:     "https://7-50-0-flare.ap2.datadoghq.com/api/ui/support/serverless/flare",
		},
		{
			name:         "bare regional datad0g.com",
			site:         "us7.datad0g.com",
			agentVersion: defaultAgentVersion,
			expected:     "https://7-50-0-flare.us7.datad0g.com/api/ui/support/serverless/flare",
		},
		{
			name:         "bare root datad0g.eu",
			site:         "datad0g.eu",
			agentVersion: defaultAgentVersion,
			expected:     "https://7-50-0-flare.datad0g.eu/api/ui/support/serverless/flare",
		},

		// Input normalization
		{
			name:         "uppercase bare regional site",
			site:         "US7.datadoghq.com",
			agentVersion: defaultAgentVersion,
			expected:     "https://7-50-0-flare.us7.datadoghq.com/api/ui/support/serverless/flare",
		},
		{
			name:         "trailing dot bare regional site",
			site:         "us7.datadoghq.com.",
			agentVersion: defaultAgentVersion,
			expected:     "https://7-50-0-flare.us7.datadoghq.com/api/ui/support/serverless/flare",
		},
		{
			name:         "uppercase and trailing dot full app URL",
			site:         "https://APP.US7.DATADOGHQ.COM./test",
			agentVersion: defaultAgentVersion,
			expected:     "https://7-50-0-flare.us7.datadoghq.com/api/ui/support/serverless/flare",
		},

		// Bare app.<site> without scheme
		{
			name:         "bare app root site",
			site:         "app.datadoghq.com",
			agentVersion: defaultAgentVersion,
			expected:     "https://7-50-0-flare.datadoghq.com/api/ui/support/serverless/flare",
		},
		{
			name:         "bare app regional site",
			site:         "app.us7.datadoghq.com",
			agentVersion: defaultAgentVersion,
			expected:     "https://7-50-0-flare.us7.datadoghq.com/api/ui/support/serverless/flare",
		},

		// Full https://app.<site>/test URLs
		{
			name:         "full app root URL",
			site:         "https://app.datadoghq.com/test",
			agentVersion: defaultAgentVersion,
			expected:     "https://7-50-0-flare.datadoghq.com/api/ui/support/serverless/flare",
		},
		{
			name:         "full app regional URL",
			site:         "https://app.us7.datadoghq.com/test",
			agentVersion: defaultAgentVersion,
			expected:     "https://7-50-0-flare.us7.datadoghq.com/api/ui/support/serverless/flare",
		},

		// Preserved explicit and custom URLs
		{
			name:         "explicit regional URL without app subdomain",
			site:         "https://us3.datadoghq.com/test",
			agentVersion: defaultAgentVersion,
			expected:     "https://us3.datadoghq.com/api/ui/support/serverless/flare",
		},
		{
			name:         "custom proxy domain URL",
			site:         "https://datadog.random.com/test",
			agentVersion: defaultAgentVersion,
			expected:     "https://datadog.random.com/api/ui/support/serverless/flare",
		},

		// Unparseable agentVersion fallback
		{
			name:         "non-semver agentVersion falls back to app.<site>",
			site:         "us7.datadoghq.com",
			agentVersion: "devel",
			expected:     "https://app.us7.datadoghq.com/api/ui/support/serverless/flare",
		},
		{
			name:         "empty agentVersion falls back to app.<site>",
			site:         "us7.datadoghq.com",
			agentVersion: "",
			expected:     "https://app.us7.datadoghq.com/api/ui/support/serverless/flare",
		},
		{
			name:         "unparseable agentVersion normalizes uppercase full app URL",
			site:         "https://APP.US7.DATADOGHQ.COM./test",
			agentVersion: "devel",
			expected:     "https://app.us7.datadoghq.com/api/ui/support/serverless/flare",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			testURL, err := url.Parse(tc.site)
			require.NoError(t, err)

			got := getServerlessFlareEndpoint(testURL, tc.agentVersion)
			assert.Equal(t, tc.expected, got.String())
		})
	}
}

func TestTracerFlareProxyHandler(t *testing.T) {
	t.Run("ok", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if req.Method != "POST" {
				w.WriteHeader(http.StatusInternalServerError)
			}

			switch req.URL.Path {
			case "/api/ui/support/serverless/flare":
				assert.Equal(t, "test", req.Header.Get("DD-API-KEY"), "got invalid API key: %q", req.Header.Get("DD-API-KEY"))
				err := req.ParseMultipartForm(1000000)
				assert.Nil(t, err)

				assert.Equal(t, "case_id", req.FormValue("case_id"))
				assert.Equal(t, "tracer_go", req.FormValue("source"))
				assert.Equal(t, "test@test.com", req.FormValue("email"))
				assert.Equal(t, "hostname", req.FormValue("hostname"))
				assert.Equal(t, "flare.zip", req.MultipartForm.File["flare_file"][0].Filename)

				w.WriteHeader(http.StatusOK)
			default:
				w.WriteHeader(http.StatusInternalServerError)
			}
		}))
		defer srv.Close()

		req, err := http.NewRequest(http.MethodPost, srv.URL, nil)
		assert.NoError(t, err)
		boundaryWriter := multipart.NewWriter(nil)

		req.Header.Set("Content-Type", boundaryWriter.FormDataContentType())
		req.Body = getTraceFlareBody(boundaryWriter.Boundary())
		req.ContentLength = -1

		rec := httptest.NewRecorder()
		cfg := newTestReceiverConfig()
		cfg.Site = srv.URL
		receiver := newTestReceiverFromConfig(cfg)
		handler := receiver.tracerFlareHandler()
		handler.(*httputil.ReverseProxy).Transport.(*tracerFlareTransport).getEndpoint = mockGetServerlessFlareEndpoint
		handler.(*httputil.ReverseProxy).Transport.(*tracerFlareTransport).agentVersion = "1.1.1"

		req.URL.Scheme = "http"
		handler.ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code)
	})

	t.Run("invalid host", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) {}))
		defer srv.Close()

		req, err := http.NewRequest(http.MethodPost, srv.URL, nil)
		assert.NoError(t, err)
		boundaryWriter := multipart.NewWriter(nil)

		req.Header.Set("Content-Type", boundaryWriter.FormDataContentType())
		req.Body = getTraceFlareBody(boundaryWriter.Boundary())
		req.ContentLength = -1

		rec := httptest.NewRecorder()
		cfg := newTestReceiverConfig()
		cfg.Site = srv.URL
		receiver := newTestReceiverFromConfig(cfg)
		receiver.tracerFlareHandler().ServeHTTP(rec, req)
		require.Equal(t, http.StatusBadGateway, rec.Code)
	})

	t.Run("bare regional site", func(t *testing.T) {
		var forwardedReq *http.Request
		cfg := newTestReceiverConfigNoPort()
		cfg.Site = " us7.datadoghq.com "
		cfg.AgentVersion = "7.50.0-devel+git.488.be5861b"
		receiver := newTestReceiverFromConfig(cfg)
		handler := receiver.tracerFlareHandler()
		handler.(*httputil.ReverseProxy).Transport.(*tracerFlareTransport).rt = roundTripperMock(func(req *http.Request) (*http.Response, error) {
			forwardedReq = req
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       http.NoBody,
			}, nil
		})

		req, err := http.NewRequest(http.MethodPost, "http://localhost:8126/tracer_flare/v1", nil)
		require.NoError(t, err)
		rec := httptest.NewRecorder()

		handler.ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code)
		require.NotNil(t, forwardedReq)
		assert.Equal(t, "https://7-50-0-flare.us7.datadoghq.com/api/ui/support/serverless/flare", forwardedReq.URL.String())
		assert.Equal(t, "7-50-0-flare.us7.datadoghq.com", forwardedReq.Host)
		assert.Equal(t, "test", forwardedReq.Header.Get("DD-API-KEY"))
	})

}
