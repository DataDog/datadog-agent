// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package rules holds rules related files
package rules

import (
	"errors"
	"fmt"
	"maps"
	"net"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/spf13/cast"

	"github.com/hashicorp/go-multierror"

	"github.com/DataDog/datadog-agent/pkg/security/secl/compiler/ast"
	"github.com/DataDog/datadog-agent/pkg/security/secl/compiler/eval"
	"github.com/DataDog/datadog-agent/pkg/security/secl/compiler/parser"
	"github.com/DataDog/datadog-agent/pkg/security/secl/compiler/pass"
	"github.com/DataDog/datadog-agent/pkg/security/secl/log"
	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
	"github.com/DataDog/datadog-agent/pkg/security/secl/utils"
	"github.com/DataDog/datadog-agent/pkg/security/secl/validators"
)

// setField is the field a set action reads its value from: a field,
// `open.file.path`, an index in an array field, `process.argv[0]`, or a key in a
// dictionary field, `process.env["PATH"]`.
type setField struct {
	// name is the name of the field, without its index or its key
	name string
	// indexed is whether the value is at an index or a key in the field
	indexed bool
}

// parseSetField parses the field of a set action.
func (rs *RuleSet) parseSetField(field string) (*setField, error) {
	node, err := rs.parsingContext.BuildExpression(field)
	if err == nil {
		node, err = pass.Run(node, pass.ResolveFields(rs.evalOpts.LegacyFields))
	}
	if err != nil {
		return nil, fmt.Errorf("invalid field '%s': %w", field, err)
	}

	switch n := node.(type) {
	case *ast.FieldRef:
		return &setField{name: n.Name}, nil
	case *ast.Index:
		if ref, ok := n.Base.(*ast.FieldRef); ok {
			return &setField{name: ref.Name, indexed: true}, nil
		}
	}
	return nil, fmt.Errorf("invalid field '%s': not a field, an index in an array field or a key in a dictionary field", field)
}

// isArrayEvaluator returns whether an evaluator returns an array of values
func isArrayEvaluator(evaluator eval.Evaluator) bool {
	switch evaluator.(type) {
	case *eval.StringArrayEvaluator, *eval.IntArrayEvaluator, *eval.BoolArrayEvaluator, *eval.CIDRArrayEvaluator:
		return true
	}
	return false
}

// Rule presents a rule in a ruleset
type Rule struct {
	*PolicyRule
	*eval.Rule
}

// DiscarderInvalidReport is a report of an invalid discarder
type DiscarderInvalidReport struct {
	RuleID eval.RuleID `json:"rule_id"`
	Field  eval.Field  `json:"field"`
}

// DiscardersReport is a report of the discarders in the ruleset
type DiscardersReport struct {
	Supported []eval.Field             `json:"supported"`
	Invalid   []DiscarderInvalidReport `json:"invalid"`

	// discarders are the discarders that can be found for each event type, and
	// multiDiscarders the ones of the entries of the supported multi discarders,
	// nil for an entry without rules, see RuleSet.SetDiscarders.
	discarders      map[eval.EventType][]*discarder
	multiDiscarders [][]*discarder
}

// RuleSetListener describes the methods implemented by an object used to be
// notified of events on a rule set.
type RuleSetListener interface {
	RuleMatch(ctx *eval.Context, rule *Rule, event eval.Event) bool
	EventDiscarderFound(rs *RuleSet, event eval.Event, field eval.Field, eventType eval.EventType)
}

// RuleSet holds a list of rules, grouped in bucket. An event can be evaluated
// against it. If the rule matches, the listeners for this rule set are notified
type RuleSet struct {
	opts             *Opts
	evalOpts         *eval.Opts
	eventRuleBuckets map[eval.EventType]*RuleBucket
	policies         atomic.Value
	fieldEvaluators  map[string]eval.Evaluator
	model            eval.Model
	eventCtor        func() eval.Event
	fakeEventCtor    func() eval.Event
	listenersLock    sync.RWMutex
	listeners        []RuleSetListener
	globalVariables  *eval.Variables
	scopedVariables  map[Scope]VariableProvider
	parsingContext   *parser.ParsingContext

	// fields holds the list of event field queries (like "process.uid") used by the entire set of rules
	fields []eval.Field
	logger log.Logger
	pool   *eval.ContextPool

	// event collector, used for tests
	eventCollector EventCollector

	// variableReads are the variables the set actions of each variable read
	// their value from, the env marks of which are merged once all the rules are
	// added, see propagateEnvKeys
	variableReads map[string][]string

	// discarders are the discarders of a report, set by SetDiscarders
	discarders      map[eval.EventType][]*discarder
	multiDiscarders [][]*discarder
}

// ListRuleIDs returns the list of RuleIDs from the ruleset
func (rs *RuleSet) ListRuleIDs() []RuleID {
	var ids []string
	for _, bucket := range rs.eventRuleBuckets {
		for _, rule := range bucket.rules {
			ids = append(ids, rule.Def.ID)
		}
	}
	return ids
}

// GetRules returns the active rules
func (rs *RuleSet) GetRules() []*Rule {
	var rules []*Rule

	eventTypes := make([]eval.EventType, 0, len(rs.eventRuleBuckets))

	for eventType := range rs.eventRuleBuckets {
		eventTypes = append(eventTypes, eventType)
	}

	slices.SortStableFunc(eventTypes, func(a, b eval.EventType) int {
		return strings.Compare(a, b)
	})

	for _, eventType := range eventTypes {
		bucket := rs.eventRuleBuckets[eventType]
		rules = append(rules, bucket.rules...)
	}
	return rules
}

// GetRuleByID returns the rule with the given ID
func (rs *RuleSet) GetRuleByID(id eval.RuleID) *Rule {
	for _, bucket := range rs.eventRuleBuckets {
		for _, rule := range bucket.rules {
			if rule.Def.ID == id {
				return rule
			}
		}
	}
	return nil
}

// GetRuleMap returns the active rules as a map by ID
func (rs *RuleSet) GetRuleMap() map[eval.RuleID]*Rule {
	ruleMap := make(map[eval.RuleID]*Rule)
	for _, bucket := range rs.eventRuleBuckets {
		for _, rule := range bucket.rules {
			ruleMap[rule.Def.ID] = rule
		}
	}
	return ruleMap
}

// GetRuleBucket returns the rule bucket for the given event type
func (rs *RuleSet) GetRuleBucket(eventType eval.EventType) *RuleBucket {
	return rs.eventRuleBuckets[eventType]
}

// GetPolicies returns the policies loaded in the rule set
func (rs *RuleSet) GetPolicies() []*Policy {
	value := rs.policies.Load()
	if value == nil {
		return nil
	}
	return value.([]*Policy)
}

