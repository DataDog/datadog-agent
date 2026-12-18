// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

// Package tracker tracks the payloads of the DogStatsD HTTP aggregation
// endpoint that are being uploaded, or whose upload is expected to be retried.
package tracker

import (
	"errors"
	"fmt"
	"sync"
	"time"
)

var (
	// ErrInProgress is returned by Track while another upload of the payload
	// is in progress.
	ErrInProgress = errors.New("payload upload already in progress")
	// ErrFull is wrapped by the errors of Track when tracking the payload would
	// exceed a limit.
	ErrFull = errors.New("too many tracked payloads")
)

type state uint8

const (
	// inFlight payloads are being uploaded.
	inFlight state = iota
	// pending payloads are not being uploaded, and are expected to be retried.
	pending
)

// payload identifies a payload within its window.
type payload struct {
	client string
	seq    uint64
}

// window holds the payloads of a window, and the channel that is closed when
// the last of them is removed, once a Wait needs it.
type window struct {
	payloads map[payload]state
	drained  chan struct{}
}

// Tracker records payloads, identified by client id, window timestamp and
// sequence number, in one of two states: in flight while an upload is in
// progress, and pending after an upload that the client is expected to retry.
// A pending payload can be tracked again, an in-flight one cannot.
//
// Payloads count toward the limits in both states. Pending payloads are kept
// until Forget. Wait waits for a window to have no payloads in either state.
//
// A Tracker is safe for concurrent use.
type Tracker struct {
	maxClients   int
	maxPerClient int

	mu      sync.Mutex
	windows map[uint64]*window
	// clients counts the payloads of each client, in every window.
	clients map[string]int
}

// New returns a tracker that holds the payloads of at most maxClients clients,
// and at most maxPerClient payloads of each.
func New(maxClients, maxPerClient int) (*Tracker, error) {
	if maxClients < 1 || maxPerClient < 1 {
		return nil, fmt.Errorf("tracker limits must be positive, got %d clients and %d payloads per client", maxClients, maxPerClient)
	}
	return &Tracker{
		maxClients:   maxClients,
		maxPerClient: maxPerClient,
		windows:      make(map[uint64]*window),
		clients:      make(map[string]int),
	}, nil
}

// Track marks the payload in flight. It returns ErrInProgress if it already is,
// and an error wrapping ErrFull if tracking a new payload would exceed a limit.
func (t *Tracker) Track(client string, ts, seq uint64) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	w := t.windows[ts]
	p := payload{client, seq}
	if w != nil {
		if st, ok := w.payloads[p]; ok {
			if st == inFlight {
				return ErrInProgress
			}
			w.payloads[p] = inFlight
			return nil
		}
	}
	n := t.clients[client]
	if n == 0 && len(t.clients) >= t.maxClients {
		return fmt.Errorf("%w: %d clients", ErrFull, t.maxClients)
	}
	if n >= t.maxPerClient {
		return fmt.Errorf("%w: %d payloads of client %s", ErrFull, t.maxPerClient, client)
	}
	if w == nil {
		w = &window{payloads: make(map[payload]state)}
		t.windows[ts] = w
	}
	w.payloads[p] = inFlight
	t.clients[client] = n + 1
	return nil
}

// Clear ends the upload of an in-flight payload, leaving the payload pending if
// retry is true, and forgetting it otherwise. Clear does nothing unless the
// payload is in flight.
func (t *Tracker) Clear(client string, ts, seq uint64, retry bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	w := t.windows[ts]
	if w == nil {
		return
	}
	p := payload{client, seq}
	if st, ok := w.payloads[p]; !ok || st != inFlight {
		return
	}
	if retry {
		w.payloads[p] = pending
		return
	}
	t.remove(ts, w, p)
}

// Forget forgets the pending payloads of the windows with a timestamp below
// threshold. In-flight payloads are kept to guard against concurrent uploads.
func (t *Tracker) Forget(threshold uint64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for ts, w := range t.windows {
		if ts >= threshold {
			continue
		}
		for p, st := range w.payloads {
			if st == pending {
				t.remove(ts, w, p)
			}
		}
	}
}

// Wait blocks until window ts has no payloads, in flight or pending, or until
// deadline, whichever comes first. It reports whether the window ran out of
// payloads before the deadline.
func (t *Tracker) Wait(ts uint64, deadline time.Time) bool {
	t.mu.Lock()
	w := t.windows[ts]
	if w == nil {
		t.mu.Unlock()
		return true
	}
	if w.drained == nil {
		w.drained = make(chan struct{})
	}
	drained := w.drained
	t.mu.Unlock()

	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	select {
	case <-drained:
		return true
	case <-timer.C:
	}
	// the window may have drained as the timer fired
	select {
	case <-drained:
		return true
	default:
		return false
	}
}

// remove deletes the payload p of window ts, w. It must be called with t.mu
// held.
func (t *Tracker) remove(ts uint64, w *window, p payload) {
	delete(w.payloads, p)
	if n := t.clients[p.client] - 1; n > 0 {
		t.clients[p.client] = n
	} else {
		delete(t.clients, p.client)
	}
	if len(w.payloads) == 0 {
		delete(t.windows, ts)
		if w.drained != nil {
			close(w.drained)
		}
	}
}
