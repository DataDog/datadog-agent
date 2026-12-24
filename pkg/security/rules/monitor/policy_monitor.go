//go:generate go run github.com/mailru/easyjson/easyjson -gen_build_flags=-mod=readonly -no_std_marshalers $GOFILE

// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package monitor holds rules related files
package monitor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/hashicorp/go-multierror"

	"github.com/DataDog/datadog-go/v5/statsd"

	"github.com/DataDog/datadog-agent/comp/core/tagger/types"
	"github.com/DataDog/datadog-agent/comp/dogstatsd/constants"
	"github.com/DataDog/datadog-agent/pkg/security/events"
	"github.com/DataDog/datadog-agent/pkg/security/metrics"
	"github.com/DataDog/datadog-agent/pkg/security/probe/kfilters"
	"github.com/DataDog/datadog-agent/pkg/security/secl/compiler/ast"
	"github.com/DataDog/datadog-agent/pkg/security/secl/compiler/eval"
	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
	"github.com/DataDog/datadog-agent/pkg/security/secl/rules"
	"github.com/DataDog/datadog-agent/pkg/security/utils"
	"github.com/DataDog/datadog-agent/pkg/util/log"
	"github.com/DataDog/datadog-agent/pkg/version"
)

const (
	// policyMetricRate defines how often the policy metric will be sent
	policyMetricRate = 30 * time.Second
)

// ruleStatus defines status of rules
type ruleStatus = map[eval.RuleID]string

// PolicyMonitor defines a policy monitor
type PolicyMonitor struct {
	sync.RWMutex

	statsdClient         statsd.ClientInterface
	policies             []*PolicyState
	rules                ruleStatus
	perRuleMetricEnabled bool
}

// SetPolicies sets the policies to monitor
func (pm *PolicyMonitor) SetPolicies(policies []*PolicyState) {
	pm.Lock()
	defer pm.Unlock()

	if pm.perRuleMetricEnabled {
		pm.rules = make(ruleStatus)
	}

	for _, p := range policies {
		if pm.perRuleMetricEnabled {
			for _, rule := range p.Rules {
				pm.rules[eval.RuleID(rule.ID)] = rule.Status
			}
		}
		p.Rules = nil // Clear rules to avoid sending them in heartbeat events
	}

	pm.policies = policies
}

// ReportHeartbeatEvent sends HeartbeatEvents reporting the current set of policies
func (pm *PolicyMonitor) ReportHeartbeatEvent(acc *events.AgentContainerContext, sender events.EventSender) {
	pm.RLock()
	rule, events := newHeartbeatEvents(acc, pm.policies)
	pm.RUnlock()

	for _, event := range events {
		sender.SendEvent(rule, event, nil, "")
	}
}

// Start the monitor
func (pm *PolicyMonitor) Start(ctx context.Context) {
	go func() {
		timerMetric := time.NewTicker(policyMetricRate)
		defer timerMetric.Stop()

		for {
			select {
			case <-ctx.Done():
				return

			case <-timerMetric.C:
				pm.RLock()
				for _, p := range pm.policies {
					tags := []string{
						"policy_name:" + p.Name,
						"policy_source:" + p.Source,
						"policy_version:" + p.Version,
						"agent_version:" + version.AgentVersion,
					}

					if err := pm.statsdClient.Gauge(metrics.MetricPolicy, 1, tags, 1.0); err != nil {
						log.Error(fmt.Errorf("failed to send policy metric: %w", err))
					}
				}

				if pm.perRuleMetricEnabled {
					for id, status := range pm.rules {
						tags := []string{
							"rule_id:" + id,
							"status:" + status,
							constants.CardinalityTagPrefix + types.LowCardinalityString,
						}

						if err := pm.statsdClient.Gauge(metrics.MetricRulesStatus, 1, tags, 1.0); err != nil {
							log.Error(fmt.Errorf("failed to send policy metric: %w", err))
						}
					}
				}
				pm.RUnlock()
			}
		}
	}()
}

