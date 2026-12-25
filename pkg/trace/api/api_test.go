// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package api

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
	"unsafe"

	"github.com/DataDog/datadog-agent/comp/core/tagger/origindetection"
	pb "github.com/DataDog/datadog-agent/pkg/proto/pbgo/trace"
	"github.com/DataDog/datadog-agent/pkg/proto/pbgo/trace/idx"
	"github.com/DataDog/datadog-agent/pkg/trace/api/apiutil"
	"github.com/DataDog/datadog-agent/pkg/trace/api/internal/header"
	"github.com/DataDog/datadog-agent/pkg/trace/api/loader"
	"github.com/DataDog/datadog-agent/pkg/trace/config"
	"github.com/DataDog/datadog-agent/pkg/trace/info"
	"github.com/DataDog/datadog-agent/pkg/trace/log"
	"github.com/DataDog/datadog-agent/pkg/trace/sampler"
	"github.com/DataDog/datadog-agent/pkg/trace/telemetry"
	"github.com/DataDog/datadog-agent/pkg/trace/testutil"
	"github.com/DataDog/datadog-agent/pkg/trace/timing"
	normalizeutil "github.com/DataDog/datadog-agent/pkg/trace/traceutil/normalize"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tinylib/msgp/msgp"
	vmsgp "github.com/vmihailenco/msgpack/v5"
	"google.golang.org/protobuf/proto"

	"github.com/DataDog/datadog-go/v5/statsd"
)

// Traces shouldn't come from more than 5 different sources
var langs = []string{"python", "ruby", "go", "java", "C#"}

// headerFields is a map used to decode the header metas
var headerFields = map[string]string{
	"lang":           "Datadog-Meta-Lang",
	"lang_version":   "Datadog-Meta-Lang-Version",
	"interpreter":    "Datadog-Meta-Lang-Interpreter",
	"tracer_version": "Datadog-Meta-Tracer-Version",
}

type noopStatsProcessor struct{}

func (noopStatsProcessor) ProcessStats(_ context.Context, _ *pb.ClientStatsPayload, _, _, _, _ string) error {
	return nil
}

func newTestReceiverFromConfig(conf *config.AgentConfig) *HTTPReceiver {
	dynConf := sampler.NewDynamicConfig()

	rawTraceChan := make(chan *Payload, 5000)
	rawTraceChanV1 := make(chan *PayloadV1, 5000)
	receiver := NewHTTPReceiver(conf, dynConf, rawTraceChan, rawTraceChanV1, noopStatsProcessor{}, telemetry.NewNoopCollector(), &statsd.NoOpClient{}, &timing.NoopReporter{})

	return receiver
}

// startTestReceiver builds a receiver from conf, binding it to a listener from
// testutil.TCPListener (overriding conf.ReceiverHost/ReceiverPort) instead of
// letting Start() bind the address itself, then starts it. Callers should dial
// the returned receiver via r.Addr(), which is authoritative, rather than
// reconstructing an address from conf. Build conf with
// newTestReceiverConfigNoPort, not newTestReceiverConfig: the latter's port
// selection would just be overwritten here.
func startTestReceiver(t *testing.T, conf *config.AgentConfig) *HTTPReceiver {
	ln := testutil.TCPListener(t)
	tcpAddr := ln.Addr().(*net.TCPAddr)
	conf.ReceiverHost = tcpAddr.IP.String()
	conf.ReceiverPort = tcpAddr.Port
	r := newTestReceiverFromConfig(conf)
	r.SetTCPListener(ln)
	r.Start()
	return r
}

// newTestReceiverConfigNoPort returns a test config with everything
// newTestReceiverConfig sets except ReceiverHost/ReceiverPort, for callers
// that bind their own listener (e.g. via startTestReceiver) and would
// otherwise immediately discard a port newTestReceiverConfig found.
func newTestReceiverConfigNoPort() *config.AgentConfig {
	conf := config.New()
	conf.Endpoints[0].APIKey = "test"
	conf.DecoderTimeout = 10000
	conf.ReceiverTimeout = 1
	// Reset IdleTimeout so the server uses ReadTimeout (1s) instead of the production
	// default (60s). Without this, tests that call io.ReadAll(resp.Body) on a real server
	// block for 60 seconds waiting for the connection to close.
	conf.ReceiverIdleTimeout = 0

	return conf
}

func newTestReceiverConfig() *config.AgentConfig {
	conf := newTestReceiverConfigNoPort()
	// Bind and dial the same concrete address. The production default is the
	// "localhost" hostname, which on macOS makes the server listen on 127.0.0.1
	// only while clients resolving "localhost" try ::1 first. Another test
	// process holding the same port on an IPv6/wildcard address (the kernel
	// hands out a port already bound on 127.0.0.1 to a wildcard listener) would
	// then silently receive this receiver's traffic.
	conf.ReceiverHost = "127.0.0.1"
	port, err := testutil.FindTCPPort()
	if err != nil {
		panic(err)
	}
	conf.ReceiverPort = port

	return conf
}

// newTestReceiverConfigWithFeatures creates a test config with specific features enabled
func newTestReceiverConfigWithFeatures(features ...string) *config.AgentConfig {
	conf := newTestReceiverConfig()
	if conf.Features == nil {
		conf.Features = make(map[string]struct{})
	}
	for _, feat := range features {
		conf.Features[feat] = struct{}{}
	}
	return conf
}

func TestMain(m *testing.M) {
	// We're about to os.Exit, no need to revert this value to original.
	// killProcess exits the process in production; panicking mirrors that
	// (the test binary dies) instead of silently continuing as a bare print
	// would, which previously let a failed bind masquerade as a protocol error.
	killProcess = func(format string, args ...interface{}) {
		panic(fmt.Sprintf("trace-agent would have exited: "+format, args...))
	}
	os.Exit(m.Run())
}

func TestServerShutdown(t *testing.T) {
	// prepare the msgpack payload
	bts, err := testutil.GetTestTraces(10, 10, true).MarshalMsg(nil)
	assert.Nil(t, err)

	// prepare the receiver
	conf := newTestReceiverConfigNoPort()
	conf.ReceiverSocket = t.TempDir() + "/somesock.sock"
	ln := testutil.TCPListener(t)
	tcpAddr := ln.Addr().(*net.TCPAddr)
	conf.ReceiverHost = tcpAddr.IP.String()
	conf.ReceiverPort = tcpAddr.Port
	dynConf := sampler.NewDynamicConfig()

	rawTraceChan := make(chan *Payload)
	rawTraceChanV1 := make(chan *PayloadV1)
	receiver := NewHTTPReceiver(conf, dynConf, rawTraceChan, rawTraceChanV1, noopStatsProcessor{}, telemetry.NewNoopCollector(), &statsd.NoOpClient{}, &timing.NoopReporter{})
	receiver.SetTCPListener(ln)

	receiver.Start()

	go func() {
		for {
			// simulate the channel being busy
			time.Sleep(100 * time.Millisecond)
			select {
			case _, ok := <-rawTraceChan:
				if !ok {
					return
				}
			case _, okV1 := <-rawTraceChanV1:
				if !okV1 {
					return
				}
			}
		}
	}()

	// Create two clients - one for TCP and one for UDS
	tcpClient := http.Client{Timeout: 10 * time.Second}
	udsClient := http.Client{
		Timeout: 10 * time.Second,
		Transport: &http.Transport{
			DialContext: func(_ context.Context, _, _ string) (net.Conn, error) {
				return net.Dial("unix", conf.ReceiverSocket)
			},
		},
	}

	wg := &sync.WaitGroup{}

	// Send requests to both TCP and UDS endpoints
	for range 50 {
		wg.Go(func() {
			for range 200 {
				// Send to TCP endpoint
				req, _ := http.NewRequest("POST", fmt.Sprintf("http://%s/v0.4/traces", receiver.Addr()), bytes.NewReader(bts))
				req.Header.Set("Content-Type", "application/msgpack")
				resp, _ := tcpClient.Do(req)
				if resp != nil {
					resp.Body.Close()
				}

				// Send to UDS endpoint
				req, _ = http.NewRequest("POST", "http://unix/v0.4/traces", bytes.NewReader(bts))
				req.Header.Set("Content-Type", "application/msgpack")
				resp, _ = udsClient.Do(req)
				if resp != nil {
					resp.Body.Close()
				}
			}
		})
	}

	time.Sleep(100 * time.Millisecond)

	receiver.Stop()

	wg.Wait()
}

// TestStopWithBlockedHandler reproduces a shutdown where a handler is still
// blocked handing its payload to the out channel when the graceful shutdown
// times out. Stop must not return until that handler has exited, so that the
// caller can close the out channels without a "send on closed channel" panic.
func TestStopWithBlockedHandler(t *testing.T) {
	for _, tc := range []struct {
		name     string
		features string
	}{
		{name: "v1"},
		{name: "v0", features: "disable-convert-traces"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conf := newTestReceiverConfigNoPort()
			if tc.features != "" {
				conf.Features[tc.features] = struct{}{}
			}
			ln := testutil.TCPListener(t)
			tcpAddr := ln.Addr().(*net.TCPAddr)
			conf.ReceiverHost = tcpAddr.IP.String()
			conf.ReceiverPort = tcpAddr.Port
			// With the default of a single connection slot, Accept would block
			// on the slot held by the request below and stall server.Shutdown.
			conf.MaxConnections = 10

			// Unbuffered and never read, so the handler blocks on its send.
			out := make(chan *Payload)
			outV1 := make(chan *PayloadV1)
			r := NewHTTPReceiver(conf, sampler.NewDynamicConfig(), out, outV1, noopStatsProcessor{}, telemetry.NewNoopCollector(), &statsd.NoOpClient{}, &timing.NoopReporter{})
			r.shutdownTimeout = 100 * time.Millisecond
			r.SetTCPListener(ln)
			r.Start()

			bts, err := testutil.GetTestTraces(1, 1, true).MarshalMsg(nil)
			require.NoError(t, err)
			req, err := http.NewRequest("POST", fmt.Sprintf("http://%s/v0.4/traces", r.Addr()), bytes.NewReader(bts))
			require.NoError(t, err)
			req.Header.Set("Content-Type", "application/msgpack")
			// The response is only flushed once the handler returns, so send
			// in the background.
			go func() {
				if resp, err := http.DefaultClient.Do(req); err == nil {
					resp.Body.Close()
				}
			}()
			// The handler creates its tag stats right after decoding the
			// payload. From there it does no more network reads before
			// blocking on the out channel, which nothing reads, so closing
			// the connection in Stop can no longer make it fail early.
			require.Eventually(t, func() bool {
				r.Stats.RLock()
				defer r.Stats.RUnlock()
				return len(r.Stats.Stats) > 0
			}, 5*time.Second, 10*time.Millisecond)

			err = r.Stop()
			assert.ErrorIs(t, err, context.DeadlineExceeded)
			assert.EqualValues(t, 1, r.droppedOnShutdown.Load())

			// What the agent does after Stop returns; this used to race with
			// the blocked handler and panic.
			close(out)
			close(outV1)
		})
	}
}

// TestStopWithHandlerOutlivingStop reproduces a shutdown where a handler that
// ignores request cancellation is still running when Stop gives up waiting for
// it. The caller then closes the out channels, and the handler must drop its
// payload when it gets to sendPayload rather than panic with "send on closed
// channel".
func TestStopWithHandlerOutlivingStop(t *testing.T) {
	for _, tc := range []struct {
		name     string
		features string
	}{
		{name: "v1"},
		{name: "v0", features: "disable-convert-traces"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conf := newTestReceiverConfigNoPort()
			if tc.features != "" {
				conf.Features[tc.features] = struct{}{}
			}
			ln := testutil.TCPListener(t)
			tcpAddr := ln.Addr().(*net.TCPAddr)
			conf.ReceiverHost = tcpAddr.IP.String()
			conf.ReceiverPort = tcpAddr.Port
			// With the default of a single connection slot, Accept would block
			// on the slot held by the request below and stall server.Shutdown.
			conf.MaxConnections = 10
			// The container tags lookup happens after the payload is decoded
			// and right before sendPayload, and doesn't honor request
			// cancellation: hold the handler there until Stop has returned.
			inLookup := make(chan struct{})
			release := make(chan struct{})
			conf.ContainerTags = func(string) ([]string, error) {
				close(inLookup)
				<-release
				return nil, nil
			}

			out := make(chan *Payload)
			outV1 := make(chan *PayloadV1)
			r := NewHTTPReceiver(conf, sampler.NewDynamicConfig(), out, outV1, noopStatsProcessor{}, telemetry.NewNoopCollector(), &statsd.NoOpClient{}, &timing.NoopReporter{})
			r.containerIDProvider = headerContainerIDProvider{}
			r.shutdownTimeout = 100 * time.Millisecond
			r.SetTCPListener(ln)
			r.Start()

			bts, err := testutil.GetTestTraces(1, 1, true).MarshalMsg(nil)
			require.NoError(t, err)
			req, err := http.NewRequest("POST", fmt.Sprintf("http://%s/v0.4/traces", r.Addr()), bytes.NewReader(bts))
			require.NoError(t, err)
			req.Header.Set("Content-Type", "application/msgpack")
			req.Header.Set(header.ContainerID, "abc123")
			// The response is only flushed once the handler returns, so send
			// in the background.
			go func() {
				if resp, err := http.DefaultClient.Do(req); err == nil {
					resp.Body.Close()
				}
			}()
			select {
			case <-inLookup:
			case <-time.After(5 * time.Second):
				t.Fatal("the handler never looked up the container tags")
			}

			// Both the graceful shutdown and the wait for the handler time out.
			err = r.Stop()
			assert.ErrorIs(t, err, context.DeadlineExceeded)
			assert.Zero(t, r.droppedOnShutdown.Load())

			// What the agent does after Stop returns.
			close(out)
			close(outV1)

			// Let the handler reach sendPayload. Before the fix, its select
			// could pick the send on the closed channel and panic (net/http
			// recovers and logs it), leaving droppedOnShutdown at 0.
			close(release)
			handlerDone := make(chan struct{})
			go func() {
				r.wg.Wait()
				close(handlerDone)
			}()
			select {
			case <-handlerDone:
			case <-time.After(5 * time.Second):
				t.Fatal("the handler did not return after being released")
			}
			assert.EqualValues(t, 1, r.droppedOnShutdown.Load())
		})
	}
}

