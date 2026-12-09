// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package quota enforces log quotas delivered over Remote Config in the logs pipeline.
package quota

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	telemetry "github.com/DataDog/datadog-agent/comp/core/telemetry/def"
	"github.com/DataDog/datadog-agent/comp/logs-library/metrics"
	"github.com/DataDog/datadog-agent/pkg/logs/message"
)

var defaultEnforcer = NewEnforcer()

// Default returns the process-wide enforcer consulted by the logs processor.
func Default() *Enforcer {
	return defaultEnforcer
}

type quotaStats struct {
	droppedEvents atomic.Int64
	droppedBytes  atomic.Int64
	lastDrop      atomic.Int64

	tlmEvents telemetry.SimpleCounter
	tlmBytes  telemetry.SimpleCounter
}

type configEntry struct {
	quotas   []*quota
	rejected []rejectedQuota
	err      error
}

// ruleSet holds the unexpired quotas and the earliest of their deadlines.
type ruleSet struct {
	quotas     []*quota
	exprIdx    []int
	nextExpiry time.Time
	local      *hostView // nil when no host tags are known
	// hostname is the agent's, which the encoder sends with every log that has no hostname of its own.
	hostname string
	// hostTag is host:<hostname>, lowercase.
	hostTag    string
	usesSource bool
	usesHost   bool // a quota names host:
	exprLeaves map[string]bool
}

// hostView is what local logs must still carry for each quota once the host's tags are removed.
type hostView struct {
	hostname string
	// full is the index of the first plain quota the host tags satisfy alone, or len(quotas).
	full     int
	residual [][]string
	// hostMask[i] has a bit set for each leaf of expression quota i that the host supplies.
	hostMask []uint16
}

func newRuleSet(quotas []*quota, now time.Time, hostname string, hostTags []string) *ruleSet {
	rs := &ruleSet{}
	for _, q := range quotas {
		if q.expired(now) {
			continue
		}
		tags := q.tags
		if q.expr != nil {
			rs.exprIdx = append(rs.exprIdx, len(rs.quotas))
			tags = q.expr.leaves
			if rs.exprLeaves == nil {
				rs.exprLeaves = map[string]bool{}
			}
			for _, l := range tags {
				rs.exprLeaves[l] = true
			}
		}
		for _, t := range tags {
			rs.usesSource = rs.usesSource || strings.HasPrefix(t, "source:")
			rs.usesHost = rs.usesHost || strings.HasPrefix(t, "host:")
		}
		rs.quotas = append(rs.quotas, q)
		if rs.nextExpiry.IsZero() || q.deadline.Before(rs.nextExpiry) {
			rs.nextExpiry = q.deadline
		}
	}
	if len(hostTags) > 0 {
		rs.local = newHostView(rs.quotas, hostname, hostTags)
	}
	rs.hostname = hostname
	if hostname != "" {
		rs.hostTag = "host:" + asciiLower(hostname)
	}
	return rs
}

// namesLeaf reports whether any of tags is a leaf of an expression quota.
func (rs *ruleSet) namesLeaf(tags []string) bool {
	for _, t := range tags {
		if lookupLower(rs.exprLeaves, t) {
			return true
		}
	}
	return false
}

// newHostView expects hostTags sorted and lowercase.
func newHostView(quotas []*quota, hostname string, hostTags []string) *hostView {
	n := 0
	for _, q := range quotas {
		n += len(q.tags)
	}
	flat := make([]string, 0, n)
	hv := &hostView{hostname: hostname, full: len(quotas), residual: make([][]string, len(quotas))}
	for i, q := range quotas {
		if q.expr != nil {
			if hv.hostMask == nil {
				hv.hostMask = make([]uint16, len(quotas))
			}
			for b, l := range q.expr.leaves {
				if _, found := slices.BinarySearch(hostTags, l); found {
					hv.hostMask[i] |= 1 << b
				}
			}
			continue
		}
		start := len(flat)
		for _, t := range q.tags {
			if _, found := slices.BinarySearch(hostTags, t); !found {
				flat = append(flat, t)
			}
		}
		hv.residual[i] = flat[start:len(flat):len(flat)]
		if len(hv.residual[i]) == 0 && hv.full == len(quotas) {
			hv.full = i
		}
	}
	return hv
}

// defaultSeriesGrace is how long a removed quota's telemetry series outlive it. It spans several runs of the
// telemetry check (every 15s by default), so the drops counted since its last run are still sent.
const defaultSeriesGrace = time.Minute

