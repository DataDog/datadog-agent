// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package helpers

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/comp/core/config"
	"github.com/DataDog/datadog-agent/pkg/util/scrubber"
	"github.com/DataDog/datadog-agent/pkg/version"
)

func TestMkURL(t *testing.T) {
	assert.Equal(t, "https://example.com/support/flare/999", mkURL("https://example.com", "999"))
	assert.Equal(t, "https://example.com/support/flare", mkURL("https://example.com", ""))
}

func TestBuildFlareBaseURL(t *testing.T) {
	cfg := config.NewMock(t)
	cfg.SetInTest("convert_dd_site_fqdn.enabled", true)
	v, err := version.Agent()
	require.NoError(t, err)
	prefix := fmt.Sprintf("https://%d-%d-%d-flare.agent.", v.Major, v.Minor, v.Patch)

	tests := []struct {
		rawURL   string
		site     string
		expected string
	}{
		{"https://app.datadoghq.com", "", prefix + "datadoghq.com"},
		{"https://app.mrf.datadoghq.com", "", prefix + "mrf.datadoghq.com"},
		{"https://org.mrf.datadoghq.com", "datadoghq.com", prefix + "datadoghq.com."},
		{"https://org.mrf.us3.datadoghq.com", "us3.datadoghq.com", prefix + "us3.datadoghq.com."},
		{"https://org.mrf.ap1.datadoghq.com", "ap1.datadoghq.com", prefix + "ap1.datadoghq.com."},
		{"https://custom.datadoghq.com", "", prefix + "datadoghq.com."},
		{"https://custom.agent.datadoghq.com", "", prefix + "datadoghq.com."},
		{"https://app.custom.datadoghq.com", "", prefix + "datadoghq.com."},
		{"https://app.datadoghq.internal", "", "https://app.datadoghq.internal"},
		{"https://app.myproxy.com", "", "https://app.myproxy.com"},
		{"https://datadog.corp.example.com", "", "https://datadog.corp.example.com"},
		{"https://my-proxy.notdatadoghq.com", "", "https://my-proxy.notdatadoghq.com"},
		{"https://evil.datadoghq.com.attacker.net", "", "https://evil.datadoghq.com.attacker.net"},
		{"https://org.mrf.us5.datadoghq.com", "us5.datadoghq.com", prefix + "us5.datadoghq.com."},
		{"https://org.mrf.datadoghq.eu", "datadoghq.eu", prefix + "datadoghq.eu."},
		{"https://org.mrf.ddog-gov.com", "ddog-gov.com", prefix + "ddog-gov.com."},
		{"https://org.mrf.datad0g.com", "datad0g.com", prefix + "datad0g.com."},
		{"https://ORG.MRF.US3.DATADOGHQ.COM", "us3.datadoghq.com", prefix + "us3.datadoghq.com."},
		{"https://org.mrf.datadoghq.com.", "datadoghq.com", prefix + "datadoghq.com."},
		{"https://app.datadoghq.com.", "", prefix + "datadoghq.com."},
		{"http://org.mrf.us3.datadoghq.com:8080/intake?foo=bar", "us3.datadoghq.com", prefix + "us3.datadoghq.com."},
		{"http://app.myproxy.com:8080/intake?foo=bar", "", "http://app.myproxy.com:8080/intake?foo=bar"},
		{"", "", ""},
		{"not-a-url", "", "not-a-url"},
	}

	for _, tt := range tests {
		t.Run(tt.rawURL, func(t *testing.T) {
			cfg.SetInTest("site", tt.site)
			actual, err := buildFlareBaseURL(cfg, tt.rawURL)
			require.NoError(t, err)
			assert.Equal(t, tt.expected, actual)
		})
	}

	t.Run("invalid URL", func(t *testing.T) {
		actual, err := buildFlareBaseURL(cfg, "http://\x7f")
		require.Error(t, err)
		assert.Empty(t, actual)
	})

	t.Run("FQDN conversion disabled", func(t *testing.T) {
		cfg.SetInTest("convert_dd_site_fqdn.enabled", false)
		cfg.SetInTest("site", "us3.datadoghq.com")
		actual, err := buildFlareBaseURL(cfg, "https://org.mrf.us3.datadoghq.com")
		require.NoError(t, err)
		assert.Equal(t, prefix+"us3.datadoghq.com", actual)
	})
}

