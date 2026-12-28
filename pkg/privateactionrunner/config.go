// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

// Package privateactionrunner contains shared configuration and behavior for the
// private action runner.
package privateactionrunner

import (
	"github.com/DataDog/datadog-agent/pkg/config/model"
	configutils "github.com/DataDog/datadog-agent/pkg/config/utils"
	"github.com/DataDog/datadog-agent/pkg/rshell/privilegedhelper"
)

const (
	Enabled         = "private_action_runner.enabled"
	LogFile         = "private_action_runner.log_file"
	APIKey          = "private_action_runner.api_key"
	RunnerSite      = "private_action_runner.site"
	RunnerURL       = "private_action_runner.par_dd_url"
	RemoteConfigURL = "remote_configuration.rc_dd_url"

	// Identity / enrollment configuration
	SelfEnroll             = "private_action_runner.self_enroll"
	APIKeyOnlyEnrollment   = "private_action_runner.api_key_only_enrollment"
	IdentityFilePath       = "private_action_runner.identity_file_path"
	IdentityUseK8sSecret   = "private_action_runner.identity_use_k8s_secret"
	IdentitySecretName     = "private_action_runner.identity_secret_name"
	PrivateKey             = "private_action_runner.private_key"
	URN                    = "private_action_runner.urn"
	SkipConnectionCreation = "private_action_runner.skip_connection_creation"

	// General config
	TaskConcurrency               = "private_action_runner.task_concurrency"
	MaxTaskTimeoutSeconds         = "private_action_runner.max_task_timeout_seconds"
	TaskTimeoutSeconds            = "private_action_runner.task_timeout_seconds"
	IdleTimeoutSeconds            = "private_action_runner.idle_timeout_seconds"
	ActionsAllowlist              = "private_action_runner.actions_allowlist"
	DefaultActionsEnabled         = "private_action_runner.default_actions_enabled"
	KubernetesRemediationsEnabled = "private_action_runner.kubernetes_remediations_enabled"
	ExecutorSocketPath            = "private_action_runner.executor.socket_path"
	SplitEnabled                  = "private_action_runner.split_enabled"
	CredentialsValues             = "private_action_runner.credentials.values"

	// HTTP Action related
	HTTPTimeoutSeconds    = "private_action_runner.http_timeout_seconds"
	HTTPAllowlist         = "private_action_runner.http_allowlist"
	HTTPAllowIMDSEndpoint = "private_action_runner.http_allow_imds_endpoint"

	// Domains actions may reach; replaces HTTPAllowlist when set
	DomainAllowlist = "private_action_runner.domain_allowlist"

	// Kubernetes action related
	KubernetesAllowedCustomResources = "private_action_runner.kubernetes_allowed_custom_resources"

	// Managed scripts
	ManagedScriptsMaxCacheSizeMiB = "private_action_runner.managed_scripts.max_cache_size_mib"

	// Restricted Shell
	RestrictedShellAllowedPaths             = "private_action_runner.restricted_shell.allowed_paths"
	RestrictedShellAllowedCommands          = "private_action_runner.restricted_shell.allowed_commands"
	RestrictedShellAllowedSystemServices    = "private_action_runner.restricted_shell.allowed_system_services"
	RestrictedShellDisableDetailedTelemetry = "private_action_runner.restricted_shell.disable_detailed_telemetry"
	RestrictedShellPrivilegedEnabled        = "private_action_runner.restricted_shell.privileged.enabled"
	RestrictedShellPrivilegedSocket         = "private_action_runner.restricted_shell.privileged.socket"
	// Unset does not narrow elevation; an explicit empty list denies it.
	RestrictedShellPrivilegedElevatableCommands = "private_action_runner.restricted_shell.privileged.elevatable_commands"
	RShellCommandNamespacePrefix                = privilegedhelper.CommandNamespacePrefix
	RShellCommandAllowAllWildcard               = privilegedhelper.CommandAllowAllWildcard
	RShellPathAllowAll                          = privilegedhelper.PathAllowAll
	RShellPrivilegedSocketDefault               = "/run/datadog/rshell-privileged.sock"

	// Meant for internal usage
	OPMSExtraHeaders = "private_action_runner.opms_extra_headers"
)

// CredentialConfig defines a named credential and its usage configuration.
type CredentialConfig struct {
	Value string `mapstructure:"value"`
	// Nil allows every action; a configured empty list denies every action.
	AllowedActions []string `mapstructure:"allowed_actions"`
	// Nil leaves destinations unrestricted; an empty list denies every destination.
	// When set, only HTTP actions may use the credential.
	AllowedHTTPDomains []string `mapstructure:"allowed_http_domains"`
}

// EnrollmentAPIKey returns the PAR API key, falling back to the Agent API key.
func EnrollmentAPIKey(cfg model.Reader) string {
	if key := configutils.SanitizeAPIKey(cfg.GetString(APIKey)); key != "" {
		return key
	}
	return configutils.SanitizeAPIKey(cfg.GetString("api_key"))
}
