// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package eval holds eval related files
package eval

import (
	"github.com/DataDog/datadog-agent/pkg/security/secl/compiler/ast"
	"github.com/DataDog/datadog-agent/pkg/security/secl/compiler/pass"
)

// MacroStore represents a store of SECL Macros
type MacroStore struct {
	macros []*Macro
}

// Add adds a macro
func (s *MacroStore) Add(macro *Macro) *MacroStore {
	s.macros = append(s.macros, macro)
	return s
}

// List lists macros
func (s *MacroStore) List() []*Macro {
	if s == nil {
		return nil
	}

	return s.macros
}

// Get returns the marcro
func (s *MacroStore) Get(id MacroID) *Macro {
	if s == nil {
		return nil
	}

	for _, m := range s.macros {
		if m.ID == id {
			return m
		}
	}
	return nil
}

// Contains returns returns true is there is already a macro with this ID in the store
func (s *MacroStore) Contains(id string) bool {
	return s.Get(id) != nil
}

// VariableStore represents a store of SECL variables
type VariableStore struct {
	Variables map[string]SECLVariable
}

// Add adds a variable
func (s *VariableStore) Add(name string, variable SECLVariable) *VariableStore {
	if s.Variables == nil {
		s.Variables = make(map[string]SECLVariable)
	}
	s.Variables[name] = variable
	return s
}

// Get returns the variable
func (s *VariableStore) Get(name string) SECLVariable {
	if s == nil || s.Variables == nil {
		return nil
	}
	return s.Variables[name]
}

// Opts are the options to be passed to the evaluator
type Opts struct {
	LegacyFields  map[Field]Field
	Constants     map[string]ast.Node
	VariableStore *VariableStore
	MacroStore    *MacroStore
	Telemetry     *Telemetry

	// PROTOTYPE: LabelStore enables the label tries when set
	LabelStore *LabelStore
}

// WithConstants set constants
func (o *Opts) WithConstants(constants map[string]ast.Node) *Opts {
	o.Constants = constants
	return o
}

// WithVariables set variables
func (o *Opts) WithVariables(variables map[string]SECLVariable) *Opts {
	if o.VariableStore == nil {
		o.VariableStore = &VariableStore{}
	}

	for n, v := range variables {
		o.VariableStore.Add(n, v)
	}
	return o
}

// WithVariableStore set the variable store
func (o *Opts) WithVariableStore(store *VariableStore) *Opts {
	o.VariableStore = store
	return o
}

// WithLegacyFields set legacy fields
func (o *Opts) WithLegacyFields(fields map[Field]Field) *Opts {
	o.LegacyFields = fields
	return o
}

// WithMacroStore set the macro store
func (o *Opts) WithMacroStore(store *MacroStore) *Opts {
	o.MacroStore = store
	return o
}

// AddMacro add a macro
func (o *Opts) AddMacro(macro *Macro) *Opts {
	if o.MacroStore == nil {
		o.MacroStore = &MacroStore{}
	}
	o.MacroStore.Add(macro)
	return o
}

// AddVariable add a variable
func (o *Opts) AddVariable(name string, variable SECLVariable) *Opts {
	if o.VariableStore == nil {
		o.VariableStore = &VariableStore{}
	}
	o.VariableStore.Add(name, variable)
	return o
}

// WithTelemetry sets the telemetry
func (o *Opts) WithTelemetry(telemetry *Telemetry) *Opts {
	o.Telemetry = telemetry
	return o
}

// passes returns the compilation passes run over the trees of the rules and of
// the macros, the fields being the ones of the model.
func (o *Opts) passes(model Model) []pass.Pass {
	return []pass.Pass{o.resolveIdents(), pass.ResolveFields(o.LegacyFields), pass.ResolveMatches(), resolveGlobs(model)}
}

// resolveGlobs returns the pass turning the patterns compared with the glob
// fields of the model into globs, a glob field being a field with an operator
// override with GlobPatterns. A model that isn't known has no glob fields. A
// glob is checked with the comparison options of its field, the separators of
// a Windows path being normalized.
func resolveGlobs(model Model) pass.Pass {
	opOverrides := func(field Field) []*OpOverrides {
		if model == nil {
			return nil
		}
		// a field the model doesn't know has no overrides, its compilation
		// reports it
		evaluator, err := model.GetEvaluator(field, "", 0)
		if err != nil {
			return nil
		}
		switch evaluator := evaluator.(type) {
		case *StringEvaluator:
			return evaluator.OpOverrides
		case *StringArrayEvaluator:
			return evaluator.OpOverrides
		default:
			return nil
		}
	}
	isGlob := func(field Field) bool {
		return globPatterns(opOverrides(field))
	}
	return pass.ResolveGlobs(isGlob, func(field Field, glob *ast.Literal) error {
		opts := overridesCmpOpts(opOverrides(field))
		pattern := ast.StringVal(glob.Value)
		if _, err := NewGlob(pattern, opts.CaseInsensitive, opts.PathSeparatorNormalize); err != nil {
			return NewError(glob.Pos, "invalid glob `%s`: %s", pattern, err)
		}
		return nil
	})
}

// resolveIdents returns the pass replacing the references to the macros and to
// the constants by their trees.
func (o *Opts) resolveIdents() pass.Pass {
	return pass.ResolveIdents(func(name string) (ast.Node, bool) {
		if macro := o.MacroStore.Get(name); macro != nil {
			return macro.ast.Root, true
		}
		value, ok := o.Constants[name]
		return value, ok
	})
}
