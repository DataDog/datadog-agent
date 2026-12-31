// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package metrics

import (
	"sync"
	"time"
	"unicode/utf8"

	"github.com/benbjohnson/clock"
)

// OverflowLabel is the source and service every key past lossMaxKeys folds into.
// Parenthesized so it does not read as, or merge with, a real source named
// "other". Issue templates read it to say the source count is a lower bound.
const OverflowLabel = "(other)"

// Bounds for the loss trackers that feed Agent Health issues (dropped logs and
// rotation loss). They record even when Agent Health is disabled and nothing ever
// reads them, so each must stay bounded on its own.
const (
	// lossQuietPeriod is how long a key must go without a new loss for its incident
	// to end, unless its tracker sets its own. An issue resolves once every key
	// behind it has gone quiet.
	lossQuietPeriod = 30 * time.Minute

	// lossMaxIncident caps the totals of an incident that never goes quiet: the
	// first loss after this long restarts its counts, so totals stay on a one-day
	// scale. The incident keeps its start time, so how long it has lasted (and the
	// severity rated on that) does not reset every day.
	lossMaxIncident = 24 * time.Hour

	// Caps keys held between two reads; source and service are unbounded user text.
	lossMaxKeys = 200

	// Caps the length of a name. Names are raw config strings (YAML, pod
	// annotations), so bounding the entry count alone does not bound memory.
	// Two names sharing a prefix this long fold into one key.
	lossMaxNameLen = 64
)

// lossKey identifies what lost data: which source and service, and for dropped logs
// also why and at which configured endpoint. Rotation loss leaves those empty.
type lossKey struct {
	source   string
	service  string
	reason   DropReason
	endpoint lossEndpoint
}

// lossEndpoint is a DropTarget without its display host.
type lossEndpoint struct {
	kind  EndpointKind
	index int
	opw   bool
}

// lossCounts is what one key lost: count is log lines for dropped logs and rotations
// for rotation loss; bytes is the data lost.
type lossCounts struct {
	count int64
	bytes int64
}

func (c lossCounts) empty() bool {
	return c.count <= 0 && c.bytes <= 0
}

// lossEntry is one key's current incident: when it started, what it lost since
// countsSinceNano (at most lossMaxIncident ago), and the host its endpoint last
// had, for display. losses counts the adds since countsSinceNano, with the adds
// that land within the tracker's mergeWindow of mergeStartNano counted once.
type lossEntry struct {
	counts          lossCounts
	losses          int64
	startNano       int64
	countsSinceNano int64
	mergeStartNano  int64
	lastLossNano    int64
	host            string
}

func (e *lossEntry) quiet(nowNano int64, period time.Duration) bool {
	return nowNano-e.lastLossNano >= int64(period)
}

// lossSummary is one key's ongoing incident.
type lossSummary struct {
	key         lossKey
	host        string
	counts      lossCounts
	losses      int64
	startedAt   time.Time
	countsSince time.Time
	lastLossAt  time.Time
}

// lossTracker holds one incident per key. Bounded without a reader: at most
// lossMaxKeys entries plus the overflow keys, each a fixed size.
type lossTracker struct {
	mu  sync.Mutex
	clk clock.Clock
	// quiet is how long a key must go without a new loss for its incident to end.
	quiet time.Duration
	// mergeWindow groups the losses one key records close together: every add
	// within mergeWindow of the first add in its group counts as one loss in
	// lossEntry.losses. Zero counts every add. counts is never merged.
	mergeWindow time.Duration
	// overflow maps a key that does not fit under lossMaxKeys to the key it folds
	// into. It must return a key from a small, fixed set.
	overflow func(lossKey) lossKey
	entries  map[lossKey]*lossEntry
	// evictScans counts evictQuietLocked calls; tests read it.
	evictScans int
}

func newLossTracker(clk clock.Clock, overflow func(lossKey) lossKey) *lossTracker {
	return &lossTracker{
		clk:      clk,
		quiet:    lossQuietPeriod,
		overflow: overflow,
		entries:  make(map[lossKey]*lossEntry),
	}
}

// add records one loss. Callers bound the names in key first.
func (t *lossTracker) add(key lossKey, counts lossCounts) {
	if counts.empty() {
		return
	}
	nowNano := t.clk.Now().UnixNano()

	t.mu.Lock()
	defer t.mu.Unlock()
	evicted := false
	t.addLocked(key, counts, "", nowNano, &evicted)
}

