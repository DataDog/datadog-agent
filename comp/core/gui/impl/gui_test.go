// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package guiimpl

import (
	"encoding/json"
	"io"
	"mime"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/DataDog/datadog-agent/comp/api/api/apiimpl/observability"
	"github.com/DataDog/datadog-agent/comp/core/config"
	ipc "github.com/DataDog/datadog-agent/comp/core/ipc/def"
	sysprobeconfig "github.com/DataDog/datadog-agent/comp/core/sysprobeconfig/def"
	telemetry "github.com/DataDog/datadog-agent/comp/core/telemetry/def"
	mocktelemetry "github.com/DataDog/datadog-agent/comp/core/telemetry/mock"
	compdef "github.com/DataDog/datadog-agent/comp/def"
	"github.com/DataDog/datadog-agent/pkg/util/fxutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type guiTestIPC struct{ ipc.Component }

func (guiTestIPC) GetAuthToken() string { return "test-ipc-token" }

type guiTestSysprobeConfig struct{ sysprobeconfig.Component }

func (guiTestSysprobeConfig) GetString(string) string { return "" }
func (guiTestSysprobeConfig) GetBool(string) bool     { return false }

func Test_guiHTTPFlow(t *testing.T) {
	tokenFile := filepath.Join(t.TempDir(), "auth_token")
	require.NoError(t, os.WriteFile(tokenFile, []byte(strings.Repeat("a", 64)), 0600))

	registry := fxutil.Test[telemetry.Mock](t, mocktelemetry.Module())
	component := NewComponent(Requires{
		Config: config.NewMockWithOverrides(t, map[string]interface{}{
			"GUI_host":               "localhost",
			"GUI_port":               "0",
			"auth_token_file_path":   tokenFile,
			"GUI_session_expiration": time.Hour,
		}),
		Ipc:            guiTestIPC{},
		SysprobeConfig: guiTestSysprobeConfig{},
		Lc:             compdef.NewTestLifecycle(t),
		Recorder:       observability.NewTelemetryMiddlewareFactory(registry, func(*http.Request) string { return "token" }),
	})
	value, ok := component.Comp.Get()
	require.True(t, ok, "GUI component must be enabled")
	g := value.(*gui)
	g.running.Store(true)
	server := httptest.NewServer(g.router)
	defer server.Close()
	jar, err := cookiejar.New(nil)
	require.NoError(t, err)
	client := &http.Client{Jar: jar}

	t.Run("unauthenticated ping is rejected", func(t *testing.T) {
		resp, err := client.Post(server.URL+"/agent/ping", "", nil)
		require.NoError(t, err)
		defer resp.Body.Close()

		assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
	})

	serverURL, err := url.Parse(server.URL)
	require.NoError(t, err)
	// A cookie set by an earlier version, which the browser would still hold.
	jar.SetCookies(serverURL, []*http.Cookie{{Name: "accessToken", Value: "legacy", Path: "/"}})

	var intentToken, accessToken string
	t.Run("intent token returns a page storing the access token", func(t *testing.T) {
		rr := httptest.NewRecorder()
		g.getIntentToken(rr, httptest.NewRequest(http.MethodGet, "/gui/intent", nil))
		require.Equal(t, http.StatusOK, rr.Code)
		intentToken = rr.Body.String()
		require.NotEmpty(t, intentToken)

		resp, err := client.Get(server.URL + "/auth?intent=" + intentToken)
		require.NoError(t, err)
		defer resp.Body.Close()

		assert.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Equal(t, "/auth", resp.Request.URL.Path)
		assert.Equal(t, "no-store", resp.Header.Get("Cache-Control"))
		assert.Equal(t, "text/html; charset=utf-8", resp.Header.Get("Content-Type"))
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		match := regexp.MustCompile(`localStorage\.setItem\("accessToken", ("[^"]*")\)`).FindSubmatch(body)
		require.NotNil(t, match, "page must store the token: %s", body)
		require.NoError(t, json.Unmarshal(match[1], &accessToken))
		require.NoError(t, g.auth.ValidateToken(accessToken))
		assert.Contains(t, string(body), `window.location.replace("/")`)

		cookies := resp.Cookies()
		require.Len(t, cookies, 1, "only the legacy cookie removal may be set")
		assert.Equal(t, "accessToken", cookies[0].Name)
		assert.Empty(t, cookies[0].Value)
		assert.Equal(t, "/", cookies[0].Path)
		assert.Less(t, cookies[0].MaxAge, 0)
		assert.Empty(t, jar.Cookies(serverURL), "legacy cookie must be removed")
	})

	t.Run("access token in a cookie is rejected", func(t *testing.T) {
		req, err := http.NewRequest(http.MethodPost, server.URL+"/agent/ping", nil)
		require.NoError(t, err)
		req.AddCookie(&http.Cookie{Name: "accessToken", Value: accessToken})

		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()

		assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
	})

	for name, header := range map[string]string{
		"without scheme": accessToken,
		"basic scheme":   "Basic " + accessToken,
		"empty bearer":   "Bearer ",
	} {
		t.Run("authorization header "+name+" is rejected", func(t *testing.T) {
			req, err := http.NewRequest(http.MethodPost, server.URL+"/agent/ping", nil)
			require.NoError(t, err)
			req.Header.Set("Authorization", header)

			resp, err := client.Do(req)
			require.NoError(t, err)
			defer resp.Body.Close()

			assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
		})
	}

	t.Run("authenticated ping returns a number", func(t *testing.T) {
		req, err := http.NewRequest(http.MethodPost, server.URL+"/agent/ping", nil)
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer "+accessToken)

		resp, err := client.Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()

		assert.Equal(t, http.StatusOK, resp.StatusCode)
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		assert.Regexp(t, `^[0-9]+$`, string(body))
	})

	t.Run("intent token cannot be reused", func(t *testing.T) {
		resp, err := client.Get(server.URL + "/auth?intent=" + intentToken)
		require.NoError(t, err)
		defer resp.Body.Close()

		assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
	})

	t.Run("cross-origin ping is rejected", func(t *testing.T) {
		req, err := http.NewRequest(http.MethodPost, server.URL+"/agent/ping", nil)
		require.NoError(t, err)
		req.Header.Set("Origin", "http://evil.example")
		req.Header.Set("Authorization", "Bearer "+accessToken)

		resp, err := client.Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()

		assert.Equal(t, http.StatusForbidden, resp.StatusCode)
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		assert.Equal(t, "invalid origin\n", string(body))
	})

	// Like CMD and IPC, requests rejected before reaching a matched handler
	// have an unknown path, never a user-provided filename.
	resp, err := http.Post(server.URL+"/checks/getConfig/private.yaml", "", nil)
	require.NoError(t, err)
	resp.Body.Close()
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)

	metrics, err := registry.GetHistogramMetric(observability.MetricSubsystem, observability.MetricName)
	require.NoError(t, err)
	foundRejected := false
	for _, metric := range metrics {
		if metric.Tags()["path"] == "unknown" && metric.Tags()["status_code"] == "401" && metric.Tags()["method"] == "POST" {
			foundRejected = true
		}
		assert.NotEqual(t, "/checks/getConfig/private.yaml", metric.Tags()["path"])
	}
	assert.True(t, foundRejected, "requests rejected by auth should use the unknown path label")

	// A single observation per request, including rejected and unmatched traffic.
	count := func() uint64 {
		families, err := registry.GetRegistry().Gather()
		require.NoError(t, err)
		var total uint64
		for _, family := range families {
			if family.GetName() == "api_server__request_duration_seconds" {
				for _, metric := range family.GetMetric() {
					total += metric.GetHistogram().GetSampleCount()
				}
			}
		}
		return total
	}
	for _, tc := range []struct {
		method, path, template string
		status                 int
	}{
		{"GET", "/", "/", 200},
		{"GET", "/view/private.js", "/view/", 404},
		{"POST", "/checks/getConfig/secret.yaml", "/checks/getConfig/{fileName}", 200},
		{"POST", "/checks/getConfig/example.d/other.yaml", "/checks/getConfig/{checkFolder}/{fileName}", 200},
		{"GET", "/checks/no-such-route", "unknown", 404},
		{"GET", "/agent/no-such-route", "unknown", 404},
		{"GET", "/checks/getConfig/secret.yaml", "unknown", 405},
		{"GET", "/agent/ping", "unknown", 405},
		{"GET", "/no-such-route", "unknown", 404},
	} {
		before := count()
		req, err := http.NewRequest(tc.method, server.URL+tc.path, nil)
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer "+accessToken)
		resp, err := client.Do(req)
		require.NoError(t, err)
		resp.Body.Close()
		assert.Equal(t, before+1, count(), "one observation per request")
		metrics, err := registry.GetHistogramMetric(observability.MetricSubsystem, observability.MetricName)
		require.NoError(t, err)
		found := false
		for _, metric := range metrics {
			tags := metric.Tags()
			if tags["path"] == tc.template && tags["method"] == tc.method && tags["status_code"] == strconv.Itoa(tc.status) {
				found = true
				assert.Equal(t, "GUI", tags["servername"])
				assert.Equal(t, "token", tags["auth"])
			}
		}
		assert.True(t, found, "%s %s", tc.method, tc.path)
	}
}