func TestGetFlareEndpointDDRAliasSiteSelection(t *testing.T) {
	t.Setenv("DD_SITE", "")
	v, err := version.Agent()
	require.NoError(t, err)
	prefix := fmt.Sprintf("https://%d-%d-%d-flare.agent.", v.Major, v.Minor, v.Patch)
	tests := []struct {
		name     string
		site     string
		expected string
	}{
		{"US3 org behind a global alias", "us3.datadoghq.com", prefix + "us3.datadoghq.com./support/flare"},
		{"US5 org behind a global alias", "us5.datadoghq.com", prefix + "us5.datadoghq.com./support/flare"},
		{"US1 explicitly configured", "datadoghq.com", prefix + "datadoghq.com./support/flare"},
		{"normalized configured site", " US3.DATADOGHQ.COM. ", prefix + "us3.datadoghq.com./support/flare"},
		{"missing configured site", "", ""},
		{"unrecognized configured site", "example.com", ""},
		{"site must not be a service hostname", "app.datadoghq.com", ""},
		{"site must not contain a URL scheme", "https://us3.datadoghq.com", ""},
		{"site must not contain a port", "us3.datadoghq.com:443", ""},
		{"site must not contain a path", "us3.datadoghq.com/path", ""},
		{"site must not spoof a Datadog suffix", "us3.datadoghq.com.attacker.net", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := config.NewMock(t)
			cfg.SetInTest("dd_url", "https://org.mrf.datadoghq.com")
			if tt.site != "" {
				cfg.SetInTest("site", tt.site)
			}
			assert.Equal(t, tt.expected, GetFlareEndpoint(cfg))
		})
	}
	t.Run("site from environment", func(t *testing.T) {
		t.Setenv("DD_SITE", "us5.datadoghq.com")
		cfg := config.NewMock(t)
		cfg.SetInTest("dd_url", "https://org.mrf.datadoghq.com")
		assert.Equal(t, prefix+"us5.datadoghq.com./support/flare", GetFlareEndpoint(cfg))
	})
	t.Run("regional alias suffix does not override configured site", func(t *testing.T) {
		cfg := config.NewMock(t)
		cfg.SetInTest("dd_url", "https://org.mrf.us3.datadoghq.com")
		cfg.SetInTest("site", "us5.datadoghq.com")
		assert.Equal(t, prefix+"us5.datadoghq.com./support/flare", GetFlareEndpoint(cfg))
	})
}

func TestSendToRejectsDDRAliasWithoutValidSite(t *testing.T) {
	t.Setenv("DD_SITE", "")
	for _, site := range []string{"", "example.com", "app.datadoghq.com", "https://us3.datadoghq.com"} {
		t.Run(site, func(t *testing.T) {
			var requestReceived atomic.Bool
			proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				requestReceived.Store(true)
				w.WriteHeader(http.StatusBadGateway)
			}))
			defer proxy.Close()
			cfg := config.NewMock(t)
			cfg.SetInTest("proxy.https", proxy.URL)
			if site != "" {
				cfg.SetInTest("site", site)
			}
			_, err := SendTo(cfg, "./testdata/blank.zip", "12345", "test@example.com", "test-api-key", "https://org.mrf.datadoghq.com", "test-hostname", FlareSource{})
			require.ErrorContains(t, err, "site (DD_SITE)")
			assert.False(t, requestReceived.Load(), "configuration errors must stop the request before credentials or archives are sent")
		})
	}
}

