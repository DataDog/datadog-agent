// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package httpimpl

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"time"

	log "github.com/DataDog/datadog-agent/comp/core/log/def"
	tagger "github.com/DataDog/datadog-agent/comp/core/tagger/def"
	"github.com/DataDog/datadog-agent/comp/dogstatsd/http/impl/internal/intake"
	"github.com/DataDog/datadog-agent/comp/dogstatsd/http/impl/internal/spool"
	"github.com/DataDog/datadog-agent/comp/dogstatsd/http/impl/internal/stream"
	"github.com/DataDog/datadog-agent/comp/dogstatsd/http/impl/internal/tracker"
	filterlist "github.com/DataDog/datadog-agent/comp/filterlist/def"
)

// requestCtx is the state of a request, shared by the steps that serve it.
type requestCtx struct {
	prefix string
	log    log.Component
	r      *http.Request
	writer http.ResponseWriter
	start  time.Time
	// status is the status of the response, or zero until it is sent.
	status int
}

func (ctx *requestCtx) debugf(format string, args ...any) {
	ctx.log.Debugf(ctx.prefix+format, args...)
}

func (ctx *requestCtx) respond(status int, format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	ctx.debugf("complete with status %d: %q", status, msg)
	ctx.status = status
	ctx.writer.WriteHeader(status)
	_, err := ctx.writer.Write([]byte(msg))
	if err != nil {
		ctx.debugf("failed to write response: %v", err)
	}
}

type handlerBase struct {
	log        log.Component
	tagger     tagger.Component
	hostname   string
	filterList filterlist.Component
	out        serializer
	tlm        endpointTelemetry
	sem        semaphore

	// maxPayloadSize caps the request body we are willing to buffer. Zero or
	// less disables the cap.
	maxPayloadSize int64
}

func (h *handlerBase) newRequestCtx(w http.ResponseWriter, r *http.Request) *requestCtx {
	return &requestCtx{
		prefix: fmt.Sprintf("dogstatsdhttp %q: ", r.RemoteAddr),
		log:    h.log,
		r:      r,
		writer: w,
		start:  time.Now(),
	}
}

// finish ends the request. The handler that created ctx must defer it.
func (h *handlerBase) finish(ctx *requestCtx) {
	h.tlm.requestDuration.Add(time.Since(ctx.start).Seconds())
}

func (h *handlerBase) handle(
	ctx *requestCtx,
	processPayload func(orig origin, r *stream.Reader) error,
) {
	w, r := ctx.writer, ctx.r

	// Claimed before anything else so that an overloaded server spends as little
	// as possible on a request it is going to refuse. The client is expected to
	// retry.
	if !h.sem.acquire() {
		h.tlm.requestOverloaded.Inc()
		ctx.respond(http.StatusServiceUnavailable, "too many requests")
		return
	}
	defer h.sem.release()

	origin, err := originFromHeader(r.Header, h.tagger)
	if err != nil {
		h.tlm.requestOriginError.Inc()
		ctx.respond(http.StatusBadRequest, "origin detection error: %v", err)
		return
	}

	if h.maxPayloadSize > 0 && r.ContentLength > h.maxPayloadSize {
		h.tlm.requestTooLarge.Inc()
		ctx.respond(http.StatusRequestEntityTooLarge, "payload exceeds the %d byte limit", h.maxPayloadSize)
		return
	}
	bodyReader := io.Reader(r.Body)
	if h.maxPayloadSize > 0 {
		bodyReader = http.MaxBytesReader(w, r.Body, h.maxPayloadSize)
	}
	body := &countingReader{r: bodyReader}
	var reader stream.Reader
	maxSize := int64(stream.MaxMetricData)
	if h.maxPayloadSize > 0 {
		maxSize = min(maxSize, h.maxPayloadSize)
	}
	err = parsePayload(&reader, bufio.NewReader(body), int(maxSize))
	r.Body.Close()
	h.tlm.requestBytes.Add(float64(body.n))
	if err != nil {
		_, bodyTooLarge := errors.AsType[*http.MaxBytesError](err)
		switch {
		case bodyTooLarge, errors.Is(err, stream.ErrMessageTooLarge):
			h.tlm.requestTooLarge.Inc()
			ctx.respond(http.StatusRequestEntityTooLarge, "payload exceeds the %d byte limit", maxSize)
		case errors.Is(err, os.ErrDeadlineExceeded):
			h.tlm.requestTimeout.Inc()
			ctx.respond(http.StatusRequestTimeout, "timed out reading request body")
		case errors.Is(err, stream.ErrMalformed):
			h.tlm.requestParseError.Inc()
			ctx.respond(http.StatusBadRequest, "error parsing body: %v", err)
		default:
			h.tlm.requestReadError.Inc()
			ctx.respond(http.StatusBadRequest, "error reading body: %v", err)
		}
		return
	}

	if err := processPayload(origin, &reader); err != nil {
		switch {
		case errors.Is(err, spool.ErrNotOpen):
			h.tlm.requestNotOpen.Inc()
			ctx.respond(http.StatusUnprocessableEntity, "window not open for payloads")
		case errors.Is(err, spool.ErrFull):
			h.tlm.requestSpoolFull.Inc()
			ctx.respond(http.StatusServiceUnavailable, "spool full")
		case errors.Is(err, spool.ErrTooLarge):
			h.tlm.requestTooLarge.Inc()
			ctx.respond(http.StatusRequestEntityTooLarge, "payload larger than the spool")
		case errors.Is(err, spool.ErrIO):
			h.tlm.requestSpoolError.Inc()
			h.log.Warnf("dogstatsd http: storing payload: %v", err)
			ctx.respond(http.StatusInternalServerError, "error storing payload")
		default:
			h.tlm.requestProcessError.Inc()
			ctx.respond(http.StatusBadRequest, "error processing payload: %v", err)
		}
		return
	}

	h.tlm.requestOK.Inc()
	ctx.respond(http.StatusOK, "OK")
}

