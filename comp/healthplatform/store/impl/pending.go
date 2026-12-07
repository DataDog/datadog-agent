// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

package storeimpl

import (
	"time"

	"github.com/DataDog/agent-payload/v5/healthplatform"

	healthplatformdef "github.com/DataDog/datadog-agent/comp/healthplatform/store/def"
)

const (
	// maxPendingNewIssuesPerType bounds, per IssueType, the pending reports of issues the store doesn't hold yet,
	// unless a storedef.NewIssueLimits sets another bound for that IssueType. An issue type can have many issues on a
	// host, one per instance or resource, each with its own ID: they all count here. It keeps a reporter that floods
	// the store with new issues from crowding out every other reporter. Most reporters have a handful of distinct
	// issues per host, so it is small.
	maxPendingNewIssuesPerType = 100
	// maxPendingNewIssues bounds the pending reports of new issues across all IssueTypes, as remote reporters can
	// choose any IssueType. A pending report takes about 3 KB with a typical payload, so it bounds them to about
	// 8 MiB.
	maxPendingNewIssues = 3000
	// maxPendingUnknownResolutions bounds the pending resolutions that may change nothing: of issues the store neither
	// holds nor has a pending change of, and repeats of a pending resolution. Most are no-ops, but some resolve an
	// issue the store has yet to restore, or send a resolution again after its notification was lost. They have a
	// bound of their own, so that new issues can't crowd them out.
	maxPendingUnknownResolutions = 10_000
)

type pendingKind int

const (
	pendingReport pendingKind = iota
	pendingResolve
	pendingResolveAll
	pendingBarrier // only tests add it, through afterPendingApplied
)

// pendingChange is one change the worker has yet to apply.
type pendingChange struct {
	kind    pendingKind
	issue   *healthplatform.Issue // pendingReport
	issueID string                // pendingReport, pendingResolve
	fn      func()                // pendingBarrier
	// counted tells that a report of a new issue counts in newPerType, under newType, and in newTotal.
	counted bool
	newType string
	// unknown tells that a resolution counts in unknownResolutions.
	unknown bool
}

// pendingState holds the changes the worker has yet to apply, in call order, and what admission decides on. It is
// all guarded by the store's pendingMu, so that a caller never waits for the worker, or for issuesMux, which the
// worker holds while it writes to the store.
//
// Every change applies, in the order it was made, as if applied right away. A report replaces the same issue's
// pending report when it has the same IssueName and nothing for that issue came since, as applying both would only
// leave the later one. Merging stops once the worker took the change: a later report is applied after it, so a
// stalled worker can apply and log both, with the same end state. A change counts against its bound until the worker applied it.
//
// Resolutions and changes to issues the store holds are always admitted while the store runs, whatever the load, so
// that a busy reporter can't leave an issue active. Only reports of issues the store doesn't hold add to it, so only
// they are bounded, per IssueType and in total; a report under another IssueName than the issue's counts as new, as
// the store starts a new lifecycle when an issue's IssueName changes. Resolutions that may change nothing, of unknown
// issues or repeating a pending one, have a bound of their own.
type pendingState struct {
	changes []*pendingChange
	// last maps an issue to its latest pending change, to spot repeats. ResolveAllIssues clears it: nothing merges
	// across it.
	last map[string]*pendingChange
	// known maps the issues that will be active once every pending change applies, to their IssueName, on which the
	// store keys an issue's lifecycle: those the store restored or was reported, less those resolved since. Admission
	// checks it instead of the store.
	known map[string]string
	// resolveAllPending tells that a ResolveAllIssues is pending, so that restored issues aren't added to known.
	resolveAllPending bool
	// started tells that the store restored its saved issues. Until then known lacks them, so a resolution of an
	// unknown issue may resolve a saved one: repeats merge, and distinct ones count against the same bound.
	started bool
	// newPerType and newTotal count the pending reports of issues the store doesn't hold, by IssueType. Issues
	// reported without one share the "" budget.
	newPerType map[string]int
	newTotal   int
	// newLimits holds the IssueTypes bounded otherwise than by maxPendingNewIssuesPerType. Set before the store
	// starts, then only read.
	newLimits map[string]int
	// resolved maps the issues the worker resolved within resolvedIssueTTL, like the store's tombstones, to when it
	// first did, and the tombstones the store restored to theirs. A report admitted for one removes it. A resolution
	// of one is a retry, which notifies observers again, so it isn't counted against maxPendingUnknownResolutions:
	// unrelated resolutions of unknown issues can't refuse the retry that recovers a lost notification.
	resolved map[string]time.Time
	// prunedAt is when resolved last dropped the entries older than resolvedIssueTTL.
	prunedAt time.Time
	// unknownResolutions counts the pending resolutions of issues the store neither holds nor has a pending change of.
	unknownResolutions int
}

