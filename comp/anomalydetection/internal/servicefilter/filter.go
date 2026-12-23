// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

// Package servicefilter provides fast zero-allocation service and untagged ingest filtering.
package servicefilter

import (
	"fmt"
	"slices"
	"strings"

	"github.com/DataDog/datadog-agent/comp/anomalydetection/internal/logging"
	pkgconfigmodel "github.com/DataDog/datadog-agent/pkg/config/model"
	"github.com/DataDog/datadog-agent/pkg/tagset"
)

const (
	serviceTagPrefix = "service:"

	// DefaultServicePolicyConfigKey selects whether services are allowed or blocked by default.
	DefaultServicePolicyConfigKey = "anomaly_detection.ingest.default_service_policy"
	// AllowedServicesConfigKey lists services permitted when default_service_policy is "block".
	AllowedServicesConfigKey = "anomaly_detection.ingest.allowed_services"
	// BlockedServicesConfigKey lists services rejected when default_service_policy is "allow".
	BlockedServicesConfigKey = "anomaly_detection.ingest.blocked_services"
	// UntaggedPolicyConfigKey controls how telemetry without a service tag is handled.
	UntaggedPolicyConfigKey = "anomaly_detection.ingest.untagged_policy"
)

// Policy defines the default ingest decision for tagged services.
type Policy uint8

const (
	// PolicyAllow allows all services except those in the blocked set.
	PolicyAllow Policy = iota
	// PolicyBlock blocks all services except those in the allowed set.
	PolicyBlock
)

// UntaggedPolicy defines how telemetry without a non-empty service tag is handled.
type UntaggedPolicy uint8

const (
	// UntaggedInherit follows the configured default service policy.
	UntaggedInherit UntaggedPolicy = iota
	// UntaggedAllow always allows untagged telemetry.
	UntaggedAllow
	// UntaggedBlock always blocks untagged telemetry.
	UntaggedBlock
)

// Config holds parsed static service filter settings from agent configuration.
type Config struct {
	DefaultPolicy  Policy
	UntaggedPolicy UntaggedPolicy
	StaticServices []string
}

// Filter matches service names and service tags against a policy and service set.
type Filter struct {
	defaultPolicy Policy
	allowUntagged bool
	serviceSet    map[string]struct{}
}

// ParsePolicy parses raw into a Policy, treating "" as PolicyAllow.
func ParsePolicy(raw string) (Policy, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "allow":
		return PolicyAllow, nil
	case "block":
		return PolicyBlock, nil
	default:
		return PolicyAllow, fmt.Errorf("invalid default_service_policy %q (expected \"allow\" or \"block\")", raw)
	}
}

// ParseUntaggedPolicy parses raw into an UntaggedPolicy, treating "" as UntaggedInherit.
func ParseUntaggedPolicy(raw string) (UntaggedPolicy, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "inherit":
		return UntaggedInherit, nil
	case "allow":
		return UntaggedAllow, nil
	case "block":
		return UntaggedBlock, nil
	default:
		return UntaggedInherit, fmt.Errorf("invalid untagged_policy %q (expected \"inherit\", \"allow\", or \"block\")", raw)
	}
}

// NewFilter builds an immutable Filter for policy, untagged, and services.
func NewFilter(policy Policy, untagged UntaggedPolicy, services []string) *Filter {
	allowUntagged := resolveAllowUntagged(policy, untagged)

	var serviceSet map[string]struct{}
	if len(services) > 0 {
		serviceSet = make(map[string]struct{}, len(services))
		for _, raw := range services {
			trimmed := strings.TrimSpace(raw)
			if trimmed != "" {
				serviceSet[trimmed] = struct{}{}
			}
		}
	}

	if policy == PolicyAllow && len(serviceSet) == 0 && allowUntagged {
		return nil
	}
	if len(serviceSet) == 0 {
		serviceSet = nil
	}

	return &Filter{
		defaultPolicy: policy,
		allowUntagged: allowUntagged,
		serviceSet:    serviceSet,
	}
}

// LoadConfig reads anomaly_detection.ingest.* settings, warning and falling back to defaults on invalid values.
func LoadConfig(cfg pkgconfigmodel.Reader) Config {
	if cfg == nil {
		return Config{}
	}

	rawPolicy := cfg.GetString(DefaultServicePolicyConfigKey)
	policy, err := ParsePolicy(rawPolicy)
	if err != nil {
		logging.Warnf("invalid %s=%q, falling back to %q: %v", DefaultServicePolicyConfigKey, rawPolicy, "allow", err)
		policy = PolicyAllow
	}

	rawUntagged := cfg.GetString(UntaggedPolicyConfigKey)
	untagged, err := ParseUntaggedPolicy(rawUntagged)
	if err != nil {
		logging.Warnf("invalid %s=%q, falling back to %q: %v", UntaggedPolicyConfigKey, rawUntagged, "inherit", err)
		untagged = UntaggedInherit
	}

	allowed := cfg.GetStringSlice(AllowedServicesConfigKey)
	blocked := cfg.GetStringSlice(BlockedServicesConfigKey)

	if policy == PolicyAllow {
		if len(allowed) > 0 {
			logging.Warnf("%s is ignored when %s=%q", AllowedServicesConfigKey, DefaultServicePolicyConfigKey, "allow")
		}
		return Config{
			DefaultPolicy:  PolicyAllow,
			UntaggedPolicy: untagged,
			StaticServices: normalizeServices(blocked),
		}
	}

	if len(blocked) > 0 {
		logging.Warnf("%s is ignored when %s=%q", BlockedServicesConfigKey, DefaultServicePolicyConfigKey, "block")
	}
	return Config{
		DefaultPolicy:  PolicyBlock,
		UntaggedPolicy: untagged,
		StaticServices: normalizeServices(allowed),
	}
}

