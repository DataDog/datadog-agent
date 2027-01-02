// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2023-present Datadog, Inc.

// Package apiimpl implements the internal Agent API which exposes endpoints such as config, flare or status
package apiimpl

import (
	"context"
	"fmt"
	"net"
	"net/http"

	"go.uber.org/fx"

	"github.com/DataDog/datadog-agent/comp/api/api/apiimpl/observability"
	api "github.com/DataDog/datadog-agent/comp/api/api/def"
	grpc "github.com/DataDog/datadog-agent/comp/api/grpcserver/def"
	"github.com/DataDog/datadog-agent/comp/core/config"
	ipc "github.com/DataDog/datadog-agent/comp/core/ipc/def"
	telemetry "github.com/DataDog/datadog-agent/comp/core/telemetry/def"
	"github.com/DataDog/datadog-agent/pkg/util/fxutil"
)

// Module defines the fx options for this component.
func Module() fxutil.Module {
	return fxutil.Component(
		fx.Provide(newRequestRecorder, newAPIServer))
}

type apiServer struct {
	cfg               config.Component
	ipc               ipc.Component
	cmdAddr           net.Addr
	ipcAddr           net.Addr
	cmdServer         *http.Server
	ipcServer         *http.Server
	recorder          observability.TelemetryMiddlewareFactory
	endpointProviders []api.EndpointProvider
	grpcComponent     grpc.Component
}

type dependencies struct {
	fx.In

	Lc                fx.Lifecycle
	IPC               ipc.Component
	Cfg               config.Component
	Recorder          observability.TelemetryMiddlewareFactory
	EndpointProviders []api.EndpointProvider `group:"agent_endpoint"`
	GrpcComponent     grpc.Component
}

var _ api.Component = (*apiServer)(nil)

func newRequestRecorder(telemetry telemetry.Component, ipc ipc.Component) (observability.TelemetryMiddlewareFactory, error) {
	getter, err := observability.AuthTagGetter(ipc.GetTLSServerConfig())
	if err != nil {
		return nil, fmt.Errorf("unable to load the IPC certificate: %w", err)
	}
	return observability.NewTelemetryMiddlewareFactory(telemetry, getter), nil
}

func newAPIServer(deps dependencies) api.Component {

	server := apiServer{
		ipc:               deps.IPC,
		cfg:               deps.Cfg,
		recorder:          deps.Recorder,
		endpointProviders: fxutil.GetAndFilterGroup(deps.EndpointProviders),
		grpcComponent:     deps.GrpcComponent,
	}

	deps.Lc.Append(fx.Hook{
		OnStart: func(_ context.Context) error { return server.startServers() },
		OnStop: func(_ context.Context) error {
			server.stopServers()
			return nil
		},
	})

	return &server
}

// CMDServerAddress returns the CMD server address.
func (server *apiServer) CMDServerAddress() net.Addr {
	return server.cmdAddr
}

// IPCServerAddress returns the IPC server address.
func (server *apiServer) IPCServerAddress() net.Addr {
	return server.ipcAddr
}
