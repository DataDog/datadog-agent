// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

// Package traceimpl implements the remoteagent component interface
package traceimpl

import (
	"context"
	"net"
	"time"

	"github.com/DataDog/datadog-agent/comp/core/config"
	flaretypes "github.com/DataDog/datadog-agent/comp/core/flare/types"
	ipc "github.com/DataDog/datadog-agent/comp/core/ipc/def"
	log "github.com/DataDog/datadog-agent/comp/core/log/def"
	remoteagent "github.com/DataDog/datadog-agent/comp/core/remoteagent/def"
	"github.com/DataDog/datadog-agent/comp/core/remoteagent/flare"
	"github.com/DataDog/datadog-agent/comp/core/remoteagent/helper"
	coretelemetry "github.com/DataDog/datadog-agent/comp/core/telemetry/def"
	compdef "github.com/DataDog/datadog-agent/comp/def"
	pbcore "github.com/DataDog/datadog-agent/pkg/proto/pbgo/core"
	"github.com/DataDog/datadog-agent/pkg/util/flavor"
)

// Requires defines the dependencies for the remoteagent component
type Requires struct {
	Lifecycle compdef.Lifecycle
	Log       log.Component
	IPC       ipc.Component
	Config    config.Component
	Telemetry coretelemetry.Component

	// Flare providers of this agent's fx graph, run by the core agent's flares
	// through the remote-agent registry.
	FlareProviders []*flaretypes.FlareFiller `group:"flare"`
}

// Provides defines the output of the remoteagent component
type Provides struct {
	Comp remoteagent.Component
}

// NewComponent creates a new remoteagent component
func NewComponent(reqs Requires) (Provides, error) {
	// Check if the remoteAgentRegistry is enabled
	if !reqs.Config.GetBool("remote_agent.registry.enabled") {
		return Provides{}, nil
	}

	// Get the registry address
	registryAddress := net.JoinHostPort(reqs.Config.GetString("cmd_host"), reqs.Config.GetString("cmd_port"))

	remoteAgentServer, err := helper.NewUnimplementedRemoteAgentServer(reqs.IPC, reqs.Log, reqs.Config, reqs.Lifecycle, registryAddress, flavor.GetFlavor(), flavor.GetHumanReadableFlavor())
	if err != nil {
		return Provides{}, err
	}

	remoteagentImpl := &remoteagentImpl{
		log:               reqs.Log,
		ipc:               reqs.IPC,
		cfg:               reqs.Config,
		flareProviders:    reqs.FlareProviders,
		providerTimeout:   reqs.Config.GetDuration("flare_provider_timeout"),
		remoteAgentServer: remoteAgentServer,
	}

	// Expose the telemetry provider so the core agent can scrape this process's metrics
	// (notably the api_server__request_duration_seconds auth tag, to track mTLS vs token
	// adoption among this agent's IPC clients).
	pbcore.RegisterTelemetryProviderServer(remoteAgentServer.GetGRPCServer(),
		helper.NewTelemetryProviderServer(reqs.Telemetry, coretelemetry.StaticMetricFilter(helper.APIServerRequestDurationMetric)))

	pbcore.RegisterFlareProviderServer(remoteAgentServer.GetGRPCServer(), remoteagentImpl)

	remoteAgentServer.Start()

	provides := Provides{
		Comp: remoteagentImpl,
	}
	return provides, nil
}

type remoteagentImpl struct {
	log log.Component
	ipc ipc.Component
	cfg config.Component

	flareProviders  []*flaretypes.FlareFiller
	providerTimeout time.Duration

	remoteAgentServer *helper.UnimplementedRemoteAgentServer
	pbcore.UnimplementedFlareProviderServer
}

// GetFlareFiles runs this agent's flare providers and returns the files they
// produced.
func (r *remoteagentImpl) GetFlareFiles(ctx context.Context, _ *pbcore.GetFlareFilesRequest) (*pbcore.GetFlareFilesResponse, error) {
	files, err := flare.Collect(ctx, r.log, r.flareProviders, r.providerTimeout)
	if err != nil {
		return nil, err
	}

	return &pbcore.GetFlareFilesResponse{
		Files: files,
	}, nil
}
