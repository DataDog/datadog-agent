// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package sbom

import (
	"sync"
	"time"
)

// UsageStream tracks whether the runtime usage of packages can reach the core
// agent, from how the stream of usage reports the remote SBOM collector reads
// from system-probe fares, so that the sbom check waits for usage only while
// some can come. Its methods are safe for concurrent use.
type UsageStream struct {
	mu       sync.Mutex
	unserved bool          // system-probe answered without the usage service
	lostAt   time.Time     // when system-probe went out of reach, zero while a stream is open
	lostFor  time.Duration // time out of reach before the open stream, since the last report
}

// Opened records that a stream opened at now, which puts system-probe within
// reach until the stream ends. The time out of reach adds up from one stream
// to the next until a report, so that streams that system-probe rejects at once
// still run it out.
func (s *UsageStream) Opened(now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.lostAt.IsZero() {
		s.lostFor += now.Sub(s.lostAt)
		s.lostAt = time.Time{}
	}
}

// Lost records that system-probe went out of reach at now: an attempt to open
// a stream failed, or a stream ended. A loss in a row keeps the time of the
// first.
func (s *UsageStream) Lost(now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lostAt.IsZero() {
		s.lostAt = now
	}
}

// Unserved records that system-probe answered without the usage service, and
// reports whether that is news.
func (s *UsageStream) Unserved() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	news := !s.unserved
	s.unserved = true
	return news
}

// Reported records that a usage report arrived, which clears the time out of
// reach.
func (s *UsageStream) Reported() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.unserved = false
	s.lostAt = time.Time{}
	s.lostFor = 0
}

// Available reports whether usage can still come at now. It stops once
// system-probe answers without the usage service, until a report arrives, or
// once system-probe has been out of reach for wait in all since its last
// report.
func (s *UsageStream) Available(now time.Time, wait time.Duration) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	lost := !s.lostAt.IsZero() && s.lostFor+now.Sub(s.lostAt) >= wait
	return !s.unserved && !lost
}

// stream is the state of the stream of runtime usage reports of the core
// agent.
var stream UsageStream

// Usage returns the state of the stream of runtime usage reports from
// system-probe, which the remote SBOM collector records and the sbom check
// consults.
func Usage() *UsageStream {
	return &stream
}
