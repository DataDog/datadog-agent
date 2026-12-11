// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package rules holds rules related files
package rules

import (
	"fmt"
	"io"
	"iter"
	"maps"
	"reflect"
	"slices"

	"github.com/hashicorp/go-multierror"
	"go.yaml.in/yaml/v3"

	"github.com/DataDog/datadog-agent/pkg/security/secl/compiler/eval"
	"github.com/DataDog/datadog-agent/pkg/security/secl/validators"
)

// PolicyMacro represents a macro loaded from a policy
type PolicyMacro struct {
	Def      *MacroDefinition
	Accepted bool
	Error    error
	Policy   *Policy
}

func (m *PolicyMacro) isAccepted() bool {
	return m.Accepted && m.Error == nil
}

// MergeWith merges macro m2 into m
func (m *PolicyMacro) MergeWith(m2 *PolicyMacro) error {
	switch m2.Def.Combine {
	case MergePolicy:
		if m.Def.Expression != "" || m2.Def.Expression != "" {
			return &ErrMacroLoad{Macro: m2, Err: ErrCannotMergeExpression}
		}
		m.Def.Values = append(m.Def.Values, m2.Def.Values...)
	case OverridePolicy:
		m.Def.Expression = m2.Def.Expression
		m.Def.Values = m2.Def.Values
	}
	return nil
}

// PolicyRule represents a rule loaded from a policy
type PolicyRule struct {
	Def      *RuleDefinition
	Actions  []*Action
	Accepted bool
	Error    error
	// FilterType is used to keep track of the type of filter that caused the rule to be filtered out
	FilterType FilterType
	// Policy includes policy information that might be updated when merging rules coming from multiple policies
	Policy PolicyInfo
	// ModifiedBy includes policy information of the rules that modified this rule (e.g. rule overrides or default rule activation)
	ModifiedBy []PolicyInfo
	// UsedBy includes policy information for all the policies that this rule is part of. These shouldn't change based when a rule is modified.
	UsedBy      []PolicyInfo
	EnableCount int // tracks the number of times the rule was enabled/disabled.It is only updated when merging conflicting rules.
	// BaseActions snapshots the rule's non-custom actions before custom overrides modify them.
	BaseActions    []*ActionDefinition
	HasBaseActions bool
}

// AreActionsSupported returns true if the actions defined on the rule are supported given a list of enabled event types
func (r *PolicyRule) AreActionsSupported(eventTypeEnabled map[eval.EventType]bool) error {
	for _, action := range r.Def.Actions {
		if err := action.IsActionSupported(eventTypeEnabled); err != nil {
			return err
		}
	}
	return nil
}

// Policies returns an iterator over the policies that this rule is part of.
func (r *PolicyRule) Policies(includeInternalPolicies bool) iter.Seq[*PolicyInfo] {
	return func(yield func(*PolicyInfo) bool) {
		for _, policy := range r.UsedBy {
			if !policy.IsInternal || includeInternalPolicies {
				if !yield(&policy) {
					return
				}
			}
		}
	}
}

func (r *PolicyRule) isAccepted() bool {
	return r.Accepted && r.Error == nil
}

func (r *PolicyRule) isFiltered() bool {
	return !r.Accepted && r.Error == nil
}

// isSameOverrideAction compares two ActionDefinitions while ignoring Set.Private.
// Overriding rules may carry stale snapshots of base set actions with outdated
// Private flags after default or content-pack updates; ignoring Set.Private here
// lets applyOverride deduplicate those stale copies against the base rule.
func isSameOverrideAction(a, b *ActionDefinition) bool {
	if a == nil || b == nil {
		return a == b
	}
	if a.Set != nil && b.Set != nil {
		bSet := *b.Set
		bSet.Private = a.Set.Private
		bCopy := *b
		bCopy.Set = &bSet
		return reflect.DeepEqual(a, &bCopy)
	}
	return reflect.DeepEqual(a, b)
}

// alignOverrideSetActionPrivate aligns an overriding set action's Private flag to
// the base rule's Set.Private when they target the same (Name, Scope) variable so
// base-rule Private takes precedence and PopulateFieldsWithRuleActionsData does not
// reject the variable for conflicting Private flags.
func alignOverrideSetActionPrivate(action *ActionDefinition, baseActions []*ActionDefinition) *ActionDefinition {
	if action == nil || action.Set == nil {
		return action
	}
	for _, base := range baseActions {
		if base != nil && base.Set != nil && base.Set.Name == action.Set.Name && base.Set.Scope == action.Set.Scope {
			if base.Set.Private != action.Set.Private {
				setCopy := *action.Set
				setCopy.Private = base.Set.Private
				actionCopy := *action
				actionCopy.Set = &setCopy
				return &actionCopy
			}
			return action
		}
	}
	return action
}