func Test_getAccessToken_intentTokenExpiry(t *testing.T) {
	g := &gui{
		auth:         newAuthenticator("test-auth-token", time.Hour),
		intentTokens: make(map[string]time.Time),
	}

	t.Run("valid unexpired token grants access", func(t *testing.T) {
		g.intentMu.Lock()
		g.intentTokens["valid"] = time.Now().Add(time.Minute)
		g.intentMu.Unlock()

		req := httptest.NewRequest(http.MethodGet, "/auth?intent=valid", nil)
		rr := httptest.NewRecorder()
		g.getAccessToken(rr, req)

		assert.Equal(t, http.StatusOK, rr.Code)
	})

	t.Run("expired token is rejected and consumed", func(t *testing.T) {
		g.intentMu.Lock()
		g.intentTokens["expired"] = time.Now().Add(-time.Second)
		g.intentMu.Unlock()

		req := httptest.NewRequest(http.MethodGet, "/auth?intent=expired", nil)
		rr := httptest.NewRecorder()
		g.getAccessToken(rr, req)

		assert.Equal(t, http.StatusUnauthorized, rr.Code)

		g.intentMu.Lock()
		_, stillPresent := g.intentTokens["expired"]
		g.intentMu.Unlock()
		assert.False(t, stillPresent, "an expired token must still be consumed on use, closing any reuse race")
	})

	t.Run("token cannot be redeemed twice", func(t *testing.T) {
		g.intentMu.Lock()
		g.intentTokens["single-use"] = time.Now().Add(time.Minute)
		g.intentMu.Unlock()

		g.getAccessToken(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/auth?intent=single-use", nil))

		rr := httptest.NewRecorder()
		g.getAccessToken(rr, httptest.NewRequest(http.MethodGet, "/auth?intent=single-use", nil))
		assert.Equal(t, http.StatusUnauthorized, rr.Code)
	})
}

func Test_getIntentToken_setsExpiryAndPurgesStale(t *testing.T) {
	g := &gui{
		intentTokens: make(map[string]time.Time),
	}
	g.running.Store(true)
	g.intentTokens["stale"] = time.Now().Add(-time.Minute)

	rr := httptest.NewRecorder()
	g.getIntentToken(rr, httptest.NewRequest(http.MethodGet, "/gui/intent", nil))

	require.Equal(t, http.StatusOK, rr.Code)
	token := rr.Body.String()
	require.NotEmpty(t, token)

	g.intentMu.Lock()
	defer g.intentMu.Unlock()

	_, staleStillPresent := g.intentTokens["stale"]
	assert.False(t, staleStillPresent, "expired intent tokens should be purged whenever a new one is issued")

	expiresAt, ok := g.intentTokens[token]
	require.True(t, ok)
	assert.WithinDuration(t, time.Now().Add(intentTokenTTL), expiresAt, 2*time.Second)
}

func Test_getIntentToken_serverNotRunning(t *testing.T) {
	g := &gui{
		intentTokens: make(map[string]time.Time),
	}

	rr := httptest.NewRecorder()
	g.getIntentToken(rr, httptest.NewRequest(http.MethodGet, "/gui/intent", nil))

	assert.Equal(t, http.StatusServiceUnavailable, rr.Code)
	assert.Empty(t, g.intentTokens)
}

func Test_serveAssets(t *testing.T) {
	root := t.TempDir()
	viewsDir := filepath.Join(root, "views")
	files := map[string]string{
		"css/stylesheet.css": "body{}",
		"js/app.js":          "console.log(1);",
		"a.unknownext":       "plain text content",
	}
	for name, content := range files {
		p := filepath.Join(viewsDir, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
		require.NoError(t, os.WriteFile(p, []byte(content), 0o644))
	}
	// sentinel outside of viewsDir that must never be served
	const secret = "top-secret-sentinel"
	require.NoError(t, os.WriteFile(filepath.Join(root, "secret.txt"), []byte(secret), 0o644))

	serve := func(target string) *httptest.ResponseRecorder {
		rr := httptest.NewRecorder()
		serveAssetsFromDir(rr, httptest.NewRequest(http.MethodGet, target, nil), viewsDir)
		return rr
	}

	t.Run("existing css file", func(t *testing.T) {
		rr := serve("/css/stylesheet.css")

		require.Equal(t, http.StatusOK, rr.Code)
		assert.Equal(t, "body{}", rr.Body.String())
		assert.Equal(t, hostMIMEType(t, ".css"), rr.Header().Get("Content-Type"))
		assert.Equal(t, strconv.Itoa(len("body{}")), rr.Header().Get("Content-Length"))
	})

	t.Run("existing js file", func(t *testing.T) {
		rr := serve("/js/app.js")

		require.Equal(t, http.StatusOK, rr.Code)
		assert.Equal(t, files["js/app.js"], rr.Body.String())
		assert.Equal(t, hostMIMEType(t, ".js"), rr.Header().Get("Content-Type"))
	})

	t.Run("missing file", func(t *testing.T) {
		rr := serve("/css/missing.css")

		assert.Equal(t, http.StatusNotFound, rr.Code)
	})

	t.Run("path traversal is confined to the views directory", func(t *testing.T) {
		for _, target := range []string{
			"/../secret.txt",
			"/..%2fsecret.txt",
			"/../../etc/passwd",
			"/..%2f..%2fetc/passwd",
		} {
			rr := serve(target)

			assert.Equal(t, http.StatusNotFound, rr.Code, target)
			assert.NotContains(t, rr.Body.String(), secret, target)
		}
	})

	t.Run("unknown extension falls back to content sniffing", func(t *testing.T) {
		if ctype := mime.TypeByExtension(".unknownext"); ctype != "" {
			t.Skipf("host MIME database maps .unknownext to %q", ctype)
		}
		rr := serve("/a.unknownext")

		require.Equal(t, http.StatusOK, rr.Code)
		assert.Equal(t, http.DetectContentType([]byte(files["a.unknownext"])), rr.Header().Get("Content-Type"))
	})
}

// hostMIMEType returns the media type the host associates with ext.
// mime.TypeByExtension merges the system MIME database (mime.types files on
// Unix, the registry on Windows) over Go's built-in table, so a host can map
// e.g. .js to text/plain; the handler must serve whatever the host reports.
func hostMIMEType(t *testing.T, ext string) string {
	t.Helper()
	ctype := mime.TypeByExtension(ext)
	require.NotEmpty(t, ctype, "no MIME type registered for %s", ext)
	return ctype
}
