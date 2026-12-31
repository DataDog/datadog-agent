// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build otlp && test

package run

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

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
	require.NotNil(t, fwd)
	_, standIn := fwd.(unavailableForwarder)
	assert.False(t, standIn)
}

// A forwarder that cannot be built fails CNM submissions with the reason, instead of startup
// with an error that only fits connected mode.
func TestNewConnectionsForwarderFailureFailsSubmissions(t *testing.T) {
	cfg := coreconfig.NewMockWithOverrides(t, map[string]interface{}{
		"api_key":                       "0123456789abcdef0123456789abcdef",
		"process_config.process_dd_url": "http://[::1",
	})

	fwd := newConnectionsForwarder(compdef.NewTestLifecycle(t), cfg, logmock.New(t), secretsmock.New(t))
	require.NotNil(t, fwd)
	_, err := fwd.SubmitConnectionChecks(nil, nil)
	assert.ErrorContains(t, err, "connections forwarder unavailable")
}
