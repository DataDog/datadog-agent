// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package httpimpl

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"testing/iotest"
	"testing/synctest"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protowire"

	"github.com/DataDog/datadog-agent/comp/core/config"
	logmock "github.com/DataDog/datadog-agent/comp/core/log/mock"
	taggerimpl "github.com/DataDog/datadog-agent/comp/core/tagger/impl"
	taggermock "github.com/DataDog/datadog-agent/comp/core/tagger/mock"
	telemetry "github.com/DataDog/datadog-agent/comp/core/telemetry/def"
	telemetrymock "github.com/DataDog/datadog-agent/comp/core/telemetry/mock"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	workloadmetaimpl "github.com/DataDog/datadog-agent/comp/core/workloadmeta/impl"
	compdef "github.com/DataDog/datadog-agent/comp/def"
	"github.com/DataDog/datadog-agent/comp/dogstatsd/http/impl/internal/spool"
	"github.com/DataDog/datadog-agent/comp/dogstatsd/http/impl/internal/stream"
	"github.com/DataDog/datadog-agent/comp/dogstatsd/http/impl/internal/tracker"
	filterlistimpl "github.com/DataDog/datadog-agent/comp/filterlist/impl"
	"github.com/DataDog/datadog-agent/pkg/metrics"
	pb "github.com/DataDog/datadog-agent/pkg/proto/pbgo/dogstatsdhttp"
)

// newFakeTagger builds a mock tagger without fx. SetupFakeTagger cannot be used
// by a test running inside a synctest bubble: it starts an fx app, and
// workloadmeta's OnStart hook reaches the process-global context in
// pkg/util/common, whose Done channel is created lazily and would then belong to
// whichever bubble touched it first, which is fatal for every later user.
func newFakeTagger(t *testing.T) taggermock.Mock {
	cfg := config.NewMock(t)
	lg := logmock.New(t)

	// The lifecycle is deliberately never started, so that hook never runs.
	wmeta := workloadmetaimpl.NewWorkloadMetaMock(workloadmetaimpl.Dependencies{
		Lc:     compdef.NewTestLifecycle(t),
		Log:    lg,
		Config: cfg,
		Params: workloadmeta.NewParams(),
	})

	return taggerimpl.NewMock(taggerimpl.MockRequires{
		Config:       cfg,
		WorkloadMeta: wmeta,
		Log:          lg,
		Telemetry:    telemetrymock.New(t),
	}).Comp
}

// drainingSerializer consumes the iterators the way the real serializer does, so
// that a payload which reaches the serializer is fully decoded.
type drainingSerializer struct {
	series []*metrics.Serie
}

func (s *drainingSerializer) SendIterableSeries(source metrics.SerieSource) error {
	for source.MoveNext() {
		s.series = append(s.series, source.Current())
	}
	return nil
}

func (s *drainingSerializer) SendSketch(metrics.SketchesSource) error {
	return nil
}

type handlerFixture struct {
	handler http.Handler
	out     *drainingSerializer
	tlm     telemetry.Mock
}

func newHandlerFixture(t *testing.T, maxPayloadSize int64) *handlerFixture {
	t.Helper()

	out := &drainingSerializer{}
	tlm := telemetrymock.New(t)

	return &handlerFixture{
		handler: &seriesHandler{handlerBase{
			log:            logmock.New(t),
			tagger:         newFakeTagger(t),
			hostname:       "default",
			filterList:     filterlistimpl.NewNoopFilterList(),
			out:            out,
			tlm:            newTelemetryStore(tlm).forEndpoint("series"),
			maxPayloadSize: maxPayloadSize,
		}},
		out: out,
		tlm: tlm,
	}
}

func (f *handlerFixture) post(t *testing.T, body io.Reader) *httptest.ResponseRecorder {
	t.Helper()

	req := httptest.NewRequest(http.MethodPost, "/series", body)
	req.Header = http.Header{"X-Dsd-Ld": {"123456789"}}

	w := httptest.NewRecorder()
	f.handler.ServeHTTP(w, req)
	return w
}

