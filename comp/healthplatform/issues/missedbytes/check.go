// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

package missedbytes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"time"

	hostnameinterface "github.com/DataDog/datadog-agent/comp/core/hostname/hostnameinterface/def"
	"github.com/DataDog/datadog-agent/comp/healthplatform/issues/internal/logsissue"
	runnerdef "github.com/DataDog/datadog-agent/comp/healthplatform/runner/def"
	logsmetrics "github.com/DataDog/datadog-agent/comp/logs-library/metrics"
)

var errLogsAgentNotRunning = errors.New("missedbytes: logs agent not running")

// maxBreakdownSources caps the tuples listed individually; totals cover them all.
const maxBreakdownSources = 10

type checker struct {
	hostname hostnameinterface.Component
}

func newChecker(hostname hostnameinterface.Component) *checker {
	return &checker{hostname: hostname}
}

// Run summarises every ongoing incident into one issue: the backend keeps a single
// row per {org, issue_type}. Once every incident has gone 30 minutes without a new
// loss the tracker returns nothing, and the next check (up to 15 minutes) and egress
// tick (up to 15 more) resolve the issue, so within an hour of the last loss.
// Always empty on Windows, where the tailer holds no os.File to size a loss with.
func (c *checker) Run() ([]runnerdef.IssueReport, error) {
	// Error means "state unknown" and leaves the scheduler's active ids alone; nil
	// would resolve the running agent's issue. See MarkLogsAgentRunning.
	if !logsmetrics.LogsAgentRunning() {
		return nil, errLogsAgentNotRunning
	}

	summaries := logsmetrics.MissedBytesSnapshot()
	if len(summaries) == 0 {
		return nil, nil
	}

	var totalBytes, totalRotations int64
	var startedAt, lastLossAt time.Time
	// The longest incident, one source and service from its start to its last
	// loss, rates severity: two short incidents on different sources are not an
	// hour of loss.
	var longestIncident time.Duration
	// The earliest time the counts can cover: startedAt, or later once an incident
	// outlasted a day and its totals restarted.
	var countsSince time.Time
	// Counted here, not in BuildIssue, which only receives the capped breakdown.
	distinctSources := make(map[string]struct{}, len(summaries))
	for _, s := range summaries {
		totalBytes += s.Bytes
		totalRotations += s.Rotations
		distinctSources[s.Source] = struct{}{}
		if startedAt.IsZero() || s.StartedAt.Before(startedAt) {
			startedAt = s.StartedAt
		}
		if s.LastLossAt.After(lastLossAt) {
			lastLossAt = s.LastLossAt
		}
		longestIncident = max(longestIncident, s.LastLossAt.Sub(s.StartedAt))
		if countsSince.IsZero() || s.CountsSince.Before(countsSince) {
			countsSince = s.CountsSince
		}
	}

	top, omitted := rankSources(summaries)
	encoded, err := json.Marshal(top)
	if err != nil {
		return nil, fmt.Errorf("missedbytes: encode breakdown: %w", err)
	}

	hostname := c.hostname.GetSafe(context.Background())
	return []runnerdef.IssueReport{{
		IssueID:   logsissue.HostIssueID(IssueID, hostname),
		IssueName: IssueName,
		Source:    logsissue.Source,
		Context: map[string]string{
			contextKeyBytes:               strconv.FormatInt(totalBytes, 10),
			contextKeyRotations:           strconv.FormatInt(totalRotations, 10),
			contextKeySourceCount:         strconv.Itoa(len(distinctSources)),
			contextKeyPairsOmitted:        strconv.Itoa(omitted),
			contextKeyStartedAt:           startedAt.UTC().Format(time.RFC3339),
			contextKeyLastLossAt:          lastLossAt.UTC().Format(time.RFC3339),
			contextKeyCountsSince:         countsSince.UTC().Format(time.RFC3339),
			contextKeyLongestIncidentSecs: strconv.FormatInt(int64(longestIncident/time.Second), 10),
			contextKeySources:             string(encoded),
		},
	}}, nil
}

// rankSources keeps the maxBreakdownSources largest tuples and returns how many it
// dropped. Ties break on source then service so ticks stay byte-identical.
func rankSources(summaries []logsmetrics.MissedBytesSummary) ([]sourceLoss, int) {
	ranked := make([]sourceLoss, 0, len(summaries))
	for _, s := range summaries {
		ranked = append(ranked, sourceLoss{
			Source:    s.Source,
			Service:   s.Service,
			Bytes:     s.Bytes,
			Rotations: s.Rotations,
		})
	}

	sort.Slice(ranked, func(i, j int) bool {
		if ranked[i].Bytes != ranked[j].Bytes {
			return ranked[i].Bytes > ranked[j].Bytes
		}
		if ranked[i].Source != ranked[j].Source {
			return ranked[i].Source < ranked[j].Source
		}
		return ranked[i].Service < ranked[j].Service
	})

	if len(ranked) <= maxBreakdownSources {
		return ranked, 0
	}
	return ranked[:maxBreakdownSources], len(ranked) - maxBreakdownSources
}
