// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package utils

import (
	"fmt"
	"sort"
	"strings"
	"sync"
)

// processingFailure identifies logs on which a rule could not run, grouped by
// why it failed and what became of the log.
type processingFailure struct {
	rule, reason, outcome string
}

// ProcessingInfo tracks statistics for processing rules applied to a log source,
// and for the logs on which a rule could not run
type ProcessingInfo struct {
	rules    map[string]int64
	failures map[processingFailure]int64
	sync.Mutex
}

// NewProcessingInfo creates a new ProcessingRulesInfo instance
func NewProcessingInfo() *ProcessingInfo {
	return &ProcessingInfo{
		rules:    make(map[string]int64),
		failures: make(map[processingFailure]int64),
	}
}

// Inc increments the counter for a specific processing rule
func (p *ProcessingInfo) Inc(ruleName string) {
	p.Lock()
	defer p.Unlock()

	p.rules[ruleName]++
}

// GetCount returns the count for a specific processing rule
func (p *ProcessingInfo) GetCount(ruleName string) int64 {
	p.Lock()
	defer p.Unlock()

	return p.rules[ruleName]
}

// IncFailure counts a log on which a processing rule could not run and returns
// the new count for that rule, reason and outcome. The reason says why the rule
// failed and the outcome what became of the log, such as "dropped" or "skipped".
// Both appear in the status, so callers must pass short fixed labels, never log
// content or error text.
func (p *ProcessingInfo) IncFailure(ruleName, reason, outcome string) int64 {
	p.Lock()
	defer p.Unlock()

	key := processingFailure{rule: ruleName, reason: reason, outcome: outcome}
	count := p.failures[key] + 1
	p.failures[key] = count
	return count
}

// GetFailureCount returns how many logs a processing rule could not run on for
// a reason, with the given outcome.
func (p *ProcessingInfo) GetFailureCount(ruleName, reason, outcome string) int64 {
	p.Lock()
	defer p.Unlock()

	return p.failures[processingFailure{rule: ruleName, reason: reason, outcome: outcome}]
}

// Reset resets the processing info
func (p *ProcessingInfo) Reset() {
	p.Lock()
	defer p.Unlock()

	p.rules = make(map[string]int64)
	p.failures = make(map[processingFailure]int64)
}

// InfoKey returns the key for this info provider
func (p *ProcessingInfo) InfoKey() string {
	return "Processing Rules"
}

// Info returns the processing rules statistics as a slice of strings
func (p *ProcessingInfo) Info() []string {
	p.Lock()
	defer p.Unlock()

	if len(p.rules) == 0 && len(p.failures) == 0 {
		return []string{"No rules applied"}
	}

	// Lines are ordered by rule, then applied before failures, then reason and
	// outcome. Ordering the finished lines would reorder them as counts grow,
	// because a count precedes the reason in a failure line.
	type entry struct{ key, line string }
	entries := make([]entry, 0, len(p.rules)+len(p.failures))
	for ruleName, count := range p.rules {
		entries = append(entries, entry{
			key:  fmt.Sprintf("Rule [%s] applied", ruleName),
			line: fmt.Sprintf("Rule [%s] applied to %d log(s)", ruleName, count),
		})
	}
	for failure, count := range p.failures {
		entries = append(entries, entry{
			key:  fmt.Sprintf("Rule [%s] could not run\x00%s\x00%s", failure.rule, failure.reason, failure.outcome),
			line: fmt.Sprintf("Rule [%s] could not run on %d log(s): %s (%s)", failure.rule, count, failure.reason, failure.outcome),
		})
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].key < entries[j].key })

	info := make([]string, len(entries))
	for i, e := range entries {
		info[i] = e.line
	}

	return info
}

// String returns a lock-safe, formatted representation of the processing info.
func (p *ProcessingInfo) String() string {
	return strings.Join(p.Info(), ", ")
}
