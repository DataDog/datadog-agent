// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

package missedbytes

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/DataDog/agent-payload/v5/healthplatform"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/DataDog/datadog-agent/comp/healthplatform/issues/internal/logshared"
)

const (
	contextKeyBytes     = "bytes_missed"
	contextKeyRotations = "rotation_count"

	// Distinct source names, not tuples: this is the count that reaches the prose.
	contextKeySourceCount = "source_count"

	contextKeyPairsOmitted = "source_service_pairs_omitted"

	// When the earliest ongoing incident on this host started, and its most recent
	// loss across every source. They drive the "Since" text, not severity.
	contextKeyStartedAt  = "started_at"
	contextKeyLastLossAt = "last_loss_at"

	// The most losses in one ongoing incident (one source and service), with
	// rotations close together counted once. It rates severity only.
	contextKeyMaxIncidentRotations = "max_incident_rotations"

	// The earliest time the counts can cover: equal to started_at, or later once an
	// incident outlasted a day and its totals restarted (then the counts cover the
	// time since counts_since, as a lower bound, while started_at keeps the real
	// start).
	contextKeyCountsSince = "counts_since"

	// Context is map[string]string, so the breakdown travels as encoded sourceLoss.
	contextKeySources = "sources"
)

// brokenAfterLosses is how many losses one incident (one source and service) needs
// before the issue reads Broken: one or two rotations that outran the tailer are a
// Warning, a source that keeps losing data at every rotation is not. Losses within
// logsmetrics.RotationMergeWindow of each other count once, so several files or
// replicas rotating together are one loss. Each loss in an incident came less than
// logsmetrics.RotationQuietPeriod after the one before, so an hourly file turns
// Broken at its third loss, about two hours after the first.
const brokenAfterLosses = 3

// sourceLoss is one tuple's share of the host total. Its JSON tags are the wire
// contract with the check.
type sourceLoss struct {
	Source    string `json:"source"`
	Service   string `json:"service"`
	Bytes     int64  `json:"bytes"`
	Rotations int64  `json:"rotations"`
}

// MissedBytesIssue is the template for "log-data-lost-after-rotation" issues.
type MissedBytesIssue struct{}

// BuildIssue decodes the IssueReport.Context and builds the proto Issue.
func (MissedBytesIssue) BuildIssue(ctx map[string]string) (*healthplatform.Issue, error) {
	// Read, not summed: the breakdown holds only the largest maxBreakdownSources.
	bytesLost, _ := strconv.ParseInt(ctx[contextKeyBytes], 10, 64)
	rotations, _ := strconv.ParseInt(ctx[contextKeyRotations], 10, 64)
	sourceCount, _ := strconv.ParseInt(ctx[contextKeySourceCount], 10, 64)
	omitted, _ := strconv.ParseInt(ctx[contextKeyPairsOmitted], 10, 64)

	startedAt, lastLossAt, countsSince := ctx[contextKeyStartedAt], ctx[contextKeyLastLossAt], ctx[contextKeyCountsSince]
	// Once the totals restarted, the counts cover only the time since countsSince,
	// not a trailing 24 hours. Incidents restart at different times, so a later
	// restart dropped some of the losses after countsSince: the counts are a lower
	// bound.
	window, atLeast := "", ""
	if start, err := time.Parse(time.RFC3339, startedAt); err == nil {
		if since, err := time.Parse(time.RFC3339, countsSince); err == nil && since.After(start) {
			window = " since " + since.UTC().Format("2006-01-02 15:04 UTC")
			atLeast = "at least "
		}
	}
	if countsSince == "" {
		countsSince = logshared.Unknown
	}
	if startedAt == "" {
		startedAt = logshared.Unknown
	}
	if lastLossAt == "" {
		lastLossAt = logshared.Unknown
	}

	sources := decodeSources(ctx[contextKeySources])

	// Nameable only when one source and one service are the entire loss.
	named := sourceCount == 1 && len(sources) == 1 && omitted == 0

	scope := fmt.Sprintf("%d %s", sourceCount, logshared.Pluralize(sourceCount, "source"))
	origin := scope
	file := "a file"
	breakdown := describeSources(sources, omitted)
	if named {
		scope = "source " + sources[0].Source
		origin = fmt.Sprintf("source %q (service %q)", sources[0].Source, sources[0].Service)
		file = "the file"
		breakdown = ""
	}
	subject := "Logs from " + origin
	if t, err := time.Parse(time.RFC3339, startedAt); err == nil {
		subject = "Since " + t.UTC().Format("2006-01-02 15:04 UTC") + ", logs from " + origin
	}

	sentences := []string{
		fmt.Sprintf("%s never reached Datadog: %s%d log %s%s closed %s before the Agent finished reading it.",
			subject, atLeast, rotations, logshared.Pluralize(rotations, "rotation"), window, file),
	}
	if breakdown != "" {
		sentences = append(sentences, breakdown)
	}

	extra, err := structpb.NewStruct(map[string]any{
		contextKeyBytes:        bytesLost,
		contextKeyRotations:    rotations,
		contextKeySourceCount:  sourceCount,
		contextKeyPairsOmitted: omitted,
		contextKeyStartedAt:    startedAt,
		contextKeyLastLossAt:   lastLossAt,
		contextKeyCountsSince:  countsSince,
		contextKeySources:      sourcesAsExtra(sources),
	})
	if err != nil {
		return nil, fmt.Errorf("missedbytes: build issue extra: %w", err)
	}

	return &healthplatform.Issue{
		IssueName: IssueName,
		IssueType: IssueType,
		Title: fmt.Sprintf("Lost %s%s of logs from %s%s",
			atLeast, logshared.HumanizeBytes(bytesLost), scope, window),
		// One block, no newlines or markdown: `agent diagnose` prints this verbatim
		// behind a fixed prefix (comp/core/diagnose/format/format.go).
		Description: strings.Join(sentences, " "),
		Category:    logshared.Category,
		Location:    logshared.Location,
		Severity:    severity(ctx[contextKeyMaxIncidentRotations]),
		Source:      logshared.Source,
		Extra:       extra,
		Tags:        []string{"logs", "file-tailing", "rotation", "data-loss"},
		Remediation: &healthplatform.Remediation{
			Summary: remediationSummary,
			Steps:   logshared.Steps(remediationSteps...),
		},
	}, nil
}

