// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

// Package servicefilter provides fast zero-allocation service allowlist matching.
package servicefilter

import (
	"strings"

	"github.com/DataDog/datadog-agent/pkg/tagset"
)

const serviceTagPrefix = "service:"

// Allowlist matches service names and service tags against a fixed set of allowed services.
type Allowlist struct {
	serviceSet map[string]struct{}
}

// NewAllowlist builds a compiled Allowlist from services, returning nil when empty.
func NewAllowlist(services []string) *Allowlist {
	if len(services) == 0 {
		return nil
	}

	serviceSet := make(map[string]struct{}, len(services))
	for _, raw := range services {
		trimmed := strings.TrimSpace(raw)
		if trimmed != "" {
			serviceSet[trimmed] = struct{}{}
		}
	}
	if len(serviceSet) == 0 {
		return nil
	}

	return &Allowlist{serviceSet: serviceSet}
}

// AllowsService returns true when service is permitted by the allowlist.
func (allowlist *Allowlist) AllowsService(service string) bool {
	if allowlist == nil {
		return true
	}
	if service == "" {
		return false
	}
	_, ok := allowlist.serviceSet[service]
	return ok
}

// AllowsTags returns true when any tag in tags matches an allowed service:<name>.
func (allowlist *Allowlist) AllowsTags(tags []string) bool {
	if allowlist == nil {
		return true
	}
	for _, tag := range tags {
		if len(tag) <= len(serviceTagPrefix) || tag[0] != 's' || tag[:len(serviceTagPrefix)] != serviceTagPrefix {
			continue
		}
		if allowlist.AllowsService(tag[len(serviceTagPrefix):]) {
			return true
		}
	}
	return false
}

// AllowsCompositeTags returns true when any tag in tags matches an allowed service:<name>.
func (allowlist *Allowlist) AllowsCompositeTags(tags tagset.CompositeTags) bool {
	if allowlist == nil {
		return true
	}
	tags1, tags2 := tags.UnsafeGet()
	return allowlist.AllowsTags(tags1) || allowlist.AllowsTags(tags2)
}
