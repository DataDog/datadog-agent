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
	// maxPendingNewIssuesPerType bounds the pending reports of new issues per IssueType, whatever their ID, so that
	// one reporter can't crowd out the others. storedef.NewIssueLimits overrides it per IssueType.
	maxPendingNewIssuesPerType = 100
	// maxPendingNewIssues bounds the pending reports of new issues across IssueTypes, as remote reporters choose
	// theirs. At about 3 KB each, that is about 9 MiB.
	maxPendingNewIssues = 3000
	// maxPendingUnknownResolutions bounds the pending resolutions that may change nothing: of unknown issues, and
	// repeats of a pending resolution. It is separate, so that new issues can't crowd them out.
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
	counted bool                  // a new issue's report, counted in newPerType[newType] and newTotal
	newType string
	unknown bool // a resolution counted in unknownResolutions
}

// pendingState holds the changes the worker has yet to apply, in call order, and what admission decides on. pendingMu
// guards it, so that callers never wait for the worker or issuesMux.
//
// Changes apply in call order. A report replaces the pending report with the same IssueId and IssueName, until the
// worker takes it. Resolutions and changes to held issues are always admitted while the store runs; only reports of
// new issues are bounded, per IssueType and in total. A report under another IssueName counts as new, as the store
// starts a new lifecycle then. Resolutions that may change nothing have a bound of their own.
type pendingState struct {
	changes []*pendingChange
	// last maps an issue id to its latest pending change, to spot repeats. ResolveAllIssues clears it.
	last map[string]*pendingChange
	// activeAfterPending maps all active issues ids to their names, including pending issues.
	// It allows seeing the status of the store while the queue is pending, without waiting on the store lock.
	activeAfterPending map[string]string
	// resolveAllPending keeps restored issues out of activeAfterPending while a ResolveAllIssues is pending.
	resolveAllPending bool
	// restoreSavedIssuesCompleted tells that the store restored its saved issues.
	// Until then activeAfterPending lacks them.
	restoreSavedIssuesCompleted bool
	// newPerType and newTotal count the pending reports of new issues; issues without an IssueType share "".
	newPerType map[string]int
	newTotal   int
	// newLimits overrides maxPendingNewIssuesPerType per IssueType. Set before the store starts.
	newLimits map[string]int
	// resolved maps the issues resolved within resolvedIssueTTL to their ResolvedAt. Resolving one again is a retry,
	// which resends a lost notification, so it isn't counted against maxPendingUnknownResolutions.
	resolved map[string]time.Time
	prunedAt time.Time // when resolved was last pruned
	// unknownResolutions counts the pending resolutions that may change nothing.
	unknownResolutions int
}

func newPendingState() pendingState {
	return pendingState{
		last:               make(map[string]*pendingChange),
		activeAfterPending: make(map[string]string),
		newPerType:         make(map[string]int),
		resolved:           make(map[string]time.Time),
	}
}

// newIssueLimit returns how many reports of new issues of issueType can be pending.
func (s *pendingState) newIssueLimit(issueType string) int {
	if limit, ok := s.newLimits[issueType]; ok {
		return limit
	}
	return maxPendingNewIssuesPerType
}

// setNewIssueLimits merges the providers' limits: invalid ones are ignored, each is capped to maxPendingNewIssues, and
// the highest wins per IssueType. It must be called before the store starts.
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

// noteResolved records the issues' ResolvedAt, so that a resolution within resolvedIssueTTL counts as a retry. A retry
// keeps ResolvedAt, so it doesn't extend the window. Runs on the worker, without issuesMux.
func (h *healthPlatformImpl) noteResolved(resolvedAt map[string]time.Time) {
	h.pendingMu.Lock()
	defer h.pendingMu.Unlock()
	for id, at := range resolvedAt {
		h.pendingState.resolved[id] = at
	}
}

// parseResolvedAt returns ResolvedAt, or the zero time, outside any retry window, when it is missing or invalid.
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

