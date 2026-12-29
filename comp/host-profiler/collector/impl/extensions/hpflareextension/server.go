// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2024-present Datadog, Inc.

// Package hpflareextension defines the server for opentelemetry flare extensions.
package hpflareextension

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"

	ipc "github.com/DataDog/datadog-agent/comp/core/ipc/def"
)

type server struct {
	srv      *http.Server
	listener net.Listener
}

// newServer does not bind the endpoint. The collector can create an extension and never start it.
func newServer(endpoint string, handler http.Handler, ipcComp ipc.Component) *server {
	r := http.NewServeMux()
	r.Handle("/", handler)

	s := &http.Server{
		Addr:    endpoint,
		Handler: ipcComp.HTTPMiddleware(r),
	}

	// mTLS: clients must present the IPC certificate
	s.TLSConfig = ipcComp.GetTLSServerConfig()
	s.TLSConfig.ClientAuth = tls.RequireAndVerifyClientCert

	return &server{srv: s}
}

// listen binds the endpoint. Call it before serve.
func (s *server) listen() error {
	listener, err := net.Listen("tcp", s.srv.Addr)
	if err != nil {
		return err
	}
	s.listener = tls.NewListener(listener, s.srv.TLSConfig)
	return nil
}

// serve blocks until shutdown. It closes the listener when it returns.
func (s *server) serve() error {
	return s.srv.Serve(s.listener)
}

func (s *server) shutdown(ctx context.Context) error {
	err := s.srv.Shutdown(ctx)
	// Shutdown closes only the listeners that Serve tracks. Serve can start after Shutdown, so close the listener here too.
	if s.listener != nil {
		if cerr := s.listener.Close(); cerr != nil && !errors.Is(cerr, net.ErrClosed) {
			err = errors.Join(err, cerr)
		}
	}
	return err
}
