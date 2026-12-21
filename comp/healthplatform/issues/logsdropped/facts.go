// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

package logsdropped

import (
	"encoding/json"
	"slices"
	"sort"
	"time"

	"github.com/DataDog/datadog-agent/comp/healthplatform/issues/internal/logshared"
	logsmetrics "github.com/DataDog/datadog-agent/comp/logs-library/metrics"
)

// keyFacts is the one IssueReport.Context key: the check's facts, as JSON.
const keyFacts = "facts"

// Extra keys: the issue details Fleet renders, and the placeholders catalog
// templates read.
const (
	keyMainLogs    = "main_endpoint_logs_dropped"
	keyMainBytes   = "main_endpoint_bytes_dropped"
	keyCopyLogs    = "log_copies_dropped"
	keyCopyBytes   = "log_copy_bytes_dropped"
	keySourceCount = "source_count"
	keyTopSources  = "top_sources"
	keyReasons     = "reasons"
	keyStartedAt   = "started_at"
	keyLastDropAt  = "last_drop_at"
	keyImpact      = "impact"
	keyEndpoints   = "endpoints"
	keyCountsSince = "counts_since"
	keyOPW         = "opw"
)

const (
	// maxTopSources bounds the sources named in the issue; source_count has the rest.
	maxTopSources = 5
	// maxEndpoints bounds the hosts named per reason. Endpoints are configured by
	// hand, so more than this is unusual.
	maxEndpoints = 5
)

// reasonOrder is every DropReason, likeliest and cheapest fix first. Remediation
// steps follow it.
var reasonOrder = []logsmetrics.DropReason{
	logsmetrics.DropReasonAuth,
	logsmetrics.DropReasonTooLarge,
	logsmetrics.DropReasonBufferFull,
	logsmetrics.DropReasonSendFailed,
	logsmetrics.DropReasonMalformed,
	logsmetrics.DropReasonEncodeFailed,
}

// sourceLoss is one (source, service) pair's loss: at the main endpoint, or, when
// the main endpoint lost nothing, of copies.
type sourceLoss struct {
	Source, Service string
	Logs            int64
}

// facts is everything the issue says, computed once by the check.
type facts struct {
	// Logs the main endpoint never got, including those dropped before sending.
	MainLogs, MainBytes int64
	// Copies lost at additional, best-effort or failover endpoints.
	CopyLogs, CopyBytes int64
	// Hosts of the endpoints other than main that lost copies, so the title can
	// name them.
	CopyHosts []string
	// Distinct source names, which is what "from N sources" counts. TopSources
	// lists source/service pairs. Both count what the headline counts: the main
	// endpoint's losses, or the copies' when the main endpoint lost nothing. The
	// tracker's overflow key is neither: it is not a source.
	SourceCount int
	// Overflow is set when sources past the tracker's cap folded into one key, so
	// SourceCount is a lower bound.
	Overflow bool
	// CountsSince is the earliest time the counts can cover: StartedAt, or later
	// once an incident outlasted a day and its totals restarted.
	CountsSince time.Time
	TopSources  []sourceLoss

	// Reasons seen, in reasonOrder; topReason lost the most logs.
	Reasons   []logsmetrics.DropReason
	TopReason logsmetrics.DropReason
	// Logs the main endpoint lost, per reason seen there: severity depends on it.
	MainByReason map[logsmetrics.DropReason]int64
	// The longest incident at the main endpoint per reason, from its first drop to
	// its last: severity tells a one-off refusal from a sustained one by it. Drops
	// before sending are not refusals, and no delivered payload ends them, so they
	// add no span.
	MainSpanByReason map[logsmetrics.DropReason]time.Duration
	// Logs dropped before any endpoint got them, per reason: part of MainByReason.
	// No request was sent for them, so the issue never calls them an HTTP refusal.
	PreSendByReason map[logsmetrics.DropReason]int64
	// Hosts each reason was seen at. Absent or empty when it happened before sending.
	Endpoints map[logsmetrics.DropReason][]string
	// Reasons seen at an Observability Pipelines Worker endpoint, whose fix is in
	// the Worker rather than in a Datadog API key or intake limit.
	OPW map[logsmetrics.DropReason]bool
	// Reasons seen at an endpoint that is not a Worker, or dropped before sending.
	// A reason in both maps needs both fixes.
	NonOPW map[logsmetrics.DropReason]bool
	// Reasons whose loss at the main endpoint was at a Worker: of a reason in both
	// maps, the main endpoint decides which fix the title and impact name.
	MainOPW map[logsmetrics.DropReason]bool
	// Hosts of the Worker endpoints per reason, a subset of Endpoints.
	OPWHosts map[logsmetrics.DropReason][]string
	// Reasons copies were lost to at a Worker, and at any other endpoint: the
	// description names the copies' causes apart from the main endpoint's.
	CopyOPW, CopyNonOPW map[logsmetrics.DropReason]bool

	// When the earliest ongoing incident started, and the most recent drop.
	StartedAt  time.Time
	LastDropAt time.Time
	// When the earliest ongoing incident at the main endpoint started: the
	// description's "Since" goes with the logs the headline counts.
	MainStartedAt time.Time
}

