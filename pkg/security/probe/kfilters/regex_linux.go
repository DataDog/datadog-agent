// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

package kfilters

import (
	"github.com/DataDog/datadog-agent/pkg/security/probe/kfilters/regexdfa"
)

// mergeRegexApprovers merges the regular expression approvers of all the event types into one automaton. It returns
// a nil automaton when there is none.
func mergeRegexApprovers(report *FilterReport) (*regexdfa.DFA, error) {
	var entries []regexdfa.Entry
	for eventType, approverReport := range report.ApproverReports {
		eventEntries, err := RegexEntries(eventType, approverReport.Approvers)
		if err != nil {
			return nil, err
		}
		entries = append(entries, eventEntries...)
	}
	if len(entries) == 0 {
		return nil, nil
	}
	return regexdfa.Compile(entries, RegexDFAMaxStates)
}