func TestReceiverRequestBodyLength(t *testing.T) {
	assert := assert.New(t)

	conf := newTestReceiverConfigNoPort()
	conf.MaxRequestBytes = 2
	ln := testutil.TCPListener(t)
	tcpAddr := ln.Addr().(*net.TCPAddr)
	conf.ReceiverHost = tcpAddr.IP.String()
	conf.ReceiverPort = tcpAddr.Port
	receiver := newTestReceiverFromConfig(conf)
	receiver.SetTCPListener(ln)
	receiver.Start()

	defer receiver.Stop()

	url := fmt.Sprintf("http://%s/v0.4/traces", receiver.Addr())

	testBody := func(expectedStatus int, bodyData string) {
		var client http.Client

		body := bytes.NewBufferString(bodyData)
		req, err := http.NewRequest("POST", url, body)
		assert.NoError(err)

		resp, err := client.Do(req)
		assert.NoError(err)
		assert.Equal(expectedStatus, resp.StatusCode)
		resp.Body.Close()
	}

	testBody(http.StatusOK, "[]")
	testBody(http.StatusRequestEntityTooLarge, " []")
}

func TestListenTCP(t *testing.T) {
	t.Run("measured", func(t *testing.T) {
		r := &HTTPReceiver{conf: &config.AgentConfig{ConnectionLimit: 0}}
		ln, err := loader.GetTCPListener("127.0.0.1:0")
		require.NoError(t, err)
		ln, err = r.listenTCPListener(ln)
		require.NoError(t, err)
		defer ln.Close()
		_, ok := ln.(*measuredListener)
		assert.True(t, ok)
	})

	t.Run("limited", func(t *testing.T) {
		r := &HTTPReceiver{conf: &config.AgentConfig{ConnectionLimit: 10}}
		ln, err := loader.GetTCPListener("127.0.0.1:0")
		require.NoError(t, err)
		ln, err = r.listenTCPListener(ln)
		require.NoError(t, err)
		defer ln.Close()
		_, ok := ln.(*rateLimitedListener)
		assert.True(t, ok)
	})
}

func TestStartBindFailurePanics(t *testing.T) {
	// Squat on a port so Start's own bind attempt fails, then assert that
	// failure is loud (TestMain's killProcess override panics) rather than
	// silently leaving the receiver unbound - see api_test.go's TestMain.
	squatter := testutil.TCPListener(t)
	tcpAddr := squatter.Addr().(*net.TCPAddr)

	conf := newTestReceiverConfigNoPort()
	conf.ReceiverHost = tcpAddr.IP.String()
	conf.ReceiverPort = tcpAddr.Port

	r := newTestReceiverFromConfig(conf)
	assert.Panics(t, r.Start)
	// Start launches the telemetry forwarder's workers before attempting the
	// TCP bind that panics, and the panic recovery above skips the rest of
	// Start, so nothing else stops them. r.Stop is not an option: it waits on
	// r.exit, which is only drained by the serve loop that never started.
	r.telemetryForwarder.Stop()
}

func TestNoDuplicatePatterns(t *testing.T) {
	handlerPatternsMap := make(map[string]int)
	for _, endpoint := range endpoints {
		handlerPatternsMap[endpoint.Pattern]++
		if handlerPatternsMap[endpoint.Pattern] > 1 {
			assert.Fail(t, fmt.Sprintf("duplicate handler pattern %v", endpoint.Pattern))
		}
	}
}

func TestTracesDecodeMakingHugeAllocation(t *testing.T) {
	r := startTestReceiver(t, newTestReceiverConfigNoPort())
	defer r.Stop()
	data := []byte{0x96, 0x97, 0xa4, 0x30, 0x30, 0x30, 0x30, 0xa6, 0x30, 0x30, 0x30, 0x30, 0x30, 0x30, 0xa6, 0x30, 0x30, 0x30, 0x30, 0x30, 0x30, 0xa6, 0x30, 0x30, 0x30, 0x30, 0x30, 0x30, 0xa6, 0x30, 0x30, 0x30, 0x30, 0x30, 0x30, 0xa6, 0x30, 0x30, 0x30, 0x30, 0x30, 0x30, 0xa6, 0x30, 0x30, 0x30, 0x30, 0x30, 0x30, 0x96, 0x94, 0x9c, 0x00, 0x00, 0x00, 0x30, 0x30, 0xd1, 0x30, 0x30, 0x30, 0x30, 0x30, 0xdf, 0x30, 0x30, 0x30, 0x30}

	path := fmt.Sprintf("http://%s/v0.5/traces", r.Addr())
	resp, err := http.Post(path, "application/msgpack", bytes.NewReader(data))
	require.NoError(t, err)
	defer resp.Body.Close()
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
}

func TestTracesDecodeSlowDecodeInvalid(t *testing.T) {
	r := startTestReceiver(t, newTestReceiverConfigNoPort())
	defer r.Stop()
	data := []byte("\x96\x90\xdd\x01\x7D\x78\x3F")
	path := fmt.Sprintf("http://%s/v0.5/traces", r.Addr())
	resp, err := http.Post(path, "application/msgpack", bytes.NewReader(data))
	require.NoError(t, err)
	defer resp.Body.Close()
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
}

func TestStateHeaders(t *testing.T) {
	assert := assert.New(t)
	cfg := newTestReceiverConfigNoPort()
	cfg.AgentVersion = "testVersion"
	r := startTestReceiver(t, cfg)
	defer r.Stop()
	url := fmt.Sprintf("http://%s", r.Addr())
	data := msgpTraces(t, pb.Traces{
		testutil.RandomTrace(10, 20),
		testutil.RandomTrace(10, 20),
		testutil.RandomTrace(10, 20),
	})

	for _, e := range []string{
		"/v0.3/traces",
		"/v0.4/traces",
		// this one will return 500, but that's fine, we want to test that all
		// reponses have the header regardless of status code
		"/v0.5/traces",
		"/v0.7/traces",
	} {
		resp, err := http.Post(url+e, "application/msgpack", bytes.NewReader(data))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		_, ok := resp.Header["Datadog-Agent-Version"]
		assert.True(ok)
		v := resp.Header.Get("Datadog-Agent-Version")
		assert.Equal("testVersion", v)

		_, ok = resp.Header["Datadog-Agent-State"]
		assert.True(ok)
		v = resp.Header.Get("Datadog-Agent-State")
		assert.NotEmpty(v)
	}
}

func TestLegacyReceiver(t *testing.T) {
	// testing traces without content-type in agent endpoints, it should use JSON decoding
	assert := assert.New(t)
	conf := newTestReceiverConfig()
	testCases := []struct {
		name        string
		r           *HTTPReceiver
		apiVersion  Version
		contentType string
		traces      pb.Trace
	}{
		{"v01 with empty content-type", newTestReceiverFromConfig(conf), v01, "", pb.Trace{testutil.GetTestSpan()}},
		{"v01 with application/json", newTestReceiverFromConfig(conf), v01, "application/json", pb.Trace{testutil.GetTestSpan()}},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			// start testing server
			server := httptest.NewServer(
				tc.r.handleWithVersion(tc.apiVersion, tc.r.handleTraces),
			)

			// send traces to that endpoint without a content-type
			data, err := json.Marshal(tc.traces)
			assert.Nil(err)
			req, err := http.NewRequest("POST", server.URL, bytes.NewBuffer(data))
			assert.Nil(err)
			req.Header.Set("Content-Type", tc.contentType)

			var client http.Client
			resp, err := client.Do(req)
			assert.Nil(err)
			assert.Equal(200, resp.StatusCode)

			// now we should be able to read the trace data
			select {
			case p := <-tc.r.outV1:
				assert.Len(p.TracerPayload.Chunks, 1)
				rt := p.TracerPayload.Chunks[0].Spans
				assert.Len(rt, 1)
				span := rt[0]
				assert.Equal([]byte{0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x2a}, p.TracerPayload.Chunks[0].TraceID)
				assert.Equal(uint64(52), span.SpanID())
				assert.Equal("fennel_IS amazing!", span.Service())
				assert.Equal("something &&<@# that should be a metric!", span.Name())
				assert.Equal("NOT touched because it is going to be hashed", span.Resource())
				httpHost, _ := span.GetAttributeAsString("http.host")
				assert.Equal("192.168.0.1", httpHost)
				httpMonitor, _ := span.GetAttributeAsFloat64("http.monitor")
				assert.Equal(41.99, httpMonitor)
			case <-time.After(5 * time.Second):
				t.Fatalf("no data received")
			}

			resp.Body.Close()
			server.Close()
		})
	}
}

// TestHandleTracesNilSpanDoesNotPanic verifies that a v0.4 JSON body carrying a
// nil span (`[[null]]`) is sanitized before it leaves the decoder. Covers both
// the legacy (pb) and converted (idx) handler paths.
func TestHandleTracesNilSpanDoesNotPanic(t *testing.T) {
	t.Run("legacy", func(t *testing.T) {
		// Conversion is on by default; opt out to exercise the legacy pb path.
		conf := newTestReceiverConfigWithFeatures("disable-convert-traces")
		r := newTestReceiverFromConfig(conf)
		server := httptest.NewServer(r.handleWithVersion(v04, r.handleTraces))
		defer server.Close()

		req, err := http.NewRequest("POST", server.URL, bytes.NewBufferString("[[null]]"))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")

		resp, err := (&http.Client{}).Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		assert.Equal(t, http.StatusOK, resp.StatusCode)

		select {
		case p := <-r.out:
			assert.Empty(t, p.TracerPayload.Chunks)
		case <-time.After(5 * time.Second):
			t.Fatal("no data received on r.out")
		}
	})

	t.Run("converted", func(t *testing.T) {
		conf := newTestReceiverConfig() // conversion enabled by default
		r := newTestReceiverFromConfig(conf)
		server := httptest.NewServer(r.handleWithVersion(v04, r.handleTraces))
		defer server.Close()

		req, err := http.NewRequest("POST", server.URL, bytes.NewBufferString("[[null]]"))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")

		resp, err := (&http.Client{}).Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		// The converted path must respond without the handler panicking; the
		// all-nil chunk is dropped during conversion so no payload is enqueued.
		assert.Equal(t, http.StatusOK, resp.StatusCode)
	})
}

func TestHandleTracesAttributesServiceAfterNilSpan(t *testing.T) {
	// Conversion is on by default; opt out to exercise the legacy pb path.
	conf := newTestReceiverConfigWithFeatures("disable-convert-traces")
	r := newTestReceiverFromConfig(conf)
	server := httptest.NewServer(r.handleWithVersion(v04, r.handleTraces))
	defer server.Close()

	body, err := json.Marshal(pb.Traces{{nil, {Service: "svc"}}})
	require.NoError(t, err)
	req, err := http.NewRequest("POST", server.URL, bytes.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")

	resp, err := (&http.Client{}).Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	assert.Equal(t, http.StatusOK, resp.StatusCode)

	r.Stats.RLock()
	defer r.Stats.RUnlock()
	found := false
	for tags := range r.Stats.Stats {
		if tags.EndpointVersion == string(v04) && tags.Service == "svc" {
			found = true
			break
		}
	}
	assert.True(t, found, "receiver stats should be attributed to the first non-nil span's service")
}

func TestLegacyDecoderSanitizesV07Payload(t *testing.T) {
	conf := newTestReceiverConfigWithFeatures("disable-convert-traces")
	r := newTestReceiverFromConfig(conf)
	server := httptest.NewServer(r.handleWithVersion(V07, r.handleTraces))
	defer server.Close()

	wire, err := (&pb.TracerPayload{Chunks: []*pb.TraceChunk{
		nil,
		{Spans: []*pb.Span{nil, {Service: "svc", TraceID: 1, SpanID: 2}}},
		nil,
	}}).MarshalMsg(nil)
	require.NoError(t, err)
	req, err := http.NewRequest("POST", server.URL, bytes.NewReader(wire))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/msgpack")

	resp, err := (&http.Client{}).Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	assert.Equal(t, http.StatusOK, resp.StatusCode)

	select {
	case p := <-r.out:
		require.Len(t, p.TracerPayload.Chunks, 1)
		require.Len(t, p.TracerPayload.Chunks[0].Spans, 1)
		assert.Equal(t, "svc", p.TracerPayload.Chunks[0].Spans[0].Service)
	case <-time.After(5 * time.Second):
		t.Fatal("no data received on r.out")
	}
}

func TestSanitizeTracerPayload(t *testing.T) {
	arrayValue := &pb.AttributeAnyValue{
		Type: pb.AttributeAnyValue_ARRAY_VALUE,
		ArrayValue: &pb.AttributeArray{Values: []*pb.AttributeArrayValue{
			nil,
			{Type: pb.AttributeArrayValue_STRING_VALUE, StringValue: "keep"},
			nil,
		}},
	}
	span := &pb.Span{
		SpanLinks: []*pb.SpanLink{nil, {TraceID: 1}, nil},
		SpanEvents: []*pb.SpanEvent{
			nil,
			{
				Name: "event",
				Attributes: map[string]*pb.AttributeAnyValue{
					"drop":  nil,
					"array": arrayValue,
				},
			},
			nil,
		},
	}
	payload := &pb.TracerPayload{Chunks: []*pb.TraceChunk{
		nil,
		{Spans: []*pb.Span{nil, span, nil}},
		{Spans: []*pb.Span{nil}},
	}}

	normalizeDecodedPayload(payload)

	require.Len(t, payload.Chunks, 1)
	require.Len(t, payload.Chunks[0].Spans, 1)
	assert.Same(t, span, payload.Chunks[0].Spans[0])
	assert.NotNil(t, payload.Chunks[0].Tags, "retained chunks must have a non-nil Tags map")
	require.Len(t, span.SpanLinks, 1)
	require.Len(t, span.SpanEvents, 1)
	assert.NotContains(t, span.SpanEvents[0].Attributes, "drop")
	require.Len(t, arrayValue.ArrayValue.Values, 1)
	assert.Equal(t, "keep", arrayValue.ArrayValue.Values[0].StringValue)
}

func TestNormalizeDecodedPayloadChunkTags(t *testing.T) {
	span := &pb.Span{Service: "svc"}
	payload := &pb.TracerPayload{Chunks: []*pb.TraceChunk{
		{Spans: []*pb.Span{span}}, // v0.7 chunk that omitted "tags"
		{Spans: []*pb.Span{span}, Tags: map[string]string{"_dd.p.dm": "-4"}}, // tags already present
	}}

	normalizeDecodedPayload(payload)

	require.Len(t, payload.Chunks, 2)
	assert.NotNil(t, payload.Chunks[0].Tags)
	assert.Empty(t, payload.Chunks[0].Tags)
	// An existing map must be left untouched.
	assert.Equal(t, map[string]string{"_dd.p.dm": "-4"}, payload.Chunks[1].Tags)
}

func TestReceiverJSONDecoder(t *testing.T) {
	// testing traces without content-type in agent endpoints, it should use JSON decoding
	assert := assert.New(t)
	conf := newTestReceiverConfig()
	testCases := []struct {
		name        string
		r           *HTTPReceiver
		apiVersion  Version
		contentType string
		traces      []pb.Trace
	}{
		{"v02 with empty content-type", newTestReceiverFromConfig(conf), v02, "", testutil.GetTestTraces(1, 1, false)},
		{"v03 with empty content-type", newTestReceiverFromConfig(conf), v03, "", testutil.GetTestTraces(1, 1, false)},
		{"v04 with empty content-type", newTestReceiverFromConfig(conf), v04, "", testutil.GetTestTraces(1, 1, false)},
		{"v02 with application/json", newTestReceiverFromConfig(conf), v02, "application/json", testutil.GetTestTraces(1, 1, false)},
		{"v03 with application/json", newTestReceiverFromConfig(conf), v03, "application/json", testutil.GetTestTraces(1, 1, false)},
		{"v04 with application/json", newTestReceiverFromConfig(conf), v04, "application/json", testutil.GetTestTraces(1, 1, false)},
		{"v02 with text/json", newTestReceiverFromConfig(conf), v02, "text/json", testutil.GetTestTraces(1, 1, false)},
		{"v03 with text/json", newTestReceiverFromConfig(conf), v03, "text/json", testutil.GetTestTraces(1, 1, false)},
		{"v04 with text/json", newTestReceiverFromConfig(conf), v04, "text/json", testutil.GetTestTraces(1, 1, false)},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			// start testing server
			server := httptest.NewServer(
				tc.r.handleWithVersion(tc.apiVersion, tc.r.handleTraces),
			)

			// send traces to that endpoint without a content-type
			data, err := json.Marshal(tc.traces)
			assert.Nil(err)
			req, err := http.NewRequest("POST", server.URL, bytes.NewBuffer(data))
			assert.Nil(err)
			req.Header.Set("Content-Type", tc.contentType)

			var client http.Client
			resp, err := client.Do(req)
			assert.Nil(err)
			assert.Equal(200, resp.StatusCode)

			// now we should be able to read the trace data
			select {
			case p := <-tc.r.outV1:
				rt := p.TracerPayload.Chunks[0].Spans
				assert.Len(rt, 1)
				span := rt[0]
				assert.Equal([]byte{0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x2a}, p.TracerPayload.Chunks[0].TraceID)
				assert.Equal(uint64(52), span.SpanID())
				assert.Equal("fennel_IS amazing!", span.Service())
				assert.Equal("something &&<@# that should be a metric!", span.Name())
				assert.Equal("NOT touched because it is going to be hashed", span.Resource())
				httpHost, _ := span.GetAttributeAsString("http.host")
				assert.Equal("192.168.0.1", httpHost)
				httpMonitor, _ := span.GetAttributeAsFloat64("http.monitor")
				assert.Equal(41.99, httpMonitor)
			case <-time.After(time.Second):
				t.Fatalf("no data received")
			}

			resp.Body.Close()
			server.Close()
		})
	}
}

