// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package info

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"expvar"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/atomic"

	"github.com/DataDog/datadog-agent/pkg/trace/config"
	"github.com/DataDog/datadog-agent/pkg/trace/watchdog"
)

var clearAddEp = map[string][]string{
	"ep": {"aaaaaaaaaaaaaaaaaaaaaaaaaaaabbbb", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaabbbb"},
}

var scrubbedAddEp = map[string][]string{
	"ep": {"****************************bbbb", "************************************bbbb"},
}

type testServerHandler struct {
	t        *testing.T
	testFile string
}

func (h *testServerHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	json, err := os.ReadFile(h.testFile)
	if err != nil {
		h.t.Errorf("error loading json file: %v", err)
	}

	switch r.URL.Path {
	case "/debug/vars":
		h.t.Logf("serving fake (static) info data for %s", r.URL.Path)
		_, err := w.Write(json)
		if err != nil {
			dumpDebugState(h.t, err)
			h.t.Errorf("error serving %s: %v", r.URL.Path, err)
		}
	default:
		h.t.Logf("answering 404 for %s", r.URL.Path)
		w.WriteHeader(http.StatusNotFound)
	}
}

func testServer(t *testing.T, testFile string) *httptest.Server {
	t.Helper()
	server := httptest.NewTLSServer(&testServerHandler{t: t, testFile: testFile})
	t.Logf("test server (serving fake yet valid data) listening on %s", server.URL)
	return server
}

type testServerWarningHandler struct {
	t *testing.T
}

func (h *testServerWarningHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	json, err := os.ReadFile("./testdata/warning.json")
	if err != nil {
		h.t.Errorf("error loading json file: %v", err)
	}

	switch r.URL.Path {
	case "/debug/vars":
		h.t.Logf("serving fake (static) info data for %s", r.URL.Path)
		_, err := w.Write(json)
		if err != nil {
			dumpDebugState(h.t, err)
			h.t.Errorf("error serving %s: %v", r.URL.Path, err)
		}
	default:
		h.t.Logf("answering 404 for %s", r.URL.Path)
		w.WriteHeader(http.StatusNotFound)
	}
}

func testServerWarning(t *testing.T) *httptest.Server {
	server := httptest.NewTLSServer(&testServerWarningHandler{t: t})
	t.Logf("test server (serving data containing worrying values) listening on %s", server.URL)
	return server
}

type testServerErrorHandler struct {
	t *testing.T
}

func (h *testServerErrorHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain")
	switch r.URL.Path {
	case "/debug/vars":
		h.t.Logf("serving fake (static) info data for %s", r.URL.Path)
		_, err := w.Write([]byte(`this is *NOT* a valid JSON, no way...`))
		if err != nil {
			dumpDebugState(h.t, err)
			h.t.Errorf("error serving %s: %v", r.URL.Path, err)
		}
	default:
		h.t.Logf("answering 404 for %s", r.URL.Path)
		w.WriteHeader(http.StatusNotFound)
	}
}

func testServerError(t *testing.T) *httptest.Server {
	server := httptest.NewTLSServer(&testServerErrorHandler{t: t})
	t.Logf("test server (serving bad data to trigger errors) listening on %s", server.URL)
	return server
}

// retryInfoCall attempts to call Info with retry logic for CI overload handling
func retryInfoCall(t *testing.T, conf *config.AgentConfig) (string, error) {
	var buf bytes.Buffer
	var info string

	// Retry with 1 second delay to handle CI overload on MacOS runners
	maxRetries := 2
	for attempt := range maxRetries {
		buf.Reset()
		err := Info(&buf, conf)
		if err != nil {
			if attempt < maxRetries-1 {
				t.Logf("Info call failed (attempt %d/%d), retrying in 1 second: %v", attempt+1, maxRetries, err)
				time.Sleep(time.Second)
			} else {
				return "", err
			}
			continue
		}
		info = buf.String()
		break
	}

	return info, nil
}

// testInit runs at the beginning of each test, this is because we *really*
// need to have InitInfo be called before doing anything
func testInit(t *testing.T, serverConfig *tls.Config) *config.AgentConfig {
	t.Helper()
	assert := assert.New(t)
	conf := config.New()
	conf.OnAdditionalEndpointsUpdate = func(func(string, []string)) {}
	conf.Endpoints[0].APIKey = "key1"
	conf.Endpoints = append(conf.Endpoints, &config.Endpoint{Host: "ABC", APIKey: "key2"})
	conf.TelemetryConfig.Endpoints[0].APIKey = "key1"
	conf.Proxy = nil
	conf.EVPProxy.APIKey = "evp_api_key"
	conf.EVPProxy.ApplicationKey = "evp_app_key"
	conf.EVPProxy.AdditionalEndpoints = clearAddEp
	conf.ProfilingProxy.AdditionalEndpoints = clearAddEp
	conf.DebuggerProxy.APIKey = "debugger_proxy_key"

	// creating in-memory auth artifacts
	conf.AuthToken = "fake-auth-token"
	// If a serverConfig is provided, we need to add the server's certificate to the client config
	if serverConfig != nil {
		assert.NotNil(serverConfig.Certificates[0].Leaf)
		certPool := x509.NewCertPool()
		certPool.AddCert(serverConfig.Certificates[0].Leaf)
		conf.IPCTLSClientConfig = &tls.Config{
			RootCAs: certPool,
		}
	}

	err := InitInfo(conf)
	require.NoError(t, err)

	return conf
}

func TestInfo(t *testing.T) {
	if os.Getenv("CI") == "true" && runtime.GOOS == "darwin" {
		t.Skip("TestInfo is known to fail on the macOS Gitlab runners.")
	}

	assert := assert.New(t)
	server := testServer(t, "./testdata/okay.json")
	assert.NotNil(server)
	defer server.Close()

	conf := testInit(t, server.TLS)
	assert.NotNil(conf)

	url, err := url.Parse(server.URL)
	assert.NotNil(url)
	assert.NoError(err)

	hostPort := strings.Split(url.Host, ":")
	assert.Equal(2, len(hostPort))
	port, err := strconv.Atoi(hostPort[1])
	assert.NoError(err)
	conf.DebugServerPort = port

	info, err := retryInfoCall(t, conf)
	assert.NoError(err)
	assert.NotEmpty(info)
	t.Logf("Info:\n%s\n", info)
	expectedInfo, err := os.ReadFile("./testdata/okay.info")
	re := regexp.MustCompile(`\r\n`)
	expectedInfoString := re.ReplaceAllString(string(expectedInfo), "\n")
	assert.NoError(err)
	assert.Equal(expectedInfoString, info)
}

func TestProbabilisticSampler(t *testing.T) {
	if os.Getenv("CI") == "true" && runtime.GOOS == "darwin" {
		t.Skip("TestProbabilisticSampler is known to fail on the macOS Gitlab runners.")
	}

	assert := assert.New(t)
	server := testServer(t, "./testdata/psp.json")
	assert.NotNil(server)
	defer server.Close()

	conf := testInit(t, server.TLS)
	assert.NotNil(conf)

	url, err := url.Parse(server.URL)
	assert.NotNil(url)
	assert.NoError(err)

	hostPort := strings.Split(url.Host, ":")
	assert.Equal(2, len(hostPort))
	port, err := strconv.Atoi(hostPort[1])
	assert.NoError(err)
	conf.DebugServerPort = port

	info, err := retryInfoCall(t, conf)
	assert.NoError(err)
	assert.NotEmpty(info)
	t.Logf("Info:\n%s\n", info)
	expectedInfo, err := os.ReadFile("./testdata/psp.info")
	re := regexp.MustCompile(`\r\n`)
	expectedInfoString := re.ReplaceAllString(string(expectedInfo), "\n")
	assert.NoError(err)
	assert.Equal(expectedInfoString, info)
}

func TestUDSInfo(t *testing.T) {
	if os.Getenv("CI") == "true" && runtime.GOOS == "darwin" {
		t.Skip("TestUDSInfo is known to fail on the macOS Gitlab runners.")
	}

	assert := assert.New(t)
	server := testServer(t, "./testdata/uds.json")
	assert.NotNil(server)
	defer server.Close()

	conf := testInit(t, server.TLS)
	assert.NotNil(conf)

	url, err := url.Parse(server.URL)
	assert.NotNil(url)
	assert.NoError(err)

	hostPort := strings.Split(url.Host, ":")
	assert.Equal(2, len(hostPort))
	port, err := strconv.Atoi(hostPort[1])
	assert.NoError(err)
	conf.DebugServerPort = port

	info, err := retryInfoCall(t, conf)
	assert.NoError(err)
	assert.NotEmpty(info)
	t.Logf("Info:\n%s\n", info)

	assert.Contains(info, "UDS receiver: /var/run/datadog/apm.socket")
	assert.Contains(info, "via tcp")
	assert.Contains(info, "via uds")
}

func TestHideAPIKeys(t *testing.T) {
	assert := assert.New(t)
	conf := testInit(t, nil)

	js := expvar.Get("config").String()
	assert.NotEqual("", js)
	var got config.AgentConfig
	err := json.Unmarshal([]byte(js), &got)
	assert.NoError(err)
	assert.NotEmpty(conf.Endpoints[0].APIKey)
	assert.Empty(got.Endpoints[0].APIKey)
}

func TestWarning(t *testing.T) {
	if os.Getenv("CI") == "true" && runtime.GOOS == "darwin" {
		t.Skip("TestWarning is known to fail on the macOS Gitlab runners.")
	}

	assert := assert.New(t)
	server := testServerWarning(t)
	assert.NotNil(server)
	defer server.Close()

	conf := testInit(t, server.TLS)
	assert.NotNil(conf)

	url, err := url.Parse(server.URL)
	assert.NotNil(url)
	assert.NoError(err)

	hostPort := strings.Split(url.Host, ":")
	assert.Equal(2, len(hostPort))
	port, err := strconv.Atoi(hostPort[1])
	assert.NoError(err)
	conf.DebugServerPort = port

	info, err := retryInfoCall(t, conf)
	assert.NoError(err)

	expectedWarning, err := os.ReadFile("./testdata/warning.info")
	re := regexp.MustCompile(`\r\n`)
	expectedWarningString := re.ReplaceAllString(string(expectedWarning), "\n")
	assert.NoError(err)
	assert.Equal(expectedWarningString, info)

	t.Logf("Info:\n%s\n", info)
}

func TestNotRunning(t *testing.T) {
	assert := assert.New(t)
	server := testServer(t, "./testdata/okay.json")
	assert.NotNil(server)

	conf := testInit(t, server.TLS)
	assert.NotNil(conf)

	url, err := url.Parse(server.URL)
	assert.NotNil(url)
	assert.NoError(err)

	server.Close()

	hostPort := strings.Split(url.Host, ":")
	assert.Equal(2, len(hostPort))
	port, err := strconv.Atoi(hostPort[1])
	assert.NoError(err)
	conf.DebugServerPort = port

	var buf bytes.Buffer
	err = Info(&buf, conf)
	assert.NotNil(err)
	info := buf.String()

	t.Logf("Info:\n%s\n", info)

	lines := strings.Split(info, "\n")
	assert.Equal(7, len(lines))
	assert.Regexp(regexp.MustCompile(`^={10,100}$`), lines[0])
	assert.Regexp(regexp.MustCompile(`^Trace Agent \(v.*\)$`), lines[1])
	assert.Regexp(regexp.MustCompile(`^={10,100}$`), lines[2])
	assert.Equal(len(lines[1]), len(lines[0]))
	assert.Equal(len(lines[1]), len(lines[2]))
	assert.Equal("", lines[3])
	assert.Equal(fmt.Sprintf("  Not running or unreachable on 127.0.0.1:%d", port), lines[4])
	assert.Equal("", lines[5])
	assert.Equal("", lines[6])
}

func TestError(t *testing.T) {
	if os.Getenv("CI") == "true" && runtime.GOOS == "darwin" {
		t.Skip("TestError is known to fail on the macOS Gitlab runners.")
	}

	assert := assert.New(t)
	server := testServerError(t)
	assert.NotNil(server)
	defer server.Close()

	conf := testInit(t, server.TLS)
	assert.NotNil(conf)

	url, err := url.Parse(server.URL)
	assert.NotNil(url)
	assert.NoError(err)

	hostPort := strings.Split(url.Host, ":")
	assert.Equal(2, len(hostPort))
	port, err := strconv.Atoi(hostPort[1])
	assert.NoError(err)
	conf.DebugServerPort = port

	var buf bytes.Buffer
	err = Info(&buf, conf)
	assert.NotNil(err)
	info := buf.String()

	t.Logf("Info:\n%s\n", info)

	lines := strings.Split(info, "\n")
	assert.Equal(8, len(lines))
	assert.Regexp(regexp.MustCompile(`^={10,100}$`), lines[0])
	assert.Regexp(regexp.MustCompile(`^Trace Agent \(v.*\)$`), lines[1])
	assert.Regexp(regexp.MustCompile(`^={10,100}$`), lines[2])
	assert.Equal(len(lines[1]), len(lines[0]))
	assert.Equal(len(lines[1]), len(lines[2]))
	assert.Equal("", lines[3])
	assert.Regexp(regexp.MustCompile(`^  Error: .*$`), lines[4])
	assert.Equal(fmt.Sprintf("  URL: https://127.0.0.1:%d/debug/vars", port), lines[5])
	assert.Equal("", lines[6])
	assert.Equal("", lines[7])
}

func TestInfoReceiverStats(t *testing.T) {
	assert := assert.New(t)
	conf := testInit(t, nil)
	assert.NotNil(conf)

	stats := NewReceiverStats(true)
	t1 := &TagStats{
		Tags{Lang: "python"},
		Stats{},
	}
	t1.Stats.TracesReceived.Store(23)
	t1.Stats.TracesBytes.Store(3244)
	t1.Stats.SpansReceived.Store(213)
	t1.Stats.SpansDropped.Store(14)
	t2 := &TagStats{
		Tags{Lang: "go"},
		Stats{},
	}
	stats.Stats = map[Tags]*TagStats{
		t1.Tags: t1,
		t2.Tags: t2,
	}

	// run this with -race flag
	done := make(chan struct{}, 4)
	for i := 0; i < 2; i++ {
		go func() {
			for j := 0; j < 1000; j++ {
				UpdateReceiverStats(stats)
			}
			done <- struct{}{}
		}()
	}
	for i := 0; i < 2; i++ {
		go func() {
			for j := 0; j < 1000; j++ {
				_ = publishReceiverStats()
			}
			done <- struct{}{}
		}()
	}
	for i := 0; i < 4; i++ {
		<-done
	}
	s := publishReceiverStats()
	switch s := s.(type) {
	case []TagStats:
		for _, tagStats := range s {
			assert.Equal(*stats.Stats[tagStats.Tags], tagStats)
		}
	default:
		t.Errorf("bad stats type: %v", s)
	}
	stats.Stats[t1.Tags].TracesReceived.Inc()
	UpdateReceiverStats(stats)
	s = publishReceiverStats()
	switch s := s.(type) {
	case []TagStats:
		for _, tagStats := range s {
			if tagStats.Tags == t1.Tags {
				assert.Equal(t1.Stats.TracesReceived, tagStats.Stats.TracesReceived)
			}
		}
	default:
		t.Errorf("bad stats type: %v", s)
	}
}

func TestInfoConfig(t *testing.T) {
	assert := assert.New(t)
	conf := testInit(t, nil)
	assert.NotNil(conf)

	js := expvar.Get("config").String() // this is what expvar will call
	assert.NotEqual("", js)
	assert.NotContains(js, "OnAdditionalEndpointsUpdate")
	var confCopy config.AgentConfig
	err := json.Unmarshal([]byte(js), &confCopy)
	assert.NoError(err)
	for i, e := range confCopy.Endpoints {
		assert.Equal("", e.APIKey, "API Keys should *NEVER* be exported")
		conf.Endpoints[i].APIKey = "" // make conf equal to confCopy to assert equality of other fields
	}
	for i, e := range confCopy.TelemetryConfig.Endpoints {
		assert.Equal("", e.APIKey, "API Keys should *NEVER* be exported")
		conf.TelemetryConfig.Endpoints[i].APIKey = "" // make conf equal to confCopy to assert equality of other fields
	}
	assert.Equal("", confCopy.EVPProxy.APIKey, "EVP API Key should *NEVER* be exported")
	conf.EVPProxy.APIKey = ""
	assert.Equal("", confCopy.EVPProxy.ApplicationKey, "Application Key should *NEVER* be exported")
	conf.EVPProxy.ApplicationKey = ""
	assert.Equal("", confCopy.DebuggerProxy.APIKey, "Debugger Proxy API Key should *NEVER* be exported")
	conf.DebuggerProxy.APIKey = ""
	assert.Equal("", confCopy.DebuggerIntakeProxy.APIKey, "Debugger Intake Proxy API Key should *NEVER* be exported")
	conf.DebuggerIntakeProxy.APIKey = ""
	// IPC Auth data should not be exposed
	conf.AuthToken = ""
	conf.IPCTLSClientConfig = nil
	conf.IPCTLSServerConfig = nil

	// Any key-like data should scrubbed
	conf.EVPProxy.AdditionalEndpoints = scrubbedAddEp
	conf.ProfilingProxy.AdditionalEndpoints = scrubbedAddEp

	conf.ContainerTags = nil
	conf.ContainerTagsWithCompleteness = nil
	conf.ContainerIDFromOriginInfo = nil
	conf.OnAdditionalEndpointsUpdate = nil

	assert.Equal(*conf, confCopy) // ensure all fields have been exported then parsed correctly
}

func TestPublishUptime(t *testing.T) {
	up := publishUptime()
	// just test the type, as the time itself is nondeterministic
	_, ok := up.(int)
	require.True(t, ok)
}

func TestPublishReceiverStats(t *testing.T) {
	ift.receiverStats = []TagStats{{
		Tags: Tags{
			Lang:    "go",
			Service: "service",
		},
		Stats: Stats{
			TracesReceived: atom(1),
			TracesDropped: &TracesDropped{
				atom(1),
				atom(2),
				atom(3),
				atom(4),
				atom(5),
				atom(6),
				atom(7),
				atom(8),
				atom(9),
				atom(10),
			},
			SpansMalformed: &SpansMalformed{
				atom(1),
				atom(2),
				atom(3),
				atom(4),
				atom(5),
				atom(6),
				atom(7),
				atom(8),
				atom(9),
				atom(10),
				atom(11),
				atom(12),
				atom(13),
				atom(14),
				atom(15),
				atom(16),
			},
			TracesFiltered:     atom(4),
			TracesPriorityNone: atom(5),
			TracesPerSamplingPriority: samplingPriorityStats{
				[maxAbsPriority*2 + 1]atomic.Int64{
					maxAbsPriority + 0: atom(1),
					maxAbsPriority + 1: atom(2),
					maxAbsPriority + 2: atom(3),
					maxAbsPriority + 3: atom(4),
					maxAbsPriority + 4: atom(5),
				},
			},
			ClientDroppedP0Traces: atom(7),
			ClientDroppedP0Spans:  atom(8),
			TracesBytes:           atom(9),
			SpansReceived:         atom(10),
			SpansDropped:          atom(11),
			SpansFiltered:         atom(12),
			EventsExtracted:       atom(13),
			EventsSampled:         atom(14),
			PayloadAccepted:       atom(15),
			PayloadRefused:        atom(16),
			PayloadTimeout:        atom(17),
		},
	}}

	testExpvarPublish(t, publishReceiverStats,
		[]interface{}{map[string]interface{}{
			"ClientDroppedP0Spans":  8.0,
			"ClientDroppedP0Traces": 7.0,
			"ConnectionType":        "",
			"EndpointVersion":       "",
			"EventsExtracted":       13.0,
			"EventsSampled":         14.0,
			"Interpreter":           "",
			"Lang":                  "go",
			"LangVendor":            "",
			"LangVersion":           "",
			"PayloadAccepted":       15.0,
			"PayloadRefused":        16.0,
			"PayloadTimeout":        17.0,
			"Service":               "service",
			"SpansDropped":          11.0,
			"SpansFiltered":         12.0,
			"SpansMalformed": map[string]interface{}{
				"DuplicateSpanID":       1.0,
				"ServiceEmpty":          2.0,
				"ServiceTruncate":       3.0,
				"ServiceInvalid":        4.0,
				"PeerServiceTruncate":   5.0,
				"PeerServiceInvalid":    6.0,
				"BaseServiceTruncate":   7.0,
				"BaseServiceInvalid":    8.0,
				"SpanNameEmpty":         9.0,
				"SpanNameTruncate":      10.0,
				"SpanNameInvalid":       11.0,
				"ResourceEmpty":         12.0,
				"TypeTruncate":          13.0,
				"InvalidStartDate":      14.0,
				"InvalidDuration":       15.0,
				"InvalidHTTPStatusCode": 16.0,
			},
			"SpansReceived": 10.0,
			"TracerVersion": "",
			"TracesBytes":   9.0,
			"TracesDropped": map[string]interface{}{
				"DecodingError":            1.0,
				"PayloadTooLarge":          2.0,
				"EmptyTrace":               3.0,
				"TraceIDZero":              4.0,
				"SpanIDZero":               5.0,
				"ForeignSpan":              6.0,
				"MSGPShortBytes":           9.0,
				"Timeout":                  7.0,
				"EOF":                      8.0,
				"DuplicateStreamingString": 10.0,
			},
			"TracesFiltered":            4.0,
			"TracesPerSamplingPriority": map[string]interface{}{},
			"TracesPriorityNone":        5.0,
			"TracesReceived":            1.0,
		}})
}

func TestPublishWatchdogInfo(t *testing.T) {
	ift.watchdogInfo = watchdog.Info{
		CPU: watchdog.CPUInfo{UserAvg: 1.2},
		Mem: watchdog.MemInfo{Alloc: 1000},
	}

	testExpvarPublish(t, publishWatchdogInfo,
		map[string]interface{}{
			"CPU": map[string]interface{}{"UserAvg": 1.2},
			"Mem": map[string]interface{}{"Alloc": 1000.0},
		})
}

func TestScrubCreds(t *testing.T) {
	assert := assert.New(t)
	conf := testInit(t, nil)
	assert.NotNil(conf)

	confExpvar := expvar.Get("config").String()
	var got config.AgentConfig
	err := json.Unmarshal([]byte(confExpvar), &got)
	assert.NoError(err)

	assert.EqualValues(got.EVPProxy.AdditionalEndpoints, scrubbedAddEp)
	assert.EqualValues(got.ProfilingProxy.AdditionalEndpoints, scrubbedAddEp)
}

// dumpDebugState dumps raw output of relevant commands when errors occur
// This is a temporary debug log intended to reveal the cause of flaky tests
// on macos runners.
func dumpDebugState(t *testing.T, err error) {
	// we are only interested on macos failure dumps
	if runtime.GOOS != "darwin" {
		return
	}

	t.Logf("=== DEBUG STATE DUMP ===")
	t.Logf("Error: %v", err)

	t.Logf("--- netstat -m ---")
	if cmd := exec.Command("netstat", "-m"); cmd != nil {
		if output, err := cmd.Output(); err == nil {
			t.Logf("%s", string(output))
		} else {
			t.Logf("netstat -m failed: %v", err)
		}
	}

	t.Logf("--- sysctl -a ---")
	if cmd := exec.Command("sysctl", "-a"); cmd != nil {
		if output, err := cmd.Output(); err == nil {
			t.Logf("%s", string(output))
		} else {
			t.Logf("sysctl -a failed: %v", err)
		}
	}

	t.Logf("=== END DEBUG STATE DUMP ===")
}