func newPendingState() pendingState {
	return pendingState{
		last:       make(map[string]*pendingChange),
		known:      make(map[string]string),
		newPerType: make(map[string]int),
		resolved:   make(map[string]time.Time),
	}
}

// newIssueLimit returns how many reports of new issues of issueType can be pending.
func (s *pendingState) newIssueLimit(issueType string) int {
	if limit, ok := s.newLimits[issueType]; ok {
		return limit
	}
	return maxPendingNewIssuesPerType
}

// setNewIssueLimits installs the bounds declared for some IssueTypes, one map per provider. A limit for no IssueType,
// or that isn't positive, is ignored, one above maxPendingNewIssues is lowered to it, and when several providers set a
// limit for one IssueType, the highest wins. It must be called before the store starts.
func (h *healthPlatformImpl) setNewIssueLimits(limits []healthplatformdef.NewIssueLimits) {
	h.pendingMu.Lock()
	defer h.pendingMu.Unlock()
	newLimits := make(map[string]int)
	for _, provided := range limits {
		for issueType, limit := range provided {
			if issueType == "" || limit <= 0 {
				h.log.Warnf("health platform: ignoring invalid new issue limit %d for %q", limit, issueType)
				continue
			}
			newLimits[issueType] = max(newLimits[issueType], min(limit, maxPendingNewIssues))
		}
	}
	h.pendingState.newLimits = newLimits
}

// noteResolved records when the worker found issues resolved, keyed by ID, so that a later resolution of one within
// resolvedIssueTTL is taken for a retry. The time is the issue's ResolvedAt, which a retry leaves as it was: a retry
// doesn't extend the window, even once it ran out, and a reopened issue resolved again gets its new lifecycle's time.
// Runs on the worker, without issuesMux.
func (h *healthPlatformImpl) noteResolved(resolvedAt map[string]time.Time) {
	h.pendingMu.Lock()
	defer h.pendingMu.Unlock()
	for id, at := range resolvedAt {
		h.pendingState.resolved[id] = at
	}
}

// parseResolvedAt returns when a lifecycle state was resolved. When it doesn't say, it returns the zero time, which no
// retry window covers: a stable fallback, as the current time would renew the window on every retry.
func parseResolvedAt(persisted *PersistedIssue) time.Time {
	at, err := time.Parse(time.RFC3339, persisted.ResolvedAt)
	if err != nil {
		return time.Time{}
	}
	return at
}

// recentlyResolved reports whether issueID was resolved within resolvedIssueTTL.
func (s *pendingState) recentlyResolved(issueID string, now time.Time) bool {
	at, ok := s.resolved[issueID]
	return ok && now.Sub(at) <= resolvedIssueTTL
}

// pruneResolved drops, at most once a minute, the resolved issues older than resolvedIssueTTL, as the store prunes
// its tombstones, so that resolved stays bounded by the resolutions of a day.
func (s *pendingState) pruneResolved(now time.Time) {
	if now.Sub(s.prunedAt) < time.Minute {
		return
	}
	s.prunedAt = now
	for id, at := range s.resolved {
		if now.Sub(at) > resolvedIssueTTL {
			delete(s.resolved, id)
		}
	}
}

