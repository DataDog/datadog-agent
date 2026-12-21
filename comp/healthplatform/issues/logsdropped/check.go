// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

package logsdropped

import (
	"context"
	"errors"

	hostnameinterface "github.com/DataDog/datadog-agent/comp/core/hostname/hostnameinterface/def"
	"github.com/DataDog/datadog-agent/comp/healthplatform/issues/internal/logshared"
	runnerdef "github.com/DataDog/datadog-agent/comp/healthplatform/runner/def"
	logsmetrics "github.com/DataDog/datadog-agent/comp/logs-library/metrics"
)

var errLogsAgentNotRunning = errors.New("logsdropped: logs agent not running")

type checker struct {
	hostname hostnameinterface.Component
}

func newChecker(hostname hostnameinterface.Component) *checker {
	return &checker{hostname: hostname}
}

// Run folds every ongoing incident into one issue per host: the backend keeps a
// single row per {org, issue_type}. The issue resolves once every incident has ended,
// because the tracker then returns nothing: 30 minutes without a new drop, or at
// once for a refusal when its endpoint accepts logs again. The next check (up to
// 15 minutes) and the next egress tick (up to 15 more) then resolve it, so up to
// an hour after the last drop, or about 30 minutes after a refusal ends.
func (c *checker) Run() ([]runnerdef.IssueReport, error) {
	// Error means "state unknown" and leaves the scheduler's active ids alone; nil
	// would resolve the running agent's issue. See MarkLogsAgentRunning.
	if !logsmetrics.LogsAgentRunning() {
		return nil, errLogsAgentNotRunning
	}

	drops := logsmetrics.DroppedLogsSnapshot()
	if len(drops) == 0 {
		return nil, nil
	}

	return []runnerdef.IssueReport{{
		IssueID:   logshared.HostIssueID(IssueID, c.hostname.GetSafe(context.Background())),
		IssueName: IssueName,
		Source:    logshared.Source,
		Context:   summarize(drops).context(),
	}}, nil
}