// GetOnDemandHookPoints gets the on-demand hook points
func (rs *RuleSet) GetOnDemandHookPoints() ([]OnDemandHookPoint, error) {
	onDemandBucket := rs.GetBucket(model.OnDemandEventType.String())
	if onDemandBucket == nil {
		return nil, nil
	}

	var hookPoints []OnDemandHookPoint

	for _, rule := range onDemandBucket.rules {
		hooks := rule.GetFieldValues("ondemand.name")
		if len(hooks) != 1 {
			return nil, fmt.Errorf("invalid number of hooks for rule %s: %d", rule.ID, len(hooks))
		}
		hook := hooks[0]
		if hook.Type != eval.ScalarValueType {
			return nil, fmt.Errorf("invalid hook type for rule %s: %s, expected scalar", rule.ID, hook.Type)
		}
		hookName, ok := hook.Value.(string)
		if !ok {
			return nil, fmt.Errorf("invalid hook value for rule %s: %s, expected string", rule.ID, hook.Value)
		}
		isSyscall := false

		probeType, probeName, found := strings.Cut(hookName, ":")
		if found {
			if probeType == "syscall" {
				isSyscall = true
				hookName = probeName
			} else {
				return nil, fmt.Errorf("invalid hook type for rule %s: %s, expected syscall or nothing", rule.ID, probeType)
			}
		}

		var args []HookPointArg
		for _, field := range rule.GetFields() {
			if !strings.HasPrefix(field, "ondemand.arg") {
				continue
			}

			_, argPart, found := strings.Cut(field, ".")
			if !found {
				return nil, fmt.Errorf("invalid hook argument field %s", field)
			}

			argN, kind, found := strings.Cut(argPart, ".")
			if !found {
				return nil, fmt.Errorf("invalid hook argument field %s", field)
			}

			switch kind {
			case "str":
				kind = "null-terminated-string"
			}

			n, err := strconv.Atoi(strings.TrimPrefix(argN, "arg"))
			if err != nil {
				return nil, fmt.Errorf("invalid hook argument field %s: %w", field, err)
			}

			args = append(args, HookPointArg{
				N:    n,
				Kind: kind,
			})
		}

		hookPoints = append(hookPoints, OnDemandHookPoint{
			Name:      hookName,
			IsSyscall: isSyscall,
			Args:      args,
		})
	}

	return sanitizeHookPoints(hookPoints)
}

func sanitizeHookPoints(hookPoints []OnDemandHookPoint) ([]OnDemandHookPoint, error) {
	type pair struct {
		name    string
		syscall bool
	}

	mapping := make(map[pair]map[int]string)
	for _, hook := range hookPoints {
		key := pair{name: hook.Name, syscall: hook.IsSyscall}
		if _, ok := mapping[key]; !ok {
			mapping[key] = make(map[int]string)
		}

		for _, arg := range hook.Args {
			if old, ok := mapping[key][arg.N]; ok && old != arg.Kind {
				return nil, fmt.Errorf("conflicting argument %d for hook %s: %s != %s", arg.N, hook.Name, old, arg.Kind)
			}
			mapping[key][arg.N] = arg.Kind
		}
	}

	var result []OnDemandHookPoint

	for key, args := range mapping {
		hp := OnDemandHookPoint{
			Name:      key.name,
			IsSyscall: key.syscall,
			Args:      make([]HookPointArg, 0, len(args)),
		}
		for n, kind := range args {
			hp.Args = append(hp.Args, HookPointArg{
				N:    n,
				Kind: kind,
			})
		}
		result = append(result, hp)
	}

	return result, nil
}

// ListMacroIDs returns the list of MacroIDs from the ruleset
func (rs *RuleSet) ListMacroIDs() []MacroID {
	var ids []string
	for _, macro := range rs.evalOpts.MacroStore.List() {
		ids = append(ids, macro.ID)
	}
	return ids
}

// GetVariables returns the variables store
func (rs *RuleSet) GetVariables() map[string]eval.SECLVariable {
	if rs.evalOpts == nil || rs.evalOpts.VariableStore == nil {
		return nil
	}
	return rs.evalOpts.VariableStore.Variables
}

// GetVariableStore returns the variable store
func (rs *RuleSet) GetVariableStore() *eval.VariableStore {
	if rs.evalOpts == nil {
		return nil
	}
	return rs.evalOpts.VariableStore
}

// AddMacros parses the macros AST and adds them to the list of macros of the ruleset
func (rs *RuleSet) AddMacros(macros []*PolicyMacro) *multierror.Error {
	var result *multierror.Error

	// Build the list of macros for the ruleset
	for _, macroDef := range macros {
		if _, err := rs.AddMacro(macroDef); err != nil {
			result = multierror.Append(result, err)
		}
	}

	return result
}

// AddMacro parses the macro AST and adds it to the list of macros of the ruleset
func (rs *RuleSet) AddMacro(pMacro *PolicyMacro) (*eval.Macro, error) {
	var err error

	if rs.evalOpts.MacroStore.Contains(pMacro.Def.ID) {
		return nil, nil
	}

	if _, found := rs.evalOpts.Constants[pMacro.Def.ID]; found {
		return nil, &ErrMacroLoad{Macro: pMacro, Err: fmt.Errorf("macro '%s' conflicts with constant", pMacro.Def.ID)}
	}

	var macro *eval.Macro

	switch {
	case pMacro.Def.Expression != "" && len(pMacro.Def.Values) > 0:
		return nil, &ErrMacroLoad{Macro: pMacro, Err: errors.New("only one of 'expression' and 'values' can be defined")}
	case pMacro.Def.Expression != "":
		if strings.Contains(pMacro.Def.Expression, "fim.write.file.") {
			return nil, &ErrMacroLoad{Macro: pMacro, Err: errors.New("macro expression cannot contain 'fim.write.file.' event types")}
		}

		if macro, err = eval.NewMacro(pMacro.Def.ID, pMacro.Def.Expression, rs.model, rs.parsingContext, rs.evalOpts); err != nil {
			return nil, &ErrMacroLoad{Macro: pMacro, Err: err}
		}
	default:
		if macro, err = eval.NewStringValuesMacro(pMacro.Def.ID, pMacro.Def.Values, rs.evalOpts); err != nil {
			return nil, &ErrMacroLoad{Macro: pMacro, Err: err}
		}
	}

	rs.evalOpts.MacroStore.Add(macro)

	return macro, nil
}

// AddRules adds rules to the ruleset and generate their partials
func (rs *RuleSet) AddRules(pRules []*PolicyRule) *multierror.Error {
	var result *multierror.Error

	for _, pRule := range pRules {
		if _, err := rs.AddRule(pRule); err != nil {
			result = multierror.Append(result, err)
		}
	}

	return result
}

// PrepareDiscarders compiles the discarders of the rule set and returns their
// report, which SetDiscarders applies. The excluded rules take no part in the
// discarders, but in the ones of excludedFields.
func (rs *RuleSet) PrepareDiscarders(excluded map[eval.RuleID]bool, excludedFields ...eval.Field) (*DiscardersReport, error) {
	supported := slices.Sorted(maps.Keys(rs.opts.SupportedDiscarders))

	// a discarder is about the events of a type, so only the fields of that
	// type, or common to all of them, can have one
	event := rs.eventCtor()
	fieldEventTypes := make(map[eval.Field]eval.EventType, len(supported))
	for _, field := range supported {
		eventType, _, _, _, err := event.GetFieldMetadata(field)
		if err != nil {
			return nil, err
		}
		fieldEventTypes[field] = eventType
	}

	prepared := make(map[eval.EventType]map[eval.Field]*discarder, len(rs.eventRuleBuckets))
	discarders := make(map[eval.EventType][]*discarder)
	for eventType, bucket := range rs.eventRuleBuckets {
		prepared[eventType] = make(map[eval.Field]*discarder, len(supported))
		for _, field := range supported {
			if fieldEventType := fieldEventTypes[field]; fieldEventType != "" && fieldEventType != eventType {
				continue
			}
			d := rs.newDiscarder(bucket.rules, field, rs.opts.SupportedDiscarders[field], excluded, excludedFields)
			prepared[eventType][field] = d
			if d.isPossible() {
				discarders[eventType] = append(discarders[eventType], d)
			}
		}
	}

	multiDiscarders := make([][]*discarder, len(rs.opts.SupportedMultiDiscarders))
	for i, mdisc := range rs.opts.SupportedMultiDiscarders {
		multiDiscarders[i] = make([]*discarder, len(mdisc.Entries))
		for j, entry := range mdisc.Entries {
			bucket := rs.eventRuleBuckets[entry.EventType.String()]
			if bucket == nil || len(bucket.rules) == 0 {
				continue
			}
			multiDiscarders[i][j] = rs.newDiscarder(bucket.rules, entry.Field, []eval.Field{entry.Field}, excluded, excludedFields)
		}
	}

	var report DiscardersReport
	for _, field := range supported {
		d, exists := prepared[fieldEventTypes[field]][field]
		if !exists {
			continue
		}

		if d.blocker != nil {
			report.Invalid = append(report.Invalid, DiscarderInvalidReport{
				RuleID: d.blocker.ID,
				Field:  field,
			})
		} else {
			report.Supported = append(report.Supported, field)
		}
	}

	report.discarders = discarders
	report.multiDiscarders = multiDiscarders

	return &report, nil
}