// requestCount returns the value of the requests counter for the given endpoint
// and status, or zero if the handler never touched it.
func requestCount(t *testing.T, tlm telemetry.Mock, endpoint, status string) float64 {
	t.Helper()

	found, err := tlm.GetCountMetric(telemetrySubsystem, "requests")
	require.NoError(t, err)

	for _, metric := range found {
		tags := metric.Tags()
		if tags["endpoint"] == endpoint && tags["status"] == status {
			return metric.Value()
		}
	}
	return 0
}

func TestHandlerPayloadSizeLimit(t *testing.T) {
	t.Run("payload under the limit is accepted", func(t *testing.T) {
		f := newHandlerFixture(t, 256<<10)
		body, err := seriesTestPayload().MarshalVT()
		require.NoError(t, err)

		require.Equal(t, http.StatusOK, f.post(t, bytes.NewReader(body)).Code)
		require.Len(t, f.out.series, 3)
		require.Equal(t, 1.0, requestCount(t, f.tlm, "series", "ok"))
		require.Zero(t, requestCount(t, f.tlm, "series", "too_large"))
	})

	t.Run("payload over the limit is rejected with 413", func(t *testing.T) {
		f := newHandlerFixture(t, 1024)
		// The body never has to be a valid payload: the read fails before it is
		// ever unmarshalled.
		body := bytes.Repeat([]byte("x"), 2048)

		w := f.post(t, bytes.NewReader(body))
		require.Equal(t, http.StatusRequestEntityTooLarge, w.Code)
		require.Contains(t, w.Body.String(), "payload exceeds the 1024 byte limit")
		require.Empty(t, f.out.series)

		require.Equal(t, 1.0, requestCount(t, f.tlm, "series", "too_large"))
		require.Zero(t, requestCount(t, f.tlm, "series", "ok"))
		require.Zero(t, requestCount(t, f.tlm, "series", "parse_error"))
	})
}

// unsized hides the length of a body, as a chunked request does.
func unsized(b []byte) io.Reader {
	return io.MultiReader(bytes.NewReader(b))
}

func TestHandlerBody(t *testing.T) {
	payload, err := seriesTestPayload().MarshalVT()
	require.NoError(t, err)

	t.Run("bytes read are counted", func(t *testing.T) {
		f := newHandlerFixture(t, 256<<10)
		require.Equal(t, http.StatusOK, f.post(t, unsized(payload)).Code)

		found, err := f.tlm.GetCountMetric(telemetrySubsystem, "request_bytes")
		require.NoError(t, err)
		require.Len(t, found, 1)
		require.Equal(t, float64(len(payload)), found[0].Value())
	})

	t.Run("an unsized body over the limit is rejected with 413", func(t *testing.T) {
		f := newHandlerFixture(t, 1024)
		// The skipped leading field takes the read past the limit before the
		// message is reached.
		body := protowire.AppendTag(nil, 100, protowire.BytesType)
		body = protowire.AppendBytes(body, make([]byte, 2048))
		w := f.post(t, unsized(append(body, payload...)))
		require.Equal(t, http.StatusRequestEntityTooLarge, w.Code)
		require.Equal(t, 1.0, requestCount(t, f.tlm, "series", "too_large"))
	})

	t.Run("a message over the limit is rejected with 413", func(t *testing.T) {
		f := newHandlerFixture(t, 1024)
		body := protowire.AppendTag(nil, 3, protowire.BytesType)
		body = protowire.AppendVarint(body, 2048)

		w := f.post(t, bytes.NewReader(body))
		require.Equal(t, http.StatusRequestEntityTooLarge, w.Code)
		require.Contains(t, w.Body.String(), "payload exceeds the 1024 byte limit")
		require.Equal(t, 1.0, requestCount(t, f.tlm, "series", "too_large"))
		require.Zero(t, requestCount(t, f.tlm, "series", "parse_error"))
	})

	t.Run("a read error is reported as such", func(t *testing.T) {
		f := newHandlerFixture(t, 1024)
		w := f.post(t, io.MultiReader(bytes.NewReader(payload[:10]), iotest.ErrReader(errors.New("broken"))))
		require.Equal(t, http.StatusBadRequest, w.Code)
		require.Contains(t, w.Body.String(), "error reading body: broken")
		require.Equal(t, 1.0, requestCount(t, f.tlm, "series", "read_error"))
	})
}

