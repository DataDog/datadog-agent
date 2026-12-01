// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package kfilters holds kfilters related files
package kfilters

import (
	"encoding/json"
	"fmt"
	"slices"

	"github.com/DataDog/datadog-agent/pkg/security/probe/config"
	"github.com/DataDog/datadog-agent/pkg/security/secl/compiler/eval"
	"github.com/DataDog/datadog-agent/pkg/security/secl/rules"
)

// AcceptModeRule describes a rule that is in accept mode
type AcceptModeRule struct {
	RuleID string `json:"rule_id"`
}

// KFilterSource describes an approver of a rule the kernel filter comes from
type KFilterSource struct {
	RuleID eval.RuleID        `json:"rule_id"`
	Field  eval.Field         `json:"field"`
	Value  interface{}        `json:"value"`
	Test   rules.ApproverTest `json:"test"`
	Weight int                `json:"weight"`
}

// KFilterReport describes a kernel filter of an event type
type KFilterReport struct {
	ID           string          `json:"id"`
	ApproverType string          `json:"approver_type"`
	Table        string          `json:"table"`
	Sources      []KFilterSource `json:"sources"`
	// Effective is the test of the kernel filter when it approves more than
	// the tests of its sources
	Effective *rules.ApproverTest `json:"effective,omitempty"`
}

// ApproverReport describes the result of the kernel policy and the approvers for an event type
type ApproverReport struct {
	Mode       PolicyMode      `json:"mode"`
	ModeReason ModeReason      `json:"mode_reason,omitempty"`
	Approvers  rules.Approvers `json:"approvers,omitempty"`
	// AcceptModeRules are the rules without approvers
	AcceptModeRules []AcceptModeRule `json:"accept_mode_rules,omitempty"`
	ApproversOnly   []eval.Field     `json:"approvers_only,omitempty"`
	// KFilters are the kernel filters of the approvers, in deny mode
	KFilters []KFilterReport `json:"kfilters,omitempty"`
	// KFiltersError is the error reporting the kernel filters
	KFiltersError string `json:"kfilters_error,omitempty"`
}

// FilterReport describes the event types and their associated policy policies
type FilterReport struct {
	ApproverReports  map[eval.EventType]*ApproverReport `json:"approvers,omitempty"`
	DiscardersReport *rules.DiscardersReport            `json:"discarders,omitempty"`
	Stats            *rules.ApproverStats               `json:"stats,omitempty"`
	// RuleApprovers are the approvers of the rules having some, of the event
	// types the kernel approves
	RuleApprovers map[eval.RuleID]rules.Approvers `json:"-"`
}

// ruleApprovers are the approvers of a rule, nil if it has none
type ruleApprovers struct {
	rule      *rules.Rule
	approvers rules.Approvers
}

// getRuleApprovers returns the approvers of each rule of an event type, in the
// order of the rules
func getRuleApprovers(rs *rules.RuleSet, eventType eval.EventType, model rules.ApproverModel) (all []ruleApprovers, err error) {
	defer func() {
		if r := recover(); r != nil {
			all, err = nil, fmt.Errorf("panic reporting the approvers of the rules of %s: %v", eventType, r)
		}
	}()

	bucket := rs.GetBucket(eventType)
	if bucket == nil {
		return nil, nil
	}
	for _, rule := range bucket.GetRules() {
		// a rule the approvers of which fail has none, as for the event type
		approvers, err := rs.GetRuleApprovers(rule, model)
		if err != nil {
			approvers = nil
		}
		all = append(all, ruleApprovers{rule: rule, approvers: approvers})
	}
	return all, nil
}

// String returns a JSON representation of the FilterReport
func (r *FilterReport) String() string {
	content, _ := json.Marshal(r)
	return string(content)
}

func computeApprovers(config *config.Config, rs *rules.RuleSet) (*FilterReport, []*rules.Rule, error) {
	// get the approvers and accept mode rules
	approvers, stats, noDiscarderRules, err := rs.GetApprovers(models)
	if err != nil {
		return nil, nil, err
	}

	filterReport := &FilterReport{
		ApproverReports:  make(map[eval.EventType]*ApproverReport),
		DiscardersReport: &rules.DiscardersReport{},
		Stats:            stats,
		RuleApprovers:    make(map[eval.RuleID]rules.Approvers),
	}

	// generate the approver reports
	for _, eventType := range rs.GetEventTypes() {
		report := &ApproverReport{Mode: PolicyModeDeny}
		filterReport.ApproverReports[eventType] = report

		if !config.EnableKernelFilters {
			report.Mode = PolicyModeNoFilter
			report.ModeReason = ModeReasonKernelFiltersDisabled
			continue
		}

		if !config.EnableApprovers {
			report.Mode = PolicyModeAccept
			report.ModeReason = ModeReasonApproversDisabled
			continue
		}

		model, exists := models[eventType]
		if !exists {
			report.Mode = PolicyModeAccept
			report.ModeReason = ModeReasonNoApproverModel
			continue
		}

		// the approvers of each rule, for the report only: a reporting error
		// is reported, it never fails the rule set
		rulesApprovers, reportErr := getRuleApprovers(rs, eventType, model)
		for _, ra := range rulesApprovers {
			if ra.approvers != nil {
				filterReport.RuleApprovers[ra.rule.ID] = ra.approvers
			}
		}

		if values, exists := approvers[eventType]; exists {
			report.ModeReason = ModeReasonApprovers
			report.Approvers = values

			// report approvers that are marked as approver only
			for field, fieldValues := range values {
				if slices.ContainsFunc(fieldValues, func(value rules.FilterValue) bool { return value.Mode == rules.ApproverOnlyMode }) {
					report.ApproversOnly = append(report.ApproversOnly, field)
				}
			}
			slices.Sort(report.ApproversOnly)

			if reportErr == nil {
				report.KFilters, reportErr = reportKFilters(eventType, values, rulesApprovers)
			}
		} else {
			report.Mode = PolicyModeAccept
			report.ModeReason = ModeReasonRulesWithoutApprovers
			if rule := stats.AcceptModeRules[eventType]; rule != nil {
				report.AcceptModeRules = append(report.AcceptModeRules, AcceptModeRule{
					RuleID: rule.ID,
				})
			}
			for _, ra := range rulesApprovers {
				if ra.approvers == nil && !slices.Contains(report.AcceptModeRules, AcceptModeRule{RuleID: ra.rule.ID}) {
					report.AcceptModeRules = append(report.AcceptModeRules, AcceptModeRule{RuleID: ra.rule.ID})
				}
			}
		}

		if reportErr != nil {
			report.KFiltersError = reportErr.Error()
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