func applyOverride(rd1, rd2 *PolicyRule) {
	// keep track of the combine
	rd1.Def.Combine = rd2.Def.Combine

	wasOverridden := false
	// for backward compatibility, by default only the expression is copied if no options
	if slices.Contains(rd2.Def.OverrideOptions.Fields, OverrideAllFields) && rd1.Policy.InternalType == DefaultPolicyType {
		tmpExpression := rd1.Def.Expression
		*rd1.Def = *rd2.Def
		rd1.Def.Expression = tmpExpression
		wasOverridden = true
	} else {
		if slices.Contains(rd2.Def.OverrideOptions.Fields, OverrideActionFields) {
			if rd2.Policy.InternalType == CustomPolicyType && rd1.Policy.InternalType == CustomPolicyType &&
				(rd2.Policy.supersedesOverride(rd1.Policy) || (rd2.Def.Actions != nil && len(rd2.Def.Actions) == 0)) {
				rd1.Def.Actions = slices.Clone(rd1.BaseActions)
				wasOverridden = true
			}
			baseActions := rd1.Def.Actions
			for _, action := range rd2.Def.Actions {
				if slices.ContainsFunc(baseActions, func(a *ActionDefinition) bool {
					return isSameOverrideAction(action, a)
				}) {
					continue
				}
				rd1.Def.Actions = append(rd1.Def.Actions, alignOverrideSetActionPrivate(action, baseActions))
				wasOverridden = true
			}
		}
		if slices.Contains(rd2.Def.OverrideOptions.Fields, OverrideEveryField) {
			rd1.Def.Every = rd2.Def.Every
			wasOverridden = true
		}
		if slices.Contains(rd2.Def.OverrideOptions.Fields, OverrideTagsField) && len(rd2.Def.Tags) > 0 {
			if rd1.Def.Tags == nil {
				rd1.Def.Tags = make(map[string]string, len(rd2.Def.Tags))
			}
			maps.Copy(rd1.Def.Tags, rd2.Def.Tags)
			wasOverridden = true
		}
		if slices.Contains(rd2.Def.OverrideOptions.Fields, OverrideProductTagsField) {
			rd1.Def.ProductTags = rd2.Def.ProductTags
		}
	}

	if wasOverridden {
		rd1.Policy = rd2.Policy
	}
}

// MergeWith merges rule r2 into r
func (r *PolicyRule) MergeWith(r2 *PolicyRule) {
	if !r.HasBaseActions && r.Policy.InternalType != CustomPolicyType && r2.Policy.InternalType == CustomPolicyType {
		r.BaseActions = slices.Clone(r.Def.Actions)
		r.HasBaseActions = true
	}

	if r2.Def.Disabled {
		r.EnableCount--
	} else {
		r.EnableCount++
	}

	supersedes := r2.Policy.InternalType == CustomPolicyType && r2.Def.Combine == OverridePolicy && r2.Policy.supersedesOverride(r.Policy)

	switch r2.Def.Combine {
	case OverridePolicy:
		if !r2.Def.Disabled {
			applyOverride(r, r2)
		}
	default:
		if r.Def.Disabled == r2.Def.Disabled {
			return
		}
	}

	if supersedes {
		r.Def.Disabled = r2.Def.Disabled
		r.Policy = r2.Policy
	} else if r.Def.Disabled {
		r.Def.Disabled = r2.Def.Disabled
		r.Policy = r2.Policy
	} else {
		if r.Policy.InternalType == DefaultPolicyType && r2.Policy.InternalType == CustomPolicyType {
			if !r2.Def.Disabled || (r2.Def.Disabled && r.EnableCount < 0) {
				r.Def.Disabled = r2.Def.Disabled
				r.Policy = r2.Policy
			}
		}
	}

	r.ModifiedBy = append(r.ModifiedBy, r2.Policy)
}

// InternalPolicyType represents the internal type of a policy
type InternalPolicyType string