// blockingSerializer parks every series request until release is closed, so a
// test can hold a known number of requests in flight.
type blockingSerializer struct {
	release chan struct{}
}

func (s *blockingSerializer) SendIterableSeries(source metrics.SerieSource) error {
	<-s.release
	for source.MoveNext() {
	}
	return nil
}

func (s *blockingSerializer) SendSketch(metrics.SketchesSource) error {
	return nil
}

// concurrencyFixture holds a series and a sketches handler sharing one
// semaphore, which is what makes the limit process-wide rather than per-endpoint.
type concurrencyFixture struct {
	series   http.Handler
	sketches http.Handler
	out      *blockingSerializer
	tlm      telemetry.Mock
}

func newConcurrencyFixture(t *testing.T, maxConcurrent int) *concurrencyFixture {
	t.Helper()

	out := &blockingSerializer{release: make(chan struct{})}
	tlm := telemetrymock.New(t)
	store := newTelemetryStore(tlm)
	fakeTagger := newFakeTagger(t)
	sem := newSemaphore(maxConcurrent)

	base := func(endpoint string) handlerBase {
		return handlerBase{
			log:        logmock.New(t),
			tagger:     fakeTagger,
			hostname:   "default",
			filterList: filterlistimpl.NewNoopFilterList(),
			out:        out,
			tlm:        store.forEndpoint(endpoint),
			sem:        sem,
		}
	}

	return &concurrencyFixture{
		series:   &seriesHandler{base("series")},
		sketches: &sketchesHandler{base("sketches")},
		out:      out,
		tlm:      tlm,
	}
}

func (f *concurrencyFixture) post(h http.Handler, body []byte) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(body))
	req.Header = http.Header{"X-Dsd-Ld": {"123456789"}}

	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

// hold starts a request and returns once it has parked in the serializer, so its
// slot is taken by the time the caller looks at it.
func (f *concurrencyFixture) hold(h http.Handler, body []byte) <-chan *httptest.ResponseRecorder {
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- f.post(h, body) }()
	synctest.Wait()
	return done
}

// Each case runs in a synctest bubble. A request that is wrongly admitted parks
// in the serializer, leaving every goroutine in the bubble blocked, which
// synctest reports at once as a deadlock instead of letting the test hang.
func TestHandlerConcurrencyLimit(t *testing.T) {
	body, err := seriesTestPayload().MarshalVT()
	require.NoError(t, err)

	t.Run("a request beyond the limit is refused with 503", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			f := newConcurrencyFixture(t, 1)
			held := f.hold(f.series, body) // takes the only slot

			w := f.post(f.series, body)
			require.Equal(t, http.StatusServiceUnavailable, w.Code)
			require.Equal(t, 1.0, requestCount(t, f.tlm, "series", "overloaded"))

			close(f.out.release)
			require.Equal(t, http.StatusOK, (<-held).Code)
		})
	})

	t.Run("the limit spans endpoints", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			f := newConcurrencyFixture(t, 1)
			held := f.hold(f.series, body)

			// A different endpoint, but the same single slot is taken. The body
			// is refused before it is read, so it need not be a sketch payload.
			w := f.post(f.sketches, nil)
			require.Equal(t, http.StatusServiceUnavailable, w.Code)
			require.Equal(t, 1.0, requestCount(t, f.tlm, "sketches", "overloaded"))
			require.Zero(t, requestCount(t, f.tlm, "series", "overloaded"))

			close(f.out.release)
			require.Equal(t, http.StatusOK, (<-held).Code)
		})
	})

	t.Run("a slot is returned once the request completes", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			f := newConcurrencyFixture(t, 1)
			close(f.out.release) // nothing blocks

			for range 3 {
				require.Equal(t, http.StatusOK, f.post(f.series, body).Code)
			}
			require.Equal(t, 3.0, requestCount(t, f.tlm, "series", "ok"))
			require.Zero(t, requestCount(t, f.tlm, "series", "overloaded"))
		})
	})

	t.Run("a limit of zero disables the cap", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			f := newConcurrencyFixture(t, 0)

			const requests = 4
			done := make(chan *httptest.ResponseRecorder, requests)
			for range requests {
				go func() { done <- f.post(f.series, body) }()
			}
			// All four park in the serializer at once. Under a limit of 1 only
			// the first would have got this far, and the rest would answer 503.
			synctest.Wait()

			close(f.out.release)
			for range requests {
				require.Equal(t, http.StatusOK, (<-done).Code)
			}
			require.Zero(t, requestCount(t, f.tlm, "series", "overloaded"))
		})
	})
}

