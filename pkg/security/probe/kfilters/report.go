// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package kfilters holds kfilters related files
package kfilters

import (
	"encoding/json"
	"slices"

	"github.com/DataDog/datadog-agent/pkg/security/probe/config"
	"github.com/DataDog/datadog-agent/pkg/security/probe/kfilters/regexdfa"
	"github.com/DataDog/datadog-agent/pkg/security/secl/compiler/eval"
	"github.com/DataDog/datadog-agent/pkg/security/secl/rules"
	"github.com/DataDog/datadog-agent/pkg/security/seclog"
)

// AcceptModeRule describes a rule that is in accept mode
type AcceptModeRule struct {
	RuleID string `json:"rule_id"`
}

// ApproverReport describes the result of the kernel policy and the approvers for an event type
type ApproverReport struct {
	Mode            PolicyMode       `json:"mode"`
	Approvers       rules.Approvers  `json:"approvers,omitempty"`
	AcceptModeRules []AcceptModeRule `json:"accept_mode_rules,omitempty"`
	ApproversOnly   []eval.Field     `json:"approvers_only,omitempty"`
}

// FilterReport describes the event types and their associated policy policies
type FilterReport struct {
	ApproverReports  map[eval.EventType]*ApproverReport `json:"approvers,omitempty"`
	DiscardersReport *rules.DiscardersReport            `json:"discarders,omitempty"`
	Stats            *rules.ApproverStats               `json:"stats,omitempty"`

	// RegexDFA is the automaton of the regular expression approvers of all the event types, nil without any
	RegexDFA *regexdfa.DFA `json:"-"`
}

// MarshalJSON marshals the FilterReport to JSON
func (r *FilterReport) MarshalJSON() ([]byte, error) {
	approverReports := make(map[eval.EventType]json.RawMessage)

	for eventType, report := range r.ApproverReports {
		if (report.Mode == PolicyModeNoFilter || report.Mode == PolicyModeAccept) && len(report.AcceptModeRules) == 0 {
			continue
		}
		raw, err := json.Marshal(report)
		if err != nil {
			return nil, err
		}
		approverReports[eventType] = raw
	}

	report := struct {
		ApproverReports  map[eval.EventType]json.RawMessage `json:"approvers,omitempty"`
		DiscardersReport *rules.DiscardersReport            `json:"discarders,omitempty"`
		Stats            *rules.ApproverStats               `json:"stats,omitempty"`
	}{
		ApproverReports:  approverReports,
		DiscardersReport: r.DiscardersReport,
		Stats:            r.Stats,
	}

	return json.Marshal(report)
}

// String returns a JSON representation of the FilterReport
func (r *FilterReport) String() string {
	content, _ := json.Marshal(r)
	return string(content)
}

func computeApprovers(config *config.Config, rs *rules.RuleSet) (*FilterReport, []*rules.Rule, error) {
	approverModels := modelsFor(config)
	filterReport, noDiscarderRules, err := computeApproversWithModels(config, rs, approverModels)
	if err != nil || !config.EnableRegexApprovers || len(regexModels) == 0 {
		return filterReport, noDiscarderRules, err
	}

	// each regular expression approver fits in the automaton on its own, but they may not all fit together
	if filterReport.RegexDFA, err = mergeRegexApprovers(filterReport); err != nil {
		seclog.Warnf("couldn't merge the regex approvers, computing the approvers without them: %s", err)
		return computeApproversWithModels(config, rs, models)
	}
	return filterReport, noDiscarderRules, nil
}

func computeApproversWithModels(config *config.Config, rs *rules.RuleSet, models map[eval.EventType]rules.ApproverModel) (*FilterReport, []*rules.Rule, error) {
	// get the approvers and accept mode rules
	approvers, stats, noDiscarderRules, err := rs.GetApprovers(models)
	if err != nil {
		return nil, nil, err
	}

	filterReport := &FilterReport{
		ApproverReports:  make(map[eval.EventType]*ApproverReport),
		DiscardersReport: &rules.DiscardersReport{},
		Stats:            stats,
	}

	// generate the approver reports
	for _, eventType := range rs.GetEventTypes() {
		report := &ApproverReport{Mode: PolicyModeDeny}
		filterReport.ApproverReports[eventType] = report

		if !config.EnableKernelFilters {
			report.Mode = PolicyModeNoFilter
			continue
		}

		if !config.EnableApprovers {
			report.Mode = PolicyModeAccept
			continue
		}

		if _, exists := models[eventType]; !exists {
			report.Mode = PolicyModeAccept
			continue
		}

		if values, exists := approvers[eventType]; exists {
			report.Approvers = values

			// report approvers that are marked as approver only
			for field, fieldValues := range values {
				if slices.ContainsFunc(fieldValues, func(value rules.FilterValue) bool { return value.Mode == rules.ApproverOnlyMode }) {
					report.ApproversOnly = append(report.ApproversOnly, field)
				}
			}
			slices.Sort(report.ApproversOnly)
		} else {
			report.Mode = PolicyModeAccept
			if rule := stats.AcceptModeRules[eventType]; rule != nil {
				report.AcceptModeRules = append(report.AcceptModeRules, AcceptModeRule{
					RuleID: rule.ID,
				})
			}
		}
	}

	return filterReport, noDiscarderRules, nil
}

func ruleListToMap(rules []*rules.Rule) map[eval.RuleID]bool {
	m := make(map[eval.RuleID]bool, len(rules))
	for _, rule := range rules {
		m[rule.ID] = true
	}
	return m
}

// ComputeFilters computes the approver and discarder and returns a FilterReport
func ComputeFilters(config *config.Config, rs *rules.RuleSet) (*FilterReport, error) {
	filterReport, noDiscarderRules, err := computeApprovers(config, rs)
	if err != nil {
		return nil, err
	}
	// the kernel checks the auid discarders before the approvers, the approver-only ones included
	rs.WithExcludedRuleFromDiscarders(ruleListToMap(noDiscarderRules), "process.auid")

	if filterReport.DiscardersReport, err = rs.GetDiscardersReport(); err != nil {
		return nil, err
	}

	return filterReport, nil
}
