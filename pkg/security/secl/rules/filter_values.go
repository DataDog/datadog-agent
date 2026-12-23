// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package rules holds rules related files
package rules

import (
	"encoding/json"

	"github.com/DataDog/datadog-agent/pkg/security/secl/compiler/eval"
)

// FilterMode defines a filter mode
type FilterMode int

const (
	// DefaultMode enabled approver and discarder
	DefaultMode FilterMode = iota
	// ApproverOnlyMode not used to generate a discarder
	ApproverOnlyMode
)

// FilterValues is a list of FilterValue
type FilterValues []FilterValue

// FilterValue is an approver of a field: the value of the comparison it
// approves, or of its test if it can be intersected, and the test the kernel
// approves events on.
type FilterValue struct {
	Field eval.Field  `json:"field"`
	Value interface{} `json:"value"`
	Mode  FilterMode  `json:"mode"`

	Approver Approver `json:"-"`
}

// MarshalJSON returns the JSON encoding of the filter value, with the test and
// the weight of its approver. Approvers are as selective as the lowest weight
// of them, the higher the more selective, and the fewer for the same weight.
func (fv FilterValue) MarshalJSON() ([]byte, error) {
	type filterValue FilterValue
	value := struct {
		filterValue
		Test   *ApproverTest `json:"test,omitempty"`
		Weight *int          `json:"weight,omitempty"`
	}{filterValue: filterValue(fv)}
	value.Test, value.Weight = fv.describe()
	return json.Marshal(value)
}

// describe returns the test and the weight of the approver, if any. They are
// left out if they panic, a reporting error never fails the rule set.
func (fv FilterValue) describe() (test *ApproverTest, weight *int) {
	if fv.Approver == nil {
		return nil, nil
	}
	defer func() {
		if r := recover(); r != nil {
			test, weight = nil, nil
		}
	}()
	t, w := fv.Approver.Report(), fv.Approver.Weight()
	return &t, &w
}

// Merge merges to FilterValues ensuring there is no duplicate value
func (fv FilterValues) Merge(n ...FilterValue) FilterValues {
LOOP:
	for _, v1 := range n {
		for _, v2 := range fv {
			if v1.Field == v2.Field && v1.Value == v2.Value && v1.Approver == v2.Approver {
				continue LOOP
			}
		}
		fv = append(fv, v1)
	}

	return fv
}

// Weight returns the weight of the approver of the value
func (fv FilterValue) Weight() int {
	return fv.Approver.Weight()
}

// RangeFilterValue defines a range value
type RangeFilterValue struct {
	Min int
	Max int
}
