// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

/*
Package api implements the agent IPC api. Using HTTP
calls, it's possible to communicate with the agent,
sending commands and receiving infos.
*/
package api

import (
	"crypto/tls"
	stdLog "log"
	"net"
	"net/http"
	"time"

	"github.com/DataDog/datadog-agent/cmd/security-agent/api/agent"
	"github.com/DataDog/datadog-agent/comp/api/api/apiimpl/observability"
	ipc "github.com/DataDog/datadog-agent/comp/core/ipc/def"
	secrets "github.com/DataDog/datadog-agent/comp/core/secrets/def"
	settings "github.com/DataDog/datadog-agent/comp/core/settings/def"
	"github.com/DataDog/datadog-agent/comp/core/status"
	telemetry "github.com/DataDog/datadog-agent/comp/core/telemetry/def"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	pkgconfigsetup "github.com/DataDog/datadog-agent/pkg/config/setup"
	"github.com/DataDog/datadog-agent/pkg/util/log"
	pkglogsetup "github.com/DataDog/datadog-agent/pkg/util/log/setup"
)

// Server implements security agent API server
type Server struct {
	listener            net.Listener
	agent               *agent.Agent
	tlsConfig           *tls.Config
	authMiddleware      func(http.Handler) http.Handler
	telemetryMiddleware func(http.Handler) http.Handler
}

// NewServer creates a new Server instance
func NewServer(statusComponent status.Component, settings settings.Component, wmeta workloadmeta.Component, ipc ipc.Component, secrets secrets.Component, telemetryComp telemetry.Component) (*Server, error) {
	listener, err := newListener()
	if err != nil {
		return nil, err
	}

	// Instrument the API server with the same request telemetry as the core agent,
	// tagging requests with the authentication mode (mTLS vs token) used by clients.
	var telemetryMiddleware func(http.Handler) http.Handler
	if authTagGetter, err := observability.AuthTagGetter(ipc.GetTLSServerConfig()); err != nil {
		log.Warnf("Unable to build the API telemetry auth tag getter: %v", err)
	} else {
		telemetryMiddleware = observability.NewTelemetryMiddlewareFactory(telemetryComp, authTagGetter).Middleware("security_api")
	}

	// mTLS: clients must present the IPC certificate, unless temporarily disabled
	tlsConfig := ipc.GetTLSServerConfig()
	if !pkgconfigsetup.Datadog().GetBool("temporary_disable_ipc_mtls_security_agent") {
		tlsConfig.ClientAuth = tls.RequireAndVerifyClientCert
	}

	return &Server{
		listener:            listener,
		agent:               agent.NewAgent(statusComponent, settings, wmeta, secrets, ipc),
		tlsConfig:           tlsConfig,
		authMiddleware:      ipc.HTTPMiddleware,
		telemetryMiddleware: telemetryMiddleware,
	}, nil
}

// Start creates the router and starts the HTTP server
func (s *Server) Start() error {
	// create the root HTTP router
	mux := http.NewServeMux()

	// IPC REST API server
	agentMux := http.NewServeMux()
	s.agent.SetupHandlers(agentMux)
	// MountWithPrefix (instead of http.StripPrefix) prepends the "/agent" prefix to
	// the route templates captured by the handlers, so the telemetry path tag reports
	// the full route (e.g. /agent/status).
	mux.Handle("/agent/", observability.MountWithPrefix("/agent", agentMux))

	// Validate token for every request
	r := s.authMiddleware(mux)
	// Instrument requests with the telemetry middleware (mTLS vs token auth tag)
	if s.telemetryMiddleware != nil {
		r = s.telemetryMiddleware(r)
	}

	// Use a stack depth of 4 on top of the default one to get a relevant filename in the stdlib
	logWriter, _ := pkglogsetup.NewLogWriter(4, log.ErrorLvl)

	srv := &http.Server{
		Handler:      r,
		ErrorLog:     stdLog.New(logWriter, "Error from the agent http API server: ", 0), // log errors to seelog,
		TLSConfig:    s.tlsConfig,
		WriteTimeout: pkgconfigsetup.Datadog().GetDuration("server_timeout") * time.Second,
	}
	tlsListener := tls.NewListener(s.listener, s.tlsConfig)

	go srv.Serve(tlsListener) //nolint:errcheck
	return nil
}

// Stop closes the connection and the server
// stops listening to new commands.
func (s *Server) Stop() {
	if s.listener != nil {
		s.listener.Close()
	}
}

// Address returns the server address.
func (s *Server) Address() *net.TCPAddr {
	return s.listener.Addr().(*net.TCPAddr)
}