// SetDiscarders sets the discarders the rule set evaluates to the ones of a
// report of PrepareDiscarders. It is called before the rule set is used.
func (rs *RuleSet) SetDiscarders(report *DiscardersReport) {
	rs.discarders = report.discarders
	rs.multiDiscarders = report.multiDiscarders
}

func appendRuleLoadError(errs *multierror.Error, rule *PolicyRule, err error) *multierror.Error {
	err = &ErrRuleLoad{Rule: rule, Err: err}
	return multierror.Append(errs, err)
}

func appendActionLoadError(errs *multierror.Error, rule *PolicyRule, action *ActionDefinition, err error) *multierror.Error {
	return appendRuleLoadError(errs, rule, &ErrActionLoad{Action: action, Err: err})
}

// PopulateFieldsWithRuleActionsData populates the fields with the data from the rule actions
func (rs *RuleSet) PopulateFieldsWithRuleActionsData(policyRules []*PolicyRule, opts PolicyLoaderOpts) *multierror.Error {
	var errs *multierror.Error

	for _, rule := range policyRules {
		for _, actionDef := range rule.Def.Actions {
			if err := actionDef.PreCheck(opts); err != nil {
				errs = appendActionLoadError(errs, rule, actionDef, err)
				continue
			}

			switch {
			case actionDef.Set != nil:
				varName := actionDef.Set.Name
				if !validators.CheckRuleID(varName) {
					errs = appendActionLoadError(errs, rule, actionDef, fmt.Errorf("invalid variable name '%s'", varName))
					continue
				}
				if actionDef.Set.Scope != "" {
					varName = string(actionDef.Set.Scope) + "." + varName
				}

				if _, err := rs.eventCtor().GetFieldValue(varName); err == nil {
					errs = appendActionLoadError(errs, rule, actionDef, fmt.Errorf("variable '%s' conflicts with field", varName))
					continue
				}

				if _, found := rs.evalOpts.Constants[varName]; found {
					errs = appendActionLoadError(errs, rule, actionDef, fmt.Errorf("variable '%s' conflicts with constant", varName))
					continue
				}

				// the field the value is read from, its type and whether it is an array
				var (
					field   *setField
					kind    reflect.Kind
					goType  string
					isArray bool
				)
				if actionDef.Set.Field != "" {
					var err error
					if field, err = rs.parseSetField(actionDef.Set.Field); err != nil {
						errs = appendActionLoadError(errs, rule, actionDef, err)
						continue
					}

					if _, kind, goType, _, err = rs.eventCtor().GetFieldMetadata(field.name); err != nil {
						errs = appendActionLoadError(errs, rule, actionDef, fmt.Errorf("failed to get field '%s': %w", field.name, err))
						continue
					}

					// whether the value is an array is told by the evaluator of the field:
					// an iterated field is one, the metadata of its field says otherwise.
					// Only the field is compiled, its subscript can read a variable
					// declared by a rule not loaded yet. An index or a key is a single
					// value, but a key in an iterated dictionary, one per element.
					evaluator, err := rs.model.GetEvaluator(field.name, "", 0)
					if err != nil {
						errs = appendActionLoadError(errs, rule, actionDef, fmt.Errorf("failed to get field '%s': %w", field.name, err))
						continue
					}
					if field.indexed {
						_, isArray = evaluator.(*eval.StringMapArrayEvaluator)
					} else {
						isArray = isArrayEvaluator(evaluator)
					}

					// the values of a dictionary are strings
					if field.indexed && kind == reflect.Map {
						kind, goType = reflect.String, "string"
					}
				}

				// 'capture' extracts a substring out of the field value, so it is only
				// supported on fields holding a single string
				if actionDef.Set.Capture != "" {
					if kind != reflect.String {
						errs = appendActionLoadError(errs, rule, actionDef, fmt.Errorf("'capture' is only supported on string fields, but field '%s' of variable '%s' is of type '%s (%s)'", actionDef.Set.Field, actionDef.Set.Name, kind, goType))
						continue
					}

					if isArray {
						errs = appendActionLoadError(errs, rule, actionDef, fmt.Errorf("'capture' is not supported on array field '%s' for variable '%s'", actionDef.Set.Field, actionDef.Set.Name))
						continue
					}
				}

				var variableValue = actionDef.Set.DefaultValue
				if variableValue == nil {
					variableValue = actionDef.Set.Value
				}

				if variableValue != nil {
					switch value := variableValue.(type) {
					case int:
						if actionDef.Set.Append {
							variableValue = []int{value}
						}
					case string:
						if actionDef.Set.Append {
							variableValue = []string{value}
						}
					case []interface{}:
						if len(value) == 0 {
							errs = appendActionLoadError(errs, rule, actionDef, fmt.Errorf("unable to infer item type for '%s'", actionDef.Set.Name))
							continue
						}

						switch arrayType := value[0].(type) {
						case int:
							variableValue = cast.ToIntSlice(value)
						case string:
							variableValue = cast.ToStringSlice(value)
						default:
							errs = appendActionLoadError(errs, rule, actionDef, fmt.Errorf("unsupported item type '%s' for array '%s'", reflect.TypeOf(arrayType), actionDef.Set.Name))
							continue
						}

						actionDef.Set.Value = variableValue
					}
				} else if field != nil {
					// an index in an array is a single value
					if isArray && !actionDef.Set.Append {
						errs = appendActionLoadError(errs, rule, actionDef, fmt.Errorf("field '%s' is an array and can only be used with 'append: yes' in set action for variable '%s'", actionDef.Set.Field, actionDef.Set.Name))
						continue
					}

					switch kind {
					case reflect.String:
						if actionDef.Set.Append {
							variableValue = []string{}
						} else {
							variableValue = ""
						}
					case reflect.Int:
						if actionDef.Set.Append {
							variableValue = []int{}
						} else {
							variableValue = 0
						}
					case reflect.Bool:
						variableValue = false
					case reflect.Struct:
						if goType == "net.IPNet" {
							variableValue = []net.IPNet{}
							break
						}
						fallthrough
					default:
						errs = appendActionLoadError(errs, rule, actionDef, fmt.Errorf("unsupported field type '%s (%s)' for variable '%s'", kind, goType, actionDef.Set.Name))
						continue
					}
				}

				var variable eval.SECLVariable
				var variableProvider VariableProvider

				if actionDef.Set.Scope != "" {
					if _, found := rs.scopedVariables[actionDef.Set.Scope]; !found {
						stateScopeBuilder := rs.opts.StateScopes[actionDef.Set.Scope]
						if stateScopeBuilder == nil {
							errs = appendActionLoadError(errs, rule, actionDef, fmt.Errorf("invalid scope '%s'", actionDef.Set.Scope))
							continue
						}

						rs.scopedVariables[actionDef.Set.Scope] = stateScopeBuilder()
					}

					variableProvider = rs.scopedVariables[actionDef.Set.Scope]
				} else {
					variableProvider = rs.globalVariables
				}

				opts := eval.VariableOpts{
					TTL:       actionDef.Set.TTL.GetDuration(),
					Size:      actionDef.Set.Size,
					Private:   actionDef.Set.Private,
					Inherited: actionDef.Set.Inherited,
					Telemetry: rs.evalOpts.Telemetry,
				}

				variable, err := variableProvider.NewSECLVariable(actionDef.Set.Name, variableValue, string(actionDef.Set.Scope), opts)
				if err != nil {
					errs = appendActionLoadError(errs, rule, actionDef, fmt.Errorf("invalid type '%s' for variable '%s' (%+v): %w", reflect.TypeOf(variableValue), actionDef.Set.Name, actionDef.Set, err))
					continue
				}
				variable.SetVariableOpts(opts)

				if existingVariable := rs.evalOpts.VariableStore.Get(varName); existingVariable != nil && reflect.TypeOf(variable) != reflect.TypeOf(existingVariable) {
					errs = appendActionLoadError(errs, rule, actionDef, fmt.Errorf("conflicting types for variable '%s': %s != %s", varName, reflect.TypeOf(variable), reflect.TypeOf(existingVariable)))
					continue
				}

				if existingVariable := rs.evalOpts.VariableStore.Get(varName); existingVariable != nil && existingVariable.GetVariableOpts().Private != variable.GetVariableOpts().Private {
					errs = appendActionLoadError(errs, rule, actionDef, fmt.Errorf("conflicting private flag for variable '%s'", varName))
					continue
				}

				rs.evalOpts.VariableStore.Add(varName, variable)
			}

			rule.Actions = append(rule.Actions, &Action{
				Def: actionDef,
			})
		}
	}
	return errs
}

