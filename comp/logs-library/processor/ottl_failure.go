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

	// A failed mask drops the log: masking is fail-closed.
	ottlOutcomeDropped = "dropped"
	// A failed include or exclude filter is skipped: the log passes through that rule.
	ottlOutcomeSkipped = "skipped"
)

// dropWarner is implemented by compiled OTTL masks, which rate-limit the
// Agent-log warning about the logs they drop, one limiter per rule.
type dropWarner interface{ ShouldWarnDrop() bool }

// recordOTTLFailure reports that an OTTL rule could not run on msg. It counts the
// failure in the source's status. When a mask dropped the log, it also warns in
// the Agent log, at most once per rule per interval; a filter that cannot run
// keeps the log, as designed, so it is only counted. Reports carry only a
// classification of err: the error text and the message can both hold log
// content, so neither is passed on. It only runs for failures, so it costs
// nothing when rules run.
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
	if outcome != ottlOutcomeDropped {
		return
	}
	if warner, ok := rule.OTTLProgram.(dropWarner); !ok || !warner.ShouldWarnDrop() {
		return
	}
	log.Warnf("logs source %q: OTTL %s rule %q could not run (%s); the log was dropped; %d log(s) affected so far",
		msg.Origin.LogSource.Name, rule.Type, rule.Name, reason, count)
}
