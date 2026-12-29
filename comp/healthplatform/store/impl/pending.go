// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

package storeimpl

import (
	"container/list"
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
	// maxPendingUnknownResolutions bounds the resolutions of unknown issues made while loading, which may resolve a
	// saved issue. It is separate, so that new issues can't crowd them out. Once restored, they are dropped.
	maxPendingUnknownResolutions = 1000
	// maxTakenChanges bounds the changes the worker takes at once, which bounds how long it holds pendingMu, and so
	// how long callers can wait for it.
	maxTakenChanges = 256
)

// entryBase is what the store holds for an issue once the changes the worker took apply.
type entryBase int

const (
	// baseUnknown: admission doesn't know the issue. After restore, the store doesn't hold it, nor resolved it within
	// resolvedIssueTTL. Before restore, the saved state may hold it.
	baseUnknown entryBase = iota
	// baseHeld: active, under heldName.
	baseHeld
	// baseResolved: resolved at resolvedAt. Resolving it again within resolvedIssueTTL is a retry, which resends a
	// lost notification.
	baseResolved
)

// pendingKind is the change an issue has pending. Each issue has at most one: a later call folds into it, following
// the transitions in admitReport and admitResolution.
type pendingKind int

const (
	pendingNone pendingKind = iota
	// pendingReport: a report waits. It is charged when it starts a new lifecycle, that is unless the issue is held
	// under the same IssueName.
	pendingReport
	// pendingResolve: a resolution waits. It is counted in unknownResolutions when the issue is unknown, unless it
	// replaced a new issue's report, whose charge it keeps. It is a retry when the issue is resolved.
	pendingResolve
)

// issueEntry is the admission state of one issue: its base, and the change it has pending on top of it.
type issueEntry struct {
	id         string
	owner      string // opaque reconciliation owner
	base       entryBase
	heldName   string    // IssueName, when held
	resolvedAt time.Time // when resolved

	pending pendingKind
	issue   *healthplatform.Issue // pending report
	elem    *list.Element         // in pendingState.queue, while a change is pending

	charged     bool   // counted in newPerType[chargedType] and newTotal
	chargedType string // IssueType the charge is counted under
	unknown     bool   // a pending resolution counted in unknownResolutions
}

// pendingState holds what the worker has yet to apply, and what admission decides on. pendingMu guards it, so that
// callers never wait for the worker or issuesMux.
//
// Each issue has one entry, with at most one pending change. Issues apply in the order of their first pending change.
// Resolutions and changes to held issues are always admitted while the store runs; only reports that start a new
// lifecycle are bounded, per IssueType and in total, and resolutions of unknown issues have a bound of their own.
type pendingState struct {
	// entries maps issue IDs to their admission state: the issues held, pending, or resolved within
	// resolvedIssueTTL.
	entries map[string]*issueEntry
	// queue lists the entries with a pending change, by first pending change.
	queue *list.List
	// barriers run once the worker applied what is pending. Only tests add them, through afterPendingApplied.
	barriers []func()
	// newPerType and newTotal count the pending charged reports; issues without an IssueType share "".
	newPerType map[string]int
	newTotal   int
	// newLimits overrides maxPendingNewIssuesPerType per IssueType. Set before the store starts.
	newLimits map[string]int
	// unknownResolutions counts the pending resolutions of unknown issues.
	unknownResolutions int
	prunedAt           time.Time // when resolved entries were last pruned
}

func newPendingState() pendingState {
	return pendingState{
		entries:    make(map[string]*issueEntry),
		queue:      list.New(),
		newPerType: make(map[string]int),
	}
}

// takenChange is a pending change the worker took, with the bounds it counts against until it applied.
type takenChange struct {
	kind        pendingKind
	issueID     string
	owner       string
	issue       *healthplatform.Issue
	charged     bool
	chargedType string
	unknown     bool
}

// newIssueLimit returns how many charged reports of issueType can be pending.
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

// hasRoom reports whether a report of issueType can be charged.
func (s *pendingState) hasRoom(issueType string) bool {
	return s.newPerType[issueType] < s.newIssueLimit(issueType) && s.newTotal < maxPendingNewIssues
}

// charge counts e's report under issueType. The caller checked hasRoom.
func (s *pendingState) charge(e *issueEntry, issueType string) {
	s.newPerType[issueType]++
	s.newTotal++
	e.charged, e.chargedType = true, issueType
}

