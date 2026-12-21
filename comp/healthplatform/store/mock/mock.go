// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

//go:build test

// Package mock provides a mock implementation of the health-platform component
package mock

import (
	"errors"
	"sync"
	"testing"

	healthplatformpayload "github.com/DataDog/agent-payload/v5/healthplatform"
	"google.golang.org/protobuf/proto"

	healthplatform "github.com/DataDog/datadog-agent/comp/healthplatform/store/def"
)

type Mock struct {
	t             testing.TB
	mu            sync.Mutex
	reconcileMu   sync.Mutex
	ownedIDs      map[string]map[string]struct{}
	issues        map[string]*healthplatformpayload.Issue
	observer      healthplatform.IssuesObserver
	resolvedIDs   []string
	reportErrOnID string
	reportErr     error
	resolveErr    error
	resourceType  string
	resourceID    string
}

// Option configures the mock store returned by New.
type Option func(*Mock)

// WithIssue pre-populates the store with an issue.
func WithIssue(issue *healthplatformpayload.Issue) Option {
	return func(m *Mock) {
		m.issues[issue.Id] = proto.Clone(issue).(*healthplatformpayload.Issue)
	}
}

// WithReportIssueError makes ReportIssue return err for issueID; other issues
// are stored normally.
func WithReportIssueError(issueID string, err error) Option {
	return func(m *Mock) {
		m.reportErrOnID = issueID
		m.reportErr = err
	}
}

// SetResolveIssueError makes ResolveIssue return err, without resolving
// anything, until it is called again with nil. It stands in for a dropped resolution.
func (m *Mock) SetResolveIssueError(err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.resolveErr = err
}

// WithResourceIdentity overrides the resourceType/resourceID returned by
// ResourceIdentity, which otherwise defaults to ("host", "test-host").
func WithResourceIdentity(resourceType, resourceID string) Option {
	return func(m *Mock) {
		m.resourceType = resourceType
		m.resourceID = resourceID
	}
}

// New returns a mock health platform store for testing.
func New(t testing.TB, opts ...Option) *Mock {
	m := &Mock{
		t:            t,
		issues:       make(map[string]*healthplatformpayload.Issue),
		ownedIDs:     make(map[string]map[string]struct{}),
		resourceType: "host",
		resourceID:   "test-host",
	}
	for _, o := range opts {
		o(m)
	}
	return m
}

// Observer returns the observer registered via RegisterIssuesObserver.
func (m *Mock) Observer() healthplatform.IssuesObserver {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.observer
}

// ResolvedIDs returns the IDs passed to ResolveIssue, in call order.
func (m *Mock) ResolvedIDs() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]string, len(m.resolvedIDs))
	copy(out, m.resolvedIDs)
	return out
}

func (m *Mock) RegisterIssuesObserver(obs healthplatform.IssuesObserver) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.observer = obs
}