func TestReceiverMsgpackDecoder(t *testing.T) {
	// testing traces without content-type in agent endpoints, it should use Msgpack decoding
	// or it should raise a 415 Unsupported media type
	assert := assert.New(t)
	conf := newTestReceiverConfig()
	testCases := []struct {
		name        string
		r           *HTTPReceiver
		apiVersion  Version
		contentType string
		traces      pb.Traces
	}{
		{"v01 with application/msgpack", newTestReceiverFromConfig(conf), v01, "application/msgpack", testutil.GetTestTraces(1, 1, false)},
		{"v02 with application/msgpack", newTestReceiverFromConfig(conf), v02, "application/msgpack", testutil.GetTestTraces(1, 1, false)},
		{"v03 with application/msgpack", newTestReceiverFromConfig(conf), v03, "application/msgpack", testutil.GetTestTraces(1, 1, false)},
		{"v04 with application/msgpack", newTestReceiverFromConfig(conf), v04, "application/msgpack", testutil.GetTestTraces(1, 1, false)},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			// start testing server
			server := httptest.NewServer(
				tc.r.handleWithVersion(tc.apiVersion, tc.r.handleTraces),
			)

			// send traces to that endpoint using the msgpack content-type
			bts, err := tc.traces.MarshalMsg(nil)
			assert.Nil(err)
			req, err := http.NewRequest("POST", server.URL, bytes.NewReader(bts))
			assert.Nil(err)
			req.Header.Set("Content-Type", tc.contentType)

			var client http.Client
			resp, err := client.Do(req)
			assert.Nil(err)

			switch tc.apiVersion {
			case v01:
				assert.Equal(415, resp.StatusCode)
			case v02:
				assert.Equal(415, resp.StatusCode)
			case v03:
				assert.Equal(200, resp.StatusCode)

				// now we should be able to read the trace data
				select {
				case p := <-tc.r.outV1:
					rt := p.TracerPayload.Chunks[0].Spans
					assert.Len(rt, 1)
					span := rt[0]
					assert.Equal([]byte{0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x2a}, p.TracerPayload.Chunks[0].TraceID)
					assert.Equal(uint64(52), span.SpanID())
					assert.Equal("fennel_IS amazing!", span.Service())
					assert.Equal("something &&<@# that should be a metric!", span.Name())
					assert.Equal("NOT touched because it is going to be hashed", span.Resource())
					httpHost, _ := span.GetAttributeAsString("http.host")
					assert.Equal("192.168.0.1", httpHost)
					httpMonitor, _ := span.GetAttributeAsFloat64("http.monitor")
					assert.Equal(41.99, httpMonitor)
				case <-time.After(time.Second):
					t.Fatalf("no data received")
				}

				body, err := io.ReadAll(resp.Body)
				assert.Nil(err)
				assert.Equal("OK\n", string(body))
			case v04:
				assert.Equal(200, resp.StatusCode)

				// now we should be able to read the trace data
				select {
				case p := <-tc.r.outV1:
					rt := p.TracerPayload.Chunks[0].Spans
					assert.Len(rt, 1)
					span := rt[0]
					assert.Equal([]byte{0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x2a}, p.TracerPayload.Chunks[0].TraceID)
					assert.Equal(uint64(52), span.SpanID())
					assert.Equal("fennel_IS amazing!", span.Service())
					assert.Equal("something &&<@# that should be a metric!", span.Name())
					assert.Equal("NOT touched because it is going to be hashed", span.Resource())
					httpHost, _ := span.GetAttributeAsString("http.host")
					assert.Equal("192.168.0.1", httpHost)
					httpMonitor, _ := span.GetAttributeAsFloat64("http.monitor")
					assert.Equal(41.99, httpMonitor)
					links := span.Links()
					assert.Equal(1, len(links))
					assert.Equal([]byte{0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x20, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x2a}, links[0].TraceID())
					assert.Equal(uint64(52), links[0].SpanID())
					a1, _ := links[0].GetAttributeAsString("a1")
					assert.Equal("v1", a1)
					a2, _ := links[0].GetAttributeAsString("a2")
					assert.Equal("v2", a2)
					assert.Equal("dd=s:2;o:rum,congo=baz123", links[0].Tracestate())
					assert.Equal(uint32(2147483649), links[0].Flags())
				case <-time.After(time.Second):
					t.Fatalf("no data received")
				}

				body, err := io.ReadAll(resp.Body)
				assert.Nil(err)
				var tr traceResponse
				err = json.Unmarshal(body, &tr)
				assert.Nil(err, "the answer should be a valid JSON")
			}

			resp.Body.Close()
			server.Close()
		})
	}
}

func TestUnmarshalTestSpanV1(t *testing.T) {
	traces := testutil.GetTestTracesV1(1, 1, false)
	bts, err := traces.MarshalMsg(nil)
	require.Nil(t, err)
	tp := &idx.InternalTracerPayload{}
	_, err = tp.UnmarshalMsg(bts)
	require.Nil(t, err)
}

func TestReceiverV1MsgpackDecoder(t *testing.T) {
	// testing traces without content-type in agent endpoints, it should use Msgpack decoding
	// or it should raise a 415 Unsupported media type
	assert := assert.New(t)
	conf := newTestReceiverConfig()

	traces := testutil.GetTestTracesV1(1, 1, false)

	r := newTestReceiverFromConfig(conf)
	// start testing server
	server := httptest.NewServer(
		r.handleWithVersion(V10, r.handleTraces),
	)

	// send traces to that endpoint using the msgpack content-type
	bts, err := traces.MarshalMsg(nil)
	assert.Nil(err)
	req, err := http.NewRequest("POST", server.URL, bytes.NewReader(bts))
	assert.Nil(err)
	req.Header.Set("Content-Type", "application/msgpack")

	var client http.Client
	resp, err := client.Do(req)
	require.Nil(t, err)
	assert.Equal(200, resp.StatusCode)

	// now we should be able to read the trace data
	select {
	case p := <-r.outV1:
		assert.Equal([]byte{0x53, 0x8c, 0x7f, 0x96, 0xb1, 0x64, 0xbf, 0x1b, 0x97, 0xbb, 0x9f, 0x4b, 0xb4, 0x72, 0xe8, 0x9f}, p.TracerPayload.Chunks[0].TraceID)
		rt := p.TracerPayload.Chunks[0].Spans
		assert.Len(rt, 1)
		span := rt[0]
		assert.Equal(uint64(52), span.SpanID())
		assert.Equal("fennel_IS amazing!", span.Service())
		assert.Equal("something &&<@# that should be a metric!", span.Name())
		assert.Equal("NOT touched because it is going to be hashed", span.Resource())
		httpHost, _ := span.GetAttributeAsString("http.host")
		assert.Equal("192.168.0.1", httpHost)
		httpMonitor, _ := span.GetAttributeAsString("http.monitor")
		assert.Equal("41.99", httpMonitor)
		links := span.Links()
		assert.Equal(1, len(links))
		assert.Equal([]byte{0x2a}, links[0].TraceID())
		assert.Equal(uint64(52), links[0].SpanID())
		a1, _ := links[0].GetAttributeAsString("a1")
		assert.Equal("v1", a1)
		a2, _ := links[0].GetAttributeAsString("a2")
		assert.Equal("v2", a2)
		assert.Equal("dd=s:2;o:rum,congo=baz123", links[0].Tracestate())
		assert.Equal(uint32(2147483649), links[0].Flags())
	case <-time.After(time.Second):
		t.Fatalf("no data received")
	}

	body, err := io.ReadAll(resp.Body)
	assert.Nil(err)
	var tr traceResponse
	err = json.Unmarshal(body, &tr)
	assert.Nil(err, "the answer should be a valid JSON")

	resp.Body.Close()
	server.Close()
}

// Test the response message when decoding with a mismatched type somewhere
func TestReceiverV1MsgpackDecoderError(t *testing.T) {
	assert := assert.New(t)
	conf := newTestReceiverConfig()

	r := newTestReceiverFromConfig(conf)
	server := httptest.NewServer(
		r.handleWithVersion(V10, r.handleTraces),
	)

	// tip: decode this using https://ref45638.github.io/msgpack-converter/
	bts := []byte{0x81, 0xa2, 0x31, 0x31, 0x91, 0x82, 0xa1, 0x34, 0x91, 0x89, 0xa1, 0x31, 0x7b, 0xa1, 0x32, 0xd9, 0x28, 0x73, 0x6f, 0x6d, 0x65, 0x74, 0x68, 0x69, 0x6e, 0x67, 0x20, 0x26, 0x26, 0x3c, 0x40, 0x23, 0x20, 0x74, 0x68, 0x61, 0x74, 0x20, 0x73, 0x68, 0x6f, 0x75, 0x6c, 0x64, 0x20, 0x62, 0x65, 0x20, 0x61, 0x20, 0x6d, 0x65, 0x74, 0x72, 0x69, 0x63, 0x21, 0xa1, 0x33, 0xd9, 0x2c, 0x4e, 0x4f, 0x54, 0x20, 0x74, 0x6f, 0x75, 0x63, 0x68, 0x65, 0x64, 0x20, 0x62, 0x65, 0x63, 0x61, 0x75, 0x73, 0x65, 0x20, 0x69, 0x74, 0x20, 0x69, 0x73, 0x20, 0x67, 0x6f, 0x69, 0x6e, 0x67, 0x20, 0x74, 0x6f, 0x20, 0x62, 0x65, 0x20, 0x68, 0x61, 0x73, 0x68, 0x65, 0x64, 0xa1, 0x34, 0x34, 0xa1, 0x35, 0x2a, 0xa1, 0x36, 0xcb, 0x43, 0xe0, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0xa1, 0x37, 0xcb, 0x43, 0xe0, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0xa1, 0x39, 0x96, 0xa9, 0x68, 0x74, 0x74, 0x70, 0x2e, 0x68, 0x6f, 0x73, 0x74, 0x01, 0xab, 0x31, 0x39, 0x32, 0x2e, 0x31, 0x36, 0x38, 0x2e, 0x30, 0x2e, 0x31, 0xac, 0x68, 0x74, 0x74, 0x70, 0x2e, 0x6d, 0x6f, 0x6e, 0x69, 0x74, 0x6f, 0x72, 0x03, 0xcb, 0x40, 0x44, 0xfe, 0xb8, 0x51, 0xeb, 0x85, 0x1f, 0xa2, 0x31, 0x31, 0x91, 0x85, 0xa1, 0x31, 0x81, 0xa1, 0x30, 0x2a, 0xa1, 0x32, 0x34, 0xa1, 0x33, 0x96, 0xa2, 0x61, 0x31, 0x01, 0xa2, 0x76, 0x31, 0xa2, 0x61, 0x32, 0x01, 0xa2, 0x76, 0x32, 0xa1, 0x34, 0xb9, 0x64, 0x64, 0x3d, 0x73, 0x3a, 0x32, 0x3b, 0x6f, 0x3a, 0x72, 0x75, 0x6d, 0x2c, 0x63, 0x6f, 0x6e, 0x67, 0x6f, 0x3d, 0x62, 0x61, 0x7a, 0x31, 0x32, 0x33, 0xa1, 0x35, 0xce, 0x80, 0x00, 0x00, 0x01, 0xa1, 0x36, 0xde, 0x00, 0x10, 0xa1, 0x30, 0x53, 0xa1, 0x31, 0xcc, 0x8c, 0xa1, 0x32, 0x7f, 0xa1, 0x33, 0xcc, 0x96, 0xa1, 0x34, 0xcc, 0xb1, 0xa1, 0x35, 0x64, 0xa1, 0x36, 0xcc, 0xbf, 0xa1, 0x37, 0x1b, 0xa1, 0x38, 0xcc, 0x97, 0xa1, 0x39, 0xcc, 0xbb, 0xa2, 0x31, 0x30, 0xcc, 0x9f, 0xa2, 0x31, 0x31, 0x4b, 0xa2, 0x31, 0x32, 0xcc, 0xb4, 0xa2, 0x31, 0x33, 0x72, 0xa2, 0x31, 0x34, 0xcc, 0xe8, 0xa2, 0x31, 0x35, 0xcc, 0x9f}
	req, err := http.NewRequest("POST", server.URL, bytes.NewReader(bts))
	assert.Nil(err)
	req.Header.Set("Content-Type", "application/msgpack")

	var client http.Client
	resp, err := client.Do(req)
	require.Nil(t, err)
	assert.Equal(400, resp.StatusCode)

	body, err := io.ReadAll(resp.Body)
	assert.Nil(err)
	assert.Contains(string(body), "msgp: attempted to decode type \"str\" with method for \"uint\"")

	resp.Body.Close()
	server.Close()
}

