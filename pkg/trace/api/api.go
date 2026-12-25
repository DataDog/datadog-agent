// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package api implements the HTTP server that receives payloads from clients.
package api

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	stdlog "log"
	"math"
	"mime"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/DataDog/datadog-go/v5/statsd"
	"github.com/tinylib/msgp/msgp"
	"go.uber.org/atomic"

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
	"github.com/DataDog/datadog-agent/pkg/trace/timing"
	normalizeutil "github.com/DataDog/datadog-agent/pkg/trace/traceutil/normalize"
	"github.com/DataDog/datadog-agent/pkg/trace/watchdog"
)

// defaultReceiverBufferSize is used as a default for the initial size of http body buffer
// if no content-length is provided (Content-Encoding: Chunked) which happens in some tracers.
//
// This value has been picked as a "safe" default. Most real life traces should be at least a few KiB
// so allocating 8KiB should provide a big enough buffer to prevent initial resizing, without blowing
// up memory usage of the tracer.
const defaultReceiverBufferSize = 8192 // 8KiB

var bufferPool = sync.Pool{
	New: func() interface{} {
		return new(bytes.Buffer)
	},
}

func getBuffer() *bytes.Buffer {
	buffer := bufferPool.Get().(*bytes.Buffer)
	buffer.Reset()
	return buffer
}

func putBuffer(buffer *bytes.Buffer) {
	bufferPool.Put(buffer)
}

func (r *HTTPReceiver) copyRequestBody(buf *bytes.Buffer, req *http.Request) (written int64, err error) {
	err = r.reserveBodySize(buf, req)
	if err != nil {
		return 0, err
	}
	return io.Copy(buf, req.Body)
}

func (r *HTTPReceiver) reserveBodySize(buf *bytes.Buffer, req *http.Request) error {
	var err error
	bufferSize := 0
	if contentSize := req.Header.Get("Content-Length"); contentSize != "" {
		bufferSize, err = strconv.Atoi(contentSize)
		if err != nil {
			log.Debugf("could not parse Content-Length header value as integer: %v", err)
		}
		if int64(bufferSize) > r.conf.MaxRequestBytes {
			// We use this error to identify that the request body size exceeds the maximum allowed size so the metrics are the same as for the limited reader.
			return apiutil.ErrLimitedReaderLimitReached
		}
	}
	if bufferSize == 0 {
		bufferSize = defaultReceiverBufferSize
	}
	// Reserve bytes.MinRead beyond the body itself: io.Copy ends in
	// bytes.Buffer.ReadFrom, which needs MinRead spare capacity for the read that
	// reports EOF, so reserving exactly bufferSize forces a realloc. The limit
	// check above deliberately uses the unpadded size so MaxRequestBytes semantics
	// are unchanged.
	if need := bufferSize + bytes.MinRead; buf.Available() < need {
		buf.Grow(need)
	}
	return nil
}

// HTTPReceiver is a collector that uses HTTP protocol and just holds
// a chan where the spans received are sent one by one
type HTTPReceiver struct {
	Stats *info.ReceiverStats

	out                 chan *Payload
	outV1               chan *PayloadV1
	conf                *config.AgentConfig
	dynConf             *sampler.DynamicConfig
	server              *http.Server
	statsProcessor      StatsProcessor
	containerIDProvider IDProvider

	// tcpLn is the TCP listener the receiver serves on. Set via SetTCPListener
	// before Start to inject a pre-bound listener (tests); otherwise Start
	// binds apm_config.receiver_host:receiver_port itself and stores the
	// result here.
	tcpLn net.Listener

	telemetryCollector telemetry.TelemetryCollector
	telemetryForwarder *TelemetryForwarder

	rateLimiterResponse int // HTTP status code when refusing

	// wg tracks open server connections (see trackConnState), so that Stop can
	// wait for every request handler to return.
	wg   sync.WaitGroup
	exit chan struct{}

	// shutdownTimeout bounds the graceful server shutdown in Stop.
	shutdownTimeout time.Duration

	// shutdownTimedOut is closed when the graceful server shutdown times out,
	// or at the latest when Stop returns, telling handlers still blocked on the
	// out channels to drop their payloads. Close it with closeShutdownTimedOut.
	shutdownTimedOut     chan struct{}
	shutdownTimedOutOnce sync.Once

	// sendMu guards sendClosed. sendPayload holds the read lock for as long as
	// it may send on an out channel, and Stop takes the write lock to set
	// sendClosed before returning, so no handler can still be sending, or start
	// to send, once the caller closes the out channels.
	sendMu     sync.RWMutex
	sendClosed bool

	// droppedOnShutdown counts payloads dropped because of the shutdown:
	// shutdownTimedOut was closed, or Stop had already returned.
	droppedOnShutdown atomic.Int64

	// recvsem is a semaphore that controls the number goroutines that can
	// be simultaneously deserializing incoming payloads.
	// It is important to control this in order to prevent decoding incoming
	// payloads faster than we can process them, and buffering them, resulting
	// in memory limit issues.
	recvsem chan struct{}

	// outOfCPUCounter is counter to throttle the out of cpu warning log
	outOfCPUCounter *atomic.Uint32

	// orgPropMarker holds the Org Propagation Marker once the background fetch
	// succeeds. An empty string means the marker is not yet available.
	orgPropMarker atomic.String

	// agentState is the Datadog-Agent-State hash served on all endpoints via
	// the Datadog-Agent-State response header. Initialised from the static /info
	// payload in makeInfoHandler and updated when orgPropMarker is set.
	agentState atomic.String

	// computeInfoAndHashMu protects computeInfoAndHash.
	computeInfoAndHashMu sync.Mutex

	// computeInfoAndHash is set by makeInfoHandler. Given an OPM value (may be
	// empty), it returns the pre-serialised JSON body for GET /info and its
	// SHA-256 hex hash (the Datadog-Agent-State header value).
	computeInfoAndHash func(opm string) (body []byte, hash string)

	// cachedInfoResponse holds the pre-serialised JSON body for GET /info.
	// Value type: []byte. Initialised by makeInfoHandler and updated by
	// setOrgPropMarker so the handler never needs to marshal on the hot path.
	cachedInfoResponse atomic.Value

	statsd   statsd.ClientInterface
	timing   timing.Reporter
	info     *watchdog.CurrentInfo
	Handlers map[string]http.Handler
}

// NewHTTPReceiver returns a pointer to a new HTTPReceiver
func NewHTTPReceiver(
	conf *config.AgentConfig,
	dynConf *sampler.DynamicConfig,
	out chan *Payload,
	outV1 chan *PayloadV1,
	statsProcessor StatsProcessor,
	telemetryCollector telemetry.TelemetryCollector,
	statsd statsd.ClientInterface,
	timing timing.Reporter,
) *HTTPReceiver {
	rateLimiterResponse := http.StatusOK
	if conf.HasFeature("429") {
		rateLimiterResponse = http.StatusTooManyRequests
	}
	semcount := conf.Decoders
	if semcount == 0 {
		semcount = runtime.GOMAXPROCS(0) / 2
		if semcount == 0 {
			semcount = 1
		}
	}
	log.Infof("Receiver configured with %d decoders and a timeout of %dms", semcount, conf.DecoderTimeout)
	containerIDProvider := NewContainerIDProviderFromConfig(conf)
	telemetryForwarder := NewTelemetryForwarder(conf, containerIDProvider, statsd)
	return &HTTPReceiver{
		Stats: info.NewReceiverStats(conf.SendAllInternalStats),

		out:                 out,
		outV1:               outV1,
		statsProcessor:      statsProcessor,
		conf:                conf,
		dynConf:             dynConf,
		containerIDProvider: containerIDProvider,

		telemetryCollector: telemetryCollector,
		telemetryForwarder: telemetryForwarder,

		rateLimiterResponse: rateLimiterResponse,

		exit:             make(chan struct{}),
		shutdownTimeout:  5 * time.Second,
		shutdownTimedOut: make(chan struct{}),

		// Based on experimentation, 4 simultaneous readers
		// is enough to keep 16 threads busy processing the
		// payloads, without overwhelming the available memory.
		// This also works well with a smaller GOMAXPROCS, since
		// the processor backpressure ensures we have at most
		// 4 payloads waiting to be queued and processed.
		recvsem: make(chan struct{}, semcount),

		outOfCPUCounter: atomic.NewUint32(0),

		statsd:   statsd,
		timing:   timing,
		info:     watchdog.NewCurrentInfo(),
		Handlers: make(map[string]http.Handler),
	}
}