// NewPolicyMonitor returns a new Policy monitor
func NewPolicyMonitor(statsdClient statsd.ClientInterface, perRuleMetricEnabled bool) *PolicyMonitor {
	return &PolicyMonitor{
		statsdClient:         statsdClient,
		perRuleMetricEnabled: perRuleMetricEnabled,
	}
}

// ReportRuleSetLoaded reports to Datadog that a new ruleset was loaded
func ReportRuleSetLoaded(bundle RulesetLoadedEventBundle, sender events.EventSender, statsdClient statsd.ClientInterface) {
	if err := statsdClient.Count(metrics.MetricRuleSetLoaded, 1, []string{}, 1.0); err != nil {
		log.Error(fmt.Errorf("failed to send ruleset_loaded metric: %w", err))
	}

	sender.SendEvent(bundle.Rule, bundle.Event, nil, "")
}

// PolicyMetadata contains the basic information about a policy
type PolicyMetadata struct {
	// Name is the name of the policy
	Name string `json:"name"`
	// Version is the version of the policy
	Version string `json:"version,omitempty"`
	// Type is the type of content served by the policy (e.g. "policy" for a default policy, "content_pack" or empty for others)
	Type string `json:"type,omitempty"`
	// Source is the source of the policy
	Source string `json:"source"`
	// ReplacePolicyID is the ID that this policy should replace
	ReplacePolicyID string `json:"replace_policy_id,omitempty"`
}

// RuleState defines a loaded rule
// easyjson:json
type RuleState struct {
	ID                     string            `json:"id"`
	Version                string            `json:"version,omitempty"`
	Expression             string            `json:"expression"`
	Status                 string            `json:"status"`
	Message                string            `json:"message,omitempty"`
	FilterType             string            `json:"filter_type,omitempty"`
	AgentVersionConstraint string            `json:"agent_version,omitempty"`
	Filters                []string          `json:"filters,omitempty"`
	Tags                   map[string]string `json:"tags,omitempty"`
	ProductTags            []string          `json:"product_tags,omitempty"`
	Actions                []RuleAction      `json:"actions,omitempty"`
	ModifiedBy             []*PolicyMetadata `json:"modified_by,omitempty"`
	Priority               int               `json:"priority,omitempty"`
	// EventTypes are the event types of the rule, several for a rule on the
	// fim fields
	EventTypes []eval.EventType `json:"event_types,omitempty"`
	// Approvers are the approvers of the rule per event type, the kernel
	// approving its events on them when the event type is in deny mode
	Approvers map[eval.EventType]rules.Approvers `json:"approvers,omitempty"`
}

// PolicyStatus defines the status of a policy
type PolicyStatus string

const (
	// PolicyStatusLoaded indicates that the policy was loaded successfully
	PolicyStatusLoaded PolicyStatus = "loaded"
	// PolicyStatusPartiallyFiltered indicates that some rules in the policy were filtered out
	PolicyStatusPartiallyFiltered PolicyStatus = "partially_filtered"
	// PolicyStatusPartiallyLoaded indicates that some rules in the policy couldn't be loaded
	PolicyStatusPartiallyLoaded PolicyStatus = "partially_loaded"
	// PolicyStatusFullyRejected indicates that all rules in the policy couldn't be loaded
	PolicyStatusFullyRejected PolicyStatus = "fully_rejected"
	// PolicyStatusFullyFiltered indicates that all rules in the policy were filtered out
	PolicyStatusFullyFiltered PolicyStatus = "fully_filtered"
	// PolicyStatusError indicates that the policy was not loaded due to an error
	PolicyStatusError PolicyStatus = "error"
)

// PolicyState is used to report policy was loaded
// easyjson:json
type PolicyState struct {
	PolicyMetadata
	Status  PolicyStatus `json:"status"`
	Message string       `json:"message,omitempty"`
	Rules   []*RuleState `json:"rules,omitempty"`
}

// ActionStatus defines the load status of an action
type ActionStatus string

const (
	// ActionStatusLoaded indicates that the action was loaded successfully
	ActionStatusLoaded ActionStatus = "loaded"
	// ActionStatusRejected indicates that the action couldn't be loaded and won't be executed
	ActionStatusRejected ActionStatus = "rejected"
)

