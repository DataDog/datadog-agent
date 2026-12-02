// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package run

import (
	"testing"

	"github.com/stretchr/testify/assert"

	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
)

func TestConfigSyncParamsNonFatal(t *testing.T) {
	params := configSyncParams()
	assert.True(t, params.OnInitSync)
	assert.True(t, params.OnInitSyncNonFatal)
	assert.Equal(t, configSyncOnInitTimeout, params.OnInitSyncTimeout)
	assert.Equal(t, configSyncTimeout, params.Timeout)
}

func TestStatsdAddr(t *testing.T) {
	cfg := configmock.New(t)
	// On Linux dogstatsd_socket has a non-empty platform default: it must not switch to UDS.
	assert.Equal(t, "localhost:8125", statsdAddr(cfg), "default unchanged: bind host and dogstatsd_port")

	cfg.SetInTest("dogstatsd_socket", "/var/run/datadog/dsd.socket")
	assert.Equal(t, "unix:///var/run/datadog/dsd.socket", statsdAddr(cfg))
}