func (s *pendingState) push(change *pendingChange) {
	s.changes = append(s.changes, change)
	if change.issueID != "" {
		s.last[change.issueID] = change
	}
}

// admitReport records the report of issue. It returns false, recording nothing, when the store is stopping, or when
// issue is new to the store and its IssueType, or the store, has too many new issues pending.
func (h *healthPlatformImpl) admitReport(issue *healthplatform.Issue) bool {
	h.pendingMu.Lock()
	defer h.pendingMu.Unlock()
	if h.closing {
		return false
	}
	s := &h.pendingState
	if last := s.last[issue.Id]; last != nil && last.kind == pendingReport && last.issue.IssueName == issue.IssueName {
		// A repeat: the later report wins, where the earlier one was. A report of a new issue moves its charge to the
		// IssueType it is now reported with, which must have room: it is applied, and counts, under that type.
		if last.counted && last.newType != issue.IssueType {
			if s.newPerType[issue.IssueType] >= s.newIssueLimit(issue.IssueType) {
				return false
			}
			if s.newPerType[last.newType]--; s.newPerType[last.newType] <= 0 {
				delete(s.newPerType, last.newType)
			}
			s.newPerType[issue.IssueType]++
			last.newType = issue.IssueType
		}
		last.issue = issue
		delete(s.resolved, issue.Id) // reported again: a later resolution is not a retry
		h.wakeWorker()
		return true
	}
	if knownName, ok := s.known[issue.Id]; !ok || knownName != issue.IssueName {
		// New to the store, or under another IssueName, which starts a new lifecycle: it counts under its IssueType.
		issueType := issue.IssueType
		if s.newPerType[issueType] >= s.newIssueLimit(issueType) || s.newTotal >= maxPendingNewIssues {
			return false
		}
		s.newPerType[issueType]++
		s.newTotal++
		change := &pendingChange{kind: pendingReport, issue: issue, issueID: issue.Id, counted: true, newType: issueType}
		s.push(change)
		s.known[issue.Id] = issue.IssueName
		delete(s.resolved, issue.Id) // reported again: a later resolution is not a retry
		h.wakeWorker()
		return true
	}
	s.push(&pendingChange{kind: pendingReport, issue: issue, issueID: issue.Id})
	s.known[issue.Id] = issue.IssueName
	delete(s.resolved, issue.Id)
	h.wakeWorker()
	return true
}

// admitResolution records the resolution of issueID. It returns false when the store is stopping, or when the
// resolution may change nothing, as the store neither holds the issue, nor has a pending change of it, nor resolved it
// within resolvedIssueTTL, or a resolution of it is already pending, and too many such resolutions are pending. An
// already pending resolution still applies.
func (h *healthPlatformImpl) admitResolution(issueID string) bool {
	h.pendingMu.Lock()
	defer h.pendingMu.Unlock()
	if h.closing {
		return false
	}
	s := &h.pendingState
	last := s.last[issueID]
	_, known := s.known[issueID]
	now := time.Now()
	// While a ResolveAllIssues is pending, it resolves the issue and notifies observers anyway, and it cleared last:
	// a resolution then counts as usual, so alternating both can't grow the pending changes without bound.
	retry := !known && last == nil && !s.resolveAllPending && s.recentlyResolved(issueID, now)
	change := &pendingChange{kind: pendingResolve, issueID: issueID}
	repeat := last != nil && last.kind == pendingResolve
	if !s.started && repeat {
		// Before the store restored its saved issues, the pending resolution hasn't applied, so a repeat can't be
		// reacting to its notification being lost: it would apply right after it, and adds nothing. A caller retrying
		// after the first applied still notifies again, as resolving a resolved issue does.
		return true
	}
	// Unknown, or repeating a pending resolution: it may change nothing, so it counts against its own bound. Before
	// the store restored its saved issues, known lacks them, so this includes the resolution of a saved issue: it is
	// only refused past the bound's distinct resolutions in that short window. A repeat is still applied once the store
	// started: it sends the resolution again in case the first one's notification was lost.
	if (!known && last == nil && !retry) || (s.started && repeat) {
		if s.unknownResolutions >= maxPendingUnknownResolutions {
			return false
		}
		s.unknownResolutions++
		change.unknown = true
	}
	delete(s.known, issueID)
	s.push(change)
	h.wakeWorker()
	return true
}