const (
	// DefaultPolicyType is the default policy type
	DefaultPolicyType InternalPolicyType = "default"
	// CustomPolicyType is the custom policy type
	CustomPolicyType InternalPolicyType = "custom"
	// RemediationPolicyType is the remediation policy type
	RemediationPolicyType InternalPolicyType = "remediation"
	// BundledPolicyType is the policy for internal use (bundled_policy_provider)
	BundledPolicyType InternalPolicyType = "internal"
	// SelftestPolicyType is the policy for self tests
	SelftestPolicyType InternalPolicyType = "selftest"
)

// PolicyInfo contains information about a policy that aren't part of the policy definition
type PolicyInfo struct {
	// Name is the name of the policy
	Name string
	// Source is the source of the policy
	Source string
	// InternalType is the internal type of the policy
	InternalType InternalPolicyType
	// Type is the type of content served by the policy (e.g. "policy" for a default policy, "content_pack" or empty for others)
	Type string
	// Version is the version of the policy, this field is copied from the policy definition
	Version string
	// ReplacePolicyID is the ID that this policy should replace
	ReplacePolicyID string
	// OverrideSpecificity is the target specificity of an override policy
	OverrideSpecificity int
	// UpdatedAt is the Unix timestamp (seconds) of the last update to an override policy
	UpdatedAt int64
	// IsInternal is true if the policy is internal
	IsInternal bool
}

func (pi PolicyInfo) hasOverridePrecedence() bool {
	return pi.OverrideSpecificity > 0 || pi.UpdatedAt > 0
}

func (pi PolicyInfo) supersedesOverride(other PolicyInfo) bool {
	if !pi.hasOverridePrecedence() {
		return false
	}
	if other.InternalType != CustomPolicyType {
		return true
	}
	if pi.OverrideSpecificity != other.OverrideSpecificity {
		return pi.OverrideSpecificity > other.OverrideSpecificity
	}
	return pi.UpdatedAt >= other.UpdatedAt
}

// Equals compares two PolicyInfo objects and returns true if they are equal
func (pi *PolicyInfo) Equals(other *PolicyInfo) bool {
	return reflect.DeepEqual(pi, other)
}

// Policy represents a policy which is composed of a list of rules, macros and on-demand hook points
type Policy struct {
	// Def is the policy definition
	Def *PolicyDef
	// Info contains the policy information such as its name, source and type
	Info PolicyInfo
	// multiple macros can have the same ID but different filters (e.g. agent version)
	Macros []*PolicyMacro
	// multiple rules can have the same ID but different filters (e.g. agent version)
	Rules []*PolicyRule
}

// GetAcceptedMacros returns the list of accepted macros that are part of the policy
func (p *Policy) GetAcceptedMacros() []*PolicyMacro {
	var acceptedMacros []*PolicyMacro
	for _, macro := range p.Macros {
		if macro.isAccepted() {
			acceptedMacros = append(acceptedMacros, macro)
		}
	}
	return acceptedMacros
}

// GetAcceptedRules returns the list of accepted rules that are part of the policy
func (p *Policy) GetAcceptedRules() []*PolicyRule {
	var acceptedRules []*PolicyRule
	for _, rule := range p.Rules {
		if rule.isAccepted() {
			acceptedRules = append(acceptedRules, rule)
		}
	}
	return acceptedRules
}

// GetFilteredRules returns the list of filtered rules that are part of the policy
func (p *Policy) GetFilteredRules() []*PolicyRule {
	var filteredRules []*PolicyRule
	for _, rule := range p.Rules {
		if rule.isFiltered() {
			filteredRules = append(filteredRules, rule)
		}
	}
	return filteredRules
}

// SetInternalCallbackAction adds an internal callback action for the given rule IDs
func (p *Policy) SetInternalCallbackAction(ruleID ...RuleID) {
	for _, id := range ruleID {
		for _, rule := range p.Rules {
			if rule.Def.ID != id {
				continue
			}

			if rule.isAccepted() && rule.Def.ID == id {
				rule.Actions = append(rule.Actions, &Action{
					InternalCallback: &InternalCallbackDefinition{},
					Def:              &ActionDefinition{},
				})
			}
		}
	}
}