// RuleAction is used to report policy was loaded
// easyjson:json
type RuleAction struct {
	Status        ActionStatus         `json:"status"`
	Message       string               `json:"message,omitempty"`
	Filter        *string              `json:"filter,omitempty"`
	Set           *RuleSetAction       `json:"set,omitempty"`
	Kill          *RuleKillAction      `json:"kill,omitempty"`
	Hash          *HashAction          `json:"hash,omitempty"`
	CoreDump      *CoreDumpAction      `json:"coredump,omitempty"`
	Log           *LogAction           `json:"log,omitempty"`
	NetworkFilter *NetworkFilterAction `json:"network_filter,omitempty"`
}

// HashAction is used to report 'hash' action
// easyjson:json
type HashAction struct {
	Enabled     bool   `json:"enabled,omitempty"`
	Field       string `json:"field,omitempty"`
	MaxFileSize int64  `json:"max_file_size,omitempty"`
}

// RuleSetAction is used to report 'set' action
// easyjson:json
type RuleSetAction struct {
	Name         string      `json:"name,omitempty"`
	Value        interface{} `json:"value,omitempty"`
	DefaultValue interface{} `json:"default_value,omitempty"`
	Field        string      `json:"field,omitempty"`
	Capture      string      `json:"capture,omitempty"`
	Expression   string      `json:"expression,omitempty"`
	Append       bool        `json:"append,omitempty"`
	Scope        string      `json:"scope,omitempty"`
	ScopeField   string      `json:"scope_field,omitempty"`
	Size         int         `json:"size,omitempty"`
	TTL          string      `json:"ttl,omitempty"`
	Inherited    bool        `json:"inherited,omitempty"`
	Private      bool        `json:"private,omitempty"`
}

// RuleKillAction is used to report the 'kill' action
// easyjson:json
type RuleKillAction struct {
	Signal string `json:"signal,omitempty"`
	Scope  string `json:"scope,omitempty"`
}

// CoreDumpAction is used to report the 'coredump' action
// easyjson:json
type CoreDumpAction struct {
	Process       bool `json:"process,omitempty"`
	Mount         bool `json:"mount,omitempty"`
	Dentry        bool `json:"dentry,omitempty"`
	NoCompression bool `json:"no_compression,omitempty"`
}

// LogAction is used to report the 'log' action
// easyjson:json
type LogAction struct {
	Level   string `json:"level,omitempty"`
	Message string `json:"message,omitempty"`
}

// NetworkFilterAction is used to report the 'network_filter' action
// easyjson:json
type NetworkFilterAction struct {
	Filter string                    `json:"filter,omitempty"`
	Policy rules.NetworkFilterPolicy `json:"policy,omitempty"`
	Scope  string                    `json:"scope,omitempty"`
}

// RulesetLoadedEvent is used to report that a new ruleset was loaded
// easyjson:json
type RulesetLoadedEvent struct {
	events.CustomEventCommonFields
	Policies       []*PolicyState         `json:"policies"`
	Filters        *kfilters.FilterReport `json:"filters,omitempty"`
	MonitoredFiles []string               `json:"monitored_files,omitempty"`
}

// ToJSON marshal using json format
func (e RulesetLoadedEvent) ToJSON() ([]byte, error) {
	return utils.MarshalEasyJSON(e)
}

// HeartbeatEvent is used to report the policies that has been loaded
// easyjson:json
type HeartbeatEvent struct {
	events.CustomEventCommonFields
	Policy *PolicyState `json:"policy"`
}

// ToJSON marshal using json format
func (e HeartbeatEvent) ToJSON() ([]byte, error) {
	return utils.MarshalEasyJSON(e)
}

// NewPolicyMetadata returns a new policy metadata object
func NewPolicyMetadata(name, source, version, policyType, replacePolicyID string) *PolicyMetadata {
	return &PolicyMetadata{
		Name:            name,
		Version:         version,
		Type:            policyType,
		Source:          source,
		ReplacePolicyID: replacePolicyID,
	}
}

// NewPolicyState returns a policy state based on the policy info
func NewPolicyState(name, source, version, policyType, replacePolicyID string, status PolicyStatus, message string) *PolicyState {
	return &PolicyState{
		PolicyMetadata: *NewPolicyMetadata(name, source, version, policyType, replacePolicyID),
		Status:         status,
		Message:        message,
	}
}

