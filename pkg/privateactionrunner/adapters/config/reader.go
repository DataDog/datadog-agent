// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package config

import (
	"net/url"
	"strings"
	"time"

	"github.com/gobwas/glob"

	"github.com/DataDog/datadog-agent/pkg/config/model"
	par "github.com/DataDog/datadog-agent/pkg/privateactionrunner"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/libs/httpdomain"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/util"
)

type readerConfig struct {
	reader model.Reader
}

var _ Config = (*readerConfig)(nil)

// New provides typed access to reader. The reader must be non-nil.
func New(reader model.Reader) Config {
	return &readerConfig{reader: reader}
}

// RunnerID derives the runner ID from the configured URN.
func (s *readerConfig) RunnerID() (string, error) {
	parts, err := util.ParseRunnerURN(s.reader.GetString(par.URN))
	if err != nil {
		return "", err
	}
	return parts.RunnerID, nil
}

// Site resolves the PAR site override and Agent fallback.
func (s *readerConfig) Site() string {
	return par.Site(s.reader)
}

// APIBaseURL resolves and validates the configured endpoint.
func (s *readerConfig) APIBaseURL() (string, error) {
	return par.APIBaseURL(s.reader, s.Site())
}

// ActionsAllowlist resolves the action policy, including defaults and
// inherited actions. Callers may modify the result without changing the policy.
func (s *readerConfig) ActionsAllowlist() ActionsAllowlist {
	return MakeActionsAllowlist(s.reader)
}

// TaskTimeout returns the default action execution budget.
func (s *readerConfig) TaskTimeout() time.Duration {
	return time.Duration(s.reader.GetInt32(par.TaskTimeoutSeconds)) * time.Second
}

// MaxTaskTimeout returns the execution ceiling. Non-positive values disable executor timeouts.
func (s *readerConfig) MaxTaskTimeout() time.Duration {
	return time.Duration(s.reader.GetInt32(par.MaxTaskTimeoutSeconds)) * time.Second
}

// OPMSExtraHeaders returns the additional OPMS request headers.
func (s *readerConfig) OPMSExtraHeaders() map[string]string {
	return s.reader.GetStringMapString(par.OPMSExtraHeaders)
}

// HTTPAllowlist returns the legacy HTTP hostname patterns.
func (s *readerConfig) HTTPAllowlist() []string {
	return s.reader.GetStringSlice(par.HTTPAllowlist)
}

// DomainAllowlist returns validated domain patterns; nil is unset and empty denies all domains.
func (s *readerConfig) DomainAllowlist() []string {
	return domainAllowlist(s.reader)
}

// AllowIMDSEndpoint reports whether HTTP actions may reach instance metadata.
func (s *readerConfig) AllowIMDSEndpoint() bool {
	return s.reader.GetBool(par.HTTPAllowIMDSEndpoint)
}

// KubernetesAllowedCustomResources returns permitted group/version/resource names.
// Nil selects CRD compatibility mode; an empty list denies all resources.
func (s *readerConfig) KubernetesAllowedCustomResources() []string {
	if !s.reader.IsConfigured(par.KubernetesAllowedCustomResources) {
		return nil
	}
	resources := s.reader.GetStringSlice(par.KubernetesAllowedCustomResources)
	if resources == nil {
		return []string{}
	}
	return resources
}

// ManagedScriptsMaxCacheBytes returns the managed-script artifact cache budget in
// bytes. Zero or negative configured values return 0, which disables eviction.
// Validate rejects values that overflow, so they also return 0 here.
func (s *readerConfig) ManagedScriptsMaxCacheBytes() int64 {
	maxCacheBytes, err := managedScriptsMaxCacheBytes(s.reader)
	if err != nil {
		return 0
	}
	return maxCacheBytes
}

// RShellAllowedPaths returns operator restrictions on paths available to shell actions.
func (s *readerConfig) RShellAllowedPaths() []string {
	return s.reader.GetStringSlice(par.RestrictedShellAllowedPaths)
}

// RShellAllowedCommands returns operator restrictions on shell commands.
func (s *readerConfig) RShellAllowedCommands() []string {
	return s.reader.GetStringSlice(par.RestrictedShellAllowedCommands)
}

