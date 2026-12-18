// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

// Package main implements a standalone Remote Config x509 client, for e2e
// testing of Magic Tunnel RPCs (rc-secrets PrepareSecretDelivery, debug ping)
// without building the full agent binary.
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"go.uber.org/fx"

	"github.com/DataDog/datadog-agent/comp/core"
	"github.com/DataDog/datadog-agent/comp/core/config"
	log "github.com/DataDog/datadog-agent/comp/core/log/def"
	rcx509client "github.com/DataDog/datadog-agent/comp/remote-config/rcx509client/def"
	rcx509clientfx "github.com/DataDog/datadog-agent/comp/remote-config/rcx509client/fx"
	rcservice "github.com/DataDog/datadog-agent/comp/remote-config/rcservice/def"
	pbgo "github.com/DataDog/datadog-agent/pkg/proto/pbgo/core"
	"github.com/DataDog/datadog-agent/pkg/util/fxutil"
	"github.com/DataDog/datadog-agent/pkg/util/option"
)

// stubRCService satisfies rcservice.Component for the runner; every method
// except GetOrgStatus panics via the nil embedded interface, and the client
// never calls those. GetOrgStatus reports an enabled, authorized org so the
// client's supervisor connects without the RC polling service.
type stubRCService struct{ rcservice.Component }

func (stubRCService) GetOrgStatus() *pbgo.OrgStatusResponse {
	return &pbgo.OrgStatusResponse{Enabled: true, Authorized: true}
}

func main() {
	confPath := "agent.yaml"
	if len(os.Args) == 3 && os.Args[1] == "-c" {
		confPath = os.Args[2]
	} else if len(os.Args) != 1 {
		fmt.Fprintf(os.Stderr, "usage: %s [-c <config file>]\n", os.Args[0])
		os.Exit(1)
	}

	err := fxutil.OneShot(run,
		fx.Supply(core.BundleParams{
			ConfigParams: config.NewAgentParams(confPath),
			LogParams:    log.ForOneShot("rcx509-client", "info", true),
		}),
		// The client component requires a non-empty RC service option but only
		// reads GetOrgStatus; the runner does not run the RC polling service.
		fx.Supply(option.New[rcservice.Component](stubRCService{})),
		core.Bundle(core.WithSecrets()),
		rcx509clientfx.Module(),
	)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}

func run(logger log.Component, client rcx509client.Component) error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// The client connects asynchronously; wait until it leaves the initialized
	// state instead of racing the first connection attempt.
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); {
		switch client.State() {
		case rcx509client.StateRunning:
			logger.Info("remote config x509 client is running, waiting for SIGINT/SIGTERM")
			<-ctx.Done()
			logger.Info("shutting down remote config x509 client")
			return nil
		case rcx509client.StateDisabled:
			return errors.New("remote config x509 client is disabled: set remote_configuration.enabled and remote_configuration.x509.enabled to true")
		case rcx509client.StateFailed:
			return fmt.Errorf("remote config x509 client failed to start, see logs above")
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(250 * time.Millisecond):
		}
	}
	return fmt.Errorf("timed out waiting for the x509 client to connect (state=%s)", client.State())
}