// ListFields returns all the fields accessed by all rules of this rule set
func (rs *RuleSet) ListFields() []string {
	return rs.fields
}

// GetRuleEventType return the rule EventType. Currently rules support only one eventType
func GetRuleEventType(rule *eval.Rule) (eval.EventType, error) {
	eventType, err := rule.GetEventType()
	if err != nil {
		return "", err
	}

	if eventType == "" {
		return "", ErrRuleWithoutEvent
	}

	return eventType, nil
}

// AddRule creates the rule evaluator and adds it to the bucket of its events
func (rs *RuleSet) AddRule(pRule *PolicyRule) (model.EventCategory, error) {
	if pRule.Def.Disabled {
		return model.UnknownCategory, nil
	}

	if slices.Contains(rs.opts.ReservedRuleIDs, pRule.Def.ID) {
		return model.UnknownCategory, &ErrRuleLoad{Rule: pRule, Err: ErrInternalIDConflict}
	}

	if slices.Contains(rs.ListRuleIDs(), pRule.Def.ID) {
		return model.UnknownCategory, nil
	}

	var tags []string
	for k, v := range pRule.Def.Tags {
		tags = append(tags, k+":"+v)
	}
	tags = append(tags, pRule.Def.ProductTags...)

	expandedRules := expandFim(pRule.Def.ID, pRule.Def.GroupID, pRule.Def.Expression)

	categories := make([]model.EventCategory, 0)
	for _, er := range expandedRules {
		category, err := rs.innerAddExpandedRule(pRule, er, tags)
		if err != nil {
			return model.UnknownCategory, err
		}
		categories = append(categories, category)
	}
	categories = slices.Compact(categories)
	if len(categories) != 1 {
		return model.UnknownCategory, &ErrRuleLoad{Rule: pRule, Err: ErrMultipleEventCategories}
	}
	return categories[0], nil
}

func (rs *RuleSet) innerAddExpandedRule(pRule *PolicyRule, exRule expandedRule, tags []string) (model.EventCategory, error) {
	// the sources of the set actions, recorded once the rule is added: a rule
	// that fails to load doesn't mark the variables it shares with other rules
	var sources []setSource

	evalRule, err := eval.NewRule(exRule.id, exRule.expr, rs.parsingContext, rs.evalOpts, tags...)
	if err != nil {
		return model.UnknownCategory, &ErrRuleLoad{Rule: pRule, Err: &ErrRuleSyntax{Err: err}}
	}

	rule := &Rule{
		PolicyRule: pRule,
		Rule:       evalRule,
	}

	if err := rule.GenEvaluator(rs.model); err != nil {
		return model.UnknownCategory, &ErrRuleLoad{Rule: pRule, Err: err}
	}

	// call an extra layer of validation
	if err := evalRule.Model.ValidateRule(evalRule); err != nil {
		return model.UnknownCategory, &ErrRuleLoad{Rule: pRule, Err: &ErrRuleSyntax{Err: err}}
	}

	eventType, err := GetRuleEventType(rule.Rule)
	if err != nil {
		return model.UnknownCategory, &ErrRuleLoad{Rule: pRule, Err: err}
	}

	// validate event context against event type
	for _, field := range rule.GetFields() {
		restrictions := rs.model.GetFieldRestrictions(field)
		if len(restrictions) > 0 && !slices.Contains(restrictions, eventType) {
			return model.UnknownCategory, &ErrRuleLoad{Rule: pRule, Err: &ErrFieldNotAvailable{Field: field, EventType: eventType, RestrictedTo: restrictions}}
		}
	}

	// ignore event types not supported
	if _, exists := rs.opts.EventTypeEnabled["*"]; !exists {
		if enabled, exists := rs.opts.EventTypeEnabled[eventType]; !exists || !enabled {
			return model.UnknownCategory, &ErrRuleLoad{Rule: pRule, Err: ErrEventTypeNotEnabled}
		}

		// ignore rules requiring an unsupported event type to execute their action
		if err = pRule.AreActionsSupported(rs.opts.EventTypeEnabled); err != nil {
			return model.UnknownCategory, &ErrRuleLoad{Rule: pRule, Err: err}
		}
	}

	for _, action := range rule.PolicyRule.Actions {
		if action.Def.Filter != nil {
			// compile action filter
			if err := action.CompileFilter(rs.parsingContext, rs.model, rs.evalOpts); err != nil {
				return model.UnknownCategory, &ErrRuleLoad{Rule: pRule, Err: err}
			}
		}

		switch {

		case action.Def.Set != nil:
			if scopeField := action.Def.Set.ScopeField; scopeField != "" {
				evaluator, _, _, err := rs.compileActionValue(scopeField)
				if err != nil {
					return model.UnknownCategory, &ErrRuleLoad{Rule: pRule, Err: &ErrScopeField{Expression: scopeField, Err: err}}
				}
				action.ScopeFieldEvaluator = evaluator
			}

			// compile the capture pattern once, per action: two rules can capture
			// different patterns out of the same field
			if err := action.CompileCaptureMatcher(); err != nil {
				return model.UnknownCategory, &ErrRuleLoad{Rule: pRule, Err: err}
			}

			if source := action.Def.Set.source(); source != "" {
				// an error of the action is reported with the action
				actionErr := func(err error) error {
					return &ErrRuleLoad{Rule: pRule, Err: &ErrActionLoad{Action: action.Def, Err: err}}
				}

				ruleEventType, err := rule.GetEventType()
				if err != nil {
					return model.UnknownCategory, actionErr(fmt.Errorf("failed to compile action expression: %w", err))
				}

				evaluator, tree, exprEventType, err := rs.compileActionValue(source)
				if err != nil {
					return model.UnknownCategory, actionErr(fmt.Errorf("failed to compile action expression: %w", err))
				}

				if exprEventType != "" && exprEventType != ruleEventType {
					return model.UnknownCategory, actionErr(fmt.Errorf("expression '%s' with event type `%s` is not compatible with '%s' rules", source, exprEventType, ruleEventType))
				}

				// validate that the expression type matches the default_value type
				if err := checkTypeCompatibility(action.Def.Set.DefaultValue, evaluator, action.Def.Set.Append); err != nil {
					return model.UnknownCategory, actionErr(fmt.Errorf("expression '%s' for variable '%s': %w", source, action.Def.Set.Name, err))
				}

				rs.fieldEvaluators[source] = evaluator
				sources = append(sources, rs.newSetSource(action.Def.Set, tree))
			}

		case action.Def.Hash != nil:
			if err := action.Def.Hash.PostCheck(evalRule); err != nil {
				return model.UnknownCategory, &ErrRuleLoad{Rule: pRule, Err: err}
			}
		}
	}

	bucket, exists := rs.eventRuleBuckets[eventType]
	if !exists {
		bucket = &RuleBucket{}
		rs.eventRuleBuckets[eventType] = bucket
	}

	if err := bucket.AddRule(rule); err != nil {
		return model.UnknownCategory, err
	}

	for _, source := range sources {
		rs.recordSetSource(source)
	}

	// Merge the fields of the new rule with the existing list of fields of the ruleset
	rs.AddFields(rule.GetEvaluator().GetFields())

	return model.GetEventTypeCategory(eventType), nil
}