func summarize(drops []logsmetrics.DroppedLogsSummary) facts {
	f := facts{
		Endpoints:        map[logsmetrics.DropReason][]string{},
		OPW:              map[logsmetrics.DropReason]bool{},
		NonOPW:           map[logsmetrics.DropReason]bool{},
		MainOPW:          map[logsmetrics.DropReason]bool{},
		OPWHosts:         map[logsmetrics.DropReason][]string{},
		MainByReason:     map[logsmetrics.DropReason]int64{},
		MainSpanByReason: map[logsmetrics.DropReason]time.Duration{},
		PreSendByReason:  map[logsmetrics.DropReason]int64{},
		CopyOPW:          map[logsmetrics.DropReason]bool{},
		CopyNonOPW:       map[logsmetrics.DropReason]bool{},
	}

	// Sources are tallied twice: the title counts the main endpoint's losses when
	// there are any, so the sources it names must be the ones that lost them.
	var all, mainOnly sourceTally
	type reasonLoss struct{ main, all int64 }
	byReason := map[logsmetrics.DropReason]reasonLoss{}
	hosts := map[logsmetrics.DropReason]map[string]struct{}{}
	opwHosts := map[logsmetrics.DropReason]map[string]struct{}{}
	copyHosts := map[string]struct{}{}

	for _, d := range drops {
		if d.Target.Main() {
			f.MainLogs += d.Logs
			f.MainBytes += d.Bytes
			if f.MainStartedAt.IsZero() || d.StartedAt.Before(f.MainStartedAt) {
				f.MainStartedAt = d.StartedAt
			}
			if d.Target.Kind == logsmetrics.EndpointBeforeSending {
				f.PreSendByReason[d.Reason] += d.Logs
			}
		} else {
			f.CopyLogs += d.Logs
			f.CopyBytes += d.Bytes
			if d.Target.Host != "" {
				copyHosts[d.Target.Host] = struct{}{}
			}
			if d.Target.OPW {
				f.CopyOPW[d.Reason] = true
			} else {
				f.CopyNonOPW[d.Reason] = true
			}
		}
		all.add(d)
		if d.Target.Main() {
			mainOnly.add(d)
		}
		if f.CountsSince.IsZero() || d.CountsSince.Before(f.CountsSince) {
			f.CountsSince = d.CountsSince
		}
		if d.Target.OPW {
			f.OPW[d.Reason] = true
			if d.Target.Main() {
				f.MainOPW[d.Reason] = true
			}
			if d.Target.Host != "" {
				if opwHosts[d.Reason] == nil {
					opwHosts[d.Reason] = map[string]struct{}{}
				}
				opwHosts[d.Reason][d.Target.Host] = struct{}{}
			}
		} else {
			f.NonOPW[d.Reason] = true
		}
		rl := byReason[d.Reason]
		rl.all += d.Logs
		if d.Target.Main() {
			rl.main += d.Logs
		}
		// Only the main endpoint itself refuses: a drop before sending is never ended
		// by a delivered payload, so two oversized lines an hour apart would read as an
		// hour of refusals.
		if d.Target.Kind == logsmetrics.EndpointMain {
			if span := d.LastDropAt.Sub(d.StartedAt); span > f.MainSpanByReason[d.Reason] {
				f.MainSpanByReason[d.Reason] = span
			}
		}
		byReason[d.Reason] = rl
		if d.Target.Host != "" {
			if hosts[d.Reason] == nil {
				hosts[d.Reason] = map[string]struct{}{}
			}
			hosts[d.Reason][d.Target.Host] = struct{}{}
		}
		if f.StartedAt.IsZero() || d.StartedAt.Before(f.StartedAt) {
			f.StartedAt = d.StartedAt
		}
		if d.LastDropAt.After(f.LastDropAt) {
			f.LastDropAt = d.LastDropAt
		}
	}

	for h := range copyHosts {
		f.CopyHosts = append(f.CopyHosts, h)
	}
	sort.Strings(f.CopyHosts)
	f.CopyHosts = f.CopyHosts[:min(len(f.CopyHosts), maxEndpoints)]

	tally := all
	if f.MainLogs > 0 {
		tally = mainOnly
	}
	f.SourceCount, f.Overflow = len(tally.sources), tally.overflow
	if f.Overflow {
		// The overflow key holds at least one source the cap left out.
		f.SourceCount = max(f.SourceCount, 1)
	}
	for o, logs := range tally.bySource {
		f.TopSources = append(f.TopSources, sourceLoss{o.Source, o.Service, logs})
	}
	sortSources(f.TopSources)
	if len(f.TopSources) > maxTopSources {
		f.TopSources = f.TopSources[:maxTopSources]
	}

	for _, r := range reasonOrder {
		if _, ok := byReason[r]; !ok {
			continue
		}
		f.Reasons = append(f.Reasons, r)
		if main := byReason[r].main; main > 0 {
			f.MainByReason[r] = main
		}
		// Main-endpoint loss outranks copies: it is what the customer's org misses.
		if cur, top := byReason[r], byReason[f.TopReason]; f.TopReason == "" ||
			cur.main > top.main || (cur.main == top.main && cur.all > top.all) {
			f.TopReason = r
		}
		if list := sortedHosts(hosts[r]); len(list) > 0 {
			f.Endpoints[r] = list
		}
		if list := sortedHosts(opwHosts[r]); len(list) > 0 {
			f.OPWHosts[r] = list
		}
	}
	return f
}