func TestReceiverV1DecodingError(t *testing.T) {
	assert := assert.New(t)
	conf := newTestReceiverConfig()
	r := newTestReceiverFromConfig(conf)
	server := httptest.NewServer(r.handleWithVersion(V10, r.handleTraces))
	data := []byte("invalid msgpack")
	var client http.Client
	req, err := http.NewRequest("POST", server.URL, bytes.NewBuffer(data))
	assert.NoError(err)
	traceCount := 10
	req.Header.Set(header.TraceCount, strconv.Itoa(traceCount))
	req.Header.Set("Content-Type", "application/msgpack")

	resp, err := client.Do(req)
	assert.NoError(err)
	resp.Body.Close()
	assert.Equal(400, resp.StatusCode)
	assert.EqualValues(traceCount, r.Stats.GetTagStats(info.Tags{EndpointVersion: "v1.0"}).TracesDropped.DecodingError.Load())
}

// TestReceiverV1DuplicateStreamingString verifies that a v1 payload re-sending a string inline is
// counted as dropped with the duplicate_streaming_string reason, not as a generic decoding error.
func TestReceiverV1DuplicateStreamingString(t *testing.T) {
	conf := newTestReceiverConfig()
	r := newTestReceiverFromConfig(conf)
	server := httptest.NewServer(r.handleWithVersion(V10, r.handleTraces))
	defer server.Close()

	// A tracer payload whose explicit string table (field 1) lists "a" twice.
	var data []byte
	data = msgp.AppendMapHeader(data, 1)
	data = msgp.AppendUint32(data, 1)
	data = msgp.AppendArrayHeader(data, 3)
	data = msgp.AppendString(data, "")
	data = msgp.AppendString(data, "a")
	data = msgp.AppendString(data, "a")

	req, err := http.NewRequest("POST", server.URL, bytes.NewBuffer(data))
	require.NoError(t, err)
	traceCount := 10
	req.Header.Set(header.TraceCount, strconv.Itoa(traceCount))
	req.Header.Set("Content-Type", "application/msgpack")

	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	resp.Body.Close()

	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
	assert.Contains(t, string(body), "duplicate streaming string")
	dropped := r.Stats.GetTagStats(info.Tags{EndpointVersion: "v1.0"}).TracesDropped
	assert.EqualValues(t, traceCount, dropped.DuplicateStreamingString.Load())
	assert.Zero(t, dropped.DecodingError.Load())
}

func TestReceiverTagStatsBoundsKeyLength(t *testing.T) {
	r := newTestReceiverFromConfig(newTestReceiverConfig())

	tagStatsFor := func(t *testing.T, lang, tracerVersion, service string) *info.TagStats {
		t.Helper()
		req, err := http.NewRequest("POST", "/v0.4/traces", nil)
		require.NoError(t, err)
		req.Header.Set(header.Lang, lang)
		req.Header.Set(header.TracerVersion, tracerVersion)
		return r.tagStats(v04, req, service)
	}

	t.Run("longValuesTruncated", func(t *testing.T) {
		// header values are bounded only by the size of the request headers and
		// the service by the size of the payload, so without this a single
		// request could hold a megabyte of strings in the stats map and in
		// every metric tag derived from it
		ts := tagStatsFor(t, strings.Repeat("a", 4096), strings.Repeat("b", 4096), strings.Repeat("c", 4096))

		assert.Len(t, ts.Lang, maxMetaValueLen)
		assert.Len(t, ts.TracerVersion, maxMetaValueLen)
		assert.Len(t, ts.Service, normalizeutil.MaxServiceLen)
	})

	t.Run("shortValuesUnchanged", func(t *testing.T) {
		// what every real tracer reports must go through untouched
		ts := tagStatsFor(t, "go", "v2.1.0", "my-service")

		assert.Equal(t, "go", ts.Lang)
		assert.Equal(t, "v2.1.0", ts.TracerVersion)
		assert.Equal(t, "my-service", ts.Service)
	})

	t.Run("truncationKeepsValidUTF8", func(t *testing.T) {
		// the limit can fall in the middle of a multi-byte character; the
		// values end up in metric tags and logs, so they must stay valid
		ts := tagStatsFor(t, strings.Repeat("é", 4096), "", strings.Repeat("é", 4096))

		assert.True(t, utf8.ValidString(ts.Lang), "lang is not valid UTF-8")
		assert.True(t, utf8.ValidString(ts.Service), "service is not valid UTF-8")
		assert.LessOrEqual(t, len(ts.Lang), maxMetaValueLen)
	})
}

// stringDataAddr returns the address of s's backing array, for asserting
// whether two strings share the same allocation. Comparing the *byte
// pointers directly via assert.Equal would compare the pointed-to byte
// values instead of the addresses, since reflect.DeepEqual dereferences
// pointers.
func stringDataAddr(s string) uintptr {
	return uintptr(unsafe.Pointer(unsafe.StringData(s)))
}

func TestCloneIfTruncated(t *testing.T) {
	t.Run("withinLimitIsNotCloned", func(t *testing.T) {
		v := "go"

		got := cloneIfTruncated(v, maxMetaValueLen)

		assert.Equal(t, v, got)
		assert.Equal(t, stringDataAddr(v), stringDataAddr(got), "value within the limit must not be cloned")
	})

	t.Run("truncatedValueIsClonedNotAliased", func(t *testing.T) {
		v := strings.Repeat("a", 4096)

		got := cloneIfTruncated(v, maxMetaValueLen)

		assert.Len(t, got, maxMetaValueLen)
		assert.NotEqual(t, stringDataAddr(v), stringDataAddr(got), "truncated value must not retain the original allocation")
	})
}

func FuzzHandleTracesV1NoPanic(f *testing.F) {
	traces := testutil.GetTestTracesV1(1, 1, false)
	bts, err := traces.MarshalMsg(nil)
	require.Nil(f, err)
	f.Add(bts)
	conf := newTestReceiverConfig()
	r := newTestReceiverFromConfig(conf)
	server := httptest.NewServer(r.handleWithVersion(V10, r.handleTraces))
	defer server.Close()
	// We just want to make sure our server never panics, regardless of the input
	f.Fuzz(func(t *testing.T, data []byte) {
		req, err := http.NewRequest("POST", server.URL, bytes.NewBuffer(data))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/msgpack")
		client := &http.Client{}
		resp, _ := client.Do(req)
		if resp != nil {
			resp.Body.Close()
		}
	})
}

func TestReceiverDecodingError(t *testing.T) {
	assert := assert.New(t)
	conf := newTestReceiverConfig()
	r := newTestReceiverFromConfig(conf)
	server := httptest.NewServer(r.handleWithVersion(v04, r.handleTraces))
	data := []byte("} invalid json")
	var client http.Client

	t.Run("no-header", func(_ *testing.T) {
		req, err := http.NewRequest("POST", server.URL, bytes.NewBuffer(data))
		assert.NoError(err)
		req.Header.Set("Content-Type", "application/json")

		resp, err := client.Do(req)
		assert.NoError(err)
		resp.Body.Close()
		assert.Equal(400, resp.StatusCode)
		assert.EqualValues(0, r.Stats.GetTagStats(info.Tags{EndpointVersion: "v0.4"}).TracesDropped.DecodingError.Load())
	})

	t.Run("with-header", func(_ *testing.T) {
		req, err := http.NewRequest("POST", server.URL, bytes.NewBuffer(data))
		assert.NoError(err)
		traceCount := 10
		req.Header.Set(header.TraceCount, strconv.Itoa(traceCount))
		req.Header.Set("Content-Type", "application/json")

		resp, err := client.Do(req)
		assert.NoError(err)
		resp.Body.Close()
		assert.Equal(400, resp.StatusCode)
		assert.EqualValues(traceCount, r.Stats.GetTagStats(info.Tags{EndpointVersion: "v0.4"}).TracesDropped.DecodingError.Load())
	})
}

