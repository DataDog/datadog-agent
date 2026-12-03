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
	const cmdSocket = "/var/run/datadog-system-probe/ipc/cmd.socket"
	cfg := configmock.New(t)
	// On Linux dogstatsd_socket has a non-empty platform default: it must not switch to UDS.
	assert.Equal(t, "localhost:8125", statsdAddr(cfg), "default unchanged: bind host and dogstatsd_port")

	// Split mode without an explicit dogstatsd_socket: the platform default is not used.
	cfg.SetInTest("cmd_socket_path", cmdSocket)
	assert.Equal(t, "localhost:8125", statsdAddr(cfg))

	// dogstatsd_socket set outside split mode (e.g. a host install with UDS): unchanged, UDP.
	cfg.SetInTest("cmd_socket_path", "")
	cfg.SetInTest("dogstatsd_socket", "/var/run/datadog/dsd.socket")
	assert.Equal(t, "localhost:8125", statsdAddr(cfg))

	// Split mode with an explicit dogstatsd_socket: the DogStatsD socket.
	cfg.SetInTest("cmd_socket_path", cmdSocket)
	assert.Equal(t, "unix:///var/run/datadog/dsd.socket", statsdAddr(cfg))
}