// sourceTally counts logs per (source, service) and the distinct source names.
type sourceTally struct {
	bySource map[origin]int64
	sources  map[string]struct{}
	overflow bool
}

type origin struct{ Source, Service string }

// The overflow key is not a source: it is neither counted nor ranked, only flagged
// so the count reads as a lower bound.
func (t *sourceTally) add(d logsmetrics.DroppedLogsSummary) {
	if t.bySource == nil {
		t.bySource, t.sources = map[origin]int64{}, map[string]struct{}{}
	}
	if d.Source == logsmetrics.OverflowLabel {
		t.overflow = true
		return
	}
	t.bySource[origin{d.Source, d.Service}] += d.Logs
	t.sources[d.Source] = struct{}{}
}

// sortedHosts lists a host set in order, at most maxEndpoints of them.
func sortedHosts(set map[string]struct{}) []string {
	list := make([]string, 0, len(set))
	for h := range set {
		list = append(list, h)
	}
	sort.Strings(list)
	return list[:min(len(list), maxEndpoints)]
}

func sortSources(s []sourceLoss) {
	sort.Slice(s, func(i, j int) bool {
		if s[i].Logs != s[j].Logs {
			return s[i].Logs > s[j].Logs
		}
		if s[i].Source != s[j].Source {
			return s[i].Source < s[j].Source
		}
		return s[i].Service < s[j].Service
	})
}

// context carries the facts as one JSON value: IssueReport.Context is a flat string
// map, and the check and BuildIssue run in the same Agent.
func (f facts) context() map[string]string {
	encoded, _ := json.Marshal(f) // only numbers, strings and times: cannot fail
	return map[string]string{keyFacts: string(encoded)}
}