// timeoutMiddleware sets a timeout for a handler. This lets us have different
// timeout values for each handler
func timeoutMiddleware(timeout time.Duration, h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), timeout)
		defer cancel()
		r = r.WithContext(ctx)
		h.ServeHTTP(w, r)
	})
}

func (r *HTTPReceiver) buildMux() *http.ServeMux {
	mux := http.NewServeMux()

	defaultTimeout := getConfiguredRequestTimeoutDuration(r.conf)

	_, infoHandler := r.makeInfoHandler()
	for _, e := range endpoints {
		if e.IsEnabled != nil && !e.IsEnabled(r.conf) {
			continue
		}
		timeout := defaultTimeout
		if e.TimeoutOverride != nil {
			timeout = e.TimeoutOverride(r.conf)
		}
		h := replyWithVersion(r.agentState.Load, r.conf.AgentVersion, timeoutMiddleware(timeout, e.Handler(r)))
		r.Handlers[e.Pattern] = h
		mux.Handle(e.Pattern, h)
	}
	r.Handlers["/info"] = infoHandler
	mux.HandleFunc("/info", infoHandler)

	return mux
}

// replyWithVersion returns an http.Handler which calls h with an addition of some
// HTTP headers containing version and state information. stateGetter is called on
// every request so that the Datadog-Agent-State header always reflects the latest
// agent state (which may change when the Org Propagation Marker is fetched).
func replyWithVersion(stateGetter func() string, version string, h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Datadog-Agent-Version", version)
		w.Header().Set("Datadog-Agent-State", stateGetter())
		h.ServeHTTP(w, r)
	})
}

func getConfiguredRequestTimeoutDuration(conf *config.AgentConfig) time.Duration {
	if conf.ReceiverTimeoutDuration > 0 {
		return conf.ReceiverTimeoutDuration
	}
	timeout := 5 * time.Second
	if conf.ReceiverTimeout > 0 {
		timeout = time.Duration(conf.ReceiverTimeout) * time.Second
	}
	return timeout
}

func getConfiguredEVPRequestTimeoutDuration(conf *config.AgentConfig) time.Duration {
	if conf.EVPProxy.ReceiverTimeoutDuration > 0 {
		return conf.EVPProxy.ReceiverTimeoutDuration
	}
	timeout := 30 * time.Second
	if conf.EVPProxy.ReceiverTimeout > 0 {
		timeout = time.Duration(conf.EVPProxy.ReceiverTimeout) * time.Second
	}
	return timeout
}

func getConfiguredProfilingRequestTimeoutDuration(conf *config.AgentConfig) time.Duration {
	timeout := 5 * time.Second
	if conf.ProfilingProxy.ReceiverTimeout > 0 {
		timeout = time.Duration(conf.ProfilingProxy.ReceiverTimeout) * time.Second
	}
	return timeout
}

// SetTCPListener makes the receiver serve on ln instead of binding
// apm_config.receiver_host:receiver_port itself. Must be called before Start.
// apm_config.receiver_port must still be non-zero for Start to enter the TCP
// branch; set it (and receiver_host) from ln.Addr() so the logged and served
// addresses agree.
func (r *HTTPReceiver) SetTCPListener(ln net.Listener) {
	r.tcpLn = ln
}

// Addr returns the address the TCP listener is bound to, or nil if the
// receiver is not serving TCP. Only valid once Start has returned.
func (r *HTTPReceiver) Addr() net.Addr {
	if r.tcpLn == nil || !r.conf.ReceiverEnabled || r.conf.ReceiverPort <= 0 {
		// ReceiverEnabled false or ReceiverPort <= 0 means Start's TCP branch
		// never ran, even if SetTCPListener preset r.tcpLn.
		return nil
	}
	return r.tcpLn.Addr()
}

