// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

// Package securityprofile holds profile related files
package securityprofile

import (
	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
)

// EventFilteringResult is used to compute metrics for the event filtering feature
type EventFilteringResult uint8

const (
	// NA not applicable for profile NoProfile and ProfileAtMaxSize state
	NA EventFilteringResult = iota
)

func (efr EventFilteringResult) toTag() string {
	return ""
}

var (
	allEventFilteringResults = []EventFilteringResult{NA}
)

type eventFilteringEntry struct {
	eventType model.EventType
	state     model.EventFilteringProfileState
	result    EventFilteringResult
}