func TestHandleWithVersionRejectCrossSite(t *testing.T) {
	assert := assert.New(t)
	conf := newTestReceiverConfig()
	r := newTestReceiverFromConfig(conf)
	server := httptest.NewServer(r.handleWithVersion(v04, r.handleTraces))

	var client http.Client
	req, err := http.NewRequest("POST", server.URL, nil)
	assert.NoError(err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Sec-Fetch-Site", "cross-site")

	resp, err := client.Do(req)
	assert.NoError(err)
	resp.Body.Close()
	assert.Equal(http.StatusForbidden, resp.StatusCode)
}

func TestReceiverUnexpectedEOF(t *testing.T) {
	assert := assert.New(t)
	conf := newTestReceiverConfig()
	r := newTestReceiverFromConfig(conf)
	server := httptest.NewServer(r.handleWithVersion(v05, r.handleTraces))
	var client http.Client
	traceCount := 2

	// we get to read the header and the entire dictionary, but the Content-Length claims
	// to be much larger
	data := []byte{
		0x92,                    // Short array with 2 elements
		0x91,                    // Short array with 1 element
		0xA5,                    // Short string with 5 elements
		'a', 'b', 'c', 'd', 'e', // bytes
	}
	req, err := http.NewRequest("POST", server.URL, bytes.NewBuffer(data))
	assert.NoError(err)
	req.Header.Set("Content-Type", "application/msgpack")
	req.Header.Set("Content-Length", "270")
	req.Header.Set(header.TraceCount, strconv.Itoa(traceCount))

	resp, err := client.Do(req)
	assert.NoError(err)

	respBodyBytes, err := io.ReadAll(resp.Body)
	assert.NoError(err)
	respBody := string(respBodyBytes)

	resp.Body.Close()
	assert.Equal(400, resp.StatusCode)
	assert.EqualValues(traceCount, r.Stats.GetTagStats(info.Tags{EndpointVersion: "v0.5"}).TracesDropped.MSGPShortBytes.Load())
	assert.Contains(respBody, "too few bytes left to read")
}

func TestHandleTracesV05RejectsInvalidDictionaryIndex(t *testing.T) {
	assert := assert.New(t)
	conf := newTestReceiverConfig()
	r := newTestReceiverFromConfig(conf)
	server := httptest.NewServer(r.handleWithVersion(v05, r.handleTraces))
	defer server.Close()

	data := []byte("\x91\x90\x91\x91\x9c\x0000000000\x80\x800")
	var decoded pb.Traces
	decodeErr := decoded.UnmarshalMsgDictionary(data)
	assert.ErrorContains(decodeErr, "dictionary index 0 out of range")

	var client http.Client
	req, err := http.NewRequest("POST", server.URL, bytes.NewBuffer(data))
	assert.NoError(err)
	req.Header.Set("Content-Type", "application/msgpack")
	req.Header.Set(header.TraceCount, "1")

	resp, err := client.Do(req)
	assert.NoError(err)
	resp.Body.Close()
	assert.Equal(http.StatusBadRequest, resp.StatusCode)
}

func TestTraceCount(t *testing.T) {
	req, err := http.NewRequest("GET", "/", nil)
	assert.NoError(t, err)

	t.Run("missing", func(t *testing.T) {
		for k := range req.Header {
			delete(req.Header, k)
		}
		_, err := traceCount(req)
		assert.EqualError(t, err, fmt.Sprintf("HTTP header %q not found", header.TraceCount))
	})

	t.Run("value-empty", func(t *testing.T) {
		req.Header.Set(header.TraceCount, "")
		_, err := traceCount(req)
		assert.EqualError(t, err, fmt.Sprintf("HTTP header %q not found", header.TraceCount))
	})

	t.Run("value-bad", func(t *testing.T) {
		req.Header.Set(header.TraceCount, "qwe")
		_, err := traceCount(req)
		assert.Equal(t, err, errInvalidHeaderTraceCountValue)
	})

	t.Run("ok", func(t *testing.T) {
		req.Header.Set(header.TraceCount, "123")
		count, err := traceCount(req)
		assert.NoError(t, err)
		assert.Equal(t, count, int64(123))
	})
}

func TestDecodeV05(t *testing.T) {
	assert := assert.New(t)
	data := [2]interface{}{
		0: []string{
			0:  "Service2",
			1:  "Name2",
			2:  "Resource",
			3:  "Service",
			4:  "Name",
			5:  "A",
			6:  "B",
			7:  "X",
			8:  "y",
			9:  "sql",
			10: "Resource2",
			11: "c",
			12: "d",
		},
		1: [][][12]interface{}{
			{
				{uint32(3), uint32(4), uint32(2), uint64(1), uint64(2), uint64(3), int64(123), int64(456), 1, map[uint32]uint32{5: 6}, map[uint32]float64{7: 1.2}, uint32(9)},
				{uint32(0), uint32(1), uint32(10), uint64(2), uint64(3), uint64(3), int64(789), int64(456), 0, map[uint32]uint32{11: 12}, map[uint32]float64{8: 1.4}, uint32(9)},
				{uint32(0), uint32(1), uint32(10), uint64(2), uint64(3), uint64(3), int64(789), int64(456), 0, map[uint32]uint32{11: 12}, map[uint32]float64{}, uint32(9)},
			},
		},
	}
	b, err := vmsgp.Marshal(&data)
	assert.NoError(err)
	req, err := http.NewRequest("POST", "/v0.5/traces", bytes.NewReader(b))
	assert.NoError(err)
	req.Header.Set(header.ContainerID, "abcdef123789456")
	emptyRecv := HTTPReceiver{}
	tp, err := emptyRecv.decodeTracerPayload(v05, req, NewIDProvider("", func(_ origindetection.OriginInfo) (string, error) {
		return "abcdef123789456", nil
	}), "python", "3.8.1", "1.2.3")
	assert.NoError(err)

	// Check payload-level fields
	assert.Equal("abcdef123789456", tp.ContainerID)
	assert.Equal("python", tp.LanguageName)
	assert.Equal("3.8.1", tp.LanguageVersion)
	assert.Equal("1.2.3", tp.TracerVersion)

	// Check we have one chunk
	assert.Len(tp.Chunks, 1)
	chunk := tp.Chunks[0]

	// Check chunk-level fields
	assert.Equal(int32(sampler.PriorityNone), chunk.Priority)

	// Check we have 3 spans
	assert.Len(chunk.Spans, 3)

	// Check first span (TraceID 1)
	span0 := chunk.Spans[0]
	assert.Equal("Service", span0.Service)
	assert.Equal("Name", span0.Name)
	assert.Equal("Resource", span0.Resource)
	assert.Equal(uint64(2), span0.SpanID)
	assert.Equal(uint64(3), span0.ParentID)
	assert.Equal(int64(123), span0.Start)
	assert.Equal(int64(456), span0.Duration)
	assert.Equal(int32(1), span0.Error)
	metaA, ok := span0.Meta["A"]
	assert.True(ok)
	assert.Equal("B", metaA)
	metricX, ok := span0.Metrics["X"]
	assert.True(ok)
	assert.Equal(1.2, metricX)
	assert.Equal("sql", span0.Type)

	// Check second span (TraceID 2)
	span1 := chunk.Spans[1]
	assert.Equal("Service2", span1.Service)
	assert.Equal("Name2", span1.Name)
	assert.Equal("Resource2", span1.Resource)
	assert.Equal(uint64(3), span1.SpanID)
	assert.Equal(uint64(3), span1.ParentID)
	assert.Equal(int64(789), span1.Start)
	assert.Equal(int64(456), span1.Duration)
	assert.Equal(int32(0), span1.Error)
	metaC, ok := span1.Meta["c"]
	assert.True(ok)
	assert.Equal("d", metaC)
	metricY, ok := span1.Metrics["y"]
	assert.True(ok)
	assert.Equal(1.4, metricY)
	assert.Equal("sql", span1.Type)

	// Check third span (TraceID 2, same as second but no metrics)
	span2 := chunk.Spans[2]
	assert.Equal("Service2", span2.Service)
	assert.Equal("Name2", span2.Name)
	assert.Equal("Resource2", span2.Resource)
	assert.Equal(uint64(3), span2.SpanID)
	assert.Equal(uint64(3), span2.ParentID)
	assert.Equal(int64(789), span2.Start)
	assert.Equal(int64(456), span2.Duration)
	assert.Equal(int32(0), span2.Error)
	metaC2, ok := span2.Meta["c"]
	assert.True(ok)
	assert.Equal("d", metaC2)
	assert.Equal("sql", span2.Type)
}

func TestDecodeTracerPayloadContentLengthTooLarge(t *testing.T) {
	// Test that decodeTracerPayload rejects requests when the Content-Length header
	// exceeds MaxRequestBytes. This prevents allocating large buffers for oversized requests.
	assert := assert.New(t)
	require := require.New(t)

	// Create a simple msgpack payload (v0.5 format)
	data := [2]interface{}{
		0: []string{
			0: "Service",
			1: "Name",
			2: "Resource",
			3: "sql",
		},
		1: [][][12]interface{}{
			{
				{uint32(3), uint32(1), uint32(2), uint64(1), uint64(2), uint64(3), int64(123), int64(456), 0, map[uint32]uint32{}, map[uint32]float64{}, uint32(3)},
			},
		},
	}
	b, err := vmsgp.Marshal(&data)
	require.NoError(err)

	// Create an HTTPReceiver with a small MaxRequestBytes
	conf := newTestReceiverConfig()
	conf.MaxRequestBytes = 100 // Set a small limit
	recv := newTestReceiverFromConfig(conf)

	// Create request with Content-Length header that exceeds MaxRequestBytes
	req, err := http.NewRequest("POST", "/v0.5/traces", bytes.NewReader(b))
	require.NoError(err)
	req.Header.Set("Content-Length", "1000") // Set Content-Length larger than MaxRequestBytes

	// Call decodeTracerPayload and expect it to fail with ErrLimitedReaderLimitReached
	_, err = recv.decodeTracerPayload(v05, req, NewIDProvider("", func(_ origindetection.OriginInfo) (string, error) {
		return "", nil
	}), "python", "3.8.1", "1.2.3")

	// Assert that we get the expected error
	assert.Error(err)
	assert.ErrorIs(err, apiutil.ErrLimitedReaderLimitReached)
}

type mockStatsProcessor struct {
	mu                sync.RWMutex
	lastP             *pb.ClientStatsPayload
	lastLang          string
	lastTracerVersion string
	containerID       string
	obfVersion        string

	// processingLantency is used to mock a busy processor.
	// use this variable to control how long the processor should 'wait' for the work to be done.
	processingLantency time.Duration
}

func (m *mockStatsProcessor) ProcessStats(ctx context.Context, p *pb.ClientStatsPayload, lang, tracerVersion, containerID, obfVersion string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.lastP = p
	m.lastLang = lang
	m.lastTracerVersion = tracerVersion
	m.containerID = containerID
	m.obfVersion = obfVersion

	select {
	case <-time.After(m.processingLantency):
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (m *mockStatsProcessor) Got() (p *pb.ClientStatsPayload, lang, tracerVersion, containerID string) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.lastP, m.lastLang, m.lastTracerVersion, m.containerID
}

func TestHandleStats(t *testing.T) {
	p := testutil.StatsPayloadSample()
	t.Run("on", func(t *testing.T) {
		cfg := newTestReceiverConfig()
		rcv := newTestReceiverFromConfig(cfg)
		mockProcessor := new(mockStatsProcessor)
		rcv.statsProcessor = mockProcessor
		mux := rcv.buildMux()
		server := httptest.NewServer(mux)

		var buf bytes.Buffer
		if err := msgp.Encode(&buf, p); err != nil {
			t.Fatal(err)
		}
		req, _ := http.NewRequest("POST", server.URL+"/v0.6/stats", &buf)
		req.Header.Set("Content-Type", "application/msgpack")
		req.Header.Set(header.Lang, "lang1")
		req.Header.Set(header.TracerVersion, "0.1.0")
		req.Header.Set(header.ContainerID, "abcdef123789456")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != 200 {
			slurp, _ := io.ReadAll(resp.Body)
			t.Fatal(string(slurp), resp.StatusCode)
		}

		resp.Body.Close()
		gotp, gotlang, gotTracerVersion, containerID := mockProcessor.Got()
		assert.True(t, proto.Equal(gotp, p), "payload did not match")
		assert.Equal(t, "lang1", gotlang, "lang did not match")
		assert.Equal(t, "0.1.0", gotTracerVersion, "tracerVersion did not match")
		assert.Equal(t, "abcdef123789456", containerID, "containerID did not match")

		_, ok := rcv.Stats.Stats[info.Tags{Lang: "lang1", EndpointVersion: "v0.6", Service: "service", TracerVersion: "0.1.0"}]
		assert.True(t, ok)
	})
	t.Run("timeout", func(t *testing.T) {
		cfg := newTestReceiverConfig()
		cfg.ReceiverTimeoutDuration = 50 * time.Millisecond
		rcv := newTestReceiverFromConfig(cfg)
		mockProcessor := &mockStatsProcessor{processingLantency: 500 * time.Millisecond}
		rcv.statsProcessor = mockProcessor
		mux := rcv.buildMux()
		server := httptest.NewServer(mux)

		var buf bytes.Buffer
		if err := msgp.Encode(&buf, p); err != nil {
			t.Fatal(err)
		}
		req, _ := http.NewRequest("POST", server.URL+"/v0.6/stats", &buf)
		req.Header.Set("Content-Type", "application/msgpack")
		req.Header.Set(header.Lang, "lang1")
		req.Header.Set(header.TracerVersion, "0.1.0")
		req.Header.Set(header.ContainerID, "abcdef123789456")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()

		assert.Equal(t, http.StatusRequestTimeout, resp.StatusCode)
	})
}

func TestHandleStatsDecodeBounds(t *testing.T) {
	t.Run("string length beyond body", func(t *testing.T) {
		rcv := newTestReceiverFromConfig(newTestReceiverConfig())
		mockProcessor := new(mockStatsProcessor)
		rcv.statsProcessor = mockProcessor

		const declared = 256 << 20
		payload := msgp.AppendMapHeader(nil, 1)
		payload = msgp.AppendString(payload, "Hostname")
		payload = append(payload, 0xdb) // str32
		payload = binary.BigEndian.AppendUint32(payload, declared)
		payload = append(payload, "host"...)

		var before, after runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&before)
		rec := httptest.NewRecorder()
		rcv.handleStats(rec, httptest.NewRequest(http.MethodPost, "/v0.6/stats", bytes.NewReader(payload)))
		runtime.ReadMemStats(&after)

		assert.Equal(t, http.StatusBadRequest, rec.Code)
		gotp, _, _, _ := mockProcessor.Got()
		assert.Nil(t, gotp)
		assert.Less(t, after.TotalAlloc-before.TotalAlloc, uint64(declared/8))
	})
	t.Run("body over limit with unknown length", func(t *testing.T) {
		cfg := newTestReceiverConfig()
		cfg.MaxRequestBytes = 16
		rcv := newTestReceiverFromConfig(cfg)
		mockProcessor := new(mockStatsProcessor)
		rcv.statsProcessor = mockProcessor

		payload, err := testutil.StatsPayloadSample().MarshalMsg(nil)
		require.NoError(t, err)
		require.Greater(t, int64(len(payload)), cfg.MaxRequestBytes)

		req := httptest.NewRequest(http.MethodPost, "/v0.6/stats", bytes.NewReader(payload))
		req.ContentLength = -1
		rec := httptest.NewRecorder()
		rcv.handleStats(rec, req)

		assert.Equal(t, http.StatusRequestEntityTooLarge, rec.Code)
		gotp, _, _, _ := mockProcessor.Got()
		assert.Nil(t, gotp)
	})
	t.Run("content length over limit", func(t *testing.T) {
		payload, err := testutil.StatsPayloadSample().MarshalMsg(nil)
		require.NoError(t, err)
		cfg := newTestReceiverConfig()
		cfg.MaxRequestBytes = int64(len(payload))
		rcv := newTestReceiverFromConfig(cfg)
		mockProcessor := new(mockStatsProcessor)
		rcv.statsProcessor = mockProcessor

		body := bytes.NewReader(payload)
		req := httptest.NewRequest(http.MethodPost, "/v0.6/stats", body)
		req.ContentLength = cfg.MaxRequestBytes + 1
		rec := httptest.NewRecorder()
		rcv.handleStats(rec, req)

		assert.Equal(t, http.StatusRequestEntityTooLarge, rec.Code)
		assert.Equal(t, len(payload), body.Len(), "body should not be read")
		gotp, _, _, _ := mockProcessor.Got()
		assert.Nil(t, gotp)
	})
	t.Run("body at limit", func(t *testing.T) {
		p := testutil.StatsPayloadSample()
		payload, err := p.MarshalMsg(nil)
		require.NoError(t, err)
		cfg := newTestReceiverConfig()
		cfg.MaxRequestBytes = int64(len(payload))
		rcv := newTestReceiverFromConfig(cfg)
		mockProcessor := new(mockStatsProcessor)
		rcv.statsProcessor = mockProcessor

		rec := httptest.NewRecorder()
		rcv.handleStats(rec, httptest.NewRequest(http.MethodPost, "/v0.6/stats", bytes.NewReader(payload)))

		assert.Equal(t, http.StatusOK, rec.Code)
		gotp, _, _, _ := mockProcessor.Got()
		assert.True(t, proto.Equal(p, gotp), "payload did not match")
	})
}

func TestStatsKeepaliveIdleTimeout(t *testing.T) {
	// When IdleTimeout is unset, Go falls back to ReadTimeout for keepalive connections.
	// Tracers reuse connections across their ~10s stats flush interval, so IdleTimeout
	// must be set independently to avoid "connection reset by peer" errors.
	runTest := func(t *testing.T, idleTimeout time.Duration) (firstErr, secondErr error) {
		cfg := newTestReceiverConfigNoPort()
		cfg.ReceiverTimeoutDuration = 50 * time.Millisecond
		cfg.ReceiverIdleTimeout = idleTimeout
		readTimeout := cfg.ReceiverTimeoutDuration

		rcv := startTestReceiver(t, cfg)
		defer rcv.Stop()

		addr := rcv.Addr().String()
		require.Eventually(t, func() bool {
			c, err := net.DialTimeout("tcp", addr, 100*time.Millisecond)
			if err != nil {
				return false
			}
			c.Close()
			return true
		}, 2*time.Second, 10*time.Millisecond)

		p := testutil.StatsPayloadSample()
		var buf bytes.Buffer
		require.NoError(t, msgp.Encode(&buf, p))
		payload := buf.Bytes()

		// doRequest bypasses http.Client's reconnect logic.
		doRequest := func(conn net.Conn) error {
			req, err := http.NewRequest(http.MethodPost, "http://"+addr+"/v0.6/stats", bytes.NewReader(payload))
			if err != nil {
				return err
			}
			req.Header.Set("Content-Type", "application/msgpack")
			if err := req.Write(conn); err != nil {
				return err
			}
			resp, err := http.ReadResponse(bufio.NewReader(conn), req)
			if err != nil {
				return err
			}
			io.Copy(io.Discard, resp.Body) //nolint:errcheck
			resp.Body.Close()
			return nil
		}

		conn, err := net.Dial("tcp", addr)
		require.NoError(t, err)
		defer conn.Close()

		firstErr = doRequest(conn)
		time.Sleep(2 * readTimeout) // sleep past ReadTimeout
		secondErr = doRequest(conn)
		return firstErr, secondErr
	}

	t.Run("without idle timeout", func(t *testing.T) {
		// With no IdleTimeout, Go falls back to ReadTimeout (50ms). The second request on the
		// same connection after 2×ReadTimeout must fail with a connection reset.
		firstErr, secondErr := runTest(t, 0)
		require.NoError(t, firstErr)
		require.Error(t, secondErr, "expected connection reset when IdleTimeout falls back to ReadTimeout")
	})

	t.Run("with idle timeout", func(t *testing.T) {
		// With IdleTimeout > ReadTimeout, the connection stays alive and both requests succeed.
		firstErr, secondErr := runTest(t, 500*time.Millisecond)
		require.NoError(t, firstErr)
		require.NoError(t, secondErr, "keepalive connection must survive past ReadTimeout")
	})
}

func TestClientComputedStatsHeader(t *testing.T) {
	conf := newTestReceiverConfig()
	rcv := newTestReceiverFromConfig(conf)
	mux := rcv.buildMux()
	server := httptest.NewServer(mux)

	// run runs the test with ClientComputedStats turned on.
	run := func(on bool) func(t *testing.T) {
		return func(t *testing.T) {
			bts, err := testutil.GetTestTraces(10, 10, true).MarshalMsg(nil)
			assert.Nil(t, err)

			req, _ := http.NewRequest("POST", server.URL+"/v0.4/traces", bytes.NewReader(bts))
			req.Header.Set("Content-Type", "application/msgpack")
			req.Header.Set(header.Lang, "lang1")
			if on {
				req.Header.Set(header.ComputedStats, "yes")
			} else {
				req.Header.Set(header.ComputedStats, "false")
			}
			var wg sync.WaitGroup
			wg.Go(func() {
				resp, err := http.DefaultClient.Do(req)
				if err != nil {
					t.Error(err)
					return
				}
				resp.Body.Close()
				if resp.StatusCode != 200 {
					t.Error(resp.StatusCode)
					return
				}
			})
			timeout := time.After(time.Second)
			for {
				select {
				case p := <-rcv.outV1:
					assert.Equal(t, p.ClientComputedStats, on)
					wg.Wait()
					return
				case <-timeout:
					t.Fatal("no output")
				}
			}
		}
	}

	t.Run("on", run(true))
	t.Run("off", run(false))
}

func TestHandleTracesV1(t *testing.T) {
	// prepare the receiver
	conf := newTestReceiverConfig()
	receiver := newTestReceiverFromConfig(conf)

	// response recorder
	handler := receiver.handleWithVersion(V10, receiver.handleTraces)

	strings := idx.NewStringTable()
	tp := idx.InternalTracerPayload{
		Strings: strings,
	}
	tp.SetLanguageName("python")
	bts, err := tp.MarshalMsg(nil)
	assert.NoError(t, err)

	rr := httptest.NewRecorder()
	req, _ := http.NewRequest("POST", "/v1.0/traces", bytes.NewReader(bts))
	req.Header.Set("Content-Type", "application/msgpack")

	handler.ServeHTTP(rr, req)

	result := rr.Result()
	defer result.Body.Close()
	assert.Equal(t, http.StatusOK, result.StatusCode)
	select {
	case p := <-receiver.outV1:
		assert.Equal(t, "python", p.TracerPayload.LanguageName())
	default:
		t.Fatal("no trace sent for processing")
	}
}

func TestHandleTraces(t *testing.T) {
	// prepare the msgpack payload
	bts, err := testutil.GetTestTraces(10, 10, true).MarshalMsg(nil)
	assert.Nil(t, err)

	// prepare the receiver
	conf := newTestReceiverConfig()
	receiver := newTestReceiverFromConfig(conf)

	// response recorder
	handler := receiver.handleWithVersion(v04, receiver.handleTraces)

	for n := range 10 {
		// consume the traces channel without doing anything
		select {
		case <-receiver.outV1:
		default:
		}

		// forge the request
		rr := httptest.NewRecorder()
		req, _ := http.NewRequest("POST", "/v0.4/traces", bytes.NewReader(bts))
		req.Header.Set("Content-Type", "application/msgpack")

		// Add meta data to simulate data coming from multiple applications
		req.Header.Set("Datadog-Meta-Lang", langs[n%len(langs)])

		handler.ServeHTTP(rr, req)
	}

	rs := receiver.Stats
	assert.Equal(t, 5, len(rs.Stats)) // We have a tagStats struct for each application

	// We test stats for each app
	for _, lang := range langs {
		ts, ok := rs.Stats[info.Tags{Lang: lang, EndpointVersion: "v0.4", Service: "fennel_IS amazing!"}]
		assert.True(t, ok)
		assert.Equal(t, int64(20), ts.TracesReceived.Load())
		assert.Equal(t, int64(83022), ts.TracesBytes.Load())
	}
	// make sure we have all our languages registered
	assert.Equal(t, "C#|go|java|python|ruby", receiver.Languages())

	t.Run("overwhelmed", func(t *testing.T) {
		// prepare the msgpack payload
		bts, err := testutil.GetTestTraces(10, 10, true).MarshalMsg(nil)
		assert.Nil(t, err)

		// prepare the receiver
		conf := newTestReceiverConfig()
		conf.DecoderTimeout = 1
		conf.Decoders = 1
		dynConf := sampler.NewDynamicConfig()

		rawTraceChan := make(chan *Payload)
		rawTraceChanV1 := make(chan *PayloadV1)
		receiver := NewHTTPReceiver(conf, dynConf, rawTraceChan, rawTraceChanV1, noopStatsProcessor{}, telemetry.NewNoopCollector(), &statsd.NoOpClient{}, &timing.NoopReporter{})
		receiver.recvsem = make(chan struct{}) // overwrite recvsem to ALWAYS block and ensure we look overwhelmed
		// response recorder
		handler := receiver.handleWithVersion(v04, receiver.handleTraces)
		rr := httptest.NewRecorder()
		req, _ := http.NewRequest("POST", "/v0.4/traces", bytes.NewReader(bts))
		req.Header.Set("Content-Type", "application/msgpack")
		req.Header.Set("Datadog-Send-Real-Http-Status", "true")
		handler.ServeHTTP(rr, req)
		result := rr.Result()
		defer result.Body.Close()
		assert.Equal(t, http.StatusTooManyRequests, result.StatusCode)
		assert.Equal(t, "application/json", result.Header.Get("Content-Type"))
	})

	t.Run("context_timeout", func(t *testing.T) {
		// prepare the msgpack payload
		bts, err := testutil.GetTestTraces(10, 10, true).MarshalMsg(nil)
		assert.Nil(t, err)

		// prepare the receiver
		conf := newTestReceiverConfig()
		conf.Decoders = 1
		dynConf := sampler.NewDynamicConfig()

		rawTraceChan := make(chan *Payload)
		receiver := NewHTTPReceiver(conf, dynConf, rawTraceChan, nil, noopStatsProcessor{}, telemetry.NewNoopCollector(), &statsd.NoOpClient{}, &timing.NoopReporter{})

		// Block the recvsem to ensure the handler waits for the semaphore
		receiver.recvsem = make(chan struct{})

		// response recorder
		handler := receiver.handleWithVersion(v04, receiver.handleTraces)
		rr := httptest.NewRecorder()

		// Create a request with a context that times out immediately
		req, _ := http.NewRequest("POST", "/v0.4/traces", bytes.NewReader(bts))
		req.Header.Set("Content-Type", "application/msgpack")
		req.Header.Set("Datadog-Send-Real-Http-Status", "true")
		req.Header.Set(header.Lang, "go")

		// Create a context with a very short timeout to trigger the context cancellation
		ctx, cancel := context.WithTimeout(context.Background(), 1*time.Nanosecond)
		defer cancel()
		req = req.WithContext(ctx)

		// Wait a bit to ensure the context is cancelled before the handler processes it
		time.Sleep(10 * time.Millisecond)

		// Get initial PayloadTimeout count
		ts := receiver.tagStats(v04, req, "")
		initialTimeout := ts.PayloadTimeout.Load()

		handler.ServeHTTP(rr, req)
		result := rr.Result()
		defer result.Body.Close()

		// Verify that we got a 429 status code
		assert.Equal(t, http.StatusTooManyRequests, result.StatusCode)

		// Verify that PayloadTimeout was incremented
		finalTimeout := ts.PayloadTimeout.Load()
		assert.Equal(t, initialTimeout+1, finalTimeout, "PayloadTimeout should be incremented when request context is cancelled")
	})

	t.Run("context_timeout_v10", func(t *testing.T) {
		// Test the same scenario for V10 endpoint
		strings := idx.NewStringTable()
		tp := idx.InternalTracerPayload{
			Strings: strings,
		}
		tp.SetLanguageName("python")
		bts, err := tp.MarshalMsg(nil)
		assert.Nil(t, err)

		conf := newTestReceiverConfig()
		conf.Decoders = 1
		dynConf := sampler.NewDynamicConfig()

		rawTraceChan := make(chan *Payload)
		rawTraceChanV1 := make(chan *PayloadV1)
		receiver := NewHTTPReceiver(conf, dynConf, rawTraceChan, rawTraceChanV1, noopStatsProcessor{}, telemetry.NewNoopCollector(), &statsd.NoOpClient{}, &timing.NoopReporter{})

		// Block the recvsem
		receiver.recvsem = make(chan struct{})

		handler := receiver.handleWithVersion(V10, receiver.handleTraces)
		rr := httptest.NewRecorder()

		req, _ := http.NewRequest("POST", "/v1.0/traces", bytes.NewReader(bts))
		req.Header.Set("Content-Type", "application/msgpack")
		req.Header.Set(header.TraceCount, "1")
		req.Header.Set(header.Lang, "python")

		// Create a context with a very short timeout
		ctx, cancel := context.WithTimeout(context.Background(), 1*time.Nanosecond)
		defer cancel()
		req = req.WithContext(ctx)

		time.Sleep(10 * time.Millisecond)

		ts := receiver.tagStats(V10, req, "")
		initialTimeout := ts.PayloadTimeout.Load()

		handler.ServeHTTP(rr, req)
		result := rr.Result()
		defer result.Body.Close()

		assert.Equal(t, http.StatusTooManyRequests, result.StatusCode)

		finalTimeout := ts.PayloadTimeout.Load()
		assert.Equal(t, initialTimeout+1, finalTimeout, "PayloadTimeout should be incremented for V10 endpoint")
	})
}

func TestHandleTracesWithoutConvertFeature(t *testing.T) {
	// Test that the old code path (with disable-convert-traces feature) still works
	// prepare the msgpack payload
	bts, err := testutil.GetTestTraces(10, 10, true).MarshalMsg(nil)
	assert.Nil(t, err)

	// prepare the receiver WITH the disable-convert-traces feature
	conf := newTestReceiverConfigWithFeatures("disable-convert-traces")
	receiver := newTestReceiverFromConfig(conf)

	// response recorder
	handler := receiver.handleWithVersion(v04, receiver.handleTraces)

	// forge the request
	rr := httptest.NewRecorder()
	req, _ := http.NewRequest("POST", "/v0.4/traces", bytes.NewReader(bts))
	req.Header.Set("Content-Type", "application/msgpack")
	req.Header.Set("Datadog-Meta-Lang", "python")

	handler.ServeHTTP(rr, req)

	// Should receive from the old 'out' channel, not 'outV1'
	select {
	case p := <-receiver.out:
		assert.NotNil(t, p)
		assert.NotNil(t, p.TracerPayload)
		assert.Equal(t, 10, len(p.TracerPayload.Chunks))
	case <-receiver.outV1:
		t.Fatal("received from outV1 but expected out channel")
	case <-time.After(time.Second):
		t.Fatal("no data received")
	}
}

func TestClientComputedTopLevel(t *testing.T) {
	conf := newTestReceiverConfig()
	rcv := newTestReceiverFromConfig(conf)
	mux := rcv.buildMux()
	server := httptest.NewServer(mux)

	// run runs the test with ClientComputedStats turned on.
	run := func(on bool) func(t *testing.T) {
		return func(t *testing.T) {
			bts, err := testutil.GetTestTraces(10, 10, true).MarshalMsg(nil)
			assert.Nil(t, err)

			req, _ := http.NewRequest("POST", server.URL+"/v0.4/traces", bytes.NewReader(bts))
			req.Header.Set("Content-Type", "application/msgpack")
			req.Header.Set(header.Lang, "lang1")
			if on {
				req.Header.Set(header.ComputedTopLevel, "yes")
			}
			var wg sync.WaitGroup
			wg.Go(func() {
				resp, err := http.DefaultClient.Do(req)
				if err != nil {
					t.Error(err)
					return
				}
				resp.Body.Close()
				if resp.StatusCode != 200 {
					t.Error(resp.StatusCode)
					return
				}
			})
			timeout := time.After(time.Second)
			for {
				select {
				case p := <-rcv.outV1:
					assert.Equal(t, p.ClientComputedTopLevel, on)
					wg.Wait()
					return
				case <-timeout:
					t.Fatal("no output")
				}
			}
		}
	}

	t.Run("on", run(true))
	t.Run("off", run(false))
}

func TestClientDropP0s(t *testing.T) {
	conf := newTestReceiverConfig()
	rcv := newTestReceiverFromConfig(conf)
	mux := rcv.buildMux()
	server := httptest.NewServer(mux)

	bts, err := testutil.GetTestTraces(10, 10, true).MarshalMsg(nil)
	assert.Nil(t, err)

	req, _ := http.NewRequest("POST", server.URL+"/v0.4/traces", bytes.NewReader(bts))
	req.Header.Set("Content-Type", "application/msgpack")
	req.Header.Set(header.Lang, "lang1")
	req.Header.Set(header.DroppedP0Traces, "153")
	req.Header.Set(header.DroppedP0Spans, "2331")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatal(resp.StatusCode)
	}
	p := <-rcv.outV1
	assert.Equal(t, p.ClientDroppedP0s, int64(153))
}

