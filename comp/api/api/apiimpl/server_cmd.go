// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package apiimpl

import (
	"fmt"
	"net/http"
	"time"

	"github.com/DataDog/datadog-agent/comp/api/api/apiimpl/internal/agent"
	"github.com/DataDog/datadog-agent/comp/api/api/apiimpl/listener"
	"github.com/DataDog/datadog-agent/comp/api/api/apiimpl/observability"
	"github.com/DataDog/datadog-agent/comp/api/grpcserver/helpers"
)

const cmdServerName string = "CMD API Server"
const cmdServerShortName string = "CMD"
const cmdSocketServerName string = "CMD API Server (unix socket)"

func (server *apiServer) startCMDServer(
	cmdAddr string,
	tmf observability.TelemetryMiddlewareFactory,
) (err error) {
	// get the transport we're going to use under HTTP
	cmdListener, err := listener.GetListener(cmdAddr)
	if err != nil {
		// we use the listener to handle commands for the Agent, there's
		// no way we can recover from this error
		return fmt.Errorf("unable to listen to address %s: %v", cmdAddr, err)
	}
	server.cmdAddr = cmdListener.Addr()

	// gRPC server
	grpcServer := server.grpcComponent.BuildServer()

	// Setup multiplexer
	// create the REST HTTP router
	agentMux := http.NewServeMux()

	cmdMux := http.NewServeMux()
	cmdMux.Handle(
		"/agent/",
		server.ipc.HTTPMiddleware(observability.MountWithPrefix("/agent",
			agent.SetupHandlers(
				agentMux,
				server.endpointProviders,
			))))

	// Add some observability in the API server
	cmdMuxHandler := tmf.Middleware(cmdServerShortName)(cmdMux)
	cmdMuxHandler = observability.LogResponseHandler(cmdServerName)(cmdMuxHandler)

	tlsConfig := server.ipc.GetTLSServerConfig()

	srv := &http.Server{
		Addr:      cmdAddr,
		Handler:   cmdMuxHandler,
		TLSConfig: tlsConfig,
	}

	if grpcServer != nil {
		srv = helpers.NewMuxedGRPCServer(cmdAddr, tlsConfig, grpcServer, cmdMuxHandler, time.Duration(server.cfg.GetInt64("server_timeout"))*time.Second)
	}

	server.cmdServer = srv
	startServer(cmdListener, srv, cmdServerName)

	// Optionally serve the same handler (gRPC, HTTP, TLS and token auth) on a unix socket,
	// for clients in another pod that share the socket directory (e.g. system-probe).
	if socketPath, enabled := listener.GetCMDSocketPath(); enabled {
		socketListener, err := listener.GetUnixListener(socketPath)
		if err != nil {
			stopServer(srv, cmdServerName)
			server.cmdServer = nil
			return fmt.Errorf("unable to listen to CMD socket %s: %v", socketPath, err)
		}
		server.cmdSocketAddr = socketListener.Addr()
		startServer(socketListener, srv, cmdSocketServerName)
	}

	return nil
}