// Start starts doing the HTTP server and is ready to receive traces
func (r *HTTPReceiver) Start() {
	r.telemetryForwarder.start()

	if !r.conf.ReceiverEnabled {
		log.Debug("HTTP Server is off: HTTPReceiver is disabled.")
		return
	}
	if r.conf.ReceiverPort == 0 &&
		r.conf.ReceiverSocket == "" &&
		r.conf.WindowsPipeName == "" {
		// none of the HTTP listeners are enabled; exit early
		log.Debug("HTTP Server is off: all listeners are disabled.")
		return
	}

	httpLogger := log.NewThrottled(5, 10*time.Second) // limit to 5 messages every 10 seconds
	r.server = &http.Server{
		// Note: We don't set WriteTimeout since we want to have different timeouts per-handler
		ReadTimeout: getConfiguredRequestTimeoutDuration(r.conf),
		ErrorLog:    stdlog.New(httpLogger, "http.Server: ", 0),
		Handler:     r.buildMux(),
		ConnContext: connContext,
		ConnState:   r.trackConnState,
	}

	if r.conf.ReceiverIdleTimeout > r.server.ReadTimeout {
		r.server.IdleTimeout = r.conf.ReceiverIdleTimeout
	}

	serving := false

	if r.conf.ReceiverPort > 0 {
		addr := net.JoinHostPort(r.conf.ReceiverHost, strconv.Itoa(r.conf.ReceiverPort))

		// ln may already be set via SetTCPListener (tests); production never
		// calls it, so ln starts nil there and the lookups below run exactly
		// as before.
		ln := r.tcpLn
		var err error
		if ln == nil {
			// When using the trace-loader, the TCP listener might be provided as an already opened file descriptor
			// so we try to get a listener from it, and fallback to listening on the given address if it fails
			if tcpFDStr, ok := os.LookupEnv("DD_APM_NET_RECEIVER_FD"); ok {
				ln, err = loader.GetListenerFromFD(tcpFDStr, "tcp_conn")
				if err == nil {
					log.Debugf("Using TCP listener from file descriptor %s", tcpFDStr)
				} else {
					log.Errorf("Error creating TCP listener from file descriptor %s: %v", tcpFDStr, err)
				}
			}
		}
		if ln == nil {
			// if the fd was not provided, or we failed to get a listener from it, listen on the given address
			ln, err = loader.GetTCPListener(addr)
		}
		if clientFDStr, ok := os.LookupEnv("DD_APM_NET_RECEIVER_CLIENT_FD"); ok {
			clientConn, err := loader.GetConnFromFD(clientFDStr, "tcp_client_conn")
			if err == nil {
				log.Debugf("Using initial TCP client connection from file descriptor %s", clientFDStr)
				ln = loader.NewListenerInitialConn(ln, clientConn)
			} else {
				log.Errorf("Error creating TCP connection from initial client file descriptor %s: %v", clientFDStr, err)
			}
		}
		if err == nil {
			ln, err = r.listenTCPListener(ln)
		}

		if err != nil {
			r.telemetryCollector.SendStartupError(telemetry.CantStartHttpServer, err)
			killProcess("Error creating tcp listener: %v", err)
		}
		r.tcpLn = ln
		go func() {
			defer watchdog.LogOnPanic(r.statsd)
			if err := r.server.Serve(ln); err != nil && err != http.ErrServerClosed {
				log.Errorf("Could not start HTTP server: %v. HTTP receiver disabled.", err)
				r.telemetryCollector.SendStartupError(telemetry.CantStartHttpServer, err)
			}
		}()
		serving = true
		log.Infof("Listening for traces at http://%s", addr)
	} else {
		log.Debug("HTTP receiver disabled by config (apm_config.receiver_port: 0).")
	}

	if path := r.conf.ReceiverSocket; path != "" {
		log.Infof("Using UDS listener at %s", path)
		// When using the trace-loader, the UDS listener might be provided as an already opened file descriptor
		// so we try to get a listener from it, and fallback to listening on the given path if it fails
		if _, err := os.Stat(filepath.Dir(path)); !os.IsNotExist(err) {
			var ln net.Listener
			var err error
			if unixFDStr, ok := os.LookupEnv("DD_APM_UNIX_RECEIVER_FD"); ok {
				ln, err = loader.GetListenerFromFD(unixFDStr, "unix_conn")
				if err == nil {
					log.Debugf("Using UDS listener from file descriptor %s", unixFDStr)
				} else {
					log.Errorf("Error creating UDS listener from file descriptor %s: %v", unixFDStr, err)
				}
			}
			if ln == nil {
				// if the fd was not provided, or we failed to get a listener from it, listen on the given path
				ln, err = loader.GetUnixListener(path)
			}

			if err != nil {
				log.Errorf("Error creating UDS listener: %v", err)
				r.telemetryCollector.SendStartupError(telemetry.CantStartUdsServer, err)
			} else {
				ln = NewMeasuredListener(ln, "uds_connections", r.conf.MaxConnections, r.statsd)

				go func() {
					defer watchdog.LogOnPanic(r.statsd)
					if err := r.server.Serve(ln); err != nil && err != http.ErrServerClosed {
						log.Errorf("Could not start UDS server: %v. UDS receiver disabled.", err)
						r.telemetryCollector.SendStartupError(telemetry.CantStartUdsServer, err)
					}
				}()
				serving = true
				log.Infof("Listening for traces at unix://%s", path)
			}
		} else {
			log.Errorf("Could not start UDS listener: socket directory does not exist: %s", path)
		}
	}

	if path := r.conf.WindowsPipeName; path != "" {
		pipepath := `\\.\pipe\` + path
		bufferSize := r.conf.PipeBufferSize
		secdec := r.conf.PipeSecurityDescriptor
		ln, err := listenPipe(pipepath, secdec, bufferSize, r.conf.MaxConnections, r.statsd)
		if err != nil {
			r.telemetryCollector.SendStartupError(telemetry.CantStartWindowsPipeServer, err)
			killProcess("Error creating %q named pipe: %v", pipepath, err)
		}
		go func() {
			defer watchdog.LogOnPanic(r.statsd)
			if err := r.server.Serve(ln); err != nil && err != http.ErrServerClosed {
				log.Errorf("Could not start Windows Pipes server: %v. Windows Pipes receiver disabled.", err)
				r.telemetryCollector.SendStartupError(telemetry.CantStartWindowsPipeServer, err)
			}
		}()
		serving = true
		log.Infof("Listening for traces on Windows pipe %q. Security descriptor is %q", pipepath, secdec)
	}

	if serving && r.conf.OnReceiverServing != nil {
		r.conf.OnReceiverServing()
	}

	go func() {
		defer watchdog.LogOnPanic(r.statsd)
		r.loop()
	}()
}

// listenTCP creates a new net.Listener on the provided TCP address.
func (r *HTTPReceiver) listenTCPListener(tcpln net.Listener) (net.Listener, error) {
	if climit := r.conf.ConnectionLimit; climit > 0 {
		ln, err := newRateLimitedListener(tcpln, climit, r.statsd)
		go func() {
			defer watchdog.LogOnPanic(r.statsd)
			ln.Refresh(climit)
		}()
		return ln, err
	}
	return NewMeasuredListener(tcpln, "tcp_connections", r.conf.MaxConnections, r.statsd), nil
}

// Stop stops the receiver and shuts down the HTTP server.
func (r *HTTPReceiver) Stop() error {
	if !r.conf.ReceiverEnabled || (r.conf.ReceiverPort == 0 && r.conf.ReceiverSocket == "" && r.conf.WindowsPipeName == "") {
		return nil
	}
	r.exit <- struct{}{}
	<-r.exit

	ctx, cancel := context.WithTimeout(context.Background(), r.shutdownTimeout)
	defer cancel()
	err := r.server.Shutdown(ctx)
	if err != nil {
		log.Warnf("Error shutting down HTTPReceiver: %v", err)
		// Some handlers are still running. Unblock those waiting to hand off a
		// payload and force-close remaining connections so the wait below can't hang.
		r.closeShutdownTimedOut()
		if cerr := r.server.Close(); cerr != nil {
			log.Warnf("Error closing HTTPReceiver: %v", cerr)
		}
	}
	// Wait for in-flight handlers, so that they hand off their payloads.
	// Handlers honor request cancellation, so this is quick once connections
	// are closed; the bound only guards against one that doesn't hanging
	// shutdown forever. Such a handler may still reach sendPayload after Stop
	// returns, which closeSends makes it drop.
	done := make(chan struct{})
	go func() {
		r.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(r.shutdownTimeout):
		log.Warnf("HTTPReceiver request handlers did not return within %s of closing the server, continuing shutdown", r.shutdownTimeout)
	}
	// The caller closes the out channels as soon as Stop returns, and a late
	// send would panic.
	r.closeSends()
	if n := r.droppedOnShutdown.Load(); n > 0 {
		log.Warnf("HTTPReceiver dropped %d payloads that were still in flight at shutdown", n)
	}
	r.telemetryForwarder.Stop()
	return err
}

// trackConnState is the server's ConnState hook. It tracks connections rather
// than requests in r.wg: the server calls the StateNew hook from its accept
// loop, which Shutdown waits on, so every wg.Add happens before Stop reaches
// wg.Wait. StateClosed is only set once the connection's handler has returned.
// Handlers served by another server (see BuildHandlers) are not tracked.
func (r *HTTPReceiver) trackConnState(_ net.Conn, state http.ConnState) {
	switch state {
	case http.StateNew:
		r.wg.Add(1)
	case http.StateClosed, http.StateHijacked:
		r.wg.Done()
	}
}

// closeShutdownTimedOut closes shutdownTimedOut, unblocking handlers waiting in
// sendPayload. It is safe to call more than once.
func (r *HTTPReceiver) closeShutdownTimedOut() {
	r.shutdownTimedOutOnce.Do(func() { close(r.shutdownTimedOut) })
}

// closeSends makes sendPayload drop every payload from now on. Once it
// returns, no handler is sending on the out channels, so the caller of Stop can
// close them.
func (r *HTTPReceiver) closeSends() {
	// Release the handlers blocked on a send first: they hold the read lock,
	// which the write lock below waits for.
	r.closeShutdownTimedOut()
	r.sendMu.Lock()
	r.sendClosed = true
	r.sendMu.Unlock()
}

// sendPayload sends p on out, or drops it if the receiver is shutting down.
//
// Stop waits for in-flight handlers, but only for a bounded time, so a handler
// can get here after Stop returned and the caller closed out. The read lock
// keeps Stop from returning while a handler can still send, and sendClosed
// tells handlers that get here after Stop returned to drop p instead.
func sendPayload[T any](r *HTTPReceiver, out chan<- T, p T) {
	r.sendMu.RLock()
	defer r.sendMu.RUnlock()
	if r.sendClosed {
		r.droppedOnShutdown.Inc()
		return
	}
	select {
	case out <- p:
	case <-r.shutdownTimedOut:
		r.droppedOnShutdown.Inc()
	}
}

// BuildHandlers builds the handlers so they are available in the trace component.
// Stop only waits for requests served by r.server, so trace intake handlers
// must not be served elsewhere: they could send on the out channels after the
// agent has closed them.
func (r *HTTPReceiver) BuildHandlers() {
	r.buildMux()
}

// UpdateAPIKey rebuilds the server handler to update API Keys in all endpoints
func (r *HTTPReceiver) UpdateAPIKey() {
	if r.server == nil {
		return
	}
	log.Debug("API Key updated. Rebuilding API handler.")
	handler := r.buildMux()
	r.server.Handler = handler
}

func (r *HTTPReceiver) handleWithVersion(v Version, f func(Version, http.ResponseWriter, *http.Request)) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		if mediaType := getMediaType(req); mediaType == "application/msgpack" && (v == v01 || v == v02) {
			// msgpack is only supported for versions >= v0.3
			httpFormatError(w, v, fmt.Errorf("unsupported media type: %q", mediaType), r.statsd)
			return
		}

		if req.Header.Get("Sec-Fetch-Site") == "cross-site" {
			http.Error(w, "cross-site request rejected", http.StatusForbidden)
			return
		}

		// TODO(x): replace with http.MaxBytesReader?
		req.Body = apiutil.NewLimitedReader(req.Body, r.conf.MaxRequestBytes)

		f(v, w, req)
	}
}

var errInvalidHeaderTraceCountValue = fmt.Errorf("%q header value is not a number", header.TraceCount)

func traceCount(req *http.Request) (int64, error) {
	str := req.Header.Get(header.TraceCount)
	if str == "" {
		return 0, fmt.Errorf("HTTP header %q not found", header.TraceCount)
	}
	n, err := strconv.Atoi(str)
	if err != nil {
		return 0, errInvalidHeaderTraceCountValue
	}
	return int64(n), nil
}

const (
	// tagContainersTags specifies the name of the tag which holds key/value
	// pairs representing information about the container (Docker, EC2, etc).
	tagContainersTags = "_dd.tags.container"
	tagProcessTags    = "_dd.tags.process"

	// tagSDKOtlpExport specifies the name of the tag which records whether the
	// Datadog SDK that produced the payload exports its telemetry via OTLP
	// ("true") or via the native Datadog protocols ("false"). An absent tag means
	// the tracer predates the tag; an empty value is never written.
	tagSDKOtlpExport = "_dd.sdk.otlp_export"
)

// TagStats returns the stats and tags coinciding with the information found in header.
// For more information, check the "Datadog-Meta-*" HTTP headers defined in this file.
func (r *HTTPReceiver) TagStats(v Version, req *http.Request, service string) *info.TagStats {
	return r.tagStats(v, req, service)
}

func (r *HTTPReceiver) tagStats(v Version, req *http.Request, service string) *info.TagStats {
	httpHeader := req.Header
	connectionType := GetConnectionType(req.Context())
	return r.Stats.GetTagStats(info.Tags{
		Lang:            truncateMetaValue(httpHeader.Get(header.Lang)),
		LangVersion:     truncateMetaValue(httpHeader.Get(header.LangVersion)),
		Interpreter:     truncateMetaValue(httpHeader.Get(header.LangInterpreter)),
		LangVendor:      truncateMetaValue(httpHeader.Get(header.LangInterpreterVendor)),
		TracerVersion:   truncateMetaValue(httpHeader.Get(header.TracerVersion)),
		EndpointVersion: string(v),
		ConnectionType:  string(connectionType),
		// The service is normalized further down the pipeline, which truncates
		// it to the same length; doing it here too keeps the service reported
		// by the receiver's own metrics in agreement with the rest.
		Service: cloneIfTruncated(service, normalizeutil.MaxServiceLen),
	})
}

// maxMetaValueLen bounds the length of a Datadog-Meta-* header value used as
// part of a stats map key. Real values are short ("go", "1.22.3", "v2.1.0");
// the limit only exists because the values are otherwise bounded by the size
// of the request headers, which would let a single request hold a megabyte of
// them in the map and in every metric tag derived from it.
const maxMetaValueLen = 200

func truncateMetaValue(v string) string {
	return cloneIfTruncated(v, maxMetaValueLen)
}

// cloneIfTruncated truncates v to limit and, only if that actually shortened
// it, clones the result: TruncateUTF8 returns a substring backed by v's
// original allocation, so a clipped megabyte-sized value would otherwise
// keep that whole allocation alive in the stats map.
func cloneIfTruncated(v string, limit int) string {
	t := normalizeutil.TruncateUTF8(v, limit)
	if len(t) == len(v) {
		return v
	}
	return strings.Clone(t)
}

// decodeTracerPayload decodes the payload in http request `req`, it handles non v1.0 requests.
// This function will be deprecated in the future and all payloads will use decodeConvertedTracerPayload instead.
// - tp is the decoded payload
// - err is the first error encountered
func (r *HTTPReceiver) decodeTracerPayload(v Version, req *http.Request, cIDProvider IDProvider, lang, langVersion, tracerVersion string) (tp *pb.TracerPayload, err error) {
	// Decoders vary in what they leave behind: legacy ones use pointer slices
	// and may preserve nil wire entries, and v0.7 may leave chunk Tags nil.
	// Establish the payload invariants here, before receiver metadata extraction
	// or the payload is handed to the processing pipeline.
	defer func() {
		if err == nil && tp != nil {
			normalizeDecodedPayload(tp)
		}
	}()

	switch v {
	case v01:
		var spans []*pb.Span
		if err = json.NewDecoder(req.Body).Decode(&spans); err != nil {
			return nil, err
		}
		return &pb.TracerPayload{
			LanguageName:    lang,
			LanguageVersion: langVersion,
			ContainerID:     cIDProvider.GetContainerID(req.Context(), req.Header),
			Chunks:          traceChunksFromSpans(spans),
			TracerVersion:   tracerVersion,
		}, nil
	case v05:
		buf := getBuffer()
		defer putBuffer(buf)
		if _, err = r.copyRequestBody(buf, req); err != nil {
			return nil, err
		}
		var traces pb.Traces
		if err = traces.UnmarshalMsgDictionary(buf.Bytes()); err != nil {
			return nil, err
		}
		return &pb.TracerPayload{
			LanguageName:    lang,
			LanguageVersion: langVersion,
			ContainerID:     cIDProvider.GetContainerID(req.Context(), req.Header),
			Chunks:          traceChunksFromTraces(traces),
			TracerVersion:   tracerVersion,
		}, err
	case V07:
		buf := getBuffer()
		defer putBuffer(buf)
		if _, err = r.copyRequestBody(buf, req); err != nil {
			return nil, err
		}
		var tracerPayload pb.TracerPayload
		_, err = tracerPayload.UnmarshalMsg(buf.Bytes())
		return &tracerPayload, err
	default:
		var traces pb.Traces
		if err = r.decodeRequest(req, &traces); err != nil {
			return nil, err
		}
		return &pb.TracerPayload{
			LanguageName:    lang,
			LanguageVersion: langVersion,
			ContainerID:     cIDProvider.GetContainerID(req.Context(), req.Header),
			Chunks:          traceChunksFromTraces(traces),
			TracerVersion:   tracerVersion,
		}, nil
	}
}

// decodeRequest decodes the payload in http request `req` into `dest`.
// It handles only v02, v03, v04 requests.
// - ranHook reports whether the decoder was able to run the pb.MetaHook
// - err is the first error encountered
func (r *HTTPReceiver) decodeRequest(req *http.Request, dest *pb.Traces) error {
	switch mediaType := getMediaType(req); mediaType {
	case "application/msgpack":
		buf := getBuffer()
		defer putBuffer(buf)
		_, err := r.copyRequestBody(buf, req)
		if err != nil {
			return err
		}
		_, err = dest.UnmarshalMsg(buf.Bytes())
		return err
	case "application/json":
		fallthrough
	case "text/json":
		fallthrough
	case "":
		return json.NewDecoder(req.Body).Decode(&dest)
	default:
		// do our best
		if err1 := json.NewDecoder(req.Body).Decode(&dest); err1 != nil {
			buf := getBuffer()
			defer putBuffer(buf)
			_, err2 := r.copyRequestBody(buf, req)
			if err2 != nil {
				return err2
			}
			_, err2 = dest.UnmarshalMsg(buf.Bytes())
			return err2
		}
		return nil
	}
}

// decodeConvertedTracerPayload decodes the payload in http request `req` directly converting to the internal tracer payload format.
// - tp is the decoded payload
// - err is the first error encountered
func (r *HTTPReceiver) decodeConvertedTracerPayload(v Version, req *http.Request, cIDProvider IDProvider, lang, langVersion, tracerVersion string) (tp *idx.InternalTracerPayload, err error) {
	switch v {
	case v01:
		var spans []*pb.Span
		if err = json.NewDecoder(req.Body).Decode(&spans); err != nil {
			return nil, err
		}
		oldPayload := &pb.TracerPayload{
			LanguageName:    lang,
			LanguageVersion: langVersion,
			ContainerID:     cIDProvider.GetContainerID(req.Context(), req.Header),
			Chunks:          traceChunksFromSpans(spans),
			TracerVersion:   tracerVersion,
		}
		return ConvertToIdx(oldPayload, "v01-json"), nil
	case v05:
		buf := getBuffer()
		defer putBuffer(buf)
		if _, err = r.copyRequestBody(buf, req); err != nil {
			return nil, err
		}
		tp := &idx.InternalTracerPayload{}
		err = tp.UnmarshalMsgDictionary(buf.Bytes())
		if err != nil {
			return nil, err
		}
		tp.SetLanguageName(lang)
		tp.SetLanguageVersion(langVersion)
		tp.SetContainerID(cIDProvider.GetContainerID(req.Context(), req.Header))
		tp.SetTracerVersion(tracerVersion)
		return tp, nil
	case V07:
		buf := getBuffer()
		defer putBuffer(buf)
		if _, err = r.copyRequestBody(buf, req); err != nil {
			return nil, err
		}
		var tracerPayload pb.TracerPayload
		_, err = tracerPayload.UnmarshalMsg(buf.Bytes())
		return ConvertToIdx(&tracerPayload, "v07-pb"), err
	case V10:
		buf := getBuffer()
		defer putBuffer(buf)
		if _, err = r.copyRequestBody(buf, req); err != nil {
			return nil, err
		}
		var tracerPayload idx.InternalTracerPayload
		_, err = tracerPayload.UnmarshalMsg(buf.Bytes())
		if err != nil {
			if r.conf.DebugV1Payloads {
				encoded := base64.StdEncoding.EncodeToString(buf.Bytes())
				log.Errorf("decodeTracerPayloadV1: failed to unmarshal payload, base64 received: %s", encoded)
			}
			return nil, err
		}
		if tracerPayload.ContainerID() == "" {
			cid := cIDProvider.GetContainerID(req.Context(), req.Header)
			tracerPayload.SetContainerID(cid)
		}
		return &tracerPayload, err
	default:
		tp := &idx.InternalTracerPayload{}
		switch mediaType := getMediaType(req); mediaType {
		case "application/msgpack":
			buf := getBuffer()
			defer putBuffer(buf)
			_, err := r.copyRequestBody(buf, req)
			if err != nil {
				return nil, err
			}
			_, err = tp.UnmarshalMsgConverted(buf.Bytes())
			if err != nil {
				return nil, err
			}
		case "application/json":
			fallthrough
		case "text/json":
			fallthrough
		case "":
			var v4Traces pb.Traces
			err = json.NewDecoder(req.Body).Decode(&v4Traces)
			if err != nil {
				return nil, err
			}
			v4TracerPayload := &pb.TracerPayload{
				LanguageName:    lang,
				LanguageVersion: langVersion,
				ContainerID:     cIDProvider.GetContainerID(req.Context(), req.Header),
				Chunks:          traceChunksFromTraces(v4Traces),
				TracerVersion:   tracerVersion,
			}
			return ConvertToIdx(v4TracerPayload, "v04-json"), nil
		default:
			// do our best
			var v4Traces pb.Traces
			if err1 := json.NewDecoder(req.Body).Decode(&v4Traces); err1 != nil {
				// JSON decoding failed, try msgpack
				buf := getBuffer()
				defer putBuffer(buf)
				_, err2 := r.copyRequestBody(buf, req)
				if err2 != nil {
					return nil, err2
				}
				_, err2 = tp.UnmarshalMsgConverted(buf.Bytes())
				if err2 != nil {
					return nil, err2
				}
				break // proto succeeded, break out to set extra fields
			}
			// JSON decoding succeeded
			v4TracerPayload := &pb.TracerPayload{
				LanguageName:    lang,
				LanguageVersion: langVersion,
				ContainerID:     cIDProvider.GetContainerID(req.Context(), req.Header),
				Chunks:          traceChunksFromTraces(v4Traces),
				TracerVersion:   tracerVersion,
			}
			return ConvertToIdx(v4TracerPayload, "v04-json"), nil
		}
		tp.SetLanguageName(lang)
		tp.SetLanguageVersion(langVersion)
		tp.SetContainerID(cIDProvider.GetContainerID(req.Context(), req.Header))
		tp.SetTracerVersion(tracerVersion)
		return tp, nil
	}
}

// replyOK replies to the given http.ResponseWriter w based on the endpoint version, with either status 200/OK
// or with a list of rates by service. It returns the number of bytes written along with reporting if the operation
// was successful.
func (r *HTTPReceiver) replyOK(req *http.Request, v Version, w http.ResponseWriter) (n uint64, ok bool) {
	switch v {
	case v01, v02, v03:
		return httpOK(w)
	default:
		ratesVersion := req.Header.Get(header.RatesPayloadVersion)
		return httpRateByService(ratesVersion, w, r.dynConf, r.statsd)
	}
}

// StatsProcessor implementations are able to process incoming client stats.
type StatsProcessor interface {
	// ProcessStats takes a stats payload and consumes it. It is considered to be originating from the given lang.
	// Context should be used to control processing timeouts, allowing the receiver to return the error response.
	ProcessStats(ctx context.Context, p *pb.ClientStatsPayload, lang, tracerVersion, containerID, obfuscationVersion string) error
}

// handleStats handles incoming stats payloads.
func (r *HTTPReceiver) handleStats(w http.ResponseWriter, req *http.Request) {
	defer r.timing.Since("datadog.trace_agent.receiver.stats_process_ms", time.Now())

	// Allow one byte past the limit so a body of exactly MaxRequestBytes reads to EOF.
	limit := r.conf.MaxRequestBytes
	if limit < math.MaxInt64 {
		limit++
	}
	rd := apiutil.NewLimitedReader(req.Body, limit)
	req.Header.Set("Accept", "application/msgpack")
	in := &pb.ClientStatsPayload{}
	var err error
	if req.ContentLength > r.conf.MaxRequestBytes {
		err = apiutil.ErrLimitedReaderLimitReached
	} else {
		// Decode from the buffered body: the streaming decoder allocates each string
		// at its declared length before reading it.
		var body []byte
		if body, err = io.ReadAll(rd); err == nil {
			_, err = in.UnmarshalMsg(body)
		}
	}
	if err != nil {
		log.Errorf("Error decoding pb.ClientStatsPayload: %v", err)
		tags := append(r.tagStats(V06, req, "").AsTags(), "reason:decode")
		_ = r.statsd.Count("datadog.trace_agent.receiver.stats_payload_rejected", 1, tags, 1)
		httpDecodingError(err, []string{"handler:stats", "codec:msgpack", "v:v0.6"}, w, r.statsd)
		return
	}

	firstService := func(cs *pb.ClientStatsPayload) string {
		if cs == nil || len(cs.Stats) == 0 || len(cs.Stats[0].Stats) == 0 {
			return ""
		}
		return cs.Stats[0].Stats[0].Service
	}

	ts := r.tagStats(V06, req, firstService(in))
	_ = r.statsd.Count("datadog.trace_agent.receiver.stats_payload", 1, ts.AsTags(), 1)
	_ = r.statsd.Count("datadog.trace_agent.receiver.stats_bytes", rd.Count, ts.AsTags(), 1)
	_ = r.statsd.Count("datadog.trace_agent.receiver.stats_buckets", int64(len(in.Stats)), ts.AsTags(), 1)

	// Resolve ContainerID based on HTTP headers
	lang := req.Header.Get(header.Lang)
	tracerVersion := req.Header.Get(header.TracerVersion)
	obfuscationVersion := req.Header.Get(header.TracerObfuscationVersion)
	containerID := r.containerIDProvider.GetContainerID(req.Context(), req.Header)

	timeout := getConfiguredRequestTimeoutDuration(r.conf)
	ctx, cancel := context.WithTimeout(req.Context(), timeout)
	defer cancel()
	if err := r.statsProcessor.ProcessStats(ctx, in, lang, tracerVersion, containerID, obfuscationVersion); err != nil {
		log.Errorf("Error processing pb.ClientStatsPayload: %v", err)
		tags := append(ts.AsTags(), "reason:timeout")
		_ = r.statsd.Count("datadog.trace_agent.receiver.stats_payload_rejected", 1, tags, 1)
		httpDecodingError(err, []string{"handler:stats", "codec:msgpack", "v:v0.6"}, w, r.statsd)
	}
}

// handleTraces knows how to handle a bunch of traces
func (r *HTTPReceiver) handleTraces(v Version, w http.ResponseWriter, req *http.Request) {
	if !r.conf.HasFeature("disable-convert-traces") {
		r.handleTracesV1(v, w, req)
		return
	}
	tracen, err := traceCount(req)
	if err == errInvalidHeaderTraceCountValue {
		log.Errorf("Failed to count traces: %s", err)
	}
	defer req.Body.Close()

	select {
	// Wait for the semaphore to become available, allowing the handler to
	// decode its payload.
	// After the configured timeout, respond without ingesting the payload,
	// and sending the configured status.
	case r.recvsem <- struct{}{}:
	case <-req.Context().Done():
		// Either the client closed the connection, or we hit a middleware timeout
		log.Debugf("request context timed out, payload dropped")
		w.WriteHeader(http.StatusTooManyRequests)
		r.tagStats(v, req, "").PayloadTimeout.Inc()
		return
	case <-time.After(time.Duration(r.conf.DecoderTimeout) * time.Millisecond):
		log.Debugf("trace-agent is overwhelmed, a payload has been rejected")
		// this payload can not be accepted
		io.Copy(io.Discard, req.Body) //nolint:errcheck
		switch v {
		case v01, v02, v03:
			// do nothing
		default:
			w.Header().Set("Content-Type", "application/json")
		}
		if isHeaderTrue(header.SendRealHTTPStatus, req.Header.Get(header.SendRealHTTPStatus)) {
			w.WriteHeader(http.StatusTooManyRequests)
		} else {
			w.WriteHeader(r.rateLimiterResponse)
		}
		r.replyOK(req, v, w)
		r.tagStats(v, req, "").PayloadRefused.Inc()
		return
	}
	defer func() {
		// Signal the semaphore that we are done decoding, so another handler
		// routine can take a turn decoding a payload.
		<-r.recvsem
	}()

	firstService := func(tp *pb.TracerPayload) string {
		if tp == nil {
			return ""
		}
		// The decoder has already removed nil entries; use the helper to skip
		// any empty chunks while finding the service used for receiver telemetry.
		if span, ok := getFirstSpan(tp); ok {
			return span.Service
		}
		return ""
	}

	start := time.Now()
	tp, err := r.decodeTracerPayload(v, req, r.containerIDProvider, req.Header.Get(header.Lang), req.Header.Get(header.LangVersion), req.Header.Get(header.TracerVersion))
	service := ""
	if err == nil {
		service = firstService(tp)
	}
	ts := r.tagStats(v, req, service)
	defer func(err error) {
		tags := append(ts.AsTags(), fmt.Sprintf("success:%v", err == nil))
		_ = r.statsd.Histogram("datadog.trace_agent.receiver.serve_traces_ms", float64(time.Since(start))/float64(time.Millisecond), tags, 1)
	}(err)
	if err != nil {
		httpDecodingError(err, []string{"handler:traces", fmt.Sprintf("v:%s", v)}, w, r.statsd)
		switch err {
		case apiutil.ErrLimitedReaderLimitReached:
			ts.TracesDropped.PayloadTooLarge.Add(tracen)
		case io.EOF, io.ErrUnexpectedEOF:
			ts.TracesDropped.EOF.Add(tracen)
		case msgp.ErrShortBytes:
			ts.TracesDropped.MSGPShortBytes.Add(tracen)
		default:
			if err, ok := err.(net.Error); ok && err.Timeout() {
				ts.TracesDropped.Timeout.Add(tracen)
			} else {
				ts.TracesDropped.DecodingError.Add(tracen)
			}
		}
		log.Errorf("Cannot decode %s traces payload (%s): %v", v, r.decodeErrorClient(req), err)
		return
	}
	if n, ok := r.replyOK(req, v, w); ok {
		tags := append(ts.AsTags(), "endpoint:traces_"+string(v))
		_ = r.statsd.Histogram("datadog.trace_agent.receiver.rate_response_bytes", float64(n), tags, 1)
	}

	ts.TracesReceived.Add(int64(len(tp.Chunks)))
	ts.TracesBytes.Add(req.Body.(*apiutil.LimitedReader).Count)
	ts.PayloadAccepted.Inc()
	ctags := getContainerTagsList(r.conf.ContainerTags, tp.ContainerID)
	if len(ctags) > 0 {
		if tp.Tags == nil {
			tp.Tags = make(map[string]string)
		}
		tp.Tags[tagContainersTags] = strings.Join(ctags, ",")
	}
	ptags := getProcessTags(req.Header, tp)
	if ptags != "" {
		if tp.Tags == nil {
			tp.Tags = make(map[string]string)
		}
		tp.Tags[tagProcessTags] = ptags
	}
	// Normalize the SDK export mode into TracerPayload.Tags. Note this is
	// deliberately not propagated to Payload (the stats path); see
	// getSDKOtlpExport.
	if otlpExport := getSDKOtlpExport(tp); otlpExport != "" {
		if tp.Tags == nil {
			tp.Tags = make(map[string]string)
		}
		tp.Tags[tagSDKOtlpExport] = otlpExport
	}
	payload := &Payload{
		Source:                 ts,
		TracerPayload:          tp,
		ClientComputedTopLevel: isHeaderTrue(header.ComputedTopLevel, req.Header.Get(header.ComputedTopLevel)),
		ClientComputedStats:    isHeaderTrue(header.ComputedStats, req.Header.Get(header.ComputedStats)),
		ClientDroppedP0s:       droppedTracesFromHeader(req.Header, ts),
		ProcessTags:            ptags,
		ContainerTags:          ctags,
	}
	sendPayload(r, r.out, payload)
}

// decodeErrorClientTagKeys are the container tags that decodeErrorClient
// logs. They name the client app. The lang and tracer version are not logged:
// they are already tags on the datadog.trace_agent.receiver.* metrics.
var decodeErrorClientTagKeys = []string{
	"service", "kube_namespace", "kube_deployment", "pod_name", "task_family", "ecs_service", "container_name", "short_image",
}

// decodeErrorClient describes the client that sent a traces payload that
// could not be decoded, so that an operator can find the app from the log
// line. The payload is not usable, so it uses only the request: the
// Content-Length, the remote address, the container ID that the headers or
// the connection give, and a few tags of that container. It runs only on the
// decode error path; the container ID and tags lookups are the same that a
// successful request does.
func (r *HTTPReceiver) decodeErrorClient(req *http.Request) string {
	var b strings.Builder
	fmt.Fprintf(&b, "content_length:%d, remote_addr:%q", req.ContentLength, req.RemoteAddr)
	var containerID string
	if r.containerIDProvider != nil {
		containerID = r.containerIDProvider.GetContainerID(req.Context(), req.Header)
	}
	fmt.Fprintf(&b, ", container_id:%q", containerID)
	if containerID == "" || r.conf.ContainerTags == nil {
		return b.String()
	}
	for _, tag := range getContainerTagsList(r.conf.ContainerTags, containerID) {
		key, value, _ := strings.Cut(tag, ":")
		if slices.Contains(decodeErrorClientTagKeys, key) {
			// Quote the value: it can come from the client's environment
			// (for example DD_SERVICE) and must not break the log line.
			fmt.Fprintf(&b, ", %s:%q", key, value)
		}
	}
	return b.String()
}

// handleTracesV1 knows how to handle a bunch of traces and converts them to the internal format if needed
func (r *HTTPReceiver) handleTracesV1(v Version, w http.ResponseWriter, req *http.Request) {
	tracen, err := traceCount(req)
	if err == errInvalidHeaderTraceCountValue {
		log.Errorf("Failed to count traces: %s", err)
	}
	defer req.Body.Close()

	select {
	// Wait for the semaphore to become available, allowing the handler to
	// decode its payload.
	// After the configured timeout, respond without ingesting the payload,
	// and sending the configured status.
	case r.recvsem <- struct{}{}:
	case <-req.Context().Done():
		// Either the client closed the connection, or we hit a middleware timeout
		log.Debugf("request context timed out, payload dropped")
		w.WriteHeader(http.StatusTooManyRequests)
		r.tagStats(v, req, "").PayloadTimeout.Inc()
		return
	case <-time.After(time.Duration(r.conf.DecoderTimeout) * time.Millisecond):
		log.Debugf("trace-agent is overwhelmed, a payload has been rejected")
		// this payload can not be accepted
		io.Copy(io.Discard, req.Body) //nolint:errcheck
		switch v {
		case v01, v02, v03:
			// do nothing
		default:
			w.Header().Set("Content-Type", "application/json")
		}
		if isHeaderTrue(header.SendRealHTTPStatus, req.Header.Get(header.SendRealHTTPStatus)) {
			w.WriteHeader(http.StatusTooManyRequests)
		} else {
			w.WriteHeader(r.rateLimiterResponse)
		}
		r.replyOK(req, v, w)
		r.tagStats(v, req, "").PayloadRefused.Inc()
		return
	}
	defer func() {
		// Signal the semaphore that we are done decoding, so another handler
		// routine can take a turn decoding a payload.
		<-r.recvsem
	}()

	firstService := func(tp *idx.InternalTracerPayload) string {
		if tp == nil {
			return ""
		}
		// Converted and native v1 decoders guarantee non-nil entries; use the
		// helper to skip any empty chunks while finding the first service.
		if span, ok := getFirstSpanV1(tp); ok {
			return span.Service()
		}
		return ""
	}

	start := time.Now()
	tp, err := r.decodeConvertedTracerPayload(v, req, r.containerIDProvider, req.Header.Get(header.Lang), req.Header.Get(header.LangVersion), req.Header.Get(header.TracerVersion))
	service := ""
	if err == nil {
		service = firstService(tp)
	}
	ts := r.tagStats(v, req, service)
	defer func(err error) {
		tags := append(ts.AsTags(), fmt.Sprintf("success:%v", err == nil))
		_ = r.statsd.Histogram("datadog.trace_agent.receiver.serve_traces_ms", float64(time.Since(start))/float64(time.Millisecond), tags, 1)
	}(err)
	if err != nil {
		httpDecodingError(err, []string{"handler:traces", fmt.Sprintf("v:%s", v)}, w, r.statsd)
		switch err {
		case apiutil.ErrLimitedReaderLimitReached:
			ts.TracesDropped.PayloadTooLarge.Add(tracen)
		case io.EOF, io.ErrUnexpectedEOF:
			ts.TracesDropped.EOF.Add(tracen)
		case msgp.ErrShortBytes:
			ts.TracesDropped.MSGPShortBytes.Add(tracen)
		default:
			if nerr, ok := err.(net.Error); ok && nerr.Timeout() {
				ts.TracesDropped.Timeout.Add(tracen)
			} else if errors.Is(err, idx.ErrDuplicateStreamingString) {
				ts.TracesDropped.DuplicateStreamingString.Add(tracen)
			} else {
				ts.TracesDropped.DecodingError.Add(tracen)
			}
		}
		log.Errorf("Cannot decode %s traces payload (%s): %v", v, r.decodeErrorClient(req), err)
		return
	}
	if n, ok := r.replyOK(req, v, w); ok {
		tags := append(ts.AsTags(), "endpoint:traces_"+string(v))
		_ = r.statsd.Histogram("datadog.trace_agent.receiver.rate_response_bytes", float64(n), tags, 1)
	}

	ts.TracesReceived.Add(int64(len(tp.Chunks)))
	ts.TracesBytes.Add(req.Body.(*apiutil.LimitedReader).Count)
	ts.PayloadAccepted.Inc()
	ctags := getContainerTagsList(r.conf.ContainerTags, tp.ContainerID())
	if len(ctags) > 0 {
		tp.SetStringAttribute(tagContainersTags, strings.Join(ctags, ","))
	}
	ptags := getProcessTagsV1(req.Header, tp)
	if ptags != "" {
		tp.SetStringAttribute(tagProcessTags, ptags)
	}
	// Normalize the SDK export mode into the payload attributes. Note this is
	// deliberately not propagated to PayloadV1 (the stats path); see
	// getSDKOtlpExport.
	if otlpExport := getSDKOtlpExportV1(tp); otlpExport != "" {
		tp.SetStringAttribute(tagSDKOtlpExport, otlpExport)
	}
	payload := &PayloadV1{
		Source:                 ts,
		TracerPayload:          tp,
		ClientComputedTopLevel: isHeaderTrue(header.ComputedTopLevel, req.Header.Get(header.ComputedTopLevel)),
		ClientComputedStats:    isHeaderTrue(header.ComputedStats, req.Header.Get(header.ComputedStats)),
		ClientDroppedP0s:       droppedTracesFromHeader(req.Header, ts),
		ProcessTags:            ptags,
		ContainerTags:          ctags,
	}
	sendPayload(r, r.outV1, payload)
}

// isHeaderTrue returns true if value is non-empty and not a "false"-like value as defined by strconv.ParseBool
// e.g. (0, f, F, FALSE, False, false) will be considered false while all other values will be true.
func isHeaderTrue(key, value string) bool {
	if len(value) == 0 {
		return false
	}
	bval, err := strconv.ParseBool(value)
	if err != nil {
		log.Debugf("Non-boolean value %s found in header %s, defaulting to true", value, key)
		return true
	}
	return bval
}

func droppedTracesFromHeader(h http.Header, ts *info.TagStats) int64 {
	var dropped int64
	if v := h.Get(header.DroppedP0Traces); v != "" {
		count, err := strconv.ParseInt(v, 10, 64)
		if err == nil {
			dropped = count
			ts.ClientDroppedP0Traces.Add(count)
		}
	}
	if v := h.Get(header.DroppedP0Spans); v != "" {
		count, err := strconv.ParseInt(v, 10, 64)
		if err == nil {
			ts.ClientDroppedP0Spans.Add(count)
		}
	}
	return dropped
}

// todo:raphael cleanup unused methods of extraction once implementation
// in all tracers is completed
// order of priority:
// 1. tags in the v07 payload
// 2. tags in the first span of the first chunk
// 3. tags in the header
func getProcessTagsV1(h http.Header, p *idx.InternalTracerPayload) string {
	if ptags, ok := p.GetAttributeAsString(tagProcessTags); ok {
		return ptags
	}
	if span, ok := getFirstSpanV1(p); ok {
		if ptags, ok := span.GetAttributeAsString(tagProcessTags); ok {
			return ptags
		}
	}
	return h.Get(header.ProcessTags)
}

func getProcessTags(h http.Header, p *pb.TracerPayload) string {
	if p.Tags != nil {
		if ptags, ok := p.Tags[tagProcessTags]; ok {
			return ptags
		}
	}
	if span, ok := getFirstSpan(p); ok {
		if ptags, ok := span.Meta[tagProcessTags]; ok {
			return ptags
		}
	}
	return h.Get(header.ProcessTags)
}

// getSDKOtlpExport extracts the "_dd.sdk.otlp_export" value from a v0.7 tracer
// payload, normalizing whichever carrier the tracer used into a single value.
// Order of priority mirrors getProcessTags:
//  1. tags in the v0.7 payload
//  2. tags in the first span of the first non-empty chunk (v0.4/v0.5, which have
//     no payload-level field on the wire)
//
// If neither carrier holds the value, the empty string is returned.
//
// The original span meta entry is deliberately not stripped, so a v0.4/v0.5
// payload legitimately carries the value in both places; the values always agree.
//
// The OTLP receive path (pkg/trace/api/otlp.go) deliberately does NOT use this
// hoist. That receiver builds a pb.TracerPayload covering many resources at
// once, so reading one span's meta and stamping it onto the whole payload would
// mis-tag payloads mixing export modes. OTLP-origin spans carry the value in
// span meta only, by design.
func getSDKOtlpExport(p *pb.TracerPayload) string {
	if p.Tags != nil {
		if v, ok := p.Tags[tagSDKOtlpExport]; ok {
			return v
		}
	}
	if span, ok := getFirstSpan(p); ok {
		if v, ok := span.Meta[tagSDKOtlpExport]; ok {
			return v
		}
	}
	return ""
}

// getSDKOtlpExportV1 is the idx/v1 equivalent of getSDKOtlpExport. See that
// function for the priority order and for why the OTLP receive path does not
// use it.
func getSDKOtlpExportV1(p *idx.InternalTracerPayload) string {
	if v, ok := p.GetAttributeAsString(tagSDKOtlpExport); ok {
		return v
	}
	if span, ok := getFirstSpanV1(p); ok {
		if v, ok := span.GetAttributeAsString(tagSDKOtlpExport); ok {
			return v
		}
	}
	return ""
}

func getFirstSpan(p *pb.TracerPayload) (*pb.Span, bool) {
	for _, chunk := range p.Chunks {
		if len(chunk.Spans) != 0 {
			return chunk.Spans[0], true
		}
	}
	return nil, false
}

func getFirstSpanV1(p *idx.InternalTracerPayload) (*idx.InternalSpan, bool) {
	for _, chunk := range p.Chunks {
		if len(chunk.Spans) != 0 {
			return chunk.Spans[0], true
		}
	}
	return nil, false
}

// handleServices handle a request with a list of several services
func (r *HTTPReceiver) handleServices(_ Version, w http.ResponseWriter, _ *http.Request) {
	httpOK(w)

	// Do nothing, services are no longer being sent to Datadog as of July 2019
	// and are now automatically extracted from traces.
}

// loop periodically submits stats about the receiver to statsd
func (r *HTTPReceiver) loop() {
	defer close(r.exit)

	var lastLog time.Time
	accStats := info.NewReceiverStats(r.conf.SendAllInternalStats)

	t := time.NewTicker(5 * time.Second)
	defer t.Stop()
	tw := time.NewTicker(r.conf.WatchdogInterval)
	defer tw.Stop()

	for {
		select {
		case <-r.exit:
			return
		case now := <-tw.C:
			r.watchdog(now)
		case now := <-t.C:
			_ = r.statsd.Gauge("datadog.trace_agent.heartbeat", 1, nil, 1)
			if cap(r.outV1) == 0 {
				_ = r.statsd.Gauge("datadog.trace_agent.receiver.out_chan_fill", 0, []string{"is_trace_buffer_set:false"}, 1)
			} else if cap(r.outV1) > 0 {
				_ = r.statsd.Gauge("datadog.trace_agent.receiver.out_chan_fill", float64(len(r.outV1))/float64(cap(r.outV1)), []string{"is_trace_buffer_set:true"}, 1)
			}

			// We update accStats with the new stats we collected
			accStats.Acc(r.Stats)

			// Publish and reset the stats accumulated during the last flush
			r.Stats.PublishAndReset(r.statsd)

			if now.Sub(lastLog) >= time.Minute {
				r.logAndResetPeriodicStats(accStats)
				lastLog = now
			}
		}
	}
}

// logAndResetPeriodicStats exposes the stats accumulated over the last minute
// to expvar and resets them.
func (r *HTTPReceiver) logAndResetPeriodicStats(accStats *info.ReceiverStats) {
	// We expose the stats accumulated to expvar
	info.UpdateReceiverStats(accStats)

	// We reset the stats accumulated during the last minute
	accStats.LogAndResetStats()

	// Also publish rates by service (they are updated by receiver)
	rates := r.dynConf.RateByService.GetNewState("").Rates
	info.UpdateRateByService(rates)
}

// killProcess exits the process with the given msg; replaced in tests.
var killProcess = func(format string, a ...interface{}) {
	log.Criticalf(format, a...)
	os.Exit(1)
}

// watchdog checks the trace-agent's heap and CPU usage and updates the rate limiter using a correct
// sampling rate to maintain resource usage within set thresholds. These thresholds are defined by
// the configuration MaxMemory and MaxCPU. If these values are 0, all limits are disabled and the rate
// limiter will accept everything.
func (r *HTTPReceiver) watchdog(now time.Time) {
	cpu, _ := r.info.CPU(now)
	wi := watchdog.Info{
		Mem: r.info.Mem(),
		CPU: cpu,
	}
	if r.conf.MaxMemory > 0 {
		if current, allowed := float64(wi.Mem.Alloc), r.conf.MaxMemory*1.5; current > allowed {
			// This is a safety mechanism: if the agent is using more than 1.5x max. memory, there
			// is likely a leak somewhere; we'll kill the process to avoid polluting host memory.
			_ = r.statsd.Count("datadog.trace_agent.receiver.oom_kill", 1, nil, 1)
			r.statsd.Flush()
			log.Criticalf("Killing process. Memory threshold exceeded: %.2fM / %.2fM", current/1024/1024, allowed/1024/1024)
			killProcess("OOM")
		}
	}
	info.UpdateWatchdogInfo(wi)

	_ = r.statsd.Gauge("datadog.trace_agent.heap_alloc", float64(wi.Mem.Alloc), nil, 1)
	_ = r.statsd.Gauge("datadog.trace_agent.cpu_percent", wi.CPU.UserAvg*100, nil, 1)
}

// Languages returns the list of the languages used in the traces the agent receives.
func (r *HTTPReceiver) Languages() string {
	// We need to use this map because we can have several tags for a same language.
	langs := make(map[string]bool)
	str := []string{}

	r.Stats.RLock()
	for tags := range r.Stats.Stats {
		if _, ok := langs[tags.Lang]; !ok {
			str = append(str, tags.Lang)
			langs[tags.Lang] = true
		}
	}
	r.Stats.RUnlock()

	sort.Strings(str)
	return strings.Join(str, "|")
}

func traceChunksFromSpans(spans []*pb.Span) []*pb.TraceChunk {
	traceChunks := []*pb.TraceChunk{}
	byID := make(map[uint64][]*pb.Span)
	for _, s := range spans {
		// A decoded span slice may contain nil entries (e.g. v0.1 JSON `[null]`);
		// skip them rather than dereferencing s.TraceID.
		if s == nil {
			continue
		}
		byID[s.TraceID] = append(byID[s.TraceID], s)
	}
	for _, t := range byID {
		traceChunks = append(traceChunks, &pb.TraceChunk{
			Priority: int32(sampler.PriorityNone),
			Spans:    t,
			Tags:     make(map[string]string),
		})
	}
	return traceChunks
}

func traceChunksFromTraces(traces pb.Traces) []*pb.TraceChunk {
	traceChunks := make([]*pb.TraceChunk, 0, len(traces))
	for _, trace := range traces {
		traceChunks = append(traceChunks, &pb.TraceChunk{
			Priority: int32(sampler.PriorityNone),
			Spans:    trace,
			Tags:     make(map[string]string),
		})
	}

	return traceChunks
}

// normalizeDecodedPayload establishes the invariants the processing pipeline
// relies on for a decoded payload.
//
// It removes nil entries produced by legacy payload decoders: after this
// function returns, every retained chunk, span, link, event, event attribute,
// and attribute-array element is non-nil. Chunks with no remaining spans are
// dropped because they carry no processable trace.
//
// It also guarantees a non-nil Tags map on every retained chunk. The v0.7
// decoder allocates Tags only when the wire payload carries a "tags" key, while
// the v0.1/v0.4/v0.5 chunk builders always allocate one; normalizing here lets
// downstream code write chunk tags without a nil check.
func normalizeDecodedPayload(tp *pb.TracerPayload) {
	chunks := compactNonNil(tp.Chunks)
	keptChunks := chunks[:0]
	for _, chunk := range chunks {
		chunk.Spans = compactNonNil(chunk.Spans)
		if len(chunk.Spans) == 0 {
			continue
		}
		if chunk.Tags == nil {
			chunk.Tags = make(map[string]string)
		}
		for _, span := range chunk.Spans {
			span.SpanLinks = compactNonNil(span.SpanLinks)
			span.SpanEvents = compactNonNil(span.SpanEvents)
			for _, event := range span.SpanEvents {
				for key, value := range event.Attributes {
					if value == nil {
						delete(event.Attributes, key)
						continue
					}
					if value.ArrayValue != nil {
						value.ArrayValue.Values = compactNonNil(value.ArrayValue.Values)
					}
				}
			}
		}
		keptChunks = append(keptChunks, chunk)
	}
	clear(chunks[len(keptChunks):])
	tp.Chunks = keptChunks
}

func compactNonNil[T any](values []*T) []*T {
	kept := values[:0]
	for _, value := range values {
		if value != nil {
			kept = append(kept, value)
		}
	}
	clear(values[len(kept):])
	return kept
}

func getContainerTagsList(fn func(string) ([]string, error), containerID string) []string {
	if containerID == "" {
		return nil
	}
	if fn == nil {
		log.Warn("ContainerTags not configured")
		return nil
	}
	list, err := fn(containerID)
	if err != nil {
		log.Tracef("Getting container tags for ID %q: %v", containerID, err)
		return nil
	}
	log.Tracef("Getting container tags for ID %q: %v", containerID, list)
	return list
}

// getContainerTags returns container and orchestrator tags belonging to containerID. If containerID
// is empty or no tags are found, an empty string is returned.
func getContainerTags(fn func(string) ([]string, error), containerID string) string {
	ctags := getContainerTagsList(fn, containerID)
	return strings.Join(ctags, ",")
}

// getMediaType attempts to return the media type from the Content-Type MIME header. If it fails
// it returns the default media type "application/json".
func getMediaType(req *http.Request) string {
	mt, _, err := mime.ParseMediaType(req.Header.Get("Content-Type"))
	if err != nil {
		log.Debugf(`Error parsing media type: %v, assuming "application/json"`, err)
		return "application/json"
	}
	return mt
}

// normalizeHTTPHeader takes a raw string and normalizes the value to be compatible
// with an HTTP header value.
func normalizeHTTPHeader(val string) string {
	val = strings.ReplaceAll(val, "\r\n", "_")
	val = strings.ReplaceAll(val, "\r", "_")
	val = strings.ReplaceAll(val, "\n", "_")
	return val
}
