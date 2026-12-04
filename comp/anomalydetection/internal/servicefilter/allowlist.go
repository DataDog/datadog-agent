// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

// Package servicefilter provides fast zero-allocation service allowlist matching.
package servicefilter

import (
	"slices"
	"strings"

	"github.com/DataDog/datadog-agent/pkg/tagset"
)

const (
	serviceTagPrefix    = "service:"
	serviceMapThreshold = 8
)

// Allowlist matches service names and service tags against a fixed set of allowed services.
type Allowlist struct {
	services      []string
	serviceSet    map[string]struct{}
	serviceTags   []string
	serviceTagSet map[string]struct{}
}

// NewAllowlist builds a compiled Allowlist from services, returning nil when empty.
func NewAllowlist(services []string) *Allowlist {
	if len(services) == 0 {
		return nil
	}

	normalized := make([]string, 0, len(services))
	for _, raw := range services {
		trimmed := strings.TrimSpace(raw)
		if trimmed != "" {
			normalized = append(normalized, trimmed)
		}
	}
	if len(normalized) == 0 {
		return nil
	}

	slices.Sort(normalized)
	normalized = slices.Compact(normalized)

	serviceTags := make([]string, len(normalized))
	for idx, svc := range normalized {
		serviceTags[idx] = serviceTagPrefix + svc
	}

	allowlist := &Allowlist{
		services:    normalized,
		serviceTags: serviceTags,
	}
	if len(normalized) > serviceMapThreshold {
		allowlist.serviceSet = make(map[string]struct{}, len(normalized))
		allowlist.serviceTagSet = make(map[string]struct{}, len(serviceTags))
		for idx, svc := range normalized {
			allowlist.serviceSet[svc] = struct{}{}
			allowlist.serviceTagSet[serviceTags[idx]] = struct{}{}
		}
	}

	return allowlist
}

// AllowsService returns true when service is permitted by the allowlist.
func (allowlist *Allowlist) AllowsService(service string) bool {
	if allowlist == nil {
		return true
	}
	if service == "" {
		return false
	}
	if allowlist.serviceSet != nil {
		_, ok := allowlist.serviceSet[service]
		return ok
	}
	return slices.Contains(allowlist.services, service)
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
		if allowlist.serviceTagSet != nil {
			if _, ok := allowlist.serviceTagSet[tag]; ok {
				return true
			}
		} else if slices.Contains(allowlist.serviceTags, tag) {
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