// parseBody parses body as a request body of the pass-through endpoints.
func parseBody(r *stream.Reader, body []byte) error {
	if err := parsePayload(r, bufio.NewReader(bytes.NewReader(body)), len(body)); err != nil {
		return err
	}
	return requireHistoricColumns(r)
}

func TestParsePayload(t *testing.T) {
	metricData := func(t *testing.T) []byte {
		b, err := seriesTestPayload().MetricData.MarshalVT()
		require.NoError(t, err)
		return b
	}
	frame := func(md []byte) []byte {
		b := protowire.AppendTag(nil, 3, protowire.BytesType)
		return protowire.AppendBytes(b, md)
	}
	numMetrics := func(r *stream.Reader) int {
		n := 0
		for r.NextMetric() {
			n++
		}
		return n
	}

	t.Run("one message", func(t *testing.T) {
		var r stream.Reader
		require.NoError(t, parseBody(&r, frame(metricData(t))))
		require.Equal(t, 3, numMetrics(&r))
		require.NoError(t, r.Err())
	})

	t.Run("metadata first", func(t *testing.T) {
		b, err := (&pb.Payload{Metadata: &pb.Metadata{Tags: []string{"a"}}}).MarshalVT()
		require.NoError(t, err)
		var r stream.Reader
		require.NoError(t, parseBody(&r, append(b, frame(metricData(t))...)))
		require.Equal(t, 3, numMetrics(&r))
		require.NoError(t, r.Err())
	})

	errorCases := map[string]func(t *testing.T) []byte{
		"empty body": func(*testing.T) []byte {
			return nil
		},
		"second message": func(t *testing.T) []byte {
			return append(frame(metricData(t)), frame(metricData(t))...)
		},
		"metadata": func(t *testing.T) []byte {
			b, err := (&pb.Payload{Metadata: &pb.Metadata{Tags: []string{"a"}}}).MarshalVT()
			require.NoError(t, err)
			return append(frame(metricData(t)), b...)
		},
		"malformed metric data": func(*testing.T) []byte {
			return frame([]byte{0x0a, 5, 'a'})
		},
		"truncated message": func(t *testing.T) []byte {
			b := frame(metricData(t))
			return b[:len(b)-1]
		},
	}
	for name, body := range errorCases {
		t.Run(name, func(t *testing.T) {
			var r stream.Reader
			require.Error(t, parseBody(&r, body(t)))
		})
	}

	missingCases := map[string]func(md *pb.MetricData){
		"timestamps": func(md *pb.MetricData) { md.Timestamps = nil },
		"intervals":  func(md *pb.MetricData) { md.Intervals = nil },
	}
	for col, drop := range missingCases {
		t.Run("missing "+col, func(t *testing.T) {
			md := seriesTestPayload().MetricData
			drop(md)
			b, err := md.MarshalVT()
			require.NoError(t, err)
			var r stream.Reader
			require.EqualError(t, parseBody(&r, frame(b)), "malformed metric data: missing required field "+col)
		})
	}
}

