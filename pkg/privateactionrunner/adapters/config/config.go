// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

package config

import "time"

// Config exposes typed access to Private Action Runner configuration.
// Implementations read from the Agent configuration store; values are not copied
// into a second configuration object.
type Config interface {
	// RunnerID derives the runner ID from the configured URN.
	RunnerID() (string, error)
	Site() string
	APIBaseURL() (string, error)
	ActionsAllowlist() ActionsAllowlist
	IsActionAllowed(bundleID, actionName string) bool

	// TaskTimeout returns the default action execution budget.
	TaskTimeout() time.Duration
	// MaxTaskTimeout returns the execution ceiling; non-positive values disable executor timeouts.
	MaxTaskTimeout() time.Duration
	TaskConcurrency() int32

	OPMSExtraHeaders() map[string]string
	HTTPTimeout() time.Duration
	HTTPAllowlist() []string

	// DomainAllowlist returns nil when unset; an empty list denies all destinations.
	DomainAllowlist() []string
	IsURLInAllowlist(url string) bool
	IsDomainAllowed(hostname string) bool
	AllowIMDSEndpoint() bool

	// KubernetesAllowedCustomResources returns nil for CRD compatibility mode.
	// An empty list denies all resources.
	KubernetesAllowedCustomResources() []string

	// ManagedScriptsMaxCacheBytes returns the managed-script artifact cache budget.
	// Zero disables eviction.
	ManagedScriptsMaxCacheBytes() int64
	RShellAllowedPaths() []string
	RShellAllowedCommands() []string

	// RShellAllowedSystemServices returns nil to preserve backend grants.
	// An empty map denies all services.
	RShellAllowedSystemServices() map[string][]string
	RShellDisableDetailedTelemetry() bool
	RShellPrivilegedEnabled() bool
	RShellPrivilegedSocket() string

	// RShellPrivilegedElevatableCommands returns nil when no local narrowing applies.
	// An empty list denies all elevation.
	RShellPrivilegedElevatableCommands() []string
	RShellAllowedCommandsConfigured() bool
	RShellAllowedPathsConfigured() bool
}