// moveCharge moves e's charge to issueType, the type its report now applies under. It returns false, changing
// nothing, when issueType has no room.
func (s *pendingState) moveCharge(e *issueEntry, issueType string) bool {
	if e.chargedType == issueType {
		return true
	}
	if s.newPerType[issueType] >= s.newIssueLimit(issueType) {
		return false
	}
	s.releaseCharge(e.chargedType)
	s.newPerType[issueType]++
	e.chargedType = issueType
	return true
}

// releaseCharge frees a charge under issueType, without changing newTotal.
func (s *pendingState) releaseCharge(issueType string) {
	if s.newPerType[issueType]--; s.newPerType[issueType] <= 0 {
		delete(s.newPerType, issueType)
	}
}

// uncharge frees the bounds e's pending change counts against.
func (s *pendingState) uncharge(e *issueEntry) {
	if e.charged {
		s.releaseCharge(e.chargedType)
		s.newTotal--
		e.charged, e.chargedType = false, ""
	}
	if e.unknown {
		s.unknownResolutions--
		e.unknown = false
	}
}

// enqueue adds e to the queue, unless it already has a pending change there.
func (s *pendingState) enqueue(e *issueEntry) {
	if e.elem == nil {
		e.elem = s.queue.PushBack(e)
	}
}

// cancel drops e's pending change, and the bounds it counts against.
func (s *pendingState) cancel(e *issueEntry) {
	s.uncharge(e)
	if e.elem != nil {
		s.queue.Remove(e.elem)
		e.elem = nil
	}
	e.pending, e.issue = pendingNone, nil
}

// startsLifecycle reports whether a report under name starts a new lifecycle on top of e's base.
func (e *issueEntry) startsLifecycle(name string) bool {
	return e.base != baseHeld || e.heldName != name
}

// admitReport records the report of issue. It returns false when the store is stopping, or the report starts a new
// lifecycle and its IssueType, or the store, has too many such reports pending.
func (h *healthPlatformImpl) admitReport(issue *healthplatform.Issue) bool {
	h.pendingMu.Lock()
	defer h.pendingMu.Unlock()
	return h.admitReportLocked(issue)
}

// admitReportLocked records the change while the caller holds pendingMu.
func (h *healthPlatformImpl) admitReportLocked(issue *healthplatform.Issue) bool {
	if h.phase == phaseStopping {
		return false
	}
	s := &h.pendingState
	name, issueType := issue.IssueName, issue.IssueType
	e := s.entries[issue.Id]
	if e == nil {
		e = &issueEntry{id: issue.Id}
	}
	// A report replaces whatever is pending, a resolution included: folded away, the resolution never applies, so the
	// report is judged against the base alone. Only a new lifecycle counts against its IssueType's limit, under the
	// IssueType the report applies under; a report back to the active IssueName frees the charge.
	switch {
	case !e.startsLifecycle(name):
		s.uncharge(e)
	case e.charged:
		if !s.moveCharge(e, issueType) {
			return false
		}
	case !s.hasRoom(issueType):
		return false
	default:
		s.charge(e, issueType)
	}
	if e.unknown { // a replaced resolution of an unknown issue
		s.unknownResolutions--
		e.unknown = false
	}
	e.pending = pendingReport
	e.issue = issue
	s.entries[issue.Id] = e
	s.enqueue(e)
	h.wakeWorker()
	return true
}

// admitResolution records the resolution of issueID. Once restored, the resolution of an unknown issue (not held,
// nothing pending, not resolved within resolvedIssueTTL) changes nothing, so it is dropped. While loading, the issue
// may be saved, so it is recorded, and bounded by maxPendingUnknownResolutions. It returns false when the store is
// stopping, or that bound is full.
func (h *healthPlatformImpl) admitResolution(issueID string) bool {
	h.pendingMu.Lock()
	defer h.pendingMu.Unlock()
	return h.admitResolutionLocked(issueID)
}