const aggregatePath = "/dogstatsd/aggregate/0f8fad5b-d9cb-469f-a165-70867728950e/1700000000/10/0"

// aggregateTestPayload is a client payload with a count and a mergeable gauge.
func aggregateTestPayload() *pb.Payload {
	return &pb.Payload{
		MetricData: &pb.MetricData{
			DictNameStr: []byte("\x03foo\x03bar"),
			DictTagStr:  []byte("\x01a"),
			DictTagsets: []int64{1, 1},
			Types:       []uint64{0x2011, 0x2018},
			NameRefs:    []int64{1, 1},
			TagsetRefs:  []int64{1, 0},
			ValsSint64:  []int64{5, 7},
			ValsUint64:  []uint64{250},
		},
	}
}

// aggregateClient and aggregateTS are the client and window of aggregatePath.
const (
	aggregateClient = "0f8fad5b-d9cb-469f-a165-70867728950e"
	aggregateTS     = 1700000000
)

type aggregateFixture struct {
	mux     *http.ServeMux
	tlm     telemetry.Mock
	sem     semaphore
	spool   *spool.Spool
	tracker *tracker.Tracker
}

// newAggregateFixture returns a handler with a spool of spoolCapacity bytes,
// where the window of aggregatePath is open, and a tracker that holds a single
// payload.
func newAggregateFixture(t *testing.T, maxPayloadSize int64, spoolCapacity uint64) *aggregateFixture {
	t.Helper()
	sp, err := spool.New(t.TempDir(), spool.Options{Capacity: spoolCapacity})
	require.NoError(t, err)
	t.Cleanup(func() { sp.Close() })
	require.NoError(t, sp.OpenWindow(aggregateTS))
	tr, err := tracker.New(1, 1)
	require.NoError(t, err)
	f := &aggregateFixture{
		mux:     http.NewServeMux(),
		tlm:     telemetrymock.New(t),
		sem:     newSemaphore(1),
		spool:   sp,
		tracker: tr,
	}
	f.mux.Handle(aggregateURLPattern, &aggregateHandler{
		handlerBase: handlerBase{
			log:            logmock.New(t),
			tagger:         newFakeTagger(t),
			hostname:       "default",
			filterList:     filterlistimpl.NewNoopFilterList(),
			tlm:            newTelemetryStore(f.tlm).forEndpoint("aggregate"),
			sem:            f.sem,
			maxPayloadSize: maxPayloadSize,
		},
		spool:   sp,
		tracker: tr,
	})
	return f
}

// trackerState probes the tracker of f for the payload of aggregatePath, and
// returns "in flight", "pending" or "untracked".
func (f *aggregateFixture) trackerState(t *testing.T) string {
	t.Helper()
	// the tracker holds a single payload
	err := f.tracker.Track(aggregateClient, aggregateTS, 1)
	if err == nil {
		return "untracked"
	}
	require.ErrorIs(t, err, tracker.ErrFull)
	if errors.Is(f.tracker.Track(aggregateClient, aggregateTS, 0), tracker.ErrInProgress) {
		return "in flight"
	}
	return "pending"
}

// payloads closes the window of aggregatePath and returns the names of its
// payloads, as <client>.<seq>.
func (f *aggregateFixture) payloads(t *testing.T) []string {
	t.Helper()
	w, err := f.spool.CloseWindow(aggregateTS)
	require.NoError(t, err)
	payloads, err := w.Payloads()
	require.NoError(t, err)
	var names []string
	for _, p := range payloads {
		names = append(names, p.Client()+"."+strconv.FormatUint(p.Seq(), 10))
	}
	return names
}

func (f *aggregateFixture) post(path string, header http.Header, body []byte) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
	req.Header = header
	w := httptest.NewRecorder()
	f.mux.ServeHTTP(w, req)
	return w
}

func marshal(t *testing.T, p *pb.Payload) []byte {
	t.Helper()
	b, err := p.MarshalVT()
	require.NoError(t, err)
	return b
}

