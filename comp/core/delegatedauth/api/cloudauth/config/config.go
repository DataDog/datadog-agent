// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

// Package config provides the config for specific delegated auth exchanges
package config

// ProviderAWS is the specifier for the AWS provider type
const ProviderAWS = "aws"

// AWSProviderConfig contains AWS-specific configuration for delegated auth.
// Implements common.ProviderConfig interface.
type AWSProviderConfig struct {
	// Region specifies the AWS region. If empty, auto-detects from EC2 metadata.
	Region string
}

// ProviderName returns the provider name for AWS.
func (c *AWSProviderConfig) ProviderName() string {
	return ProviderAWS
}

// ProviderOIDC is the specifier for the custom OIDC provider type
const ProviderOIDC = "oidc"

// OIDCOrgPlaceholder in delegated_auth.oidc.token_file stands for the lowercase org UUID of each instance.
const OIDCOrgPlaceholder = "{org_uuid}"

// OIDCProviderConfig contains custom OIDC configuration for delegated auth.
// Implements common.ProviderConfig interface.
type OIDCProviderConfig struct {
	// TokenFile is the absolute path to a Datadog-scoped workload JWT, re-read on every exchange.
	TokenFile string
}

// ProviderName returns the provider name for custom OIDC.
func (c *OIDCProviderConfig) ProviderName() string {
	return ProviderOIDC
}
