// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package processor

import (
	"errors"

	"github.com/DataDog/datadog-agent/comp/logs/agent/config"
	"github.com/DataDog/datadog-agent/pkg/logs/message"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

// Why an OTTL rule could not run, and what became of the log. Both show in the
// source's status and in the Agent log, so they are fixed labels: never message
// content or error text, which can quote either.
const (
	ottlReasonNotJSON         = "not JSON"
	ottlReasonMissingParent   = "missing parent"
	ottlReasonEvaluationError = "evaluation error"

	// A failed mask drops the log unless its error policy allows later rules to run.
	ottlOutcomeDropped   = "dropped"
	ottlOutcomeContinued = "continued"
	// A failed include or exclude filter is skipped: the log passes through that rule.
	ottlOutcomeSkipped = "skipped"
)

// maskFailureWarner is implemented by compiled OTTL masks, which rate-limit
// Agent-log warnings about evaluation failures, one limiter per rule.
type maskFailureWarner interface{ ShouldWarnMaskFailure() bool }

// recordOTTLFailure reports that an OTTL rule could not run on msg. It counts the
// failure in the source's status. For masks, it also warns in the Agent log,
// at most once per rule per interval. Filter errors are only counted.
// Reports use fixed labels because the error and message can contain log data.
func recordOTTLFailure(msg *message.Message, rule *config.ProcessingRule, err error, outcome string) {
	reason := ottlReasonEvaluationError
	switch {
	case errors.Is(err, config.ErrOTTLNotJSON):
		reason = ottlReasonNotJSON
	case errors.Is(err, config.ErrOTTLMaskMissingParent):
		reason = ottlReasonMissingParent
	}
	count := msg.RecordProcessingRuleFailure(rule.Type, rule.Name, reason, outcome)
	if count == 0 {
		// The message has no source to attribute the failure to.
		return
	}
	if outcome != ottlOutcomeDropped && outcome != ottlOutcomeContinued {
		return
	}
	if warner, ok := rule.OTTLProgram.(maskFailureWarner); !ok || !warner.ShouldWarnMaskFailure() {
		return
	}
	consequence := "the log was dropped"
	if outcome == ottlOutcomeContinued {
		consequence = "processing continued without this mask"
	}
	log.Warnf("logs source %q: OTTL %s rule %q could not run (%s); %s; %d log(s) affected so far",
		msg.Origin.LogSource.Name, rule.Type, rule.Name, reason, consequence, count)
}