// jsonSafeValue returns a JSON serializable representation of a value. Values of rejected
// actions weren't validated and may not be serializable, which
// would prevent the whole report from being sent.
func jsonSafeValue(value interface{}) interface{} {
	if _, err := json.Marshal(value); err != nil {
		return fmt.Sprintf("%v", value)
	}
	return value
}

func newRuleAction(def *rules.ActionDefinition, status ActionStatus) RuleAction {
	ruleAction := RuleAction{Status: status, Filter: def.Filter}
	if def.Kill != nil {
		ruleAction.Kill = &RuleKillAction{
			Scope:  def.Kill.Scope,
			Signal: def.Kill.Signal,
		}
	}
	if def.Set != nil {
		ruleAction.Set = &RuleSetAction{
			Name:         def.Set.Name,
			Value:        jsonSafeValue(def.Set.Value),        // interface so we need to check that it is json safe
			DefaultValue: jsonSafeValue(def.Set.DefaultValue), // interface so we need to check that it is json safe
			Field:        def.Set.Field,
			Capture:      def.Set.Capture,
			Expression:   def.Set.Expression,
			Append:       def.Set.Append,
			Scope:        string(def.Set.Scope),
			Size:         def.Set.Size,
			Inherited:    def.Set.Inherited,
			ScopeField:   def.Set.ScopeField,
			Private:      def.Set.Private,
		}
		if def.Set.TTL != nil {
			ruleAction.Set.TTL = def.Set.TTL.String()
		}
	}
	if def.Hash != nil {
		ruleAction.Hash = &HashAction{
			Enabled:     true,
			Field:       def.Hash.Field,
			MaxFileSize: def.Hash.MaxFileSize,
		}
	}
	if def.CoreDump != nil {
		ruleAction.CoreDump = &CoreDumpAction{
			Process:       def.CoreDump.Process,
			Mount:         def.CoreDump.Mount,
			Dentry:        def.CoreDump.Dentry,
			NoCompression: def.CoreDump.NoCompression,
		}
	}
	if def.Log != nil {
		ruleAction.Log = &LogAction{
			Level:   def.Log.Level,
			Message: def.Log.Message,
		}
	}
	if def.NetworkFilter != nil {
		ruleAction.NetworkFilter = &NetworkFilterAction{
			Filter: def.NetworkFilter.BPFFilter,
			Policy: def.NetworkFilter.Policy,
			Scope:  def.NetworkFilter.Scope,
		}
	}
	return ruleAction
}

// RuleStateFromRule returns a rule state based on the given rule
func RuleStateFromRule(rule *rules.PolicyRule, policy *rules.PolicyInfo, status string, message string, actionErrors map[*rules.ActionDefinition]error) *RuleState {
	ruleState := &RuleState{
		ID:                     rule.Def.ID,
		Version:                rule.Policy.Version,
		Expression:             rule.Def.Expression,
		Status:                 status,
		Message:                message,
		Tags:                   rule.Def.Tags,
		ProductTags:            rule.Def.ProductTags,
		AgentVersionConstraint: rule.Def.AgentVersionConstraint,
		Filters:                rule.Def.Filters,
		Priority:               rule.Def.Priority,
	}

	for _, action := range rule.Actions {
		ruleState.Actions = append(ruleState.Actions, newRuleAction(action.Def, ActionStatusLoaded))
	}

	// actions of the rule definition that were not loaded
	for _, actionDef := range rule.Def.Actions {
		// a `null` entry in the YAML actions list yields a nil definition
		if actionDef == nil {
			continue
		}
		if !slices.ContainsFunc(rule.Actions, func(action *rules.Action) bool { return action.Def == actionDef }) {
			ruleAction := newRuleAction(actionDef, ActionStatusRejected)
			if err := actionErrors[actionDef]; err != nil {
				ruleAction.Message = err.Error()
			}
			ruleState.Actions = append(ruleState.Actions, ruleAction)
		}
	}

	for _, pInfo := range rule.ModifiedBy {
		// let's say we have rule A that's disabled in a default policy D1 but that's being enabled by custom policy C2
		// in this case rule.ModifiedBy will contain policy C2, and rule A will be reported in both policies (D1 and C2).
		// -
		// in the case of D1, rule A should include information about C2 in the modified_by field
		// but in the case of C2, rule A shouldn't report the same information because it doesn't really makes sense to
		// say that rule A was mofified by C2 from the point of view of the C2 policy.
		// (we could decide to include that information for C2 but it is kind of redundant)
		if policy.Equals(&pInfo) {
			continue
		}
		ruleState.ModifiedBy = append(ruleState.ModifiedBy, NewPolicyMetadata(pInfo.Name, pInfo.Source, pInfo.Version, pInfo.Type, pInfo.ReplacePolicyID))
	}

	if !rule.Accepted {
		ruleState.FilterType = string(rule.FilterType)
		switch rule.FilterType {
		case rules.FilterTypeRuleID:
			ruleState.Message = "rule ID was filtered out"
		case rules.FilterTypeAgentVersion:
			ruleState.Message = "this agent version doesn't support this rule"
		case rules.FilterTypeRuleFilter:
			ruleState.Message = "none of the rule filters matched the host or configuration of this agent"
		}
	}

	return ruleState
}

