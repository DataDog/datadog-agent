// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

package agenthealth

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/DataDog/agent-payload/v5/healthplatform"

	"github.com/DataDog/datadog-agent/test/fakeintake/aggregator"
)

const (
	defaultIssueTimeout      = 2 * time.Minute
	defaultIssuePollInterval = 10 * time.Second
)

func findIssuesByID(t testing.TB, report *aggregator.AgentHealthPayload, issueID string) []*healthplatform.Issue {
	t.Helper()
	if report == nil || report.HealthReport == nil || issueID == "" {
		return nil
	}
	issue := report.Issues[issueID]
	if issue.GetId() != issueID {
		return nil
	}
	return []*healthplatform.Issue{issue}
}

// findIssuesByPrefix discovers scoped instances with a nonempty discriminator after the colon.
func findIssuesByPrefix(report *aggregator.AgentHealthPayload, prefix string) []*healthplatform.Issue {
	if report == nil || report.HealthReport == nil || prefix == "" {
		return nil
	}
	prefix = strings.TrimSuffix(prefix, ":") + ":"
	var results []*healthplatform.Issue
	for id, issue := range report.Issues {
		if suffix, ok := strings.CutPrefix(id, prefix); ok && suffix != "" && issue.GetId() == id {
			results = append(results, issue)
		}
	}
	return results
}

var matchesIssueDigest = regexp.MustCompile(`^[0-9a-f]{16}$`).MatchString

type healthReports func() ([]*aggregator.AgentHealthPayload, error)

type issueExpectation struct {
	id           string
	idPrefix     string
	matchesScope func(string) bool
	resourceType string
	resourceID   string
	name         string
	issueType    string
	category     string
	severity     healthplatform.IssueSeverity
	source       string
	location     string
	tags         []string
	matchesExtra func(*structpb.Struct) bool
	firstSeen    string
	lastSeen     string
	activeAt     time.Time
}

func (want issueExpectation) freshReport(report *aggregator.AgentHealthPayload, after time.Time) bool {
	if report == nil || report.HealthReport == nil || !report.GetCollectedTime().After(after) {
		return false
	}
	host := report.GetHost()
	return want.resourceID != "" && host.GetResourceId() == want.resourceID && host.GetResourceType() == want.resourceType &&
		(want.resourceType != "host" || host.GetHostname() == want.resourceID)
}

func (want issueExpectation) match(t testing.TB, report *aggregator.AgentHealthPayload, after time.Time, state healthplatform.IssueState) *healthplatform.Issue {
	t.Helper()
	if !want.freshReport(report, after) {
		return nil
	}
	activeCount := want.activeCount(report)
	if activeCount > 1 || (state == healthplatform.IssueState_ISSUE_STATE_RESOLVED && activeCount != 0) {
		return nil
	}
	var candidates []*healthplatform.Issue
	switch {
	case want.id != "":
		candidates = findIssuesByID(t, report, want.id)
	case state == healthplatform.IssueState_ISSUE_STATE_ACTIVE && want.matchesScope != nil:
		candidates = findIssuesByPrefix(report, want.idPrefix)
	}
	for _, issue := range candidates {
		if !want.matchesInstance(issue, state) || !want.lifecycleMatches(issue, after, state) {
			continue
		}
		// A resolved tombstone carries only the instance identity, category, and lifecycle.
		if state == healthplatform.IssueState_ISSUE_STATE_RESOLVED || want.activeDetailsMatch(issue) {
			return issue
		}
	}
	return nil
}

func (want issueExpectation) activeCount(report *aggregator.AgentHealthPayload) int {
	count := 0
	for _, issue := range report.Issues {
		if issue.GetIssueType() == want.issueType && issue.GetPersistedIssue().GetState() == healthplatform.IssueState_ISSUE_STATE_ACTIVE {
			count++
		}
	}
	return count
}