func (p *Policy) parse(macroFilters []MacroFilter, ruleFilters []RuleFilter) error {
	var errs *multierror.Error

MACROS:
	for _, macroDef := range p.Def.Macros {
		macro := &PolicyMacro{
			Def:      macroDef,
			Accepted: true,
			Policy:   p,
		}
		p.Macros = append(p.Macros, macro)
		for _, filter := range macroFilters {
			macro.Accepted, macro.Error = filter.IsMacroAccepted(macroDef)
			if macro.Error != nil {
				errs = multierror.Append(errs, &ErrMacroLoad{Macro: macro, Err: fmt.Errorf("error when evaluating one of the macro filters: %w", macro.Error)})
			}

			if !macro.Accepted {
				continue MACROS
			}
		}

		if macroDef.ID == "" {
			macro.Error = &ErrMacroLoad{Err: fmt.Errorf("no ID defined for macro with expression `%s`", macroDef.Expression)}
			errs = multierror.Append(errs, macro.Error)
			continue
		}
		if !validators.CheckRuleID(macroDef.ID) {
			macro.Error = &ErrMacroLoad{Macro: macro, Err: fmt.Errorf("ID does not match pattern `%s`", validators.RuleIDPattern)}
			errs = multierror.Append(errs, macro.Error)
			continue
		}
	}

RULES:
	for _, ruleDef := range p.Def.Rules {
		rule := &PolicyRule{
			Def:      ruleDef,
			Accepted: true,
			Policy:   p.Info,
			UsedBy:   []PolicyInfo{p.Info}, // get a copy of the policy information in the UsedBy field as well as the Policy field can be modified on a per-rule basis when merging rules from different policies
		}
		p.Rules = append(p.Rules, rule)

		if rule.Def.ID == "" {
			rule.Error = &ErrRuleLoad{Rule: rule, Err: ErrRuleWithoutID}
			errs = multierror.Append(errs, rule.Error)
			continue
		}
		if !validators.CheckRuleID(ruleDef.ID) {
			rule.Error = &ErrRuleLoad{Rule: rule, Err: ErrRuleIDPattern}
			errs = multierror.Append(errs, rule.Error)
			continue
		}

		if ruleDef.GroupID != "" && !validators.CheckRuleID(ruleDef.GroupID) {
			rule.Error = &ErrRuleLoad{Rule: rule, Err: ErrRuleIDPattern}
			errs = multierror.Append(errs, rule.Error)
			continue
		}

		if ruleDef.Expression == "" && !ruleDef.Disabled && ruleDef.Combine == "" {
			rule.Error = &ErrRuleLoad{Rule: rule, Err: ErrRuleWithoutExpression}
			errs = multierror.Append(errs, rule.Error)
			continue
		}

		for _, filter := range ruleFilters {
			rule.Accepted, rule.Error = filter.IsRuleAccepted(ruleDef)
			if rule.Error != nil {
				errs = multierror.Append(errs, &ErrRuleLoad{Rule: rule, Err: rule.Error})
			}

			if !rule.Accepted {
				rule.FilterType = filter.GetType()
				continue RULES
			}
		}
	}

	return errs.ErrorOrNil()
}

// LoadPolicyFromDefinition load a policy from a definition
func LoadPolicyFromDefinition(info *PolicyInfo, def *PolicyDef, macroFilters []MacroFilter, ruleFilters []RuleFilter) (*Policy, error) {
	if def != nil {
		if def.Version != "" {
			info.Version = def.Version
		}
		if def.ReplacePolicyID != "" {
			info.ReplacePolicyID = def.ReplacePolicyID
		}
		if def.Type != "" {
			info.Type = def.Type
		}
		if def.OverrideSpecificity != 0 {
			info.OverrideSpecificity = def.OverrideSpecificity
		}
		if def.UpdatedAt != 0 {
			info.UpdatedAt = def.UpdatedAt
		}
	}

	p := &Policy{
		Def:  def,
		Info: *info,
	}

	return p, p.parse(macroFilters, ruleFilters)
}

// LoadPolicy load a policy
func LoadPolicy(info *PolicyInfo, reader io.Reader, macroFilters []MacroFilter, ruleFilters []RuleFilter) (*Policy, error) {
	def := PolicyDef{}
	decoder := yaml.NewDecoder(reader)
	if err := decoder.Decode(&def); err != nil {
		return nil, &ErrPolicyLoad{Name: info.Name, Source: info.Source, Type: info.Type, Err: err}
	}

	return LoadPolicyFromDefinition(info, &def, macroFilters, ruleFilters)
}