// NewPoliciesState returns the states of policies and rules, the loaded rules
// having their event types and approvers when given the filter report
func NewPoliciesState(rs *rules.RuleSet, filteredRules []*rules.PolicyRule, err *multierror.Error, includeInternalPolicies bool, filterReport *kfilters.FilterReport) []*PolicyState {
	mp := make(map[string]*PolicyState)

	var policyState *PolicyState
	var exists bool

	// ruleStates indexes, per policy, the rule states already reported keyed by rule ID. The same
	// rule ID can surface from several sources (loaded, load error, filtered) and a single rule can
	// even yield more than one load error. Indexing lets us update the existing rule state in place
	// instead of appending a duplicate, so a policy reports at most one rule state per rule ID.
	ruleStates := make(map[string]map[eval.RuleID]*RuleState)
	addOrUpdateRuleState := func(policyState *PolicyState, ruleState *RuleState) {
		states, ok := ruleStates[policyState.Name]
		if !ok {
			states = make(map[eval.RuleID]*RuleState)
			ruleStates[policyState.Name] = states
		}
		if existing, ok := states[eval.RuleID(ruleState.ID)]; ok {
			*existing = *ruleState
			return
		}
		states[eval.RuleID(ruleState.ID)] = ruleState
		policyState.Rules = append(policyState.Rules, ruleState)
	}

	actionErrors := make(map[*rules.ActionDefinition]error)
	if err != nil {
		for _, err := range err.Errors {
			if aerr, ok := errors.AsType[*rules.ErrActionLoad](err); ok {
				actionErrors[aerr.Action] = aerr.Err
			}
		}
	}

	// the event types and approvers of the policy rules, a fim rule being
	// expanded into a rule per event type
	eventTypes := make(map[eval.RuleID][]eval.EventType)
	ruleApprovers := make(map[eval.RuleID]map[eval.EventType]rules.Approvers)
	if filterReport != nil {
		for _, rule := range rs.GetRules() {
			eventType, err := rule.GetEventType()
			if err != nil {
				continue
			}
			id := rule.Def.ID
			if !slices.Contains(eventTypes[id], eventType) {
				eventTypes[id] = append(eventTypes[id], eventType)
			}
			for field, values := range filterReport.RuleApprovers[rule.ID] {
				if ruleApprovers[id] == nil {
					ruleApprovers[id] = make(map[eval.EventType]rules.Approvers)
				}
				if ruleApprovers[id][eventType] == nil {
					ruleApprovers[id][eventType] = make(rules.Approvers)
				}
				ruleApprovers[id][eventType][field] = ruleApprovers[id][eventType][field].Merge(values...)
			}
		}
	}

	ruleIDs := make(map[eval.RuleID]struct{})
	for _, rule := range rs.GetRules() {
		if _, found := ruleIDs[rule.Def.ID]; found {
			continue
		}

		ruleIDs[rule.Def.ID] = struct{}{}
		for pInfo := range rule.Policies(includeInternalPolicies) {
			if policyState, exists = mp[pInfo.Name]; !exists {
				policyState = NewPolicyState(pInfo.Name, pInfo.Source, pInfo.Version, pInfo.Type, pInfo.ReplacePolicyID, PolicyStatusLoaded, "")
				mp[pInfo.Name] = policyState
			}
			ruleState := RuleStateFromRule(rule.PolicyRule, pInfo, "loaded", "", actionErrors)
			ruleState.EventTypes = eventTypes[rule.Def.ID]
			ruleState.Approvers = ruleApprovers[rule.Def.ID]
			addOrUpdateRuleState(policyState, ruleState)
		}
	}

	// rules ignored due to errors
	// they will be reported at the end of the policies list
	if err != nil && err.Errors != nil {
		for _, err := range err.Errors {
			if rerr, ok := err.(*rules.ErrRuleLoad); ok {
				// Some errors (e.g. an invalid action) don't prevent the rule from being loaded:
				// the rule is in the rule set and already reported as loaded by the loop above. Only
				// rules that were actually rejected can be reported as errors here, otherwise the
				// same rule ID would be reported both as loaded and as an error in the same policy.
				if _, loaded := ruleIDs[rerr.Rule.Def.ID]; loaded {
					continue
				}
				for pInfo := range rerr.Rule.Policies(includeInternalPolicies) {
					policyName := pInfo.Name
					if policyState, exists = mp[policyName]; !exists {
						// if the policy is not in the map, this means that no rule from this policy was loaded successfully
						policyState = NewPolicyState(pInfo.Name, pInfo.Source, pInfo.Version, pInfo.Type, pInfo.ReplacePolicyID, PolicyStatusFullyRejected, "")
						mp[policyName] = policyState
					} else if policyState.Status == PolicyStatusLoaded {
						policyState.Status = PolicyStatusPartiallyLoaded
					}
					addOrUpdateRuleState(policyState, RuleStateFromRule(rerr.Rule, pInfo, string(rerr.Type()), rerr.Err.Error(), actionErrors))
				}
			} else if pErr, ok := err.(*rules.ErrPolicyLoad); ok {
				policyName := pErr.Name
				if policyState, exists = mp[policyName]; !exists {
					mp[policyName] = NewPolicyState(pErr.Name, pErr.Source, pErr.Version, pErr.Type, "", PolicyStatusError, pErr.Err.Error())
				} else { // this case shouldn't happen, but just in case it does let's update the policy status
					policyState.Status = PolicyStatusError
					if policyState.Message == "" {
						policyState.Message = pErr.Err.Error()
					}
				}
			}
		}
	}

	for _, rule := range filteredRules {
		for pInfo := range rule.Policies(includeInternalPolicies) {
			policyName := pInfo.Name
			if policyState, exists = mp[policyName]; !exists {
				// if the policy is not in the map, this means that no rule from this policy was loaded successfully
				policyState = NewPolicyState(pInfo.Name, pInfo.Source, pInfo.Version, pInfo.Type, pInfo.ReplacePolicyID, PolicyStatusFullyFiltered, "")
				mp[policyName] = policyState
			} else if policyState.Status == PolicyStatusLoaded {
				policyState.Status = PolicyStatusPartiallyFiltered
			}
			addOrUpdateRuleState(policyState, RuleStateFromRule(rule, pInfo, "filtered", "", nil))
		}
	}

	var policies []*PolicyState
	for _, policy := range mp {
		policies = append(policies, policy)
	}

	// sort by policy type & name
	slices.SortStableFunc(policies, func(a, b *PolicyState) int {
		return strings.Compare(a.Name, b.Name)
	})

	return policies
}

