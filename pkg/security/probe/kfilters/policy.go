// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package kfilters holds kfilters related files
package kfilters

import (
	"encoding/json"
	"errors"
)

// PolicyMode represents the policy mode (accept or deny)
type PolicyMode uint8

// Policy modes
const (
	PolicyModeNoFilter PolicyMode = iota
	PolicyModeAccept
	PolicyModeDeny

	// need to be aligned with the kernel size
	BasenameFilterSize = 32 // including \0
)

func (m PolicyMode) String() string {
	switch m {
	case PolicyModeAccept:
		return "accept"
	case PolicyModeDeny:
		return "deny"
	case PolicyModeNoFilter:
		return "no filter"
	}
	return ""
}

// MarshalJSON returns the JSON encoding of the policy mode
func (m PolicyMode) MarshalJSON() ([]byte, error) {
	s := m.String()
	if s == "" {
		return nil, errors.New("invalid policy mode")
	}

	return json.Marshal(s)
}

// ModeReason is why an event type has its policy mode
type ModeReason string

// Mode reasons
const (
	// ModeReasonApprovers is the deny mode of an event type all the rules of which have approvers
	ModeReasonApprovers ModeReason = "approvers"
	// ModeReasonRulesWithoutApprovers is the accept mode of an event type some rules of which have no approvers
	ModeReasonRulesWithoutApprovers ModeReason = "rules_without_approvers"
	// ModeReasonNoApproverModel is the accept mode of an event type the kernel doesn't approve
	ModeReasonNoApproverModel ModeReason = "no_approver_model"
	// ModeReasonApproversDisabled is the accept mode of the event types when the approvers are disabled
	ModeReasonApproversDisabled ModeReason = "approvers_disabled"
	// ModeReasonKernelFiltersDisabled is the no filter mode of the event types when the kernel filters are disabled
	ModeReasonKernelFiltersDisabled ModeReason = "kernel_filters_disabled"
)