func BenchmarkHandleTracesFromOneApp(b *testing.B) {
	assert := assert.New(b)
	// prepare the payload
	// msgpack payload
	bts, err := testutil.GetTestTraces(1, 1, true).MarshalMsg(nil)
	assert.Nil(err)

	// prepare the receiver
	conf := newTestReceiverConfig()
	receiver := newTestReceiverFromConfig(conf)

	// response recorder
	handler := receiver.handleWithVersion(v04, receiver.handleTraces)

	// benchmark
	b.ResetTimer()
	b.ReportAllocs()
	for n := 0; n < b.N; n++ {
		b.StopTimer()
		// consume the traces channel without doing anything
		select {
		case <-receiver.outV1:
		default:
		}

		// forge the request
		rr := httptest.NewRecorder()
		req, _ := http.NewRequest("POST", "/v0.4/traces", bytes.NewReader(bts))
		req.Header.Set("Content-Type", "application/msgpack")

		// Add meta data to simulate data coming from multiple applications
		for _, v := range headerFields {
			req.Header.Set(v, langs[n%len(langs)])
		}

		// trace only this execution
		b.StartTimer()
		handler.ServeHTTP(rr, req)
	}
}

func BenchmarkHandleTracesFromMultipleApps(b *testing.B) {
	assert := assert.New(b)
	// prepare the payload
	// msgpack payload
	bts, err := testutil.GetTestTraces(1, 1, true).MarshalMsg(nil)
	assert.Nil(err)

	// prepare the receiver
	conf := newTestReceiverConfig()
	receiver := newTestReceiverFromConfig(conf)

	// response recorder
	handler := receiver.handleWithVersion(v04, receiver.handleTraces)

	// benchmark
	b.ResetTimer()
	b.ReportAllocs()
	for n := 0; n < b.N; n++ {
		b.StopTimer()
		// consume the traces channel without doing anything
		select {
		case <-receiver.outV1:
		default:
		}

		// forge the request
		rr := httptest.NewRecorder()
		req, _ := http.NewRequest("POST", "/v0.4/traces", bytes.NewReader(bts))
		req.Header.Set("Content-Type", "application/msgpack")

		// Add meta data to simulate data coming from multiple applications
		for _, v := range headerFields {
			req.Header.Set(v, langs[n%len(langs)])
		}

		// trace only this execution
		b.StartTimer()
		handler.ServeHTTP(rr, req)
	}
}

