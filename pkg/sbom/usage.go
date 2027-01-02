// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package sbom

import (
	"sync"
	"time"

	"github.com/hashicorp/golang-lru/v2/simplelru"

	"github.com/DataDog/datadog-agent/pkg/sbom/usage"
)

// maxUsageReports bounds the workloads whose latest usage report a
// UsageStream keeps, a few times the containers of a busy node, and
// maxUsageKeys the keys of those reports, twice the keys system-probe holds.
const (
	maxUsageReports = 4096
	maxUsageKeys    = 1 << 19
)

// UsageKey names the workload that a usage report covers.
type UsageKey struct {
	Kind usage.KeyKind
	ID   string // the image with usage.KeyImage, the container with usage.KeyContainer
}

// UsageKeyOf returns the key of the workload that r, a valid report, covers.
func UsageKeyOf(r *usage.Report) UsageKey {
	switch r.KeyKind {
	case usage.KeyImage:
		return UsageKey{Kind: usage.KeyImage, ID: r.ImageID}
	case usage.KeyContainer:
		return UsageKey{Kind: usage.KeyContainer, ID: r.ContainerIDs[0]}
	}
	return UsageKey{Kind: usage.KeyHost}
}

// UsageStream holds what the remote SBOM collector learns from the stream of
// usage reports of system-probe, for the sbom check: the latest report of each
// workload, and whether usage can reach the core agent, so that the check
// waits for usage only while some can come. Its methods are safe for
// concurrent use.
type UsageStream struct {
	mu       sync.Mutex
	unserved bool          // system-probe answered without the usage service
	lostAt   time.Time     // when system-probe went out of reach, zero while a stream is open
	lostFor  time.Duration // time out of reach before the open stream, since the last report

	reports *simplelru.LRU[UsageKey, *usage.Report]
	keys    int                   // keys of the reports
	changed map[UsageKey]struct{} // keys set since the check took them
	wake    chan struct{}         // one slot, which Set fills
	files   bool                  // a report of the files that ran was set
}

// makeStore makes the store of s. s.mu must be held.
func (s *UsageStream) makeStore() {
	if s.reports != nil {
		return
	}
	s.reports, _ = simplelru.NewLRU(maxUsageReports, s.evicted)
	s.changed = make(map[UsageKey]struct{})
	s.wake = make(chan struct{}, 1)
}

// evicted accounts for the report r of key, which leaves the store. s.mu must
// be held.
func (s *UsageStream) evicted(key UsageKey, r *usage.Report) {
	s.keys -= len(r.Keys)
	delete(s.changed, key)
}

// Set keeps r, a valid report, as the latest of its workload, and wakes the
// receiver of Changed. At the bounds, the reports set least recently go.
func (s *UsageStream) Set(r *usage.Report) {
	key := UsageKeyOf(r)
	s.mu.Lock()
	s.makeStore()
	if old, ok := s.reports.Peek(key); ok {
		s.keys -= len(old.Keys)
	}
	s.reports.Add(key, r)
	s.keys += len(r.Keys)
	for s.keys > maxUsageKeys && s.reports.Len() > 1 {
		s.reports.RemoveOldest()
	}
	s.changed[key] = struct{}{}
	s.files = true
	wake := s.wake
	s.mu.Unlock()

	s.signal(wake)
}

// FilesReported reports whether a report of the files that ran was set, as a
// system-probe that records files sends, and one that reports packages never
// does.
func (s *UsageStream) FilesReported() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.files
}

// ChangeAll hands every report kept to the next TakeChanged, for a receiver
// that starts after reports arrived.
func (s *UsageStream) ChangeAll() {
	s.mu.Lock()
	s.makeStore()
	for _, key := range s.reports.Keys() {
		s.changed[key] = struct{}{}
	}
	wake := s.wake
	s.mu.Unlock()

	s.signal(wake)
}

// signal wakes the receiver of Changed.
func (s *UsageStream) signal(wake chan struct{}) {
	select {
	case wake <- struct{}{}:
	default:
	}
}

// Changed returns the channel that receives a value after Set or ChangeAll. It
// holds one value, so a burst of reports wakes its receiver once.
func (s *UsageStream) Changed() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.makeStore()
	return s.wake
}

// TakeChanged returns the keys set since the last call, and those ChangeAll
// handed to it.
func (s *UsageStream) TakeChanged() []UsageKey {
	s.mu.Lock()
	defer s.mu.Unlock()
	keys := make([]UsageKey, 0, len(s.changed))
	for key := range s.changed {
		keys = append(keys, key)
	}
	clear(s.changed)
	return keys
}

// Report returns the latest report of key, nil when there is none.
func (s *UsageStream) Report(key UsageKey) *usage.Report {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.reports == nil {
		return nil
	}
	r, _ := s.reports.Peek(key)
	return r
}

// Reports returns the latest report of each workload.
func (s *UsageStream) Reports() map[UsageKey]*usage.Report {
	s.mu.Lock()
	defer s.mu.Unlock()
	reports := make(map[UsageKey]*usage.Report)
	if s.reports == nil {
		return reports
	}
	for _, key := range s.reports.Keys() {
		if r, ok := s.reports.Peek(key); ok {
			reports[key] = r
		}
	}
	return reports
}

// Forget drops the report of key.
func (s *UsageStream) Forget(key UsageKey) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.reports == nil {
		return
	}
	s.reports.Remove(key)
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

// stream holds the stream of runtime usage reports of the core agent.
var stream UsageStream

// Usage returns what the stream of runtime usage reports from system-probe
// carries, which the remote SBOM collector records and the sbom check
// consults.
func Usage() *UsageStream {
	return &stream
}
