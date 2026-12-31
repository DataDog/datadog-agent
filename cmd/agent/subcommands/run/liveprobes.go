// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && bpf

package run

import (
	"context"
	"net"
	"net/url"
	"os"
	"strconv"

	"go.uber.org/fx"

	"github.com/DataDog/datadog-agent/comp/core/config"
	ipc "github.com/DataDog/datadog-agent/comp/core/ipc/def"
	log "github.com/DataDog/datadog-agent/comp/core/log/def"
	pkgconfighelper "github.com/DataDog/datadog-agent/pkg/config/helper"
	"github.com/DataDog/datadog-agent/pkg/dyninst/userspacepoc/agentprobes"
	"github.com/DataDog/datadog-agent/pkg/dyninst/userspacepoc/handoff"
	ddgrpc "github.com/DataDog/datadog-agent/pkg/util/grpc"
)

// The live probes proof of concept (pkg/dyninst/userspacepoc): Go programs
// that import its tracerprobes hand their probe runtime to the Agent over a
// Unix socket, and the Agent installs the probes that Remote Config gives
// them, with no system-probe. It is off unless DD_LIVE_PROBES_ENABLED is
// true; DD_LIVE_PROBES_SOCKET overrides the socket.
const (
	liveProbesEnabledEnv = "DD_LIVE_PROBES_ENABLED"
	liveProbesSocketEnv  = "DD_LIVE_PROBES_SOCKET"
	// liveProbesDefaultSocket is tracerprobes.DefaultSocket.
	liveProbesDefaultSocket = "/var/run/datadog/live-probes.sock"
)

func liveProbesModules() fx.Option {
	return fx.Invoke(startLiveProbes)
}

func startLiveProbes(lc fx.Lifecycle, cfg config.Component, ipcComp ipc.Component,
	logger log.Component) error {
	if on, _ := strconv.ParseBool(os.Getenv(liveProbesEnabledEnv)); !on {
		return nil
	}
	socket := os.Getenv(liveProbesSocketEnv)
	if socket == "" {
		socket = liveProbesDefaultSocket
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	lc.Append(fx.Hook{
		OnStart: func(context.Context) error {
			// The subscription is the one system-probe uses: the Agent's
			// own gRPC server relays the Remote Config of the tracers it
			// serves.
			addr, err := pkgconfighelper.GetIPCAddress(cfg)
			if err != nil {
				return err
			}
			rc, err := ddgrpc.GetDDAgentSecureClient(ctx, addr,
				pkgconfighelper.GetIPCPort(cfg),
				ipcComp.GetTLSClientConfig().Clone())
			if err != nil {
				return err
			}
			l, err := handoff.Listen(socket)
			if err != nil {
				return err
			}
			// Snapshots, statuses and symbols go to the trace agent, as
			// the tracers' own uploads do.
			intake := &url.URL{Scheme: "http", Host: net.JoinHostPort(
				"127.0.0.1", strconv.Itoa(cfg.GetInt("apm_config.receiver_port")))}
			logger.Infof("live probes: taking probe runtimes on %s, uploading "+
				"to %s", socket, intake)
			go func() {
				defer close(done)
				err := agentprobes.Serve(ctx, l, rc,
					agentprobes.Config{AgentURL: intake})
				if ctx.Err() == nil {
					logger.Errorf("live probes: %v", err)
				}
			}()
			return nil
		},
		OnStop: func(stopCtx context.Context) error {
			cancel()
			select {
			case <-done:
			case <-stopCtx.Done():
			}
			return nil
		},
	})
	return nil
}
