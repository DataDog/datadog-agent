// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package model

// PRMRequest represents a single privileged PRM query to be executed by system-probe.
type PRMRequest struct {
	DeviceUUID string `json:"device_uuid"`
	Port       int    `json:"port"`
	// Group is the PPCNT group for raw TLV queries. It is ignored when CounterIDs is set.
	Group int `json:"group"`
	// CounterIDs lists NVML PRM counter IDs (nvmlPRMCounterId_t) to read through the typed
	// nvmlDeviceReadPRMCounters_v1 API. When set, the request is a typed request and Group is unused.
	CounterIDs []int `json:"counter_ids,omitempty"`
}

// PRMResponse contains the result of a PRMRequest.
type PRMResponse struct {
	Request PRMRequest `json:"request"`
	// Counters holds the decoded values. Raw TLV requests key them by metric name; typed requests
	// key them by the decimal counter ID. Typed counters that failed individually are omitted.
	Counters map[string]uint64 `json:"counters,omitempty"`
	Error    string            `json:"error,omitempty"`
}