// admitResolutionLocked records the change while the caller holds pendingMu.
func (h *healthPlatformImpl) admitResolutionLocked(issueID string) bool {
	if h.phase == phaseStopping {
		return false
	}
	s := &h.pendingState
	e := s.entries[issueID]
	if e == nil {
		e = &issueEntry{id: issueID}
	}
	// A resolved entry older than resolvedIssueTTL, or without a valid ResolvedAt, is out of its retry window, even
	// before pruning drops it.
	if e.base == baseResolved && (e.pending == pendingNone || e.pending == pendingReport) && time.Since(e.resolvedAt) > resolvedIssueTTL {
		e.base, e.resolvedAt = baseUnknown, time.Time{}
	}
	if e.base == baseUnknown && e.pending == pendingNone && h.phase == phaseLoaded {
		// Once restored, admission knows every issue the store holds: this one isn't, so there is nothing to resolve.
		delete(s.entries, issueID)
		return true
	}
	switch e.pending {
	case pendingResolve:
		return true // already being resolved: it applies, and notifies, once
	case pendingReport:
		if e.base == baseResolved {
			// Resolved already: the resolution replaces the report as a retry, which resends a lost notification.
			s.uncharge(e)
			e.pending, e.issue = pendingResolve, nil
			return true
		}
		if e.base == baseUnknown && h.phase == phaseLoaded {
			// A new issue, resolved before it was stored: it never reaches the store.
			s.cancel(e)
			delete(s.entries, issueID)
			return true
		}
	}
	// A resolution of an unknown issue may change nothing, so it is bounded. Before restore, this includes the saved
	// issues. One replacing a new issue's report keeps its charge instead: always admitted, and still
	// bounded, by the bound on new issues.
	keepCharge := e.base == baseUnknown && e.charged && !e.unknown
	if e.base == baseUnknown && !e.unknown && !keepCharge && s.unknownResolutions >= maxPendingUnknownResolutions {
		if e.pending == pendingNone {
			delete(s.entries, issueID) // nothing to keep: an expired entry, or a new one
		}
		return false
	}
	if e.pending != pendingNone && !keepCharge {
		s.uncharge(e) // the pending report is dropped; the resolution applies in its place
	}
	if e.base == baseUnknown && !e.unknown && !keepCharge {
		e.unknown = true
		s.unknownResolutions++
	}
	e.pending, e.issue = pendingResolve, nil
	s.entries[issueID] = e
	s.enqueue(e)
	h.wakeWorker()
	return true
}

// markRestored records the restored issues, unless a change admitted before restore already gave them a base, and
// drops the resolutions admitted while loading of issues the store doesn't hold. From then on, admission knows every
// issue the store holds, and the worker only gets resolutions that may change something.
func (h *healthPlatformImpl) markRestored(active map[string]string, resolved map[string]time.Time, owners map[string]string) {
	h.pendingMu.Lock()
	defer h.pendingMu.Unlock()
	s := &h.pendingState
	if h.phase == phaseLoading {
		h.phase = phaseLoaded
	}
	for id, name := range active {
		e := s.entries[id]
		if e == nil {
			e = &issueEntry{id: id}
			s.entries[id] = e
		}
		if e.owner == "" {
			e.owner = owners[id]
		}
		if e.base == baseUnknown {
			e.base, e.heldName = baseHeld, name
			s.reclassify(e)
		}
	}
	for id, at := range resolved {
		e := s.entries[id]
		if e == nil {
			e = &issueEntry{id: id}
			s.entries[id] = e
		}
		if e.base == baseUnknown {
			e.base, e.resolvedAt = baseResolved, at
			s.reclassify(e)
		}
	}
	for id, e := range s.entries {
		// A resolution admitted while loading of an issue restore didn't give a base: the store doesn't hold it, so
		// there is nothing to resolve. Like a resolution of an unknown issue admitted once restored, it is dropped,
		// along with the report of a new issue it replaced.
		if e.base == baseUnknown && e.pending == pendingResolve {
			s.cancel(e)
			delete(s.entries, id)
		}
	}
}

// reclassify updates the pending change of an entry admitted before restore, which took the issue as unknown, now
// that restore gave it a base: its resolution no longer counts as unknown, and a resolution of a resolved issue is a
// retry.
func (s *pendingState) reclassify(e *issueEntry) {
	if e.unknown {
		s.unknownResolutions--
		e.unknown = false
	}
	switch {
	case e.pending == pendingResolve:
		// A retry, or the resolution of a held issue, isn't bounded: it no longer needs a replaced report's charge.
		s.uncharge(e)
	case e.pending == pendingReport && !e.startsLifecycle(e.issue.IssueName):
		s.uncharge(e) // an update of a held issue isn't bounded
	}
}

