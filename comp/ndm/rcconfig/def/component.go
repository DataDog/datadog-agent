// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

// Package rcconfig reports which network devices NDM Remote Configuration schedules.
package rcconfig

// team: network-device-monitoring-core

// Component reports which devices NDM Remote Configuration schedules.
type Component interface {
	// IsManaged reports whether Remote Configuration schedules a check polling
	// ip in namespace, other than a check whose config digest is ownDigest.
	// namespace is the normalized namespace the snmp check uses, and ownDigest
	// the autodiscovery digest (integration.Config.IntDigest) of the caller's
	// config: autodiscovery schedules configs with the same digest only once.
	IsManaged(namespace, ip string, ownDigest uint64) bool
}
