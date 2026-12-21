// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

// Package config provides the config for specific delegated auth exchanges
package config

import "strings"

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

// OIDCProviderConfig contains custom OIDC configuration for delegated auth.
// Implements common.ProviderConfig interface.
type OIDCProviderConfig struct {
	// TokenFile is the absolute path to a Datadog-scoped workload JWT, re-read on every exchange.
	TokenFile string
	// TokenFiles maps an org UUID to its own token file; orgs not listed use TokenFile.
	TokenFiles map[string]string
}

// TokenFileFor returns the token file for orgUUID and whether it came from TokenFiles.
func (c *OIDCProviderConfig) TokenFileFor(orgUUID string) (string, bool) {
	if path, ok := c.TokenFiles[orgUUID]; ok {
		return path, true
	}
	// Org UUIDs are case-insensitive, and config loading may lowercase map keys.
	for org, path := range c.TokenFiles {
		if strings.EqualFold(org, orgUUID) {
			return path, true
		}
	}
	return c.TokenFile, false
}

// ProviderName returns the provider name for custom OIDC.
func (c *OIDCProviderConfig) ProviderName() string {
	return ProviderOIDC
}