// RShellAllowedSystemServices returns operator restrictions on system services.
// Nil leaves backend grants unchanged; an empty map denies all services.
func (s *readerConfig) RShellAllowedSystemServices() map[string][]string {
	if !s.reader.IsConfigured(par.RestrictedShellAllowedSystemServices) {
		return nil
	}
	services := s.reader.GetStringMapStringSlice(par.RestrictedShellAllowedSystemServices)
	if services == nil {
		return map[string][]string{}
	}
	return services
}

// RShellDisableDetailedTelemetry reports whether detailed shell telemetry is disabled.
func (s *readerConfig) RShellDisableDetailedTelemetry() bool {
	return s.reader.GetBool(par.RestrictedShellDisableDetailedTelemetry)
}

// RShellPrivilegedEnabled reports whether the privileged helper may be used.
func (s *readerConfig) RShellPrivilegedEnabled() bool {
	return s.reader.GetBool(par.RestrictedShellPrivilegedEnabled)
}

// RShellPrivilegedSocket returns the address of the privileged helper.
func (s *readerConfig) RShellPrivilegedSocket() string {
	return s.reader.GetString(par.RestrictedShellPrivilegedSocket)
}

// RShellPrivilegedElevatableCommands preserves nil when no local narrowing is configured.
func (s *readerConfig) RShellPrivilegedElevatableCommands() []string {
	if !s.reader.IsConfigured(par.RestrictedShellPrivilegedElevatableCommands) {
		return nil
	}
	commands := s.reader.GetStringSlice(par.RestrictedShellPrivilegedElevatableCommands)
	if commands == nil {
		return []string{}
	}
	return commands
}

// RShellAllowedCommandsConfigured distinguishes explicit restrictions from schema defaults.
func (s *readerConfig) RShellAllowedCommandsConfigured() bool {
	return s.reader.IsConfigured(par.RestrictedShellAllowedCommands)
}

// RShellAllowedPathsConfigured distinguishes explicit restrictions from schema defaults.
func (s *readerConfig) RShellAllowedPathsConfigured() bool {
	return s.reader.IsConfigured(par.RestrictedShellAllowedPaths)
}

// HTTPTimeout converts the configured seconds to a duration, or returns the default.
func (s *readerConfig) HTTPTimeout() time.Duration {
	if seconds := s.reader.GetInt32(par.HTTPTimeoutSeconds); seconds != 0 {
		return time.Duration(seconds) * time.Second
	}
	return defaultHTTPClientTimeout
}

// TaskConcurrency returns the configured maximum number of concurrent tasks.
func (s *readerConfig) TaskConcurrency() int32 {
	return s.reader.GetInt32(par.TaskConcurrency)
}

func (s *readerConfig) IsActionAllowed(bundleId, actionName string) bool {
	return s.ActionsAllowlist().IsActionAllowed(bundleId, actionName)
}

func (s *readerConfig) IsURLInAllowlist(urlStr string) bool {
	allowlist := s.HTTPAllowlist()
	if allowlist == nil {
		return true
	}

	// Parse the URL
	parsedURL, err := url.Parse(urlStr)
	if err != nil {
		return false
	}
	hostname := parsedURL.Hostname()

	// Convert hostname to lowercase for case-insensitive comparison
	hostname = strings.ToLower(hostname)

	// Check for exact matches
	for _, pattern := range allowlist {
		if strings.ToLower(pattern) == hostname {
			return true
		}
	}
	// Check for glob pattern matches
	for _, pattern := range allowlist {
		globPattern := strings.ToLower(pattern)
		matcher, err := glob.Compile(globPattern)
		if err == nil && matcher.Match(hostname) {
			return true
		}
	}

	return false
}

// IsDomainAllowed reports whether hostname equals an entry of DomainAllowlist or
// is a subdomain of a *.domain entry, comparing the ASCII form net/http dials.
// A nil DomainAllowlist allows every domain.
func (s *readerConfig) IsDomainAllowed(hostname string) bool {
	allowlist := s.DomainAllowlist()
	if allowlist == nil {
		return true
	}
	return httpdomain.AllowsHost(allowlist, hostname)
}
