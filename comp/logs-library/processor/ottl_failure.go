// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package processor

import (
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/DataDog/datadog-agent/comp/logs/agent/config"
	"github.com/DataDog/datadog-agent/pkg/logs/message"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

// Why an OTTL rule could not run, and what became of the log. Both show in the
// source's status and in the Agent log, so they are fixed labels: never message
// content or error text, which can quote either.
const (
	ottlReasonNotJSON         = "not JSON"
	ottlReasonEvaluationError = "evaluation error"

	// A failed mask drops the log: masking is fail-closed.
	ottlOutcomeDropped = "dropped"
	// A failed include or exclude filter is skipped: the log passes through that rule.
	ottlOutcomeSkipped = "skipped"
)

const (
	// The Agent log reports the first log of each kind of failure, then at most once per interval.
	ottlFailureWarnInterval = 10 * time.Minute
	// Sources are told apart by name, which comes from configuration, so the limiters
	// stay few. Sources named after short-lived entities could churn, so past this
	// many, new kinds of failure share one limiter instead of growing the registry.
	maxOTTLFailureLimiters = 1024
)

// ottlFailureLimiters rate-limits the Agent-log warning about OTTL rules that could
// not run, once per source, rule, reason and outcome.
type ottlFailureLimiters struct {
	limiters sync.Map // ottlFailureKey -> *log.Limit
	size     atomic.Int64
}

type ottlFailureKey struct {
	source, ruleType, ruleName, reason, outcome string
}

var ottlFailureWarnings ottlFailureLimiters

// shouldLog reports whether this failure is due in the Agent log: the first time
// for each kind, then once per ottlFailureWarnInterval.
func (l *ottlFailureLimiters) shouldLog(key ottlFailureKey) bool {
	if limiter, ok := l.limiters.Load(key); ok {
		return limiter.(*log.Limit).ShouldLog()
	}
	if l.size.Load() >= maxOTTLFailureLimiters {
		key = ottlFailureKey{}
	}
	limiter, loaded := l.limiters.LoadOrStore(key, log.NewLogLimit(1, ottlFailureWarnInterval))
	if !loaded {
		l.size.Add(1)
	}
	return limiter.(*log.Limit).ShouldLog()
}

// recordOTTLFailure reports that an OTTL rule could not run on msg. It counts the
// failure in the source's status, and warns in the Agent log at a limited rate.
// Reports carry only a classification of err: the error text and the message
// can both hold log content, so neither is passed on. It only runs for failures,
// so it costs nothing when rules run.
func recordOTTLFailure(msg *message.Message, rule *config.ProcessingRule, err error, outcome string) {
	reason := ottlReasonEvaluationError
	if errors.Is(err, config.ErrOTTLNotJSON) {
		reason = ottlReasonNotJSON
	}
	count := msg.RecordProcessingRuleFailure(rule.Type, rule.Name, reason, outcome)
	if count == 0 {
		// The message has no source to attribute the failure to.
		return
	}
	source := msg.Origin.LogSource.Name
	if !ottlFailureWarnings.shouldLog(ottlFailureKey{source: source, ruleType: rule.Type, ruleName: rule.Name, reason: reason, outcome: outcome}) {
		return
	}
	effect := "the rule was skipped for the log"
	if outcome == ottlOutcomeDropped {
		effect = "the log was dropped"
	}
	log.Warnf("logs source %q: OTTL %s rule %q could not run (%s); %s; %d log(s) affected so far",
		source, rule.Type, rule.Name, reason, effect, count)
}
