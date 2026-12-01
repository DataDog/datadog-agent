// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package dogtelextensionimpl

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"strconv"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"

	taggerserver "github.com/DataDog/datadog-agent/comp/core/tagger/server"
	pb "github.com/DataDog/datadog-agent/pkg/proto/pbgo/core"
	"github.com/DataDog/datadog-agent/pkg/util/hostport"
)

var taggerServerGracefulStopTimeout = 5 * time.Second

// taggerServerWrapper implements minimal pb.AgentSecureServer for tagger only
type taggerServerWrapper struct {
	pb.UnimplementedAgentSecureServer
	taggerSrv *taggerserver.Server
}

// TaggerStreamEntities implements pb.AgentSecureServer
func (w *taggerServerWrapper) TaggerStreamEntities(in *pb.StreamTagsRequest, out pb.AgentSecure_TaggerStreamEntitiesServer) error {
	return w.taggerSrv.TaggerStreamEntities(in, out)
}

// TaggerFetchEntity implements pb.AgentSecureServer
func (w *taggerServerWrapper) TaggerFetchEntity(ctx context.Context, in *pb.FetchEntityRequest) (*pb.FetchEntityResponse, error) {
	return w.taggerSrv.TaggerFetchEntity(ctx, in)
}

// startTaggerServer starts the minimal tagger gRPC server
func (e *dogtelExtension) startTaggerServer() error {
	// 1. Fail closed before binding anything if the IPC TLS configuration is
	// unusable: without a server certificate the server cannot serve TLS, and
	// without client-certificate enforcement it would have no authentication.
	tlsConf := e.ipc.GetTLSServerConfig()
	if tlsConf == nil || len(tlsConf.Certificates) == 0 {
		return errors.New("tagger server: the IPC TLS configuration is required")
	}
	tlsConf.ClientAuth = tls.RequireAndVerifyClientCert

	// 2. Create listener
	addr := hostport.Join(e.config.TaggerServerAddr, strconv.Itoa(e.config.TaggerServerPort))
	lis, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("failed to create listener on %s: %w", addr, err)
	}
	e.taggerListener = lis

	// Store the actual port (useful when auto-assigning with port 0)
	e.taggerServerPort = lis.Addr().(*net.TCPAddr).Port

	// 3. Create tagger server component (from comp/core/tagger/server)
	maxEventSize := e.config.TaggerMaxMessageSize / 2
	taggerSrv := taggerserver.NewServer(
		e.tagger,
		e.telemetry,
		maxEventSize,
		e.config.TaggerMaxConcurrentSync,
	)

	grpcOpts := []grpc.ServerOption{
		grpc.Creds(credentials.NewTLS(tlsConf)),
		grpc.MaxRecvMsgSize(e.config.TaggerMaxMessageSize),
		grpc.MaxSendMsgSize(e.config.TaggerMaxMessageSize),
	}

	// 4. Create gRPC server
	e.taggerServer = grpc.NewServer(grpcOpts...)

	// 5. Register tagger service
	pb.RegisterAgentSecureServer(e.taggerServer, &taggerServerWrapper{
		taggerSrv: taggerSrv,
	})

	// 6. Start serving in goroutine
	go func() {
		e.log.Infof("Starting tagger gRPC server on %s (port %d)", addr, e.taggerServerPort)
		if err := e.taggerServer.Serve(lis); err != nil {
			e.log.Errorf("Tagger server error: %v", err)
		}
	}()

	return nil
}

// stopTaggerServer stops the tagger gRPC server. It attempts a graceful stop
// (waiting for in-flight RPCs to finish) but falls back to a forced Stop() if
// any stream subscriber is still connected after taggerServerGracefulStopTimeout.
// This prevents TaggerStreamEntities long-lived streams from blocking process exit.
func (e *dogtelExtension) stopTaggerServer() {
	if e.taggerServer != nil {
		e.log.Info("Stopping tagger gRPC server")
		stopped := make(chan struct{})
		go func() {
			e.taggerServer.GracefulStop()
			close(stopped)
		}()
		select {
		case <-stopped:
			// clean shutdown
		case <-time.After(taggerServerGracefulStopTimeout):
			e.log.Warn("Tagger gRPC server did not stop gracefully within timeout; forcing stop")
			e.taggerServer.Stop()
			<-stopped // wait for GracefulStop goroutine to return
		}
		e.taggerServer = nil
	}
	if e.taggerListener != nil {
		e.taggerListener.Close()
		e.taggerListener = nil
	}
}