func BenchmarkDecoderJSON(b *testing.B) {
	assert := assert.New(b)
	traces := testutil.GetTestTraces(150, 66, true)

	// json payload
	payload, err := json.Marshal(traces)
	assert.Nil(err)

	// benchmark
	b.ResetTimer()
	b.ReportAllocs()
	for n := 0; n < b.N; n++ {
		b.StopTimer()
		reader := bytes.NewReader(payload)

		b.StartTimer()
		var spans pb.Traces
		decoder := json.NewDecoder(reader)
		_ = decoder.Decode(&spans)
	}
}

func BenchmarkDecoderMsgpack(b *testing.B) {
	assert := assert.New(b)

	// msgpack payload
	bts, err := testutil.GetTestTraces(150, 66, true).MarshalMsg(nil)
	assert.Nil(err)
	bufferPool := &sync.Pool{
		New: func() interface{} {
			return new(bytes.Buffer)
		},
	}

	// benchmark
	b.ResetTimer()
	b.ReportAllocs()
	for n := 0; n < b.N; n++ {
		var traces pb.Traces
		buffer := bufferPool.Get().(*bytes.Buffer)
		buffer.Reset()
		_, _ = io.Copy(buffer, bytes.NewReader(bts))
		_, _ = traces.UnmarshalMsg(buffer.Bytes())
		bufferPool.Put(buffer)
	}
}

// buildV05Payload builds a msgpack-encoded v0.5 ("dictionary") trace payload with
// nTraces chunks of nSpansPerChunk spans each, referencing a shared string dictionary.
// The wire layout mirrors what tracers POST to /v0.5/traces and is decoded identically
// by both the legacy (pb.Traces) and converted (idx.InternalTracerPayload) paths, so the
// same bytes can feed both BenchmarkDecodeV05Legacy and BenchmarkDecodeV05Converted.
func buildV05Payload(b *testing.B, nTraces, nSpansPerChunk int) []byte {
	b.Helper()
	// Shared string dictionary. Spans reference entries by index.
	dict := []string{
		0:  "", // index 0 is conventionally the empty string
		1:  "my-service",
		2:  "my-operation",
		3:  "my-resource",
		4:  "web",
		5:  "http.method",
		6:  "GET",
		7:  "http.status_code",
		8:  "env",
		9:  "prod",
		10: "version",
		11: "1.2.3",
		12: "component",
		13: "net/http",
		14: "_sampling_priority_v1",
	}
	traces := make([][][12]interface{}, nTraces)
	for t := range nTraces {
		rootID := uint64(t*nSpansPerChunk + 1)
		spans := make([][12]interface{}, nSpansPerChunk)
		for s := range nSpansPerChunk {
			spanID := uint64(t*nSpansPerChunk + s + 1)
			parentID := rootID
			if s == 0 {
				parentID = 0 // first span in the chunk is the local root
			}
			spans[s] = [12]interface{}{
				1,                 // service (dict ref)
				2,                 // name (dict ref)
				3,                 // resource (dict ref)
				uint64(t + 1),     // traceID
				spanID,            // spanID
				parentID,          // parentID
				int64(1234567890), // start
				int64(1000),       // duration
				0,                 // error
				map[interface{}]interface{}{ // meta (dict ref -> dict ref)
					5:  6,
					8:  9,
					10: 11,
					12: 13,
				},
				map[interface{}]float64{ // metrics (dict ref -> float64)
					7:  200,
					14: 1,
				},
				4, // type (dict ref)
			}
		}
		traces[t] = spans
	}
	payload := [2]interface{}{0: dict, 1: traces}
	bts, err := vmsgp.Marshal(&payload)
	require.NoError(b, err)
	return bts
}

// benchIDProvider is a no-op container-ID provider for the decode benchmarks.
var benchIDProvider = NewIDProvider("", func(_ origindetection.OriginInfo) (string, error) {
	return "", nil
})

// buildV04Payload builds a msgpack-encoded v0.4 trace payload (a pb.Traces blob) with
// nTraces chunks of nSpansPerChunk spans each. The per-span attribute shape (4 meta,
// 2 metrics) mirrors buildV05Payload so the converted v0.4 and v0.5 decode paths can be
// compared on equivalent input.
func buildV04Payload(b *testing.B, nTraces, nSpansPerChunk int) []byte {
	b.Helper()
	traces := make(pb.Traces, nTraces)
	for t := range nTraces {
		rootID := uint64(t*nSpansPerChunk + 1)
		trace := make(pb.Trace, nSpansPerChunk)
		for s := range nSpansPerChunk {
			spanID := uint64(t*nSpansPerChunk + s + 1)
			parentID := rootID
			if s == 0 {
				parentID = 0 // first span in the chunk is the local root
			}
			trace[s] = &pb.Span{
				Service:  "my-service",
				Name:     "my-operation",
				Resource: "my-resource",
				Type:     "web",
				TraceID:  uint64(t + 1),
				SpanID:   spanID,
				ParentID: parentID,
				Start:    1234567890,
				Duration: 1000,
				Meta: map[string]string{
					"http.method": "GET",
					"env":         "prod",
					"version":     "1.2.3",
					"component":   "net/http",
				},
				Metrics: map[string]float64{
					"http.status_code":      200,
					"_sampling_priority_v1": 1,
				},
			}
		}
		traces[t] = trace
	}
	bts, err := traces.MarshalMsg(nil)
	require.NoError(b, err)
	return bts
}

// BenchmarkDecodeV04Converted measures the convert-traces (default) v0.4 decode path:
// decode the msgpack pb.Traces payload directly into the internal idx.InternalTracerPayload
// format via UnmarshalMsgConverted.
func BenchmarkDecodeV04Converted(b *testing.B) {
	bts := buildV04Payload(b, 10, 10)
	recv := HTTPReceiver{}

	b.ResetTimer()
	b.ReportAllocs()
	b.SetBytes(int64(len(bts)))
	for n := 0; n < b.N; n++ {
		req, _ := http.NewRequest("POST", "/v0.4/traces", bytes.NewReader(bts))
		req.Header.Set("Content-Type", "application/msgpack")
		if _, err := recv.decodeConvertedTracerPayload(v04, req, benchIDProvider, "python", "3.8.1", "1.2.3"); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkDecodeV05Legacy measures the legacy (convert-traces disabled) v0.5 decode
// path: decode the dictionary payload into pb.Traces and build a pb.TracerPayload.
func BenchmarkDecodeV05Legacy(b *testing.B) {
	bts := buildV05Payload(b, 10, 10)
	recv := HTTPReceiver{}

	b.ResetTimer()
	b.ReportAllocs()
	b.SetBytes(int64(len(bts)))
	for n := 0; n < b.N; n++ {
		req, _ := http.NewRequest("POST", "/v0.5/traces", bytes.NewReader(bts))
		if _, err := recv.decodeTracerPayload(v05, req, benchIDProvider, "python", "3.8.1", "1.2.3"); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkDecodeV05Converted measures the convert-traces (default) v0.5 decode path:
// decode the dictionary payload directly into the internal idx.InternalTracerPayload
// format. Compare against BenchmarkDecodeV05Legacy to gauge the feature's impact.
func BenchmarkDecodeV05Converted(b *testing.B) {
	bts := buildV05Payload(b, 10, 10)
	recv := HTTPReceiver{}

	b.ResetTimer()
	b.ReportAllocs()
	b.SetBytes(int64(len(bts)))
	for n := 0; n < b.N; n++ {
		req, _ := http.NewRequest("POST", "/v0.5/traces", bytes.NewReader(bts))
		if _, err := recv.decodeConvertedTracerPayload(v05, req, benchIDProvider, "python", "3.8.1", "1.2.3"); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkWatchdog(b *testing.B) {
	now := time.Now()
	conf := newTestReceiverConfig()
	conf.Endpoints[0].APIKey = "apikey_2"
	r := NewHTTPReceiver(conf, nil, nil, nil, nil, telemetry.NewNoopCollector(), &statsd.NoOpClient{}, &timing.NoopReporter{})

	b.ResetTimer()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		r.watchdog(now)
	}
}

func TestReplyOKV5(t *testing.T) {
	r := startTestReceiver(t, newTestReceiverConfigNoPort())
	defer r.Stop()

	data, err := vmsgp.Marshal([2][]interface{}{{}, {}})
	assert.NoError(t, err)
	path := fmt.Sprintf("http://%s/v0.5/traces", r.Addr())
	resp, err := http.Post(path, "application/msgpack", bytes.NewReader(data))
	assert.NoError(t, err)
	slurp, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	assert.Contains(t, string(slurp), `"rate_by_service"`)
}

func TestExpvar(t *testing.T) {
	if testing.Short() {
		return
	}

	c := newTestReceiverConfig()
	c.DebugServerPort = 6789
	assert.NoError(t, info.InitInfo(c))

	// Starting a TLS httptest server to retrieve tlsCert
	ts := httptest.NewTLSServer(http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) {}))
	tlsConfig := ts.TLS.Clone()
	// Setting a client with the proper TLS configuration
	client := ts.Client()
	ts.Close()

	// Starting Debug Server
	s := NewDebugServer(c)
	s.SetTLSConfig(tlsConfig)

	// Starting the Debug server
	s.Start()
	defer s.Stop()

	resp, err := client.Get(fmt.Sprintf("https://127.0.0.1:%d/debug/vars", c.DebugServerPort))
	require.NoError(t, err)
	defer resp.Body.Close()

	t.Run("read-expvars", func(t *testing.T) {
		assert.EqualValues(t, resp.StatusCode, http.StatusOK, "failed to read expvars from local server")
	})
	t.Run("valid-response", func(t *testing.T) {
		if resp.StatusCode == http.StatusOK {
			var out map[string]interface{}
			err = json.NewDecoder(resp.Body).Decode(&out)
			assert.NoError(t, err, "/debug/vars must return valid json")
			assert.NotNil(t, out["receiver"], "expvar receiver must not be nil")
		}
	})
}

func TestWithoutIPCCert(t *testing.T) {
	c := newTestReceiverConfig()

	// Getting an available port
	a, err := net.ResolveTCPAddr("tcp", "localhost:0")
	require.NoError(t, err)

	var l *net.TCPListener
	l, err = net.ListenTCP("tcp", a)
	require.NoError(t, err)

	availablePort := l.Addr().(*net.TCPAddr).Port
	require.NoError(t, l.Close())
	require.NotZero(t, availablePort)

	c.DebugServerPort = availablePort
	info.InitInfo(c)

	// Starting Debug Server
	s := NewDebugServer(c)

	// Starting the Debug server
	s.Start()
	defer s.Stop()

	// Server should not be able to connect because it didn't start
	conn, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(c.DebugServerPort)), time.Second)
	require.Error(t, err)
	if conn != nil {
		conn.Close()
	}
}

func TestDebugServerListensOnConfiguredHost(t *testing.T) {
	for _, host := range []string{"127.0.0.1", "::1"} {
		t.Run(host, func(t *testing.T) {
			ln, err := net.Listen("tcp", net.JoinHostPort(host, "0"))
			if err != nil {
				t.Skipf("cannot listen on %s: %s", host, err)
			}
			port := ln.Addr().(*net.TCPAddr).Port
			require.NoError(t, ln.Close())

			c := newTestReceiverConfig()
			c.DebugServerHost = host
			c.DebugServerPort = port

			ts := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
			tlsConfig := ts.TLS.Clone()
			ts.Close()

			s := NewDebugServer(c)
			s.SetTLSConfig(tlsConfig)
			s.Start()
			t.Cleanup(s.Stop)

			conn, err := net.DialTimeout("tcp", net.JoinHostPort(host, strconv.Itoa(port)), time.Second)
			require.NoError(t, err)
			conn.Close()

			other := "::1"
			if host == "::1" {
				other = "127.0.0.1"
			}
			conn, err = net.DialTimeout("tcp", net.JoinHostPort(other, strconv.Itoa(port)), time.Second)
			if conn != nil {
				conn.Close()
			}
			require.Error(t, err)
		})
	}
}

func TestNormalizeHTTPHeader(t *testing.T) {
	tests := []struct {
		input    string
		expected string
	}{
		{
			input:    "Header: value\nAnother header: value",
			expected: "Header: value_Another header: value",
		},
		{
			input:    "Header: value\rAnother header: value",
			expected: "Header: value_Another header: value",
		},
		{
			input:    "Header: value\r\nAnother header: value",
			expected: "Header: value_Another header: value",
		},
		{
			input:    "SingleLineHeader: value",
			expected: "SingleLineHeader: value",
		},
		{
			input:    "\rLeading carriage return",
			expected: "_Leading carriage return",
		},
		{
			input:    "\nLeading line break",
			expected: "_Leading line break",
		},
		{
			input:    "Trailing carriage return\r",
			expected: "Trailing carriage return_",
		},
		{
			input:    "Trailing line break\n",
			expected: "Trailing line break_",
		},
		{
			input:    "Multiple\r\nline\r\nbreaks",
			expected: "Multiple_line_breaks",
		},
		{
			input:    "",
			expected: "",
		},
	}

	for _, test := range tests {
		result := normalizeHTTPHeader(test.input)
		if result != test.expected {
			t.Errorf("normalizeHTTPHeader(%q) = %q; expected %q", test.input, result, test.expected)
		}
	}
}

func TestGetProcessTags(t *testing.T) {
	tests := []struct {
		name     string
		header   http.Header
		payload  *pb.TracerPayload
		expected string
	}{
		{
			name: "process tags in payload tags",
			header: http.Header{
				header.ProcessTags: []string{"header-value"},
			},
			payload: &pb.TracerPayload{
				Tags: map[string]string{
					tagProcessTags: "payload-tag-value",
				},
			},
			expected: "payload-tag-value",
		},
		{
			name:   "process tags in first span meta",
			header: http.Header{header.ProcessTags: []string{"header-value"}},
			payload: &pb.TracerPayload{
				Chunks: []*pb.TraceChunk{
					{
						Spans: []*pb.Span{
							{
								Meta: map[string]string{
									tagProcessTags: "span-meta-value",
								},
							},
						},
					},
				},
			},
			expected: "span-meta-value",
		},
		{
			name: "process tags in header only",
			header: http.Header{
				header.ProcessTags: []string{"header-value"},
			},
			payload:  &pb.TracerPayload{},
			expected: "header-value",
		},
		{
			name:     "no tags anywhere",
			header:   http.Header{},
			payload:  &pb.TracerPayload{},
			expected: "",
		},
		{
			name:   "chunks but no spans",
			header: http.Header{header.ProcessTags: []string{"header-value"}},
			payload: &pb.TracerPayload{
				Chunks: []*pb.TraceChunk{
					{},
				},
			},
			expected: "header-value",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			result := getProcessTags(tc.header, tc.payload)
			if result != tc.expected {
				t.Errorf("expected %q, got %q", tc.expected, result)
			}
		})
	}
}