// compileActionValue compiles the field or the expression an action reads a
// value from, and returns the event type of its fields.
func (rs *RuleSet) compileActionValue(expr string) (eval.Evaluator, ast.Node, eval.EventType, error) {
	node, err := rs.parsingContext.BuildExpression(expr)
	if err != nil {
		return nil, nil, "", err
	}
	state := eval.NewState(rs.model)
	evaluator, tree, _, err := eval.Compile(node, rs.evalOpts, state)
	if err != nil {
		return nil, nil, "", err
	}

	// an action isn't evaluated over the elements of an iterator, an iterator
	// variable would read the element of another evaluation. The tree is the one
	// compiled, a macro holding one included.
	if ast.Any(tree, func(n ast.Node) bool {
		ref, ok := n.(*ast.FieldRef)
		return ok && ref.Iter != nil
	}) {
		return nil, nil, "", errors.New("iterator variables aren't supported in an action")
	}
	eventType, err := eval.EventTypeFromState(rs.model, state)
	return evaluator.(eval.Evaluator), tree, eventType, err
}

// envKeys returns the keys a compiled tree reads dictionary fields at, the
// environment variables of a process, and whether one of them is evaluated per
// event. Testing a key, `"PATH" in process.env`, reads no value.
func (rs *RuleSet) envKeys(tree ast.Node) (keys []string, evaluated bool) {
	ast.Any(tree, func(n ast.Node) bool {
		index, ok := n.(*ast.Index)
		if !ok {
			return false
		}
		ref, ok := index.Base.(*ast.FieldRef)
		if !ok {
			return false
		}
		if _, kind, _, _, err := rs.eventCtor().GetFieldMetadata(ref.Name); err != nil || kind != reflect.Map {
			return false
		}
		if key, ok := index.Subscript.(*ast.Literal); ok && key.Value.Kind() == ast.String {
			keys = append(keys, ast.StringVal(key.Value))
		} else {
			evaluated = true
		}
		return false
	})
	return keys, evaluated
}

// setSource is what the source of a set action reads: the keys of the
// environment variables of a process, whether one of them is evaluated per
// event, whether it copies envp entries as is, and the variables
type setSource struct {
	variable  string
	envKeys   []string
	evaluated bool
	filtered  bool
	variables []string
}

// newSetSource returns what the compiled source of a set action reads
func (rs *RuleSet) newSetSource(set *SetDefinition, tree ast.Node) setSource {
	source := setSource{variable: set.Name}
	if set.Scope != "" {
		source.variable = string(set.Scope) + "." + set.Name
	}
	source.envKeys, source.evaluated = rs.envKeys(tree)
	// envp entries copied as is can be filtered on their keys, a part of one
	// or a value computed out of one can't
	if isEnvpEntries(tree) && set.Capture == "" {
		source.filtered = true
	} else if ast.Any(tree, isEnvpField) {
		source.evaluated = true
	}
	ast.Any(tree, func(n ast.Node) bool {
		if ref, ok := n.(*ast.VariableRef); ok {
			source.variables = append(source.variables, rs.variableName(ref.Name))
		}
		return false
	})
	return source
}

// isEnvpField returns whether a node reads the environment of a process as
// KEY=value entries: `exec.envp`, `process.ancestors.envp`
func isEnvpField(n ast.Node) bool {
	ref, ok := n.(*ast.FieldRef)
	return ok && strings.HasSuffix(ref.Name, ".envp")
}

// isEnvpEntries returns whether a tree is an envp field or one of its entries:
// `exec.envp`, `exec.envp[0]`
func isEnvpEntries(tree ast.Node) bool {
	if index, ok := tree.(*ast.Index); ok {
		tree = index.Base
	}
	return isEnvpField(tree)
}

// variableName returns the name of the variable a reference refers to, its
// length included: `${tok.length}` refers to `tok`
func (rs *RuleSet) variableName(ref string) string {
	if rs.evalOpts.VariableStore.Get(ref) == nil {
		if name, ok := strings.CutSuffix(ref, ".length"); ok {
			return name
		}
	}
	return ref
}

// recordSetSource records what the source of a set action reads: the env
// marks in the options of its variable, for the serializer to check them
// against envs_with_value, and the variables it reads, for propagateEnvKeys
func (rs *RuleSet) recordSetSource(source setSource) {
	if len(source.variables) > 0 {
		rs.variableReads[source.variable] = append(rs.variableReads[source.variable], source.variables...)
	}
	if variable := rs.evalOpts.VariableStore.Get(source.variable); variable != nil {
		opts := variable.GetVariableOpts()
		if mergeEnvMarks(&opts, source.envKeys, source.evaluated, source.filtered) {
			variable.SetVariableOpts(opts)
		}
	}
}

// mergeEnvMarks merges env marks into the options of a variable, and returns
// whether they changed
func mergeEnvMarks(opts *eval.VariableOpts, keys []string, evaluated, filtered bool) bool {
	changed := (evaluated && !opts.EnvKeyEvaluated) || (filtered && !opts.EnvFiltered)
	opts.EnvKeyEvaluated = opts.EnvKeyEvaluated || evaluated
	opts.EnvFiltered = opts.EnvFiltered || filtered
	for _, key := range keys {
		if !slices.Contains(opts.EnvKeys, key) {
			opts.EnvKeys = append(opts.EnvKeys, key)
			changed = true
		}
	}
	return changed
}