// addAll records several losses that happened at once (one dropped payload) under
// a single lock acquisition, at an endpoint whose display host is host. Callers
// bound the names in each key first.
func (t *lossTracker) addAll(losses map[lossKey]lossCounts, host string) {
	if len(losses) == 0 {
		return
	}
	nowNano := t.clk.Now().UnixNano()

	t.mu.Lock()
	defer t.mu.Unlock()
	// One batch shares one nowNano, so one scan frees everything a later key in the
	// batch could free; scanning per new key is O(keys in batch x lossMaxKeys).
	evicted := false
	for key, counts := range losses {
		if !counts.empty() {
			t.addLocked(key, counts, host, nowNano, &evicted)
		}
	}
}

func (t *lossTracker) addLocked(key lossKey, counts lossCounts, host string, nowNano int64, evicted *bool) {
	entry, ok := t.entries[key]
	if !ok {
		if len(t.entries) >= lossMaxKeys && !*evicted {
			// Keys that went quiet hold no incident; free them before folding a new
			// key into the overflow. Nothing else frees them without a reader.
			t.evictQuietLocked(nowNano)
			*evicted = true
		}
		if len(t.entries) >= lossMaxKeys {
			key = t.overflow(key)
			entry, ok = t.entries[key]
		}
		if !ok {
			entry = &lossEntry{startNano: nowNano, countsSinceNano: nowNano}
			t.entries[key] = entry
		}
	}

	switch {
	case entry.lastLossNano == 0:
	case entry.quiet(nowNano, t.quiet):
		// A key that went quiet starts a new incident.
		*entry = lossEntry{startNano: nowNano, countsSinceNano: nowNano}
	case nowNano-entry.countsSinceNano >= int64(lossMaxIncident):
		// The incident goes on; only its totals restart.
		entry.counts = lossCounts{}
		entry.losses = 0
		entry.mergeStartNano = 0
		entry.countsSinceNano = nowNano
	}
	if entry.mergeStartNano == 0 || nowNano-entry.mergeStartNano >= int64(t.mergeWindow) {
		entry.losses++
		entry.mergeStartNano = nowNano
	}
	entry.counts.count += counts.count
	entry.counts.bytes += counts.bytes
	entry.lastLossNano = nowNano
	entry.host = host
}

// endWhere ends the incidents of every key that matches. The next loss under such
// a key starts a new incident.
func (t *lossTracker) endWhere(match func(lossKey) bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for key := range t.entries {
		if match(key) {
			delete(t.entries, key)
		}
	}
}

func (t *lossTracker) evictQuietLocked(nowNano int64) {
	t.evictScans++
	for key, entry := range t.entries {
		if entry.quiet(nowNano, t.quiet) {
			delete(t.entries, key)
		}
	}
}

// collectAndPrune returns one summary per ongoing incident, in no particular order,
// and drops the keys that went quiet, so a quiet agent returns to an empty tracker.
func (t *lossTracker) collectAndPrune() []lossSummary {
	nowNano := t.clk.Now().UnixNano()

	t.mu.Lock()
	defer t.mu.Unlock()

	summaries := make([]lossSummary, 0, len(t.entries))
	for key, entry := range t.entries {
		if entry.quiet(nowNano, t.quiet) || entry.counts.empty() {
			delete(t.entries, key)
			continue
		}
		summaries = append(summaries, lossSummary{
			key:         key,
			host:        entry.host,
			counts:      entry.counts,
			losses:      entry.losses,
			startedAt:   time.Unix(0, entry.startNano),
			countsSince: time.Unix(0, entry.countsSinceNano),
			lastLossAt:  time.Unix(0, entry.lastLossNano),
		})
	}
	return summaries
}

func (t *lossTracker) reset() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.entries = make(map[lossKey]*lossEntry)
}

// lossCutMark ends a name boundNameTo cut, so a reader can tell it was cut. It
// matches the issue templates' own ellipsis.
const lossCutMark = "..."

// boundNameTo caps a name at maxLen runes, cutting on a rune boundary and ending a
// cut name with lossCutMark. The result stays within maxLen, so the templates,
// which sanitize to the same bound, render it as is.
func boundNameTo(name string, maxLen int) string {
	if utf8.RuneCountInString(name) <= maxLen {
		return name
	}
	return string([]rune(name)[:maxLen-len(lossCutMark)]) + lossCutMark
}