func TestGetSDKOtlpExport(t *testing.T) {
	tests := []struct {
		name     string
		payload  *pb.TracerPayload
		expected string
	}{
		{
			name: "payload tags win over span meta",
			payload: &pb.TracerPayload{
				Tags: map[string]string{
					tagSDKOtlpExport: "false",
				},
				Chunks: []*pb.TraceChunk{
					{
						Spans: []*pb.Span{
							{Meta: map[string]string{tagSDKOtlpExport: "span-meta-value"}},
						},
					},
				},
			},
			expected: "false",
		},
		{
			name: "first span meta when payload tags absent",
			payload: &pb.TracerPayload{
				Chunks: []*pb.TraceChunk{
					{
						Spans: []*pb.Span{
							{Meta: map[string]string{tagSDKOtlpExport: "false"}},
							{Meta: map[string]string{tagSDKOtlpExport: "ignored"}},
						},
					},
				},
			},
			expected: "false",
		},
		{
			name: "first span of the first non-empty chunk is used",
			payload: &pb.TracerPayload{
				Chunks: []*pb.TraceChunk{
					{}, // empty chunk, must be skipped
					{
						Spans: []*pb.Span{
							{Meta: map[string]string{tagSDKOtlpExport: "false"}},
						},
					},
					{
						Spans: []*pb.Span{
							{Meta: map[string]string{tagSDKOtlpExport: "ignored"}},
						},
					},
				},
			},
			expected: "false",
		},
		{
			name:     "absent everywhere",
			payload:  &pb.TracerPayload{},
			expected: "",
		},
		{
			name: "chunks but no spans",
			payload: &pb.TracerPayload{
				Chunks: []*pb.TraceChunk{{}},
			},
			expected: "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.expected, getSDKOtlpExport(tc.payload))
		})
	}
}

func TestGetSDKOtlpExportV1(t *testing.T) {
	newPayload := func(payloadVal string, chunkSpanVals ...[]string) *idx.InternalTracerPayload {
		tp := &idx.InternalTracerPayload{Strings: idx.NewStringTable()}
		if payloadVal != "" {
			tp.SetStringAttribute(tagSDKOtlpExport, payloadVal)
		}
		for _, spanVals := range chunkSpanVals {
			chunk := &idx.InternalTraceChunk{Strings: tp.Strings}
			for _, v := range spanVals {
				span := idx.NewInternalSpan(tp.Strings, &idx.Span{})
				if v != "" {
					span.SetStringAttribute(tagSDKOtlpExport, v)
				}
				chunk.Spans = append(chunk.Spans, span)
			}
			tp.Chunks = append(tp.Chunks, chunk)
		}
		return tp
	}

	tests := []struct {
		name     string
		payload  *idx.InternalTracerPayload
		expected string
	}{
		{
			name:     "payload attributes win over span attributes",
			payload:  newPayload("false", []string{"span-attr-value"}),
			expected: "false",
		},
		{
			name:     "first span attributes when payload attributes absent",
			payload:  newPayload("", []string{"false", "ignored"}),
			expected: "false",
		},
		{
			name:     "first span of the first non-empty chunk is used",
			payload:  newPayload("", []string{}, []string{"false"}, []string{"ignored"}),
			expected: "false",
		},
		{
			name:     "absent everywhere",
			payload:  newPayload("", []string{""}),
			expected: "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.expected, getSDKOtlpExportV1(tc.payload))
		})
	}
}

// TestSDKOtlpExportHoistedToPayloadTags exercises the write site: the value must
// land in TracerPayload.Tags, and must be entirely absent (not an empty string)
// when no carrier provided it.
func TestSDKOtlpExportHoistedToPayloadTags(t *testing.T) {
	send := func(t *testing.T, tp *pb.TracerPayload) *pb.TracerPayload {
		t.Helper()
		conf := newTestReceiverConfigWithFeatures("disable-convert-traces")
		r := newTestReceiverFromConfig(conf)
		server := httptest.NewServer(r.handleWithVersion(V07, r.handleTraces))
		defer server.Close()

		wire, err := tp.MarshalMsg(nil)
		require.NoError(t, err)
		req, err := http.NewRequest("POST", server.URL, bytes.NewReader(wire))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/msgpack")

		resp, err := (&http.Client{}).Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		require.Equal(t, http.StatusOK, resp.StatusCode)

		select {
		case p := <-r.out:
			// The value must not leak onto the stats path.
			assert.Empty(t, p.ProcessTags)
			return p.TracerPayload
		case <-time.After(5 * time.Second):
			t.Fatal("no data received on r.out")
			return nil
		}
	}

	t.Run("hoisted from first span of first non-empty chunk", func(t *testing.T) {
		out := send(t, &pb.TracerPayload{Chunks: []*pb.TraceChunk{
			{},
			{Spans: []*pb.Span{
				{Service: "svc", TraceID: 1, SpanID: 2, Meta: map[string]string{tagSDKOtlpExport: "false"}},
			}},
		}})
		assert.Equal(t, "false", out.Tags[tagSDKOtlpExport])
	})

	t.Run("absent everywhere writes no key", func(t *testing.T) {
		out := send(t, &pb.TracerPayload{Chunks: []*pb.TraceChunk{
			{Spans: []*pb.Span{{Service: "svc", TraceID: 1, SpanID: 2}}},
		}})
		_, ok := out.Tags[tagSDKOtlpExport]
		assert.False(t, ok, "expected no %q key in TracerPayload.Tags, got %#v", tagSDKOtlpExport, out.Tags)
	})
}

// TestSDKOtlpExportHoistedToPayloadAttributesV1 is the idx/v1 equivalent of
// TestSDKOtlpExportHoistedToPayloadTags.
func TestSDKOtlpExportHoistedToPayloadAttributesV1(t *testing.T) {
	send := func(t *testing.T, tp *idx.InternalTracerPayload) *idx.InternalTracerPayload {
		t.Helper()
		r := newTestReceiverFromConfig(newTestReceiverConfig())
		handler := r.handleWithVersion(V10, r.handleTraces)

		bts, err := tp.MarshalMsg(nil)
		require.NoError(t, err)

		rr := httptest.NewRecorder()
		req, err := http.NewRequest("POST", "/v1.0/traces", bytes.NewReader(bts))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/msgpack")
		handler.ServeHTTP(rr, req)

		result := rr.Result()
		defer result.Body.Close()
		require.Equal(t, http.StatusOK, result.StatusCode)

		select {
		case p := <-r.outV1:
			assert.Empty(t, p.ProcessTags)
			return p.TracerPayload
		default:
			t.Fatal("no trace sent for processing")
			return nil
		}
	}

	t.Run("hoisted from first span", func(t *testing.T) {
		tp := &idx.InternalTracerPayload{Strings: idx.NewStringTable()}
		chunk := &idx.InternalTraceChunk{Strings: tp.Strings}
		span := idx.NewInternalSpan(tp.Strings, &idx.Span{})
		span.SetStringAttribute(tagSDKOtlpExport, "false")
		chunk.Spans = append(chunk.Spans, span)
		tp.Chunks = append(tp.Chunks, chunk)

		out := send(t, tp)
		v, ok := out.GetAttributeAsString(tagSDKOtlpExport)
		assert.True(t, ok)
		assert.Equal(t, "false", v)
	})

	t.Run("absent everywhere writes no attribute", func(t *testing.T) {
		tp := &idx.InternalTracerPayload{Strings: idx.NewStringTable()}
		chunk := &idx.InternalTraceChunk{Strings: tp.Strings}
		chunk.Spans = append(chunk.Spans, idx.NewInternalSpan(tp.Strings, &idx.Span{}))
		tp.Chunks = append(tp.Chunks, chunk)

		out := send(t, tp)
		_, ok := out.GetAttributeAsString(tagSDKOtlpExport)
		assert.False(t, ok, "expected no %q attribute on the tracer payload", tagSDKOtlpExport)
	})
}

func TestUpdateAPIKey(t *testing.T) {
	assert := assert.New(t)

	var counter int // keeps track of every time the buildHandler function has been called
	buildHandler := func(*HTTPReceiver) http.Handler {
		counter++
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			fmt.Fprintf(w, "%d", counter)
		})
	}

	testEndpoint := Endpoint{
		Pattern: "/test",
		Handler: buildHandler,
	}
	AttachEndpoint(testEndpoint)

	receiver := startTestReceiver(t, newTestReceiverConfigNoPort())
	defer receiver.Stop()

	assert.Equal(1, counter)

	url := fmt.Sprintf("http://%s/test", receiver.Addr())

	for i := 1; i <= 10; i++ {
		receiver.UpdateAPIKey() // force handler rebuild

		req, err := http.NewRequest("GET", url, nil)
		assert.NoError(err)

		resp, err := http.DefaultClient.Do(req)
		assert.NoError(err)
		defer resp.Body.Close()

		assert.Equal(200, resp.StatusCode)

		body, err := io.ReadAll(resp.Body)
		assert.NoError(err)

		number, err := strconv.Atoi(string(body))
		assert.NoError(err)

		assert.Equal(counter, number)
	}
}

func msgpTraces(t *testing.T, traces pb.Traces) []byte {
	bts, err := traces.MarshalMsg(nil)
	if err != nil {
		t.Fatal(err)
	}
	return bts
}

// headerContainerIDProvider returns the container ID that the request header
// gives, like the real provider does for tracers that send it.
type headerContainerIDProvider struct{}

func (headerContainerIDProvider) GetContainerID(_ context.Context, h http.Header) string {
	return h.Get(header.ContainerID)
}

func TestDecodeErrorLogNamesClient(t *testing.T) {
	var output bytes.Buffer
	oldLogger := log.SetLogger(log.NewBufferLogger(&output))
	t.Cleanup(func() { log.SetLogger(oldLogger) })

	// The request sets the lang and tracer version headers, and the container
	// has more tags. The log line has neither: the lang and tracer version are
	// already tags on the receiver metrics, and the other tags do not name the app.
	for name, features := range map[string][]string{
		"v1":     nil,
		"legacy": {"disable-convert-traces"},
	} {
		t.Run(name, func(t *testing.T) {
			output.Reset()
			conf := newTestReceiverConfigWithFeatures(features...)
			conf.MaxRequestBytes = 2
			conf.ContainerTags = func(cid string) ([]string, error) {
				require.Equal(t, "abc123", cid)
				return []string{"service:checkout", "kube_namespace:shop", "kube_deployment:checkout", "pod_name:checkout-7d9f-x2", "container_name:app", "short_image:checkout", "image_id:sha256:deadbeef", "kube_ownerref_kind:replicaset"}, nil
			}
			r := newTestReceiverFromConfig(conf)
			r.containerIDProvider = headerContainerIDProvider{}

			req := httptest.NewRequest(http.MethodPost, "/v0.4/traces", strings.NewReader(" []"))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set(header.ContainerID, "abc123")
			req.Header.Set(header.Lang, "go")
			req.Header.Set(header.TracerVersion, "v1.2.3")
			req.RemoteAddr = "10.1.2.3:41234"
			rec := httptest.NewRecorder()
			r.handleWithVersion(v04, r.handleTraces).ServeHTTP(rec, req)
			require.Equal(t, http.StatusRequestEntityTooLarge, rec.Code)

			_, line, found := strings.Cut(output.String(), "[ERROR] ")
			require.True(t, found, "no error logged: %s", output.String())
			assert.Equal(t, `Cannot decode v0.4 traces payload (content_length:3, remote_addr:"10.1.2.3:41234", container_id:"abc123", service:"checkout", kube_namespace:"shop", kube_deployment:"checkout", pod_name:"checkout-7d9f-x2", container_name:"app", short_image:"checkout"): read limit reached`, line)
		})
	}
}

func TestDecodeErrorClientQuotesTagValues(t *testing.T) {
	conf := newTestReceiverConfig()
	conf.ContainerTags = func(string) ([]string, error) {
		return []string{"service:fake\n2026-01-01 00:00:00 UTC | TRACE | ERROR | forged line"}, nil
	}
	r := newTestReceiverFromConfig(conf)
	r.containerIDProvider = headerContainerIDProvider{}
	req := httptest.NewRequest(http.MethodPost, "/v0.4/traces", nil)
	req.Header.Set(header.ContainerID, "abc123")
	got := r.decodeErrorClient(req)
	assert.NotContains(t, got, "\n")
	assert.Contains(t, got, `service:"fake\n2026-01-01 00:00:00 UTC | TRACE | ERROR | forged line"`)
}

func TestDecodeErrorLogWithoutContainer(t *testing.T) {
	conf := newTestReceiverConfig()
	conf.ContainerTags = func(string) ([]string, error) {
		t.Fatal("container tags must not be looked up without a container ID")
		return nil, nil
	}
	r := newTestReceiverFromConfig(conf)
	r.containerIDProvider = headerContainerIDProvider{}
	req := httptest.NewRequest(http.MethodPost, "/v0.4/traces", nil)
	req.ContentLength = 42
	req.RemoteAddr = "@"
	assert.Equal(t, `content_length:42, remote_addr:"@", container_id:""`, r.decodeErrorClient(req))
}