func TestSendToDDRAliasUsesConfiguredSite(t *testing.T) {
	v, err := version.Agent()
	require.NoError(t, err)
	for _, site := range []string{"us3.datadoghq.com", "us5.datadoghq.com"} {
		t.Run(site, func(t *testing.T) {
			targets := make(chan string, 1)
			proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				targets <- r.Host
				w.WriteHeader(http.StatusBadGateway)
			}))
			defer proxy.Close()
			cfg := config.NewMock(t)
			cfg.SetInTest("site", site)
			cfg.SetInTest("proxy.https", proxy.URL)
			_, err := SendTo(cfg, "./testdata/blank.zip", "12345", "test@example.com", "test-api-key", "https://org.mrf.datadoghq.com", "test-hostname", FlareSource{})
			require.Error(t, err, "the local proxy deliberately rejects the connection")
			select {
			case target := <-targets:
				assert.Equal(t, fmt.Sprintf("%d-%d-%d-flare.agent.%s.:443", v.Major, v.Minor, v.Patch, site), target)
			default:
				t.Fatal("the request did not reach the local proxy")
			}
		})
	}
}

func TestFlareHasRightForm(t *testing.T) {
	var lastRequest *http.Request

	cfg := config.NewMock(t)

	testCases := []struct {
		name        string
		handlerFunc http.HandlerFunc
		fail        bool
	}{
		{
			name: "ok",
			handlerFunc: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				// This server serves two requests:
				//  * the original flare request URL, which redirects on HEAD to /post-target
				//  * HEAD /post-target - responds with 200 OK
				//  * POST /post-target - the final POST
				if r.Header.Get("DD-API-KEY") != "abcdef" {
					w.WriteHeader(403)
					io.WriteString(w, "request missing DD-API-KEY header")
				}

				if r.Method == "HEAD" && r.RequestURI == "/support/flare/12345" {
					// redirect to /post-target.
					w.Header().Set("Location", "/post-target")
					w.WriteHeader(307)
				} else if r.Method == "HEAD" && r.RequestURI == "/post-target" {
					// accept a HEAD to /post-target
					w.WriteHeader(200)
				} else if r.Method == "POST" && r.RequestURI == "/post-target" {
					// handle the actual POST
					w.Header().Set("Content-Type", "application/json")
					lastRequest = r
					err := lastRequest.ParseMultipartForm(1000000)
					assert.NoError(t, err)
					io.WriteString(w, "{}")
				} else {
					w.WriteHeader(500)
					io.WriteString(w, "path not recognized by httptest server")
				}
			}),
			fail: false,
		},
		{
			name: "service unavailable",
			handlerFunc: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(503)
				io.WriteString(w, "path not recognized by httptest server")
			}),
			fail: true,
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(*testing.T) {
			ts := httptest.NewServer(testCase.handlerFunc)
			defer ts.Close()

			ddURL := ts.URL

			archivePath := "./testdata/blank.zip"
			caseID := "12345"
			email := "dev@datadoghq.com"
			apiKey := "abcdef"
			source := FlareSource{}

			_, err := SendTo(cfg, archivePath, caseID, email, apiKey, ddURL, "test-hostname", source)

			if testCase.fail {
				assert.Error(t, err)
				expectedErrorMessage := "We couldn't reach the flare backend " +
					scrubber.ScrubLine(mkURL(ddURL, caseID)) +
					" via redirects: 503 Service Unavailable"
				assert.Equal(t, expectedErrorMessage, err.Error())
			} else {
				assert.NoError(t, err)
				av, _ := version.Agent()

				assert.Equal(t, caseID, lastRequest.FormValue("case_id"))
				assert.Equal(t, email, lastRequest.FormValue("email"))
				assert.Equal(t, av.String(), lastRequest.FormValue("agent_version"))
				assert.Equal(t, "test-hostname", lastRequest.FormValue("hostname"))
			}
		})
	}
}

// lateCloseTransport leaves the request body open after RoundTrip returns, which the
// RoundTripper contract allows and net/http's transport does.
type lateCloseTransport struct {
	err  error
	body io.Closer
}