// BuildFilter builds an immutable Filter from static config and dynamic services.
func (c Config) BuildFilter(dynamicServices []string) *Filter {
	if len(dynamicServices) == 0 {
		return NewFilter(c.DefaultPolicy, c.UntaggedPolicy, c.StaticServices)
	}
	combined := make([]string, 0, len(c.StaticServices)+len(dynamicServices))
	combined = append(combined, c.StaticServices...)
	combined = append(combined, dynamicServices...)
	return NewFilter(c.DefaultPolicy, c.UntaggedPolicy, combined)
}

// LoadFromConfig reads anomaly_detection.ingest.* settings, warning and falling back to defaults on invalid values.
func LoadFromConfig(cfg pkgconfigmodel.Reader) *Filter {
	return LoadConfig(cfg).BuildFilter(nil)
}

// ExtractServicesFromTags returns sorted, deduplicated non-empty service names from service:<name> tags.
func ExtractServicesFromTags(tags []string) []string {
	var services []string
	for _, tag := range tags {
		if len(tag) <= len(serviceTagPrefix) || tag[0] != 's' || tag[:len(serviceTagPrefix)] != serviceTagPrefix {
			continue
		}
		svc := strings.TrimSpace(tag[len(serviceTagPrefix):])
		if svc != "" {
			services = append(services, svc)
		}
	}
	return normalizeServices(services)
}

func normalizeServices(raw []string) []string {
	if len(raw) == 0 {
		return nil
	}
	normalized := make([]string, 0, len(raw))
	for _, svc := range raw {
		trimmed := strings.TrimSpace(svc)
		if trimmed != "" {
			normalized = append(normalized, trimmed)
		}
	}
	if len(normalized) == 0 {
		return nil
	}
	slices.Sort(normalized)
	return slices.Compact(normalized)
}

func resolveAllowUntagged(policy Policy, untagged UntaggedPolicy) bool {
	switch untagged {
	case UntaggedAllow:
		return true
	case UntaggedBlock:
		return false
	default:
		return policy == PolicyAllow
	}
}

// AllowsAll returns true when every tagged and untagged service is permitted.
func (filter *Filter) AllowsAll() bool {
	return filter == nil || (filter.defaultPolicy == PolicyAllow && len(filter.serviceSet) == 0 && filter.allowUntagged)
}

// BlocksAll returns true when every tagged and untagged service is rejected.
func (filter *Filter) BlocksAll() bool {
	return filter != nil && filter.defaultPolicy == PolicyBlock && len(filter.serviceSet) == 0 && !filter.allowUntagged
}

// Policy returns the filter's effective default service policy.
func (filter *Filter) Policy() Policy {
	if filter == nil {
		return PolicyAllow
	}
	return filter.defaultPolicy
}

// AllowsUntagged returns true when telemetry without a service tag is permitted.
func (filter *Filter) AllowsUntagged() bool {
	if filter == nil {
		return true
	}
	return filter.allowUntagged
}

// AllowsService returns true when service is permitted by the filter.
func (filter *Filter) AllowsService(service string) bool {
	if filter == nil {
		return true
	}
	if service == "" {
		return filter.allowUntagged
	}
	_, matched := filter.serviceSet[service]
	return filter.decide(true, matched)
}

// AllowsTags returns true when tags are permitted by the filter.
func (filter *Filter) AllowsTags(tags []string) bool {
	if filter == nil {
		return true
	}
	hasService, matched := filter.scanTags(tags)
	return filter.decide(hasService, matched)
}

// AllowsCompositeTags returns true when composite tags are permitted by the filter.
func (filter *Filter) AllowsCompositeTags(tags tagset.CompositeTags) bool {
	if filter == nil {
		return true
	}
	tags1, tags2 := tags.UnsafeGet()
	hasService1, matched1 := filter.scanTags(tags1)
	if matched1 {
		return filter.decide(true, true)
	}
	hasService2, matched2 := filter.scanTags(tags2)
	return filter.decide(hasService1 || hasService2, matched2)
}

func (filter *Filter) scanTags(tags []string) (bool, bool) {
	hasService := false
	for _, tag := range tags {
		if len(tag) <= len(serviceTagPrefix) || tag[0] != 's' || tag[:len(serviceTagPrefix)] != serviceTagPrefix {
			continue
		}
		hasService = true
		if _, ok := filter.serviceSet[tag[len(serviceTagPrefix):]]; ok {
			return true, true
		}
	}
	return hasService, false
}

func (filter *Filter) decide(hasService, matched bool) bool {
	if !hasService {
		return filter.allowUntagged
	}
	if filter.defaultPolicy == PolicyAllow {
		return !matched
	}
	return matched
}