// parseFacts reads a context back. A missing or malformed value reads as zero or
// empty: the issue still renders, with less detail. Every value is bounded and
// sanitized here because the context is the trust boundary.
func parseFacts(ctx map[string]string) facts {
	var raw facts
	_ = json.Unmarshal([]byte(ctx[keyFacts]), &raw)

	f := facts{
		MainLogs:     max(raw.MainLogs, 0),
		MainBytes:    max(raw.MainBytes, 0),
		CopyLogs:     max(raw.CopyLogs, 0),
		CopyBytes:    max(raw.CopyBytes, 0),
		CopyHosts:    sanitizeHosts(raw.CopyHosts),
		SourceCount:  max(raw.SourceCount, 0),
		Overflow:     raw.Overflow,
		Endpoints:    map[logsmetrics.DropReason][]string{},
		OPW:          map[logsmetrics.DropReason]bool{},
		NonOPW:       map[logsmetrics.DropReason]bool{},
		MainOPW:      map[logsmetrics.DropReason]bool{},
		OPWHosts:     map[logsmetrics.DropReason][]string{},
		MainByReason: map[logsmetrics.DropReason]int64{},
		StartedAt:    raw.StartedAt,
		LastDropAt:   raw.LastDropAt,

		MainStartedAt:   raw.MainStartedAt,
		PreSendByReason: map[logsmetrics.DropReason]int64{},
		CopyOPW:         map[logsmetrics.DropReason]bool{},
		CopyNonOPW:      map[logsmetrics.DropReason]bool{},

		CountsSince: raw.CountsSince,

		MainSpanByReason: map[logsmetrics.DropReason]time.Duration{},
	}
	for _, s := range raw.TopSources[:min(len(raw.TopSources), maxTopSources)] {
		f.TopSources = append(f.TopSources, sourceLoss{
			Source:  logshared.SanitizeName(s.Source),
			Service: logshared.SanitizeName(s.Service),
			Logs:    max(s.Logs, 0),
		})
	}
	// Only known reasons survive, in reasonOrder, so remediation stays a closed set.
	for _, r := range reasonOrder {
		if !slices.Contains(raw.Reasons, r) {
			continue
		}
		f.Reasons = append(f.Reasons, r)
		if main := raw.MainByReason[r]; main > 0 {
			f.MainByReason[r] = main
			if span := raw.MainSpanByReason[r]; span > 0 {
				f.MainSpanByReason[r] = span
			}
			if pre := raw.PreSendByReason[r]; pre > 0 {
				f.PreSendByReason[r] = min(pre, main)
			}
		}
		if raw.CopyOPW[r] {
			f.CopyOPW[r] = true
		}
		if raw.CopyNonOPW[r] {
			f.CopyNonOPW[r] = true
		}
		if raw.OPW[r] {
			f.OPW[r] = true
			if raw.MainOPW[r] {
				f.MainOPW[r] = true
			}
			if hosts := sanitizeHosts(raw.OPWHosts[r]); len(hosts) > 0 {
				f.OPWHosts[r] = hosts
			}
		}
		if raw.NonOPW[r] {
			f.NonOPW[r] = true
		}
		if hosts := sanitizeHosts(raw.Endpoints[r]); len(hosts) > 0 {
			f.Endpoints[r] = hosts
		}
	}
	if slices.Contains(f.Reasons, raw.TopReason) {
		f.TopReason = raw.TopReason
	} else if len(f.Reasons) > 0 {
		f.TopReason = f.Reasons[0]
	}
	return f
}

// nonWorkerHosts is the hosts reason r was seen at, minus the Workers'.
func (f facts) nonWorkerHosts(r logsmetrics.DropReason) []string {
	var hosts []string
	for _, h := range f.Endpoints[r] {
		if !slices.Contains(f.OPWHosts[r], h) {
			hosts = append(hosts, h)
		}
	}
	return hosts
}

// sanitizeHosts bounds a host list read from the context, and each host in it.
func sanitizeHosts(hosts []string) []string {
	var out []string
	for _, h := range hosts[:min(len(hosts), maxEndpoints)] {
		out = append(out, logshared.SanitizeTo(h, logsmetrics.DroppedLogsMaxHostLen))
	}
	return out
}