// propagateEnvKeys merges into each variable the env marks of the variables its
// set actions read, once all the rules are added: a variable read from a hidden
// one is hidden, whatever order the rules are added in, cycles included. A value
// read from envp entries is no longer a list of entries to filter: it is hidden
func (rs *RuleSet) propagateEnvKeys() {
	for changed := true; changed; {
		changed = false
		for name, reads := range rs.variableReads {
			variable := rs.evalOpts.VariableStore.Get(name)
			if variable == nil {
				continue
			}
			opts := variable.GetVariableOpts()
			updated := false
			for _, read := range reads {
				if source := rs.evalOpts.VariableStore.Get(read); source != nil {
					sourceOpts := source.GetVariableOpts()
					updated = mergeEnvMarks(&opts, sourceOpts.EnvKeys, sourceOpts.EnvKeyEvaluated || sourceOpts.EnvFiltered, false) || updated
				}
			}
			if updated {
				variable.SetVariableOpts(opts)
				changed = true
			}
		}
	}
}

// checkTypeCompatibility validates that the evaluator's return type is compatible with the default value type.
func checkTypeCompatibility(defaultValue interface{}, evaluator interface{}, isAppend bool) error {
	if defaultValue == nil {
		return nil
	}

	// Get the evaluator's output type from its Value/Values field
	t := reflect.TypeOf(evaluator).Elem()
	var exprType reflect.Type
	if field, ok := t.FieldByName("Value"); ok {
		exprType = field.Type
	} else if field, ok := t.FieldByName("Values"); ok {
		exprType = field.Type
	} else {
		return fmt.Errorf("unable to determine type for evaluator %s", t.Name())
	}

	defaultType := reflect.TypeOf(defaultValue)
	exprKind, defaultKind := exprType.Kind(), defaultType.Kind()

	if isAppend && defaultKind != reflect.Slice && exprKind == reflect.Slice {
		// appending an array to a variable whose default_value is one of its elements
		exprType = exprType.Elem()
		exprKind = exprType.Kind()
	}

	// Helper to get the actual element kind from a slice, inferring from values if element type is interface{}
	getSliceElemKind := func(defaultVal interface{}, defaultTyp reflect.Type) reflect.Kind {
		elemKind := defaultTyp.Elem().Kind()
		if elemKind == reflect.Interface {
			// Infer from actual values in the slice
			v := reflect.ValueOf(defaultVal)
			if v.Len() > 0 {
				elemKind = reflect.TypeOf(v.Index(0).Interface()).Kind()
			}
		}
		return elemKind
	}

	// When append is true and default_value is a slice, compare against the element type
	if isAppend && defaultKind == reflect.Slice && exprKind != reflect.Slice {
		elemKind := getSliceElemKind(defaultValue, defaultType)
		if elemKind != exprKind {
			return fmt.Errorf("incompatible types: expression returns %s but default_value element type is %s", exprKind, elemKind)
		}
	} else if defaultKind != exprKind {
		return fmt.Errorf("incompatible types: expression returns %s but default_value is %s", exprKind, defaultKind)
	} else if exprKind == reflect.Slice {
		defaultElemKind := getSliceElemKind(defaultValue, defaultType)
		exprElemKind := exprType.Elem().Kind()
		if defaultElemKind != exprElemKind {
			return fmt.Errorf("incompatible slice element types: expression returns %s but default_value element type is %s", exprElemKind, defaultElemKind)
		}
	}

	return nil
}

// NotifyRuleMatch notifies all the ruleset listeners that an event matched a rule
func (rs *RuleSet) NotifyRuleMatch(ctx *eval.Context, rule *Rule, event eval.Event) {
	rs.listenersLock.RLock()
	defer rs.listenersLock.RUnlock()

	for _, listener := range rs.listeners {
		if !listener.RuleMatch(ctx, rule, event) {
			break
		}
	}
}

// NotifyDiscarderFound notifies all the ruleset listeners that a discarder was found for an event
func (rs *RuleSet) NotifyDiscarderFound(event eval.Event, field eval.Field, eventType eval.EventType) {
	rs.listenersLock.RLock()
	defer rs.listenersLock.RUnlock()

	for _, listener := range rs.listeners {
		listener.EventDiscarderFound(rs, event, field, eventType)
	}
}

// AddListener adds a listener on the ruleset
func (rs *RuleSet) AddListener(listener RuleSetListener) {
	rs.listenersLock.Lock()
	defer rs.listenersLock.Unlock()

	rs.listeners = append(rs.listeners, listener)
}

// HasRulesForEventType returns if there is at least one rule for the given event type
func (rs *RuleSet) HasRulesForEventType(eventType eval.EventType) bool {
	bucket, found := rs.eventRuleBuckets[eventType]
	if !found {
		return false
	}
	return len(bucket.rules) > 0
}

// GetBucket returns rule bucket for the given event type
func (rs *RuleSet) GetBucket(eventType eval.EventType) *RuleBucket {
	if bucket, exists := rs.eventRuleBuckets[eventType]; exists {
		return bucket
	}
	return nil
}

// GetApprovers returns the approvers of the event types having an approver model
func (rs *RuleSet) GetApprovers(models map[eval.EventType]ApproverModel) (map[eval.EventType]Approvers, *ApproverStats, []*Rule, error) {
	var (
		approvers        = make(map[eval.EventType]Approvers)
		noDiscarderRules []*Rule
		stats            = NewApproverStats()
	)

	for _, eventType := range rs.GetEventTypes() {
		model, exists := models[eventType]
		if !exists {
			continue
		}

		evtApprovers, evtStats, evtNoDiscarderRules, err := rs.GetEventTypeApprovers(eventType, model)
		stats.Merge(evtStats)

		if err != nil || len(evtApprovers) == 0 {
			continue
		}

		approvers[eventType] = evtApprovers
		noDiscarderRules = append(noDiscarderRules, evtNoDiscarderRules...)
	}

	return approvers, stats, noDiscarderRules, nil
}

// GetEventTypeApprovers returns the approvers of an event type
func (rs *RuleSet) GetEventTypeApprovers(eventType eval.EventType, model ApproverModel) (Approvers, *ApproverStats, []*Rule, error) {
	bucket, exists := rs.eventRuleBuckets[eventType]
	if !exists {
		return nil, nil, nil, ErrNoEventTypeBucket{EventType: eventType}
	}

	// all the rules needs to be of the same type
	return getApprovers(bucket.rules, model)
}

// GetFieldValues returns all the values of the given field
func (rs *RuleSet) GetFieldValues(field eval.Field) []eval.FieldValue {
	var values []eval.FieldValue

	for _, bucket := range rs.eventRuleBuckets {
		for _, rule := range bucket.rules {
			rv := rule.GetFieldValues(field)
			if len(rv) > 0 {
				values = append(values, rv...)
			}
		}
	}

	return values
}

// discarder is a discarder of an event type: its field, with the fields it
// discards together, is a discarder of an event when no rule can match it
type discarder struct {
	field eval.Field
	// partials are the partials of the rules over the fields that depend on the
	// event, rules the number of rules taking part in the discarder
	partials []eval.BoolEvalFnc
	rules    int
	// blocker is the rule preventing the discarder, whatever the event
	blocker *Rule
}

// newDiscarder compiles the discarder of a field for the rules of an event type
func (rs *RuleSet) newDiscarder(rules []*Rule, field eval.Field, fields []eval.Field, excluded map[eval.RuleID]bool, excludedFields []eval.Field) *discarder {
	d := &discarder{field: field}
	keepsExcluded := slices.ContainsFunc(fields, func(field eval.Field) bool { return slices.Contains(excludedFields, field) })

	for _, rule := range rules {
		if _, exists := excluded[rule.ID]; exists && !keepsExcluded {
			continue
		}

		partial, value, err := rule.CompilePartial(fields)
		if err != nil {
			rs.logger.Errorf("no discarder for `%s`: %s", field, err)
			d.blocker = rule
			return d
		}
		if partial == nil && value {
			d.blocker = rule
			return d
		}
		if partial != nil {
			d.partials = append(d.partials, partial)
		}
		d.rules++
	}

	return d
}