func (rt *lateCloseTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	rt.body = req.Body
	// Read past the form fields so the archive is open and still being uploaded.
	if _, err := io.ReadFull(req.Body, make([]byte, 64<<10)); err != nil {
		return nil, err
	}
	if rt.err != nil {
		return nil, rt.err
	}
	return &http.Response{
		StatusCode: http.StatusBadRequest,
		Status:     "400 Bad Request",
		Header:     http.Header{},
		Body:       io.NopCloser(strings.NewReader("Bad Request")),
	}, nil
}

func assertUploadOver(t *testing.T, rt *lateCloseTransport) {
	t.Helper()
	body, ok := rt.body.(*flareBody)
	require.True(t, ok, "the request body should be the flare body")
	select {
	case <-body.done:
	default:
		assert.Fail(t, "the upload should be over when the call returns")
	}
}

func TestReadAndPostFlareFileClosesArchiveWhenTransportClosesBodyLate(t *testing.T) {
	testCases := []struct {
		name         string
		transportErr error
	}{
		{name: "response before the upload completes"},
		{name: "transport error", transportErr: errors.New("connection reset")},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			archivePath := filepath.Join(t.TempDir(), "flare.zip")
			require.NoError(t, os.WriteFile(archivePath, make([]byte, 1<<20), 0600))

			rt := &lateCloseTransport{err: tc.transportErr}
			resp, err := readAndPostFlareFile(archivePath, "12345", "test@example.com", "hostname", "http://flare.invalid/support/flare/12345", FlareSource{}, &http.Client{Transport: rt}, "test-api-key")
			if tc.transportErr != nil {
				require.ErrorIs(t, err, tc.transportErr)
			} else {
				require.NoError(t, err)
				_, err = analyzeResponse(resp, "test-api-key")
				require.ErrorContains(t, err, "HTTP 400")
				resp.Body.Close()
			}

			assertUploadOver(t, rt)
			assertArchiveClosed(t, archivePath)
			rt.body.Close()
		})
	}
}

// removeDuringUploadTransport removes the archive while the upload still has it open.
type removeDuringUploadTransport struct {
	path      string
	removeErr error
}

func (rt *removeDuringUploadTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	defer req.Body.Close()
	// Read past the form fields so the archive is open and still being uploaded.
	if _, err := io.ReadFull(req.Body, make([]byte, 64<<10)); err != nil {
		return nil, err
	}
	rt.removeErr = os.Remove(rt.path)
	return nil, errors.New("connection reset")
}

func TestReadAndPostFlareFileArchiveCanBeRemovedDuringUpload(t *testing.T) {
	archivePath := filepath.Join(t.TempDir(), "flare.zip")
	require.NoError(t, os.WriteFile(archivePath, make([]byte, 1<<20), 0600))

	rt := &removeDuringUploadTransport{path: archivePath}
	resp, err := readAndPostFlareFile(archivePath, "12345", "test@example.com", "hostname", "http://flare.invalid/support/flare/12345", FlareSource{}, &http.Client{Transport: rt}, "test-api-key")
	if resp != nil {
		resp.Body.Close()
	}
	require.Error(t, err)
	require.NoError(t, rt.removeErr, "the archive should be removable while it is being uploaded")
	_, err = os.Stat(archivePath)
	assert.ErrorIs(t, err, os.ErrNotExist)
}

func TestFlareBodyReleaseStopsAtDeadline(t *testing.T) {
	reader, _ := io.Pipe()
	// The upload never finishes, as when a read of the archive blocks.
	body := newFlareBody(reader, make(chan struct{}), time.Now())

	released := make(chan struct{})
	go func() {
		body.release()
		close(released)
	}()
	select {
	case <-released:
	case <-time.After(5 * time.Second):
		assert.Fail(t, "release should return once the upload deadline has passed")
	}
}