// pruneResolved drops, at most once a minute, the entries older than resolvedIssueTTL, like the store's tombstones.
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

// admitReport records the report of issue. It returns false when the store is stopping, or the issue is new and its
// IssueType, or the store, has too many new issues pending.
func (h *healthPlatformImpl) admitReport(issue *healthplatform.Issue) bool {
	h.pendingMu.Lock()
	defer h.pendingMu.Unlock()
	if h.closing {
		return false
	}
	s := &h.pendingState
	if last := s.last[issue.Id]; last != nil && last.kind == pendingReport && last.issue.IssueName == issue.IssueName {
		// A repeat replaces the pending report. A new issue's charge moves to its current IssueType, which needs room.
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
	if activeName, ok := s.activeAfterPending[issue.Id]; !ok || activeName != issue.IssueName {
		// New, or under another IssueName, which starts a new lifecycle.
		issueType := issue.IssueType
		if s.newPerType[issueType] >= s.newIssueLimit(issueType) || s.newTotal >= maxPendingNewIssues {
			return false
		}
		s.newPerType[issueType]++
		s.newTotal++
		change := &pendingChange{kind: pendingReport, issue: issue, issueID: issue.Id, counted: true, newType: issueType}
		s.push(change)
		s.activeAfterPending[issue.Id] = issue.IssueName
		delete(s.resolved, issue.Id) // reported again: a later resolution is not a retry
		h.wakeWorker()
		return true
	}
	s.push(&pendingChange{kind: pendingReport, issue: issue, issueID: issue.Id})
	s.activeAfterPending[issue.Id] = issue.IssueName
	delete(s.resolved, issue.Id)
	h.wakeWorker()
	return true
}

// admitResolution records the resolution of issueID. It returns false when the store is stopping, or the resolution
// may change nothing and maxPendingUnknownResolutions are pending. It may change nothing when the issue is unknown
// (not held, nothing pending, not resolved within resolvedIssueTTL) or a resolution of it is already pending.
func (h *healthPlatformImpl) admitResolution(issueID string) bool {
	h.pendingMu.Lock()
	defer h.pendingMu.Unlock()
	if h.closing {
		return false
	}
	s := &h.pendingState
	last := s.last[issueID]
	_, active := s.activeAfterPending[issueID]
	now := time.Now()
	// While a ResolveAllIssues is pending, a retry counts, so that alternating both can't grow without bound.
	retry := !active && last == nil && !s.resolveAllPending && s.recentlyResolved(issueID, now)
	change := &pendingChange{kind: pendingResolve, issueID: issueID}
	repeat := last != nil && last.kind == pendingResolve
	if !s.restoreSavedIssuesCompleted && repeat {
		// Before restore, the first resolution hasn't applied yet, so a repeat adds nothing.
		return true
	}
	// Unknown, or a repeat after restore (which resends the notification): it may change nothing, so it is bounded.
	// Before restore, activeAfterPending lacks saved issues, so their resolutions count here too.
	if (!active && last == nil && !retry) || (s.restoreSavedIssuesCompleted && repeat) {
		if s.unknownResolutions >= maxPendingUnknownResolutions {
			return false
		}
		s.unknownResolutions++
		change.unknown = true
	}
	delete(s.activeAfterPending, issueID)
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
	s.activeAfterPending = make(map[string]string) // every issue will be resolved; a later report adds it again
	s.resolveAllPending = true
	h.wakeWorker()
	return true
}

// markRestored adds the restored issues to activeAfterPending and resolved, except those with a pending change, which already
// decided their state, and the active ones when a ResolveAllIssues is pending.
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
			s.activeAfterPending[id] = name
		}
	}
}

// markStarted records that the store restored its saved issues.
func (h *healthPlatformImpl) markStarted() {
	h.pendingMu.Lock()
	defer h.pendingMu.Unlock()
	h.pendingState.restoreSavedIssuesCompleted = true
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

// applyPending applies the pending changes in order, and returns false when there were none. Runs on the worker.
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