// isPossible returns whether the discarder can be found for an event
func (d *discarder) isPossible() bool {
	return d.blocker == nil && d.rules > 0
}

// isDiscarder returns whether the discarder is found for the event of the context
func (d *discarder) isDiscarder(ctx *eval.Context) bool {
	if !d.isPossible() {
		return false
	}
	for _, partial := range d.partials {
		if partial(ctx) {
			return false
		}
	}
	return true
}

func (rs *RuleSet) runSetActions(_ eval.Event, ctx *eval.Context, rule *Rule) error {
	for _, action := range rule.PolicyRule.Actions {
		// set context scope field evaluator
		ctx.SetScopeFieldEvaluator(action.ScopeFieldEvaluator)

		if !action.IsAccepted(ctx) {
			continue
		}

		switch {
		// other actions are handled by ruleset listeners
		case action.Def.Set != nil:
			name := string(action.Def.Set.Scope)
			if name != "" {
				name += "."
			}
			name += action.Def.Set.Name

			variable := rs.evalOpts.VariableStore.Get(name)
			if variable == nil {
				return fmt.Errorf("unknown variable `%s` in rule `%s`", name, rule.ID)
			}

			if mutable, ok := variable.(eval.MutableVariable); ok {
				value := action.Def.Set.Value
				if evaluator := rs.fieldEvaluators[action.Def.Set.source()]; evaluator != nil {
					value = evaluator.Eval(ctx)
				}

				// extract the correlation artifact out of the field value. A value that
				// doesn't match is a no-op leaving the variable untouched: capture rules
				// can be attached to high frequency events, so this must stay silent.
				if action.CaptureMatcher != nil {
					strValue, ok := value.(string)
					if !ok {
						break
					}

					captured, found := action.CaptureMatcher.Capture(strValue)
					if !found {
						break
					}

					value = captured
				}

				if action.Def.Set.Append {
					if err := mutable.Append(ctx, value); err != nil {
						if errors.Is(err, eval.ErrScopeNotAvailable) {
							break
						}
						return fmt.Errorf("append is not supported for type `%s` with variable `%s` in rule `%s`: %w", reflect.TypeOf(value), name, rule.ID, err)
					}
				} else {
					if err := mutable.Set(ctx, value); err != nil {
						if errors.Is(err, eval.ErrScopeNotAvailable) {
							break
						}
						return err
					}
				}
			}

			if rs.opts.ruleActionPerformedCb != nil {
				rs.opts.ruleActionPerformedCb(rule, action.Def)
			}

		}

		ctx.PerActionReset()
	}

	return nil
}

func (rs *RuleSet) runLogActions(_ eval.Event, ctx *eval.Context, rule *Rule) error {
	for _, action := range rule.PolicyRule.Actions {
		if !action.IsAccepted(ctx) {
			continue
		}

		switch {
		// other actions are handled by ruleset listeners
		case action.Def.Log != nil:
			message := action.Def.Log.Message
			if message == "" {
				message = fmt.Sprintf("Rule %s triggered", rule.ID)
			}

			switch strings.ToLower(action.Def.Log.Level) {
			case "debug":
				rs.logger.Debugf("%s", message)
			case "info":
				rs.logger.Infof("%s", message)
			case "warning":
				rs.logger.Warnf("%s", message)
			case "error":
				rs.logger.Errorf("%s", message)
			}
		}
	}

	return nil
}

// Evaluate the specified event against the set of rules
func (rs *RuleSet) Evaluate(event eval.Event) bool {
	ctx := rs.pool.Get(event)
	defer rs.pool.Put(ctx)

	eventType := event.GetType()

	bucket, exists := rs.eventRuleBuckets[eventType]
	if !exists {
		return false
	}

	// Since logger is an interface this call cannot be inlined, requiring to pass the trace call arguments
	// through the heap. To improve this situation we first check if we actually need to call the function.
	if rs.logger.IsTracing() {
		rs.logger.Tracef("Evaluating event of type `%s` against set of %d rules", eventType, len(bucket.rules))
	}

	result := false

	resetEventEvalCtx := func() {
		event.(*model.Event).RuleTags = nil
	}
	defer resetEventEvalCtx()

	for _, rule := range bucket.rules {
		utils.PprofDoWithoutContext(rule.GetPprofLabels(), func() {
			event := event.(*model.Event)
			event.RuleTags = rule.PolicyRule.Def.ProductTags

			if rule.GetEvaluator().Eval(ctx) {
				if rs.logger.IsTracing() {
					rs.logger.Tracef("Rule `%s` matches with event `%s`\n", rule.ID, event)
				}

				if err := rs.runSetActions(event, ctx, rule); err != nil {
					rs.logger.Errorf("Error while executing 'set' actions: %s", err)
				}

				if err := rs.runLogActions(event, ctx, rule); err != nil {
					rs.logger.Errorf("Error while executing 'log' actions: %s", err)
				}

				rs.NotifyRuleMatch(ctx, rule, event)
				result = true
			}
			ctx.PerEvalReset()
		})
	}

	// no-op in the general case, only used to collect events in functional tests
	// for debugging purposes
	rs.eventCollector.CollectEvent(rs, ctx, event, result)

	return result
}

// EvaluateDiscarders evaluates the discarders for the given event if any
func (rs *RuleSet) EvaluateDiscarders(event eval.Event) {
	ctx := rs.pool.Get(event)
	defer rs.pool.Put(ctx)

	eventType := event.GetType()
	bucket, exists := rs.eventRuleBuckets[eventType]
	if !exists {
		return
	}

	if rs.logger.IsTracing() {
		rs.logger.Tracef("Looking for discarders for event of type `%s`", eventType)
	}

	var mdiscsToCheck []*multiDiscarderCheck

	for _, field := range bucket.fields {
		if check := rs.getValidMultiDiscarder(field); check != nil {
			value, err := event.GetFieldValue(field)
			if err != nil {
				rs.logger.Debugf("Failed to get field value for %s: %s", field, err)
				continue
			}

			// currently only support string values
			if valueStr, ok := value.(string); ok {
				check.value = valueStr
				mdiscsToCheck = append(mdiscsToCheck, check)
			}
		}
	}

	for _, d := range rs.discarders[eventType] {
		if d.isDiscarder(ctx) {
			rs.NotifyDiscarderFound(event, d.field, eventType)
		}
	}

	for _, check := range mdiscsToCheck {
		isMultiDiscarder := true
		for j, entry := range check.mdisc.Entries {
			d := rs.multiDiscarders[check.index][j]
			if d == nil {
				continue
			}

			dctx, err := buildDiscarderCtx(entry.EventType, entry.Field, check.value)
			if err != nil {
				rs.logger.Errorf("failed to build discarder context: %v", err)
				isMultiDiscarder = false
				break
			}

			if !d.isDiscarder(dctx) {
				isMultiDiscarder = false
				break
			}
		}

		if isMultiDiscarder {
			rs.NotifyDiscarderFound(event, check.mdisc.FinalField, check.mdisc.FinalEventType.String())
		}
	}
}