func TestSendToEmptyHostnameFallsBackToUnknown(t *testing.T) {
	type formResult struct {
		hostname string
		err      error
	}
	// Buffered so the handler never blocks; the test reads it after the POST
	// response is received, which establishes the happens-before relationship.
	forms := make(chan formResult, 4)

	cfg := config.NewMock(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			// The body can't be read once the handler returned.
			if err := r.ParseMultipartForm(1000000); err != nil {
				forms <- formResult{err: err}
			} else {
				forms <- formResult{hostname: r.FormValue("hostname")}
			}
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(200)
		_, _ = w.Write([]byte(`{"error": "", "case_id": 12345, "request_uuid": ""}`))
	}))
	defer server.Close()

	_, err := SendTo(cfg, "./testdata/blank.zip", "12345", "test@example.com", "test-api-key", server.URL, "", FlareSource{})
	require.NoError(t, err)

	select {
	case form := <-forms:
		require.NoError(t, form.err)
		assert.Equal(t, "unknown", form.hostname)
	default:
		t.Fatal("the flare POST never reached the test server")
	}
}

func TestAnalyzeResponse(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		r := &http.Response{
			StatusCode: 200,
			Header:     http.Header{"Content-Type": []string{"application/json; charset=UTF-8"}},
			Body:       io.NopCloser(bytes.NewBuffer([]byte("{\"case_id\": 1234}"))),
		}
		resstr, reserr := analyzeResponse(r, "abcdef")
		require.NoError(t, reserr)
		require.Equal(t,
			"Your logs were successfully uploaded. For future reference, your internal case id is 1234",
			resstr)
	})

	t.Run("error-from-server", func(t *testing.T) {
		r := &http.Response{
			StatusCode: 200,
			Header:     http.Header{"Content-Type": []string{"application/json; charset=UTF-8"}},
			Body:       io.NopCloser(bytes.NewBuffer([]byte("{\"case_id\": 1234, \"error\": \"uhoh\", \"request_uuid\": \"1dd9a912-843f-4987-9007-b915edb3d047\"}"))),
		}
		resstr, reserr := analyzeResponse(r, "abcdef")
		require.Equal(t, errors.New("uhoh"), reserr)
		require.Equal(t,
			"An error occurred while uploading the flare: uhoh. Please contact support by email and facilitate the request uuid: `1dd9a912-843f-4987-9007-b915edb3d047`.",
			resstr)
	})

	t.Run("error-from-server-with-no-request_uuid", func(t *testing.T) {
		r := &http.Response{
			StatusCode: 200,
			Header:     http.Header{"Content-Type": []string{"application/json; charset=UTF-8"}},
			Body:       io.NopCloser(bytes.NewBuffer([]byte("{\"case_id\": 1234, \"error\": \"uhoh\"}"))),
		}
		resstr, reserr := analyzeResponse(r, "abcdef")
		require.Equal(t, errors.New("uhoh"), reserr)
		require.Equal(t,
			"An error occurred while uploading the flare: uhoh. Please contact support by email.",
			resstr)
	})

	t.Run("unparseable-from-server", func(t *testing.T) {
		r := &http.Response{
			StatusCode: 200,
			Header:     http.Header{"Content-Type": []string{"application/json; charset=UTF-8"}},
			Body:       io.NopCloser(bytes.NewBuffer([]byte("thats-not-json"))),
		}
		resstr, reserr := analyzeResponse(r, "abcdef")
		require.Equal(t,
			errors.New("invalid character 'h' in literal true (expecting 'r')\n"+
				"Server returned:\n"+
				"thats-not-json"),
			reserr)
		require.Equal(t,
			"Error: could not deserialize response body -- Please contact support by email.",
			resstr)
	})

	t.Run("unparseable-from-server-huge", func(t *testing.T) {
		var respBuilder strings.Builder
		respBuilder.WriteString("uhoh")
		for i := 0; i < 100; i++ {
			respBuilder.WriteString("\npad this out to be pretty long")
		}
		resp := respBuilder.String()
		r := &http.Response{
			StatusCode: 200,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(bytes.NewBuffer([]byte(resp))),
		}
		resstr, reserr := analyzeResponse(r, "abcdef")
		require.Equal(t,
			errors.New("invalid character 'u' looking for beginning of value\n"+
				"Server returned:\n"+
				resp[:150]),
			reserr)
		require.Equal(t,
			"Error: could not deserialize response body -- Please contact support by email.",
			resstr)
	})

	t.Run("no-content-type", func(t *testing.T) {
		r := &http.Response{
			StatusCode: 200,
			Body:       io.NopCloser(bytes.NewBuffer([]byte("{\"json\": true}"))),
		}
		resstr, reserr := analyzeResponse(r, "abcdef")
		require.Equal(t,
			errors.New("Server returned a 200 but with no content-type header\n"+
				"Server returned:\n"+
				"{\"json\": true}"),
			reserr)
		require.Equal(t,
			"Error: could not deserialize response body -- Please contact support by email.",
			resstr)
	})

	t.Run("bad-content-type", func(t *testing.T) {
		r := &http.Response{
			StatusCode: 200,
			Header:     http.Header{"Content-Type": []string{"text/plain"}},
			Body:       io.NopCloser(bytes.NewBuffer([]byte("{\"json\": true}"))),
		}
		resstr, reserr := analyzeResponse(r, "abcdef")
		require.Equal(t,
			errors.New("Server returned a 200 but with an unknown content-type text/plain\n"+
				"Server returned:\n"+
				"{\"json\": true}"),
			reserr)
		require.Equal(t,
			"Error: could not deserialize response body -- Please contact support by email.",
			resstr)
	})

	t.Run("unknown-status", func(t *testing.T) {
		r := &http.Response{
			StatusCode: 502,
			Status:     "Bad Gateway",
			Body:       io.NopCloser(bytes.NewBuffer([]byte("<html>.."))),
		}
		resstr, reserr := analyzeResponse(r, "abcdef")
		require.Equal(t,
			errors.New("HTTP 502 Bad Gateway\n"+
				"Server returned:\n"+
				"<html>.."),
			reserr)
		require.Equal(t,
			"Error: could not deserialize response body -- Please contact support by email.",
			resstr)
	})

	t.Run("forbidden-no-api-key", func(t *testing.T) {
		r := &http.Response{
			StatusCode: 403,
		}
		resstr, reserr := analyzeResponse(r, "")
		require.Equal(t,
			errors.New("HTTP 403 Forbidden: API key is missing"),
			reserr)
		require.Equal(t, "", resstr)
	})

	t.Run("forbidden-with-api-key", func(t *testing.T) {
		r := &http.Response{
			StatusCode: 403,
		}
		resstr, reserr := analyzeResponse(r, "abcd123abcd12344abcd1234")
		require.Equal(t,
			errors.New("HTTP 403 Forbidden: Make sure your API key is valid. API Key ending with: d1234"),
			reserr)
		require.Equal(t, "", resstr)
	})
}