func TestAggregateHandler(t *testing.T) {
	t.Run("accepted", func(t *testing.T) {
		f := newAggregateFixture(t, 1024, 1<<20)
		w := f.post(aggregatePath, http.Header{"X-Dsd-Ld": {"123456789"}}, marshal(t, aggregateTestPayload()))
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		require.Equal(t, 1.0, requestCount(t, f.tlm, "aggregate", "ok"))
		require.Equal(t, []string{aggregateClient + ".0"}, f.payloads(t))
		require.Equal(t, "untracked", f.trackerState(t))
	})

	t.Run("duplicate", func(t *testing.T) {
		f := newAggregateFixture(t, 1024, 1<<20)
		body := marshal(t, aggregateTestPayload())
		require.Equal(t, http.StatusOK, f.post(aggregatePath, nil, body).Code)
		used := f.spool.Used()
		require.NotZero(t, used)

		w := f.post(aggregatePath, nil, body)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		require.Equal(t, used, f.spool.Used())
		require.Equal(t, "untracked", f.trackerState(t))
		require.Equal(t, []string{aggregateClient + ".0"}, f.payloads(t))
	})

	t.Run("in progress", func(t *testing.T) {
		f := newAggregateFixture(t, 1024, 1<<20)
		require.NoError(t, f.tracker.Track(aggregateClient, aggregateTS, 0))
		w := f.post(aggregatePath, nil, marshal(t, aggregateTestPayload()))
		require.Equal(t, http.StatusConflict, w.Code)
		require.Contains(t, w.Body.String(), "already in progress")
		require.Equal(t, 1.0, requestCount(t, f.tlm, "aggregate", "in_progress"))
		require.Empty(t, f.payloads(t))
		// the upload in progress keeps it
		require.Equal(t, "in flight", f.trackerState(t))
	})

	t.Run("tracker full", func(t *testing.T) {
		f := newAggregateFixture(t, 1024, 1<<20)
		require.NoError(t, f.tracker.Track(aggregateClient, aggregateTS, 1))
		w := f.post(aggregatePath, nil, marshal(t, aggregateTestPayload()))
		require.Equal(t, http.StatusServiceUnavailable, w.Code)
		require.Contains(t, w.Body.String(), "too many tracked payloads")
		require.Equal(t, 1.0, requestCount(t, f.tlm, "aggregate", "tracker_full"))
		require.Empty(t, f.payloads(t))
	})

	spoolRejected := map[string]struct {
		capacity uint64
		prepare  func(t *testing.T, f *aggregateFixture)
		path     string
		code     int
		status   string
		msg      string
		tracked  string
	}{
		"window not open": {
			path: "/dogstatsd/aggregate/0f8fad5b-d9cb-469f-a165-70867728950e/1700000010/10/0",
			code: http.StatusUnprocessableEntity, status: "window_not_open", msg: "window not open",
			tracked: "untracked",
		},
		"larger than the spool": {
			capacity: 10,
			code:     http.StatusRequestEntityTooLarge, status: "too_large", msg: "payload larger than the spool",
			tracked: "untracked",
		},
		"spool full": {
			capacity: 1000,
			prepare: func(t *testing.T, f *aggregateFixture) {
				// leaves one byte
				tmp, err := f.spool.CreateTmp("0f8fad5b-d9cb-469f-a165-70867728950e")
				require.NoError(t, err)
				_, err = tmp.Write(make([]byte, 999))
				require.NoError(t, err)
				require.NoError(t, tmp.Commit(aggregateTS, 1))
			},
			code: http.StatusServiceUnavailable, status: "spool_full", msg: "spool full",
			tracked: "pending",
		},
		"spool error": {
			prepare: func(t *testing.T, f *aggregateFixture) { require.NoError(t, f.spool.Close()) },
			code:    http.StatusInternalServerError, status: "spool_error", msg: "error storing payload",
			tracked: "pending",
		},
	}
	for name, c := range spoolRejected {
		t.Run(name, func(t *testing.T) {
			capacity := c.capacity
			if capacity == 0 {
				capacity = 1 << 20
			}
			f := newAggregateFixture(t, 1024, capacity)
			if c.prepare != nil {
				c.prepare(t, f)
			}
			path := c.path
			if path == "" {
				path = aggregatePath
			}
			w := f.post(path, nil, marshal(t, aggregateTestPayload()))
			require.Equal(t, c.code, w.Code)
			require.Contains(t, w.Body.String(), c.msg)
			require.Equal(t, 1.0, requestCount(t, f.tlm, "aggregate", c.status))
			require.Zero(t, requestCount(t, f.tlm, "aggregate", "ok"))
			require.Equal(t, c.tracked, f.trackerState(t))
		})
	}

	t.Run("overloaded", func(t *testing.T) {
		f := newAggregateFixture(t, 1024, 1<<20)
		require.True(t, f.sem.acquire())
		w := f.post(aggregatePath, nil, marshal(t, aggregateTestPayload()))
		require.Equal(t, http.StatusServiceUnavailable, w.Code)
		require.Equal(t, 1.0, requestCount(t, f.tlm, "aggregate", "overloaded"))
		require.Equal(t, "pending", f.trackerState(t))
	})

	timestamps := aggregateTestPayload()
	timestamps.MetricData.Timestamps = []int64{1700000000, 0}
	gauge := aggregateTestPayload()
	gauge.MetricData.Types[0] = 0x2013

	rejected := map[string]struct {
		path   string
		header http.Header
		body   []byte
		code   int
		status string
		msg    string
	}{
		"bad path": {
			path: "/dogstatsd/aggregate/0f8fad5b-d9cb-469f-a165-70867728950e/1700000005/10/0",
			body: marshal(t, aggregateTestPayload()),
			code: http.StatusBadRequest, status: "process_error", msg: "not a multiple of 10",
		},
		"bad origin": {
			header: http.Header{"X-Dsd-Ed": {"it-maybe"}},
			code:   http.StatusBadRequest, status: "origin_error", msg: "origin detection error",
		},
		"empty body": {
			code: http.StatusBadRequest, status: "read_error", msg: "error reading body: EOF",
		},
		"too large": {
			body: bytes.Repeat([]byte("x"), 2048),
			code: http.StatusRequestEntityTooLarge, status: "too_large", msg: "payload exceeds the 1024 byte limit",
		},
		"second message": {
			body: append(marshal(t, aggregateTestPayload()), marshal(t, aggregateTestPayload())...),
			code: http.StatusBadRequest, status: "parse_error", msg: "unexpected data after payload",
		},
		"timestamps": {
			body: marshal(t, timestamps),
			code: http.StatusBadRequest, status: "process_error", msg: "unexpected column timestamps",
		},
		"gauge": {
			body: marshal(t, gauge),
			code: http.StatusBadRequest, status: "process_error", msg: "metric type Gauge is not accepted",
		},
	}
	for name, c := range rejected {
		t.Run(name, func(t *testing.T) {
			f := newAggregateFixture(t, 1024, 1<<20)
			path := c.path
			if path == "" {
				path = aggregatePath
			}
			w := f.post(path, c.header, c.body)
			require.Equal(t, c.code, w.Code)
			require.Contains(t, w.Body.String(), c.msg)
			require.Equal(t, 1.0, requestCount(t, f.tlm, "aggregate", c.status))
			require.Zero(t, requestCount(t, f.tlm, "aggregate", "ok"))
			require.Empty(t, f.payloads(t))
			require.Equal(t, "untracked", f.trackerState(t))
		})
	}

	t.Run("unrouted", func(t *testing.T) {
		f := newAggregateFixture(t, 1024, 1<<20)
		w := f.post("/dogstatsd/aggregate/0f8fad5b-d9cb-469f-a165-70867728950e/1700000000/10", nil, nil)
		require.Equal(t, http.StatusNotFound, w.Code)
	})
}