// noteResolved records the issues' ResolvedAt, so that a resolution within resolvedIssueTTL counts as a retry. A retry
// keeps ResolvedAt, so it doesn't extend the window. An issue held by a newer change stays held. Runs on the worker,
// without issuesMux.
func (h *healthPlatformImpl) noteResolved(resolvedAt map[string]time.Time) {
	h.pendingMu.Lock()
	defer h.pendingMu.Unlock()
	s := &h.pendingState
	for id, at := range resolvedAt {
		e := s.entries[id]
		if e == nil {
			e = &issueEntry{id: id}
			s.entries[id] = e
		}
		if e.base != baseHeld {
			e.base, e.resolvedAt = baseResolved, at
		}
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

// pruneResolved drops, at most once a minute, the resolved entries older than resolvedIssueTTL with nothing pending,
// like the store's tombstones.
func (s *pendingState) pruneResolved(now time.Time) {
	if now.Sub(s.prunedAt) < time.Minute {
		return
	}
	s.prunedAt = now
	for id, e := range s.entries {
		if e.base == baseResolved && e.pending == pendingNone && now.Sub(e.resolvedAt) > resolvedIssueTTL {
			delete(s.entries, id)
		}
	}
}

// afterPendingApplied runs fn once the worker applied every change admitted before it. Only tests use it.
func (h *healthPlatformImpl) afterPendingApplied(fn func()) {
	h.pendingMu.Lock()
	defer h.pendingMu.Unlock()
	h.pendingState.barriers = append(h.pendingState.barriers, fn)
	h.wakeWorker()
}

// wakeWorker tells the worker that changes are pending, without waiting. The caller holds pendingMu.
func (h *healthPlatformImpl) wakeWorker() {
	select {
	case h.wake <- struct{}{}:
	default: // the worker is already due to look
	}
}

// take moves what is pending to the worker, at most maxTakenChanges at once: each entry gets the base it has once its
// change applied. The taken changes keep counting against their bounds until release. It returns false when nothing
// was pending.
func (s *pendingState) take() (changes []takenChange, barriers []func(), ok bool) {
	if s.queue.Len() == 0 && len(s.barriers) == 0 {
		return nil, nil, false
	}
	now := time.Now()
	changes = make([]takenChange, 0, min(s.queue.Len(), maxTakenChanges))
	for len(changes) < maxTakenChanges && s.queue.Len() > 0 {
		e := s.queue.Remove(s.queue.Front()).(*issueEntry)
		changes = append(changes, takenChange{
			kind: e.pending, issueID: e.id, issue: e.issue, charged: e.charged, chargedType: e.chargedType, unknown: e.unknown,
			owner: e.owner,
		})
		switch {
		case e.pending != pendingResolve:
			e.base, e.heldName, e.resolvedAt = baseHeld, e.issue.IssueName, time.Time{}
		case e.base == baseResolved:
			// A retry: resolved already, it keeps ResolvedAt.
		case e.base == baseHeld:
			e.base, e.heldName, e.resolvedAt = baseResolved, "", now // noteResolved records its ResolvedAt
		default:
			// An unknown issue: markRestored drops these resolutions, and the worker only takes changes once
			// loaded, so only a test taking changes directly gets here.
			delete(s.entries, e.id)
		}
		e.pending, e.issue, e.elem = pendingNone, nil, nil
		e.charged, e.chargedType, e.unknown = false, "", false
	}
	if s.queue.Len() == 0 {
		// Barriers wait for every change admitted before them.
		barriers, s.barriers = s.barriers, nil
	}
	return changes, barriers, true
}

// applyPending applies what is pending: each issue's change, in the order of its first pending change. It returns false when it applied nothing: nothing was pending, or the store is still
// loading, so changes wait for restore. Runs on the worker.
func (h *healthPlatformImpl) applyPending() bool {
	h.pendingMu.Lock()
	if h.phase == phaseLoading {
		// Changes wait for restore, which may give their issues a base: applied now, a resolution of a saved issue
		// would change nothing, and restore would then hold the issue as active.
		h.pendingMu.Unlock()
		return false
	}
	changes, barriers, ok := h.pendingState.take()
	h.pendingState.pruneResolved(time.Now())
	h.pendingMu.Unlock()
	if !ok {
		return false
	}

	for _, change := range changes {
		switch change.kind {
		case pendingReport:
			h.apply(func() { h.applyReport(change.issue, change.owner) })
		case pendingResolve:
			h.apply(func() { h.resolveIssue(change.issueID) })
		}
		h.release(change)
	}
	for _, fn := range barriers {
		fn()
	}
	return true
}

// release frees the bounds a change counted against, once the worker applied it.
func (h *healthPlatformImpl) release(change takenChange) {
	if !change.charged && !change.unknown {
		return
	}
	h.pendingMu.Lock()
	defer h.pendingMu.Unlock()
	s := &h.pendingState
	if change.charged {
		s.releaseCharge(change.chargedType)
		s.newTotal--
	}
	if change.unknown {
		s.unknownResolutions--
	}
}