// countingReader counts the bytes read from r.
type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

// parsePayload points r at the metric data of a client payload, which holds
// exactly one MetricData message, of at most maxSize bytes, with nothing after
// it. A larger message is rejected with an error wrapping stream.ErrMessageTooLarge.
func parsePayload(r *stream.Reader, in *bufio.Reader, maxSize int) error {
	if err := r.ReadPayload(in, maxSize); err != nil {
		return err
	}
	if _, err := in.Peek(1); err != io.EOF {
		if err == nil {
			return fmt.Errorf("%w: unexpected data after payload", stream.ErrMalformed)
		}
		return err
	}
	return nil
}

// requireHistoricColumns rejects a payload without the columns of historic
// metrics.
func requireHistoricColumns(r *stream.Reader) error {
	for _, c := range []stream.Column{stream.ColTimestamps, stream.ColIntervals} {
		if !r.HasColumn(c) {
			return fmt.Errorf("%w: missing required field %v", stream.ErrMalformed, c)
		}
	}
	return nil
}

type seriesHandler struct {
	handlerBase
}

func (h *seriesHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	ctx := h.newRequestCtx(w, r)
	defer h.finish(ctx)
	h.handle(ctx, func(origin origin, reader *stream.Reader) error {
		if err := requireHistoricColumns(reader); err != nil {
			return err
		}
		it := newSeriesIterator(reader, origin, h.hostname, h.filterList.GetMetricFilterList())
		err := h.out.SendIterableSeries(it)
		it.stats.report(&h.tlm)
		if err == nil {
			err = it.err
		}
		return err
	})
}

type sketchesHandler struct {
	handlerBase
}

func (h *sketchesHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	ctx := h.newRequestCtx(w, r)
	defer h.finish(ctx)
	h.handle(ctx, func(origin origin, reader *stream.Reader) error {
		if err := requireHistoricColumns(reader); err != nil {
			return err
		}
		it := newSketchIterator(reader, origin, h.hostname, h.filterList.GetMetricFilterList())
		err := h.out.SendSketch(it)
		it.stats.report(&h.tlm)
		if err == nil {
			err = it.err
		}
		return err
	})
}

// aggregateHandler receives the payloads of the aggregation endpoint, routed
// with aggregateURLPattern, and stores them in the spool.
type aggregateHandler struct {
	handlerBase
	spool   *spool.Spool
	tracker *tracker.Tracker
}

func (h *aggregateHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	ctx := h.newRequestCtx(w, r)
	defer h.finish(ctx)

	// Checked before handle claims the semaphore, as they need neither a slot
	// nor the body.
	id, err := aggregationRequestIDFromURL(r)
	if err != nil {
		h.tlm.requestProcessError.Inc()
		ctx.respond(http.StatusBadRequest, "%v", err)
		return
	}
	if err := h.tracker.Track(id.client, id.timestamp, id.seq); err != nil {
		if errors.Is(err, tracker.ErrInProgress) {
			h.tlm.requestInProgress.Inc()
			ctx.respond(http.StatusConflict, "%v", err)
		} else {
			h.tlm.requestTrackerFull.Inc()
			ctx.respond(http.StatusServiceUnavailable, "%v", err)
		}
		return
	}
	defer func() {
		h.tracker.Clear(id.client, id.timestamp, id.seq, retryable(ctx.status))
	}()

	h.handle(ctx, func(origin origin, reader *stream.Reader) error {
		// A client that missed the response to an accepted payload sends it again.
		exists, err := h.spool.Exists(spool.Timestamp(id.timestamp), id.client, id.seq)
		if err != nil || exists {
			return err
		}
		tmp, err := h.spool.CreateTmp(id.client)
		if err != nil {
			return err
		}
		defer func() {
			if err := tmp.Abort(); err != nil {
				h.log.Warnf("dogstatsd http: failed to discard payload: %v", err)
			}
		}()
		if err := intake.Process(reader, origin.getTagsWith, tmp); err != nil {
			return err
		}
		return tmp.Commit(spool.Timestamp(id.timestamp), id.seq)
	})
}

// retryable reports whether the client is expected to retry a request answered
// with status. A zero status, of a request that ended without a response, is
// retryable.
func retryable(status int) bool {
	return status == 0 || status >= 500 || status == http.StatusRequestTimeout
}
