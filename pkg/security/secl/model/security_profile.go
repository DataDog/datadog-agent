// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package model holds the security profile data model
package model

// EventFilteringProfileState is used to compute metrics for the event filtering feature
type EventFilteringProfileState uint8

const (
	// NoProfile is used to count the events for which we didn't have a profile
	NoProfile EventFilteringProfileState = iota
	// ProfileAtMaxSize is used to count the events that didn't make it into a profile because their matching profile
	// reached the max size threshold
	ProfileAtMaxSize
)

// AllEventFilteringProfileState is the list of all EventFilteringProfileState
var AllEventFilteringProfileState = []EventFilteringProfileState{NoProfile, ProfileAtMaxSize}

// String returns the string representation of the EventFilteringProfileState
func (efr EventFilteringProfileState) String() string {
	switch efr {
	case NoProfile:
		return "no_profile"
	case ProfileAtMaxSize:
		return "profile_at_max_size"
	}
	return ""
}

// ToTag returns the tag representation of the EventFilteringProfileState
func (efr EventFilteringProfileState) ToTag() string {
	return "profile_state:" + efr.String()
}
