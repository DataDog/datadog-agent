// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package eval holds eval related files
package eval

// State defines the current state of the rule compilation
type State struct {
	model       Model
	field       Field
	fieldValues map[Field][]FieldValue
	macros      MacroEvaluatorGetter
	registers   []Register
	// readFields and readVariables are what the expression reads, the fields
	// referenced with %{field} and the ones read by its macros included
	readFields    map[Field]bool
	readVariables map[string]bool
}

// recordFieldRead records that the expression reads a field
func (s *State) recordFieldRead(field Field) {
	if s.readFields == nil {
		s.readFields = make(map[Field]bool)
	}
	s.readFields[field] = true
}

// recordVariableRead records that the expression reads a variable
func (s *State) recordVariableRead(name string) {
	if s.readVariables == nil {
		s.readVariables = make(map[string]bool)
	}
	s.readVariables[name] = true
}

// recordMacroReads records that the expression reads what a macro reads
func (s *State) recordMacroReads(macro *MacroEvaluator) {
	for _, field := range macro.readFields {
		s.recordFieldRead(field)
	}
	for _, name := range macro.readVariables {
		s.recordVariableRead(name)
	}
}

// ReadFields returns the fields the expression reads, the fields referenced
// with %{field} and the ones read by its macros included
func (s *State) ReadFields() []Field {
	return KeysOfMap(s.readFields)
}

// ReadVariables returns the variables the expression reads, the ones read by
// its macros included
func (s *State) ReadVariables() []string {
	return KeysOfMap(s.readVariables)
}

// UpdateFields updates the fields used in the rule
func (s *State) UpdateFields(field Field) {
	if _, ok := s.fieldValues[field]; !ok {
		s.fieldValues[field] = []FieldValue{}
	}
}

// UpdateFieldValues updates the field values
func (s *State) UpdateFieldValues(field Field, value FieldValue) error {
	values := s.fieldValues[field]
	for _, v := range values {
		// compare only comparable
		switch v.Value.(type) {
		case int, uint, int64, uint64, string, bool:
			if v == value {
				return nil
			}
		}
	}

	values = append(values, value)
	s.fieldValues[field] = values
	return s.model.ValidateField(field, value)
}

// NewState returns a new State
func NewState(model Model, field Field, macros MacroEvaluatorGetter) *State {
	return &State{
		field:       field,
		macros:      macros,
		model:       model,
		fieldValues: make(map[Field][]FieldValue),
	}
}

// MacroEvaluatorGetter is an interface to get a MacroEvaluator
type MacroEvaluatorGetter interface {
	GetMacroEvaluator(macroID string) (*MacroEvaluator, bool)
}