func TestSendToRetryLogic(t *testing.T) {
	cfg := config.NewMock(t)

	testCases := []struct {
		name             string
		serverBehavior   func(_ int) (statusCode int, response string, delay time.Duration)
		expectedAttempts int
		expectSuccess    bool
		expectedError    string
	}{
		{
			name: "success on first attempt",
			serverBehavior: func(_ int) (int, string, time.Duration) {
				return 200, `{"case_id": 1234, "message": "Your logs were successfully uploaded"}`, 0
			},
			expectedAttempts: 1,
			expectSuccess:    true,
		},
		{
			// A 5xx means the server received the request and may already have created a
			// ticket; the flare POST is not idempotent, so it must not be retried.
			name: "no retry on 500 error (non-idempotent create)",
			serverBehavior: func(_ int) (int, string, time.Duration) {
				return 500, "Internal Server Error", 0
			},
			expectedAttempts: 1,
			expectSuccess:    false,
			expectedError:    "HTTP 500",
		},
		{
			// A 5xx body embedding a dial error must not be treated as a transport failure.
			name: "no retry on 5xx whose body mentions a dial error",
			serverBehavior: func(_ int) (int, string, time.Duration) {
				return 503, "upstream connect error or disconnect/reset before headers: connection refused", 0
			},
			expectedAttempts: 1,
			expectSuccess:    false,
			expectedError:    "HTTP 503",
		},
		{
			name: "non-retryable 400 error",
			serverBehavior: func(_ int) (int, string, time.Duration) {
				return 400, "Bad Request", 0
			},
			expectedAttempts: 1,
			expectSuccess:    false,
			expectedError:    "HTTP 400",
		},
		{
			name: "non-retryable 404 error",
			serverBehavior: func(_ int) (int, string, time.Duration) {
				return 404, "Not Found", 0
			},
			expectedAttempts: 1,
			expectSuccess:    false,
			expectedError:    "HTTP 404",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			attemptCount := 0
			var lastAttemptTime time.Time
			var timeBetweenAttempts []time.Duration

			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("DD-API-KEY") != "test-api-key" {
					w.WriteHeader(403)
					io.WriteString(w, "Forbidden")
					return
				}

				if r.Method == "HEAD" && r.URL.Path == "/support/flare/12345" {
					w.Header().Set("Location", "/post-target")
					w.WriteHeader(307)
					return
				}
				if r.Method == "HEAD" && r.URL.Path == "/post-target" {
					w.WriteHeader(200)
					return
				}
				if r.Method == "POST" && r.URL.Path == "/post-target" {
					attemptCount++

					if !lastAttemptTime.IsZero() {
						timeBetweenAttempts = append(timeBetweenAttempts, time.Since(lastAttemptTime))
					}
					lastAttemptTime = time.Now()

					statusCode, response, delay := tc.serverBehavior(attemptCount)

					if delay > 0 {
						time.Sleep(delay)
					}

					if statusCode == 200 {
						w.Header().Set("Content-Type", "application/json")
					}
					w.WriteHeader(statusCode)
					io.WriteString(w, response)
					return
				}

				w.WriteHeader(404)
				io.WriteString(w, "Not Found")
			}))
			defer server.Close()
			result, err := SendTo(cfg, "./testdata/blank.zip", "12345", "test@example.com", "test-api-key", server.URL, "test-hostname", FlareSource{})

			assert.Equal(t, tc.expectedAttempts, attemptCount, "Unexpected number of attempts")

			if tc.expectSuccess {
				assert.NoError(t, err, "Expected success but got error")
				assert.Contains(t, result, "Your logs were successfully uploaded", "Expected success message")
			} else {
				assert.Error(t, err, "Expected error but got success")
				if tc.expectedError != "" {
					assert.Contains(t, err.Error(), tc.expectedError, "Error message doesn't match expected")
				}
			}

			// Verify retry delays
			if len(timeBetweenAttempts) > 0 {
				for i, duration := range timeBetweenAttempts {
					expectedDelay := 1 * time.Second
					assert.True(t, duration >= expectedDelay-500*time.Millisecond && duration <= expectedDelay+500*time.Millisecond,
						"Retry delay %d was %v, expected around %v", i+1, duration, expectedDelay)
				}
			}
		})
	}
}
func TestIsRetryableFlareError(t *testing.T) {
	testCases := []struct {
		name     string
		err      error
		expected bool
	}{
		{
			name:     "nil error",
			err:      nil,
			expected: false,
		},
		{
			// url.Error wrapping, as http.Client returns it.
			name:     "dial connection refused",
			err:      &url.Error{Op: "Post", URL: "https://example.com", Err: &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connect: connection refused")}},
			expected: true,
		},
		{
			name:     "dial network unreachable",
			err:      &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("network unreachable")},
			expected: true,
		},
		{
			// Connect-phase timeout: connection never established.
			name:     "dial timeout",
			err:      &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("i/o timeout")},
			expected: true,
		},
		{
			name:     "dns i/o timeout",
			err:      &net.DNSError{Err: "i/o timeout", Name: "example.com", IsTimeout: true},
			expected: true,
		},
		{
			name:     "dns server misbehaving",
			err:      &net.DNSError{Err: "server misbehaving", Name: "example.com", IsTemporary: true},
			expected: true,
		},
		{
			name:     "dns no such host",
			err:      &net.DNSError{Err: "no such host", Name: "example.com", IsNotFound: true},
			expected: true,
		},
		{
			// TLS handshake failed after dial succeeded; no request bytes were written.
			name:     "tls handshake timeout",
			err:      &url.Error{Op: "Post", URL: "https://example.com", Err: errors.New("net/http: TLS handshake timeout")},
			expected: true,
		},
		{
			// Request was sent, so it may have been processed.
			name:     "read connection reset not retryable",
			err:      &net.OpError{Op: "read", Net: "tcp", Err: errors.New("connection reset by peer")},
			expected: false,
		},
		{
			// Can fire after the request was sent.
			name:     "client timeout not retryable",
			err:      &url.Error{Op: "Post", URL: "https://example.com", Err: errors.New("context deadline exceeded (Client.Timeout exceeded while awaiting headers)")},
			expected: false,
		},
		{
			name:     "generic error not retryable",
			err:      errors.New("invalid request format"),
			expected: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			result := isRetryableFlareError(tc.err)
			assert.Equal(t, tc.expected, result, "isRetryableFlareError result mismatch")
		})
	}
}