// severity is HIGH (the Fleet UI's "Agent Health: Broken") once one incident (one
// source and service) has brokenAfterLosses losses, and MEDIUM
// (Warning) before that or when the count is unknown.
func severity(maxIncidentRotations string) healthplatform.IssueSeverity {
	n, err := strconv.ParseInt(maxIncidentRotations, 10, 64)
	if err == nil && n >= brokenAfterLosses {
		return healthplatform.IssueSeverity_ISSUE_SEVERITY_HIGH
	}
	return healthplatform.IssueSeverity_ISSUE_SEVERITY_MEDIUM
}

// decodeSources tolerates a malformed value: totals stay usable, so a failure only
// degrades the wording. Every consumer reads names through here, so it sanitizes.
func decodeSources(encoded string) []sourceLoss {
	if encoded == "" {
		return nil
	}
	var sources []sourceLoss
	if err := json.Unmarshal([]byte(encoded), &sources); err != nil {
		return nil
	}
	for i := range sources {
		sources[i].Source = logshared.SanitizeName(sources[i].Source)
		sources[i].Service = logshared.SanitizeName(sources[i].Service)
	}
	return sources
}

// describeSources renders the breakdown ranked by bytes, plus a count of what the
// cap left out. Rotation counts are left to Extra.
func describeSources(sources []sourceLoss, omitted int64) string {
	if len(sources) == 0 {
		return ""
	}
	parts := make([]string, 0, len(sources)+1)
	for _, s := range sources {
		parts = append(parts, fmt.Sprintf("%s/%s %s", s.Source, s.Service, logshared.HumanizeBytes(s.Bytes)))
	}
	if omitted > 0 {
		parts = append(parts, fmt.Sprintf("and %d other %s", omitted, logshared.Pluralize(omitted, "source/service pair")))
	}
	return "Most affected: " + strings.Join(parts, ", ") + "."
}

// sourcesAsExtra reshapes the breakdown so the backend receives objects, not a string.
func sourcesAsExtra(sources []sourceLoss) []any {
	values := make([]any, 0, len(sources))
	for _, s := range sources {
		values = append(values, map[string]any{
			"source":    s.Source,
			"service":   s.Service,
			"bytes":     s.Bytes,
			"rotations": s.Rotations,
		})
	}
	return values
}