func (want issueExpectation) lifecycleMatches(issue *healthplatform.Issue, after time.Time, state healthplatform.IssueState) bool {
	if state != healthplatform.IssueState_ISSUE_STATE_ACTIVE && state != healthplatform.IssueState_ISSUE_STATE_RESOLVED {
		return false
	}
	lifecycle := issue.GetPersistedIssue()
	firstSeen, firstErr := time.Parse(time.RFC3339, lifecycle.GetFirstSeen())
	lastSeen, lastErr := time.Parse(time.RFC3339, lifecycle.GetLastSeen())
	if firstErr != nil || lastErr != nil || lastSeen.Before(firstSeen) {
		return false
	}
	if want.firstSeen != "" {
		capturedLastSeen, err := time.Parse(time.RFC3339, want.lastSeen)
		if err != nil || lifecycle.GetFirstSeen() != want.firstSeen || lastSeen.Before(capturedLastSeen) {
			return false
		}
	}
	if state == healthplatform.IssueState_ISSUE_STATE_ACTIVE {
		return lifecycle.GetResolvedAt() == ""
	}
	resolvedAt, err := time.Parse(time.RFC3339, lifecycle.GetResolvedAt())
	capturedLastSeen, capturedErr := time.Parse(time.RFC3339, want.lastSeen)
	// Store timestamps have second precision; an indistinguishable same-second transition is insufficient evidence.
	return want.firstSeen != "" && capturedErr == nil && err == nil && resolvedAt.After(capturedLastSeen) &&
		!resolvedAt.Before(lastSeen) && !resolvedAt.Before(after)
}

func (want *issueExpectation) captureActive(issue *healthplatform.Issue, collected time.Time) {
	want.id = issue.GetId()
	want.firstSeen = issue.GetPersistedIssue().GetFirstSeen()
	want.lastSeen = issue.GetPersistedIssue().GetLastSeen()
	want.activeAt = collected
}

func (want issueExpectation) matchesInstance(issue *healthplatform.Issue, state healthplatform.IssueState) bool {
	if issue == nil || issue.PersistedIssue == nil || issue.PersistedIssue.State != state ||
		issue.IssueName != want.name || issue.IssueType != want.issueType || issue.Category != want.category {
		return false
	}
	if want.id != "" {
		return issue.Id == want.id
	}
	scope, ok := strings.CutPrefix(issue.Id, strings.TrimSuffix(want.idPrefix, ":")+":")
	return ok && scope != "" && want.matchesScope != nil && want.matchesScope(scope)
}

func (want issueExpectation) activeDetailsMatch(issue *healthplatform.Issue) bool {
	if issue.Source != want.source || issue.Severity != want.severity || issue.Location != want.location ||
		issue.Extra == nil || want.matchesExtra == nil || !want.matchesExtra(issue.Extra) || issue.GetRemediation().GetSummary() == "" {
		return false
	}
	for _, tag := range want.tags {
		if !slices.Contains(issue.Tags, tag) {
			return false
		}
	}
	return slices.ContainsFunc(issue.Remediation.Steps, func(step *healthplatform.RemediationStep) bool {
		return step.GetText() != ""
	})
}

func (want issueExpectation) matchReports(t testing.TB, reports []*aggregator.AgentHealthPayload, after time.Time, state healthplatform.IssueState) (*healthplatform.Issue, time.Time, error) {
	t.Helper()
	reports = slices.Clone(reports)
	reports = slices.DeleteFunc(reports, func(report *aggregator.AgentHealthPayload) bool { return report == nil })
	slices.SortFunc(reports, func(a, b *aggregator.AgentHealthPayload) int {
		return a.GetCollectedTime().Compare(b.GetCollectedTime())
	})
	var found *healthplatform.Issue
	var collected time.Time
	resolved := false
	for _, report := range reports {
		boundary := after
		if !want.activeAt.IsZero() {
			boundary = want.activeAt.Add(-time.Nanosecond)
		}
		if !want.freshReport(report, boundary) {
			continue
		}
		if count := want.activeCount(report); count > 1 {
			return nil, time.Time{}, fmt.Errorf("found %d ACTIVE %s issues on %s %q at %s", count, want.issueType, want.resourceType, want.resourceID, report.GetCollectedTime())
		}
		if want.firstSeen != "" {
			issue := report.Issues[want.id]
			if resolved && issue == nil {
				if want.activeCount(report) != 0 {
					return nil, time.Time{}, fmt.Errorf("another ACTIVE %s issue appeared after %q resolved at %s", want.issueType, want.id, report.GetCollectedTime())
				}
				continue
			}
			if issue == nil {
				return nil, time.Time{}, fmt.Errorf("captured ACTIVE issue %q disappeared before %s at %s", want.id, state, report.GetCollectedTime())
			}
			observedState := issue.GetPersistedIssue().GetState()
			if observedState == healthplatform.IssueState_ISSUE_STATE_RESOLVED && want.activeCount(report) != 0 {
				return nil, time.Time{}, fmt.Errorf("another ACTIVE %s issue remained after %q resolved at %s", want.issueType, want.id, report.GetCollectedTime())
			}
			if !want.matchesInstance(issue, observedState) || !want.lifecycleMatches(issue, after, observedState) {
				return nil, time.Time{}, fmt.Errorf("captured lifecycle of %q changed or became stale at %s", want.id, report.GetCollectedTime())
			}
			if observedState == healthplatform.IssueState_ISSUE_STATE_RESOLVED &&
				(state != observedState || !report.GetCollectedTime().After(after)) {
				return nil, time.Time{}, fmt.Errorf("captured issue %q resolved before the expected recovery at %s", want.id, report.GetCollectedTime())
			}
			if resolved && observedState == healthplatform.IssueState_ISSUE_STATE_ACTIVE {
				return nil, time.Time{}, fmt.Errorf("captured issue %q became ACTIVE after resolution at %s", want.id, report.GetCollectedTime())
			}
		}
		if issue := want.match(t, report, after, state); issue != nil {
			found, collected = issue, report.GetCollectedTime()
			if state == healthplatform.IssueState_ISSUE_STATE_ACTIVE && want.firstSeen == "" {
				want.captureActive(issue, collected)
			}
			resolved = state == healthplatform.IssueState_ISSUE_STATE_RESOLVED
		}
	}
	return found, collected, nil
}