// Enforcer holds the active quotas. Check is safe to call concurrently with Update.
type Enforcer struct {
	mu      sync.Mutex
	configs map[string]*configEntry
	stats   map[string]*quotaStats
	// retired holds the stats of quotas no config has any more, with when they were removed, until their
	// telemetry series are deleted. A quota that comes back in that time takes its stats back.
	retired     map[string]retiredStats
	seriesGrace time.Duration
	lastSync    time.Time
	hostname    string
	hostTags    []string

	now func() time.Time
	// tickEvery is how often the clock advances while quotas are active, or 0 to advance it only in tick.
	tickEvery time.Duration
	ticking   bool

	active atomic.Pointer[ruleSet]
	clock  atomic.Int64
}

type retiredStats struct {
	stats   *quotaStats
	removed time.Time
}

// NewEnforcer returns an enforcer with no active quotas.
func NewEnforcer() *Enforcer {
	return &Enforcer{
		configs:     map[string]*configEntry{},
		stats:       map[string]*quotaStats{},
		retired:     map[string]retiredStats{},
		seriesGrace: defaultSeriesGrace,
		now:         time.Now,
		tickEvery:   time.Second,
	}
}

// Update replaces all configs, keyed by path, and returns each path's parse error.
func (e *Enforcer) Update(configs map[string][]byte) map[string]error {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.update(configs)
}

// UpdateWithHostTags is Update and SetHostTags in a single rule set rebuild.
func (e *Enforcer) UpdateWithHostTags(configs map[string][]byte, tags []string, hostname string) map[string]error {
	norm := normalizeHostTags(tags)
	e.mu.Lock()
	defer e.mu.Unlock()
	e.hostname, e.hostTags = hostname, norm
	return e.update(configs)
}

// update replaces the configs and rebuilds the rule set. e.mu must be held.
func (e *Enforcer) update(configs map[string][]byte) map[string]error {
	e.configs = make(map[string]*configEntry, len(configs))
	result := make(map[string]error, len(configs))
	for path, raw := range configs {
		quotas, rejected, err := parseSnapshot(raw)
		e.configs[path] = &configEntry{quotas: quotas, rejected: rejected, err: err}
		if err == nil && len(rejected) > 0 {
			msgs := make([]string, len(rejected))
			for i, r := range rejected {
				msgs[i] = r.err.Error()
			}
			err = fmt.Errorf("rejected %d of %d quotas: %s", len(rejected), len(rejected)+len(quotas), strings.Join(msgs, "; "))
		}
		result[path] = err
	}
	e.lastSync = e.now()

	var quotas []*quota
	stats := map[string]*quotaStats{}
	for _, path := range slices.Sorted(maps.Keys(e.configs)) {
		for _, q := range e.configs[path].quotas {
			if stats[q.id] == nil {
				stats[q.id] = e.stats[q.id]
				if r, ok := e.retired[q.id]; ok && stats[q.id] == nil {
					stats[q.id] = r.stats
					delete(e.retired, q.id)
				}
				if stats[q.id] == nil {
					stats[q.id] = &quotaStats{
						tlmEvents: metrics.TlmQuotaDroppedEvents.WithValues(q.id),
						tlmBytes:  metrics.TlmQuotaDroppedBytes.WithValues(q.id),
					}
				}
			}
			q.stats = stats[q.id]
			quotas = append(quotas, q)
		}
	}
	// Keep a removed quota's series until the telemetry check has sent its last drops; advance deletes them.
	for k, st := range e.stats {
		if stats[k] == nil {
			e.retired[k] = retiredStats{stats: st, removed: e.lastSync}
		}
	}
	e.stats = stats
	e.active.Store(newRuleSet(quotas, e.lastSync, e.hostname, e.hostTags))
	if e.advance(e.lastSync) && e.tickEvery > 0 && !e.ticking {
		e.ticking = true
		go e.runClock()
	}
	return result
}

// SetHostTags sets the tags that logs from hostname, or with no hostname, match quotas on without carrying them.
func (e *Enforcer) SetHostTags(tags []string, hostname string) {
	norm := normalizeHostTags(tags)
	e.mu.Lock()
	defer e.mu.Unlock()
	if hostname == e.hostname && slices.Equal(norm, e.hostTags) {
		return
	}
	e.hostname, e.hostTags = hostname, norm
	if rs := e.active.Load(); rs != nil {
		e.active.Store(newRuleSet(rs.quotas, e.now(), hostname, norm))
	}
}

func normalizeHostTags(tags []string) []string {
	norm := make([]string, 0, len(tags))
	for _, t := range tags {
		if t = strings.TrimSpace(t); t != "" {
			norm = append(norm, asciiLower(t))
		}
	}
	slices.Sort(norm)
	return slices.Compact(norm)
}

// HostTags returns the hostname and normalized tags last passed to SetHostTags.
func (e *Enforcer) HostTags() (hostname string, tags []string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.hostname, slices.Clone(e.hostTags)
}

// Active reports whether any quota is enforcing.
func (e *Enforcer) Active() bool {
	rs := e.active.Load()
	return rs != nil && len(rs.quotas) > 0
}

