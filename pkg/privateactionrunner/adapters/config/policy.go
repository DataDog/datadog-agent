// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

package config

import (
	"strings"

	"k8s.io/apimachinery/pkg/util/sets"
)

// ActionsAllowlist maps bundle IDs to allowed action names, including wildcards.
type ActionsAllowlist map[string]sets.Set[string]

// IsActionAllowed matches exact actions and integration/sub-bundle wildcards.
func (a ActionsAllowlist) IsActionAllowed(bundleId, actionName string) bool {
	if a[bundleId].Has(actionName) {
		return true
	}

	// Wildcards may cover an integration and its sub-bundles, but must never
	// enable the entire com.datadoghq namespace.
	if !strings.HasPrefix(bundleId, "com.datadoghq.") {
		return false
	}
	parts := strings.Split(bundleId, ".")
	for _, part := range parts {
		if part == "" || strings.Contains(part, "*") {
			return false
		}
	}
	for len(parts) >= 3 {
		if a[strings.Join(parts, ".")].Has("*") {
			return true
		}
		parts = parts[:len(parts)-1]
	}
	return false
}