func (m *Mock) ReportIssue(issue *healthplatformpayload.Issue) error {
	m.t.Helper()
	if issue == nil || issue.Id == "" {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.reportErr != nil && issue.Id == m.reportErrOnID {
		return m.reportErr
	}
	m.issues[issue.Id] = proto.Clone(issue).(*healthplatformpayload.Issue)
	return nil
}

// ReconcileIssues synchronously reports a snapshot and resolves omitted issues previously admitted for owner.
func (m *Mock) ReconcileIssues(owner string, issues []*healthplatformpayload.Issue) error {
	return m.reconcile(owner, issues, true)
}

// ReportOwnedIssues synchronously reports issues for owner without resolving any omitted issues.
func (m *Mock) ReportOwnedIssues(owner string, issues []*healthplatformpayload.Issue) error {
	return m.reconcile(owner, issues, false)
}

func (m *Mock) reconcile(owner string, issues []*healthplatformpayload.Issue, resolveOmitted bool) error {
	m.reconcileMu.Lock()
	defer m.reconcileMu.Unlock()
	if owner == "" {
		return errors.New("issue owner cannot be empty")
	}
	var errs []error
	reported := make(map[string]*healthplatformpayload.Issue, len(issues))
	for _, issue := range issues {
		if issue == nil || issue.Id == "" {
			errs = append(errs, errors.New("issue and issue id must not be empty"))
			continue
		}
		reported[issue.Id] = issue
	}
	if m.ownedIDs[owner] == nil {
		m.ownedIDs[owner] = make(map[string]struct{})
	}
	for id, issue := range reported {
		if err := m.ReportIssue(issue); err != nil {
			errs = append(errs, err)
			continue
		}
		for _, owned := range m.ownedIDs {
			delete(owned, id)
		}
		m.ownedIDs[owner][id] = struct{}{}
	}
	if !resolveOmitted {
		return errors.Join(errs...)
	}
	for id := range m.ownedIDs[owner] {
		if reported[id] != nil || m.GetIssue(id) == nil {
			continue
		}
		if err := m.ResolveIssue(id); err != nil {
			errs = append(errs, err)
			continue
		}
	}
	return errors.Join(errs...)
}

func (m *Mock) GetAllIssues() (int, map[string]*healthplatformpayload.Issue) {
	m.mu.Lock()
	defer m.mu.Unlock()
	count := 0
	result := make(map[string]*healthplatformpayload.Issue)
	for id, issue := range m.issues {
		if issue != nil {
			result[id] = proto.Clone(issue).(*healthplatformpayload.Issue)
			count++
		}
	}
	return count, result
}

func (m *Mock) GetIssue(issueID string) *healthplatformpayload.Issue {
	m.mu.Lock()
	defer m.mu.Unlock()
	issue := m.issues[issueID]
	if issue == nil {
		return nil
	}
	return proto.Clone(issue).(*healthplatformpayload.Issue)
}

func (m *Mock) ResolveIssue(issueID string) error {
	m.mu.Lock()
	if m.resolveErr != nil {
		err := m.resolveErr
		m.mu.Unlock()
		return err
	}
	issue := m.issues[issueID]
	delete(m.issues, issueID)
	m.resolvedIDs = append(m.resolvedIDs, issueID)
	obs := m.observer
	m.mu.Unlock()
	if issue != nil {
		notifyResolved(obs, issue)
	}
	return nil
}

// notifyResolved sends a resolved tombstone for issue to obs, mirroring the
// real store: ResolveIssue always notifies with
// State == RESOLVED, regardless of the issue's state beforehand, and the
// send is non-blocking so a full or unread observer channel can't hang the
// caller.
func notifyResolved(obs healthplatform.IssuesObserver, issue *healthplatformpayload.Issue) {
	if obs.ResolvedCh == nil {
		return
	}
	resolved := proto.Clone(issue).(*healthplatformpayload.Issue)
	if resolved.PersistedIssue == nil {
		resolved.PersistedIssue = &healthplatformpayload.PersistedIssue{}
	}
	resolved.PersistedIssue.State = healthplatformpayload.IssueState_ISSUE_STATE_RESOLVED
	select {
	case obs.ResolvedCh <- resolved:
	default:
	}
}

func (m *Mock) GetActiveIssueIDsByIssueName(issueName string) []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var ids []string
	for id, issue := range m.issues {
		if issue != nil && issue.IssueName == issueName {
			ids = append(ids, id)
		}
	}
	return ids
}

// IssueDiscriminator returns hostID unchanged; tests that care about
// deployment_id collapse should assert against selfident directly.
func (m *Mock) IssueDiscriminator(hostID string) string {
	return hostID
}

// ResourceID returns the resourceID configured via WithResourceIdentity,
// defaulting to "test-host".
func (m *Mock) ResourceID() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.resourceID
}

// ResourceIdentity returns the resourceType/resourceID configured via
// WithResourceIdentity, defaulting to ("host", "test-host"), ignoring
// hostname.
func (m *Mock) ResourceIdentity(_ string) (string, string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.resourceType, m.resourceID
}