func TestSendToWithNetworkErrors(t *testing.T) {
	cfg := config.NewMock(t)

	t.Run("no retry on 500 error (non-idempotent create)", func(t *testing.T) {
		attemptCount := 0

		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == "HEAD" && r.URL.Path == "/support/flare/12345" {
				w.Header().Set("Location", "/post-target")
				w.WriteHeader(307)
				return
			}
			if r.Method == "HEAD" && r.URL.Path == "/post-target" {
				w.WriteHeader(200)
				return
			}
			if r.Method == "POST" && r.URL.Path == "/post-target" {
				attemptCount++
				w.WriteHeader(500)
				w.Write([]byte("Internal Server Error"))
			}
		}))
		defer server.Close()

		result, err := SendTo(cfg, "./testdata/blank.zip", "12345", "test@example.com", "test-api-key", server.URL, "test-hostname", FlareSource{})

		assert.Error(t, err, "Expected error")
		assert.Contains(t, err.Error(), "HTTP 500", "Expected the 500 to surface directly, not a retry-exhaustion error")
		assert.Equal(t, 1, attemptCount, "A 5xx must not be retried: the ticket may already have been created")
		assert.Empty(t, result, "Expected empty result on error")
	})

	t.Run("no retry on 400 error", func(t *testing.T) {
		attemptCount := 0

		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == "HEAD" && r.URL.Path == "/support/flare/12345" {
				w.Header().Set("Location", "/post-target")
				w.WriteHeader(307)
				return
			}
			if r.Method == "HEAD" && r.URL.Path == "/post-target" {
				w.WriteHeader(200)
				return
			}
			if r.Method == "POST" && r.URL.Path == "/post-target" {
				attemptCount++

				w.WriteHeader(400)
				w.Write([]byte("Bad Request"))
			}
		}))
		defer server.Close()

		result, err := SendTo(cfg, "./testdata/blank.zip", "12345", "test@example.com", "test-api-key", server.URL, "test-hostname", FlareSource{})

		assert.Error(t, err, "Expected error")
		assert.Equal(t, 1, attemptCount, "Expected only 1 attempt (no retries)")
		assert.Equal(t, result, "Error: could not deserialize response body -- Please contact support by email.")
	})
}