// admitResolveAll records the resolution of every active issue. It returns false only when the store is stopping.
func (h *healthPlatformImpl) admitResolveAll() bool {
	h.pendingMu.Lock()
	defer h.pendingMu.Unlock()
	if h.closing {
		return false
	}
	s := &h.pendingState
	if n := len(s.changes); n == 0 || s.changes[n-1].kind != pendingResolveAll {
		s.push(&pendingChange{kind: pendingResolveAll})
	}
	s.last = make(map[string]*pendingChange)
	s.known = make(map[string]string) // every issue will be resolved; a later report adds it again
	s.resolveAllPending = true
	h.wakeWorker()
	return true
}

// markRestored adds the active issues of a restored state to known, with their IssueName, except those with a
// pending change, whose admission already decided whether they will be active. A pending ResolveAllIssues resolves
// them all.
func (h *healthPlatformImpl) markRestored(active map[string]string, resolved map[string]time.Time) {
	h.pendingMu.Lock()
	defer h.pendingMu.Unlock()
	s := &h.pendingState
	for id, at := range resolved {
		if _, ok := s.resolved[id]; !ok && s.last[id] == nil {
			s.resolved[id] = at
		}
	}
	if s.resolveAllPending {
		return
	}
	for id, name := range active {
		if s.last[id] == nil {
			s.known[id] = name
		}
	}
}

// markStarted records that the store restored its saved issues: from then on, resolutions of unknown issues count
// against their bound.
func (h *healthPlatformImpl) markStarted() {
	h.pendingMu.Lock()
	defer h.pendingMu.Unlock()
	h.pendingState.started = true
}

// afterPendingApplied runs fn once the worker applied every change admitted before it. Only tests use it.
func (h *healthPlatformImpl) afterPendingApplied(fn func()) {
	h.pendingMu.Lock()
	defer h.pendingMu.Unlock()
	h.pendingState.push(&pendingChange{kind: pendingBarrier, fn: fn})
	h.wakeWorker()
}

// wakeWorker tells the worker that changes are pending, without waiting. The caller holds pendingMu.
func (h *healthPlatformImpl) wakeWorker() {
	select {
	case h.wake <- struct{}{}:
	default: // the worker is already due to look
	}
}

// applyPending takes the pending changes and applies them in order. It returns false when there were none. Runs on
// the worker.
func (h *healthPlatformImpl) applyPending() bool {
	h.pendingMu.Lock()
	s := &h.pendingState
	changes := s.changes
	if len(changes) == 0 {
		h.pendingMu.Unlock()
		return false
	}
	s.changes = nil
	s.last = make(map[string]*pendingChange)
	s.resolveAllPending = false
	s.pruneResolved(time.Now())
	h.pendingMu.Unlock()

	for _, change := range changes {
		switch change.kind {
		case pendingReport:
			h.apply(func() { h.applyReport(change.issue) })
		case pendingResolve:
			h.apply(func() { h.resolveIssue(change.issueID) })
		case pendingResolveAll:
			h.apply(h.resolveAllIssues)
		case pendingBarrier:
			change.fn()
		}
		h.release(change)
	}
	return true
}

// release frees the bounds a change counted against, once the worker applied it.
func (h *healthPlatformImpl) release(change *pendingChange) {
	if !change.counted && !change.unknown {
		return
	}
	h.pendingMu.Lock()
	defer h.pendingMu.Unlock()
	s := &h.pendingState
	if change.counted {
		if s.newPerType[change.newType]--; s.newPerType[change.newType] <= 0 {
			delete(s.newPerType, change.newType)
		}
		s.newTotal--
	}
	if change.unknown {
		s.unknownResolutions--
	}
}
