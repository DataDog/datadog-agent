// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package run

import (
	"net"
	"strconv"

	configsync "github.com/DataDog/datadog-agent/comp/core/configsync/def"
	"github.com/DataDog/datadog-agent/pkg/config/model"
	configutils "github.com/DataDog/datadog-agent/pkg/config/utils"
)

// configSyncParams returns the configsync parameters of system-probe. A failed sync at startup
// is not fatal: system-probe may start before the core agent (e.g. in its own pod) and then
// keeps its local configuration until the periodic sync reaches the core agent.
func configSyncParams() configsync.Params {
	params := configsync.NewParams(configSyncTimeout, true, configSyncOnInitTimeout)
	params.OnInitSyncNonFatal = true
	return params
}

// statsdAddr returns the DogStatsD address for system-probe's own metrics. In split mode
// (cmd_socket_path set: system-probe runs in its own pod, so localhost is not DogStatsD) it is
// the DogStatsD unix socket when dogstatsd_socket is explicitly configured. Otherwise it is the
// bind host and dogstatsd_port, as before, whatever dogstatsd_socket says.
func statsdAddr(cfg model.Reader) string {
	if cfg.GetString("cmd_socket_path") != "" && cfg.IsConfigured("dogstatsd_socket") {
		if socket := cfg.GetString("dogstatsd_socket"); socket != "" {
			return "unix://" + socket
		}
	}
	return net.JoinHostPort(configutils.GetBindHost(cfg), strconv.Itoa(cfg.GetInt("dogstatsd_port")))
}