func (want *issueExpectation) waitFor(t *testing.T, getHealth healthReports, after time.Time, state healthplatform.IssueState) *healthplatform.Issue {
	t.Helper()
	var found *healthplatform.Issue
	var collected time.Time
	var historyErr error
	require.EventuallyWithT(t, func(ct *assert.CollectT) {
		reports, err := getHealth()
		require.NoError(ct, err)
		found, collected, historyErr = want.matchReports(t, reports, after, state)
		if found != nil || historyErr != nil {
			return
		}
		assert.Failf(ct, "no matching health issue", "wanted %s %s (id %q, prefix %q) on %s %q after %s, inspected %d reports",
			state, want.issueType, want.id, want.idPrefix, want.resourceType, want.resourceID, after, len(reports))
	}, defaultIssueTimeout, defaultIssuePollInterval)
	require.NoError(t, historyErr)
	if state == healthplatform.IssueState_ISSUE_STATE_ACTIVE && want.firstSeen == "" {
		want.captureActive(found, collected)
	}
	return found
}

// checkAbsent permits valid resolution history replayed on startup and rejects active or malformed issues of the given type.
func (want issueExpectation) checkAbsent(getHealth healthReports, after time.Time) error {
	reports, err := getHealth()
	if err != nil {
		return err
	}
	for _, report := range reports {
		if !want.freshReport(report, after) {
			continue
		}
		for id, issue := range report.Issues {
			if issue.GetIssueType() != want.issueType {
				continue
			}
			if id != issue.GetId() || !want.matchesInstance(issue, healthplatform.IssueState_ISSUE_STATE_RESOLVED) {
				return fmt.Errorf("unexpected %s issue %q on %s %q at %s", want.issueType, id, want.resourceType, want.resourceID, report.GetCollectedTime())
			}
		}
	}
	return nil
}

func invalidConfigIssue(hostname string) issueExpectation {
	return issueExpectation{
		idPrefix: "invalid-config", matchesScope: matchesIssueDigest, resourceType: "host", resourceID: hostname,
		name: "Invalid Config", issueType: "invalid_config", category: "configuration",
		severity: healthplatform.IssueSeverity_ISSUE_SEVERITY_MEDIUM, source: "config", location: "agent",
		tags: []string{"config", "schema"},
		matchesExtra: func(extra *structpb.Struct) bool {
			fields := extra.GetFields()
			if fields["config_path"].GetStringValue() != "/etc/datadog-agent/datadog.yaml" {
				return false
			}
			for _, violation := range fields["violations"].GetListValue().GetValues() {
				v := violation.GetStructValue().GetFields()
				if v["path"].GetStringValue() == "/check_runners" && v["actual_type"].GetStringValue() == "string" &&
					slices.ContainsFunc(v["expected_types"].GetListValue().GetValues(), func(kind *structpb.Value) bool {
						return kind.GetStringValue() == "integer"
					}) {
					return true
				}
			}
			return false
		},
	}
}
