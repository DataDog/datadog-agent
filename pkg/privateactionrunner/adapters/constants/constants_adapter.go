// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

package constants

const (
	// InternalUseDDURLForOPMSEnvVar is an internal-only env var for tests.
	// When set to "true", PAR sends OPMS requests to the configured dd_url.
	// NOT intended for customer use.
	InternalUseDDURLForOPMSEnvVar = "DD_INTERNAL_PAR_USE_DD_URL_FOR_OPMS"

	// InternalEnableTelemetryEnvVar is an internal-only env var for SMP tests.
	// When set to "true", PAR exposes the core telemetry endpoint.
	// NOT intended for customer use.
	InternalEnableTelemetryEnvVar = "DD_INTERNAL_PAR_ENABLE_TELEMETRY"

	// InternalDrainTimeoutSecondsEnvVar is an internal-only env var for tests.
	// It lowers how long in-flight actions may run once PAR stops. Shared with par-control.
	// NOT intended for customer use.
	InternalDrainTimeoutSecondsEnvVar = "DD_INTERNAL_PAR_DRAIN_TIMEOUT_SECONDS"

	JwtHeaderName           = "X-Datadog-OnPrem-JWT"
	ModeHeaderName          = "X-Datadog-OnPrem-Modes"
	VersionHeaderName       = "X-Datadog-OnPrem-Version"
	PlatformHeaderName      = "X-Datadog-OnPrem-Platform"
	ArchitectureHeaderName  = "X-Datadog-OnPrem-Architecture"
	FlavorHeaderName        = "X-Datadog-OnPrem-Flavor"
	ContainerizedHeaderName = "X-Datadog-OnPrem-Containerized"
)

// HTTP Connection Constants
var (
	BaseUrlTokenName         = "base_url"
	BodyGroupName            = "body"
	BodyContentTokenName     = "content"
	BodyContentTypeTokenName = "content_type"
	UrlParametersGroupName   = "url_parameters"
	HeadersGroupName         = "headers"
	TestingName              = "testing"
	TestingPathName          = "path"
	TestingVerbName          = "verb"
)
