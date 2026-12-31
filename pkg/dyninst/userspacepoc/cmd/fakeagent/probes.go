// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux && bpf

package main

import (
	"context"
	"log"
	"net"
	"net/url"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"

	"github.com/DataDog/datadog-agent/pkg/dyninst/dyninsttest"
	"github.com/DataDog/datadog-agent/pkg/dyninst/userspacepoc/agentprobes"
	"github.com/DataDog/datadog-agent/pkg/dyninst/userspacepoc/handoff"
	pbgo "github.com/DataDog/datadog-agent/pkg/proto/pbgo/core"
)

// agentSecure serves the mock's Remote Config subscription over gRPC, as the
// agent's IPC server does.
type agentSecure struct {
	pbgo.UnimplementedAgentSecureServer
	rc *dyninsttest.MockAgentRCServer
}

func (a *agentSecure) CreateConfigSubscription(
	stream pbgo.AgentSecure_CreateConfigSubscriptionServer) error {
	return a.rc.CreateConfigSubscription(stream)
}

// serveProbes runs the agent's half of the probes in the background: it
// takes runtimes on socket, follows the tracers' Remote Config through the
// mock's subscription, and uploads to the intake at addr.
func serveProbes(rc *dyninsttest.MockAgentRCServer, socket, addr string) error {
	l, err := handoff.Listen(socket)
	if err != nil {
		return err
	}
	bc := bufconn.Listen(1 << 20)
	s := grpc.NewServer(grpc.Creds(insecure.NewCredentials()))
	pbgo.RegisterAgentSecureServer(s, &agentSecure{rc: rc})
	go func() { _ = s.Serve(bc) }()
	conn, err := grpc.NewClient("passthrough://bufnet",
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) {
			return bc.Dial()
		}))
	if err != nil {
		return err
	}
	cfg := agentprobes.Config{AgentURL: &url.URL{Scheme: "http", Host: addr}}
	go func() {
		err := agentprobes.Serve(context.Background(), l,
			pbgo.NewAgentSecureClient(conn), cfg)
		log.Printf("probes: %v", err)
	}()
	return nil
}