// RulesetLoadedEventBundle is used to report a ruleset loaded event
type RulesetLoadedEventBundle struct {
	Rule  *rules.Rule
	Event *events.CustomEvent
}

// NewRuleSetLoadedEvent returns the rule (e.g. ruleset_loaded) and a populated custom event for a new_rules_loaded event
func NewRuleSetLoadedEvent(acc *events.AgentContainerContext, rs *rules.RuleSet, policies []*PolicyState, filterReport *kfilters.FilterReport) RulesetLoadedEventBundle {
	evt := RulesetLoadedEvent{
		Policies:       policies,
		Filters:        filterReport,
		MonitoredFiles: extractMonitoredFilesAndFolders(rs),
	}
	evt.FillCustomEventCommonFields(acc)

	return RulesetLoadedEventBundle{
		Rule:  events.NewCustomRule(events.RulesetLoadedRuleID, events.RulesetLoadedRuleDesc, nil),
		Event: events.NewCustomEvent(model.CustomEventType, evt),
	}
}

// newHeartbeatEvents returns the rule (e.g. heartbeat) and a populated custom event for a heartbeat event
func newHeartbeatEvents(acc *events.AgentContainerContext, policies []*PolicyState) (*rules.Rule, []*events.CustomEvent) {
	var evts []*events.CustomEvent

	for _, policy := range policies {
		evt := HeartbeatEvent{
			Policy: policy,
		}
		evt.FillCustomEventCommonFields(acc)
		evts = append(evts, events.NewCustomEvent(model.CustomEventType, evt))
	}

	return events.NewCustomRule(events.HeartbeatRuleID, events.HeartbeatRuleDesc, nil),
		evts
}

