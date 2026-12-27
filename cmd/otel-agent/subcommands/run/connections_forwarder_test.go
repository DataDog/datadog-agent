// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build otlp && test

package run

import (
	"testing"

	"github.com/stretchr/testify/assert"

	coreconfig "github.com/DataDog/datadog-agent/comp/core/config"
	logmock "github.com/DataDog/datadog-agent/comp/core/log/mock"
	secretsmock "github.com/DataDog/datadog-agent/comp/core/secrets/mock"
	compdef "github.com/DataDog/datadog-agent/comp/def"
)

// Standalone mode sets only the API key and site from the Datadog exporter config.
func TestNewConnectionsForwarderFromStandaloneConfig(t *testing.T) {
	cfg := coreconfig.NewMockWithOverrides(t, map[string]interface{}{
		"api_key": "0123456789abcdef0123456789abcdef",
		"site":    "datadoghq.eu",
	})

	fwd := newConnectionsForwarder(compdef.NewTestLifecycle(t), cfg, logmock.New(t), secretsmock.New(t))
	assert.NotNil(t, fwd)
}

// A forwarder that cannot be built leaves CNM disabled instead of failing startup.
func TestNewConnectionsForwarderFailureDisablesCNM(t *testing.T) {
	cfg := coreconfig.NewMockWithOverrides(t, map[string]interface{}{
		"api_key":                       "0123456789abcdef0123456789abcdef",
		"process_config.process_dd_url": "http://[::1",
	})

	fwd := newConnectionsForwarder(compdef.NewTestLifecycle(t), cfg, logmock.New(t), secretsmock.New(t))
	assert.Nil(t, fwd)
}