func (rs *RuleSet) getValidMultiDiscarder(field string) *multiDiscarderCheck {
	if rs.multiDiscarders == nil {
		return nil
	}
	for i, mdisc := range rs.opts.SupportedMultiDiscarders {
		for _, entry := range mdisc.Entries {
			if entry.Field == field {
				return &multiDiscarderCheck{
					mdisc: mdisc,
					index: i,
				}
			}
		}
	}

	return nil
}

type multiDiscarderCheck struct {
	mdisc *MultiDiscarder
	index int
	value string
}

func buildDiscarderCtx(eventType model.EventType, field string, value interface{}) (*eval.Context, error) {
	ev := model.NewFakeEvent()
	ev.BaseEvent.Type = uint32(eventType)
	if err := ev.SetFieldValue(field, value); err != nil {
		return nil, err
	}
	return eval.NewContext(ev), nil
}

// GetEventTypes returns all the event types handled by the ruleset
func (rs *RuleSet) GetEventTypes() []eval.EventType {
	eventTypes := make([]string, 0, len(rs.eventRuleBuckets))
	for eventType := range rs.eventRuleBuckets {
		eventTypes = append(eventTypes, eventType)
	}
	return eventTypes
}

// AddFields merges the provided set of fields with the existing set of fields of the ruleset
func (rs *RuleSet) AddFields(fields []eval.EventType) {
NewFields:
	for _, newField := range fields {
		for _, oldField := range rs.fields {
			if oldField == newField {
				continue NewFields
			}
		}
		rs.fields = append(rs.fields, newField)
	}
}

// StopEventCollector stops the event collector
func (rs *RuleSet) StopEventCollector() []CollectedEvent {
	return rs.eventCollector.Stop()
}

// LoadPolicies loads policies from the provided policy loader
func (rs *RuleSet) LoadPolicies(loader *PolicyLoader, opts PolicyLoaderOpts) ([]*PolicyRule, *multierror.Error) {
	var (
		errs          *multierror.Error
		allRules      []*PolicyRule
		filteredRules []*PolicyRule
		allMacros     []*PolicyMacro
		macroIndex    = make(map[string]*PolicyMacro)
		rulesIndex    = make(map[string]*PolicyRule)
	)

	policies, err := loader.LoadPolicies(opts)
	if err != nil {
		errs = multierror.Append(errs, err)
	}
	rs.policies.Store(policies)

	for _, policy := range policies {
		if len(policy.Macros) == 0 && len(policy.Rules) == 0 && (policy.Info.Name != DefaultPolicyName && !policy.Info.IsInternal) {
			errs = multierror.Append(errs, &ErrPolicyLoad{
				Name:    policy.Info.Name,
				Type:    policy.Info.Type,
				Version: policy.Info.Version,
				Source:  policy.Info.Source,
				Err:     ErrPolicyIsEmpty,
			})
			continue
		}

		for _, macro := range policy.GetAcceptedMacros() {
			if existingMacro := macroIndex[macro.Def.ID]; existingMacro != nil {
				if err := existingMacro.MergeWith(macro); err != nil {
					errs = multierror.Append(errs, err)
				}
			} else {
				macroIndex[macro.Def.ID] = macro
				allMacros = append(allMacros, macro)
			}
		}

		for _, rule := range policy.GetAcceptedRules() {
			if existingRule := rulesIndex[rule.Def.ID]; existingRule != nil {
				existingRule.UsedBy = append(existingRule.UsedBy, rule.Policy)
				existingRule.MergeWith(rule)
			} else {
				rulesIndex[rule.Def.ID] = rule
				allRules = append(allRules, rule)
			}
		}

		for _, rule := range policy.GetFilteredRules() {
			if existingRule := rulesIndex[rule.Def.ID]; existingRule != nil {
				// if the rule is already in the rules index, this means that a rule with the same ID was already accepted
				// in this case let's only report the version of the rule that was accepted
				continue
			}
			filteredRules = append(filteredRules, rule)
		}
	}

	if err := rs.AddMacros(allMacros); err.ErrorOrNil() != nil {
		errs = multierror.Append(errs, err)
	}

	if err := rs.PopulateFieldsWithRuleActionsData(allRules, opts); err.ErrorOrNil() != nil {
		errs = multierror.Append(errs, err)
	}

	if err := rs.AddRules(allRules); err.ErrorOrNil() != nil {
		errs = multierror.Append(errs, err)
	}

	rs.propagateEnvKeys()

	return filteredRules, errs
}

// NewEvent returns a new event using the embedded constructor
func (rs *RuleSet) NewEvent() eval.Event {
	return rs.eventCtor()
}

// SetFakeEventCtor sets the fake event constructor to the provided callback
func (rs *RuleSet) SetFakeEventCtor(fakeEventCtor func() eval.Event) {
	rs.fakeEventCtor = fakeEventCtor
}

// NewFakeEvent returns a new event using the embedded constructor for fake events
func (rs *RuleSet) NewFakeEvent() eval.Event {
	if rs.fakeEventCtor != nil {
		return rs.fakeEventCtor()
	}

	return model.NewFakeEvent()
}

// CleanupExpiredVariables cleans up all epxired variables in the ruleset
func (rs *RuleSet) CleanupExpiredVariables() {
	if rs.globalVariables != nil {
		rs.globalVariables.CleanupExpiredVariables()
	}

	for _, variableProvider := range rs.scopedVariables {
		variableProvider.CleanupExpiredVariables()
	}
}

// CopyInheritedVariables snapshots the inherited variables visible to scope
// across every scoped variable provider in the ruleset. Used when the scope's
// parent chain is about to change (e.g. process reparenting) and the values
// resolved through inheritance should be preserved at their pre-change state.
func (rs *RuleSet) CopyInheritedVariables(scope eval.VariableScope) {
	for _, variableProvider := range rs.scopedVariables {
		variableProvider.CopyInheritedVariables(scope)
	}
}

// NewRuleSet returns a new ruleset for the specified data model
func NewRuleSet(model eval.Model, eventCtor func() eval.Event, opts *Opts, evalOpts *eval.Opts) *RuleSet {
	logger := log.OrNullLogger(opts.Logger)

	if evalOpts.MacroStore == nil {
		evalOpts.WithMacroStore(&eval.MacroStore{})
	}

	if evalOpts.VariableStore == nil {
		evalOpts.WithVariableStore(&eval.VariableStore{})
	}

	// Set legacy fields mapping on the model if it has the method
	if setter, ok := model.(interface {
		SetLegacyFields(map[eval.Field]eval.Field)
	}); ok {
		setter.SetLegacyFields(evalOpts.LegacyFields)
	}

	return &RuleSet{
		model:            model,
		eventCtor:        eventCtor,
		opts:             opts,
		evalOpts:         evalOpts,
		eventRuleBuckets: make(map[eval.EventType]*RuleBucket),
		logger:           logger,
		pool:             eval.NewContextPool(),
		fieldEvaluators:  make(map[string]eval.Evaluator),
		variableReads:    make(map[string][]string),
		scopedVariables:  make(map[Scope]VariableProvider),
		globalVariables:  eval.NewVariables(),
		parsingContext:   parser.NewParsingContext(opts.RuleCacheEnabled),
	}
}

// GetScopedVariables returns all scoped variables that match the given name and scope
func (rs *RuleSet) GetScopedVariables(scope Scope, name string) map[eval.ScopeHashKey]eval.Variable {
	variableProvider, found := rs.scopedVariables[scope]
	if !found {
		return nil
	}
	return variableProvider.GetScopedVariables(name)
}