// extractMonitoredFilesAndFolders extracts file and folder paths from rule expressions
func extractMonitoredFilesAndFolders(rs *rules.RuleSet) []string {
	if rs == nil {
		return nil
	}

	// file.name and file.path of each FIM event
	fimFields := make(map[string]bool)
	for _, event := range model.GetEventTypePerCategory(model.FIMCategory)[model.FIMCategory] {
		fimFields[event+".file.name"] = true
		fimFields[event+".file.path"] = true
	}

	pathsSet := make(map[string]bool)
	for _, rule := range rs.GetRules() {
		tree := rule.GetResolvedAst()
		if tree == nil {
			continue
		}
		collectMonitoredPaths(tree.Root, fimFields, pathsSet)
	}

	if len(pathsSet) == 0 {
		return nil
	}

	monitored := make([]string, 0, len(pathsSet))
	for path := range pathsSet {
		monitored = append(monitored, path)
	}

	return monitored
}

// collectMonitoredPaths adds to paths the strings a FIM field is positively
// compared to in a boolean expression in negation normal form: `==`, `=~` and
// `in`. A negated comparison is a UnaryExpr, and is skipped like `!=`, `!~` and
// `not in`.
func collectMonitoredPaths(node ast.Node, fimFields map[string]bool, paths map[string]bool) {
	switch n := node.(type) {
	case *ast.LogicalExpr:
		collectMonitoredPaths(n.Left, fimFields, paths)
		collectMonitoredPaths(n.Right, fimFields, paths)
	case *ast.ScalarCompareExpr:
		if n.Op != ast.ScalarEqual && n.Op != ast.ScalarMatch {
			return
		}
		field, value := n.Left, n.Right
		if !isFIMField(field, fimFields) {
			field, value = value, field
		}
		if isFIMField(field, fimFields) {
			addStringLiteral(value, paths)
		}
	case *ast.ArrayCompareExpr:
		if n.Op != ast.ArrayIn || !isFIMField(n.Left, fimFields) {
			return
		}
		if array, ok := n.Right.(*ast.Array); ok {
			for _, member := range array.Members {
				addStringLiteral(member, paths)
			}
		}
	}
}

// isFIMField returns whether node is a reference to one of the FIM fields.
func isFIMField(node ast.Node, fimFields map[string]bool) bool {
	field, ok := node.(*ast.FieldRef)
	return ok && fimFields[field.Name]
}

// addStringLiteral adds to paths the value of node if it is a non-empty string,
// pattern or regexp literal.
func addStringLiteral(node ast.Node, paths map[string]bool) {
	literal, ok := node.(*ast.Literal)
	if !ok || literal.Value.Kind().Family() != ast.StringFamily {
		return
	}
	if path := ast.StringVal(literal.Value); path != "" {
		paths[path] = true
	}
}