func (e *Enforcer) runClock() {
	t := time.NewTicker(e.tickEvery)
	defer t.Stop()
	for range t.C {
		if !e.tick() {
			return
		}
	}
}

// tick advances the clock to now and reports whether quotas remain active.
func (e *Enforcer) tick() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.advance(e.now()) {
		e.ticking = false
		return false
	}
	return true
}

// advance sets the clock to now, drops expired quotas, deletes the series of quotas removed more than
// seriesGrace ago, and reports whether any quota or retired series remain. e.mu must be held.
func (e *Enforcer) advance(now time.Time) bool {
	e.clock.Store(now.Unix())
	rs := e.active.Load()
	if len(rs.quotas) > 0 && !now.Before(rs.nextExpiry) {
		rs = newRuleSet(rs.quotas, now, e.hostname, e.hostTags)
		e.active.Store(rs)
	}
	for k, r := range e.retired {
		if now.Sub(r.removed) >= e.seriesGrace {
			metrics.TlmQuotaDroppedEvents.Delete(k)
			metrics.TlmQuotaDroppedBytes.Delete(k)
			delete(e.retired, k)
		}
	}
	return len(rs.quotas) > 0 || len(e.retired) > 0
}

// Check reports whether msg should be dropped, counting msg.Size() bytes when it is.
func (e *Enforcer) Check(msg *message.Message) bool {
	return e.CheckAs(msg, msg.Hostname, msg.Size)
}

// CheckAs reports whether msg, sent with hostname, should be dropped. When it is, size is called once for the
// bytes to count: the processor passes the uncompressed size msg would have been sent with.
func (e *Enforcer) CheckAs(msg *message.Message, hostname string, size func() int64) bool {
	rs := e.active.Load()
	if rs == nil || len(rs.quotas) == 0 {
		return false
	}
	q := rs.match(msg.Origin, hostname)
	if q == nil {
		return false
	}
	n := size()
	q.stats.droppedEvents.Add(1)
	q.stats.droppedBytes.Add(n)
	q.stats.lastDrop.Store(e.clock.Load())
	q.stats.tlmEvents.Inc()
	q.stats.tlmBytes.Add(float64(n))
	return true
}

// ConfigStatus describes one received config for agent status.
type ConfigStatus struct {
	Path   string
	Error  string
	Quotas []QuotaStatus
}

// QuotaStatus describes one quota for agent status.
type QuotaStatus struct {
	ID    string
	Scope string
	Path  string
	Error string
	// HostTags lists the quota's tags that the agent's host tags supply for local logs.
	HostTags      string
	State         string
	ExpiresAt     string
	DroppedEvents int64
	DroppedBytes  int64
	LastDrop      string
}

// Status returns the state of every received config.
func (e *Enforcer) Status() (lastSync string, configs []ConfigStatus) {
	e.mu.Lock()
	defer e.mu.Unlock()

	now := e.now()
	for _, path := range slices.Sorted(maps.Keys(e.configs)) {
		entry := e.configs[path]
		cs := ConfigStatus{Path: path}
		if entry.err != nil {
			cs.Error = entry.err.Error()
		}
		rejected := entry.rejected
		for _, q := range entry.quotas {
			for len(rejected) > 0 && rejected[0].index < q.index {
				cs.Quotas = append(cs.Quotas, rejectedStatus(rejected[0]))
				rejected = rejected[1:]
			}
			tags, path := q.tags, "plain"
			if q.expr != nil {
				tags, path = q.expr.positiveLeaves(), "expression"
			}
			qs := QuotaStatus{
				ID:            q.id,
				Scope:         q.scope,
				Path:          path,
				HostTags:      strings.Join(hostCovered(tags, e.hostTags), ","),
				State:         "enforcing",
				ExpiresAt:     formatTime(q.deadline),
				DroppedEvents: q.stats.droppedEvents.Load(),
				DroppedBytes:  q.stats.droppedBytes.Load(),
			}
			if q.expired(now) {
				qs.State = "expired"
			}
			if last := q.stats.lastDrop.Load(); last > 0 {
				qs.LastDrop = formatTime(time.Unix(last, 0))
			}
			cs.Quotas = append(cs.Quotas, qs)
		}
		for _, r := range rejected {
			cs.Quotas = append(cs.Quotas, rejectedStatus(r))
		}
		configs = append(configs, cs)
	}
	if !e.lastSync.IsZero() {
		lastSync = formatTime(e.lastSync)
	}
	return lastSync, configs
}

func rejectedStatus(r rejectedQuota) QuotaStatus {
	return QuotaStatus{ID: r.id, Scope: r.scope, State: "rejected", Error: r.err.Error()}
}

func hostCovered(tags, hostTags []string) []string {
	var out []string
	for _, t := range tags {
		if _, found := slices.BinarySearch(hostTags, t); found {
			out = append(out, t)
		}
	}
	return out
}

func formatTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}
