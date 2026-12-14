// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build darwin

// Package main implements a standalone macOS Workload Protection collector proof
// of concept: it reads Endpoint Security events from /usr/bin/eslogger, evaluates
// them against SECL rules, and ships matches to the runtime-security intake.
//
// This deliberately does not go through system-probe or the security-agent. The
// point is to get a real macOS event in front of the backend without first
// porting pkg/security/probe and pkg/eventmonitor, both of which are
// linux || windows.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	secretnooptypes "github.com/DataDog/datadog-agent/comp/core/secrets/noop-impl/types"
	logscompression "github.com/DataDog/datadog-agent/comp/serializer/logscompression/impl"
	pkgconfigmodel "github.com/DataDog/datadog-agent/pkg/config/model"
	pkgconfigsetup "github.com/DataDog/datadog-agent/pkg/config/setup"
	"github.com/DataDog/datadog-agent/pkg/security/darwin"
	"github.com/DataDog/datadog-agent/pkg/security/module"
	"github.com/DataDog/datadog-agent/pkg/util/log"
	logsetup "github.com/DataDog/datadog-agent/pkg/util/log/setup"
	"github.com/DataDog/datadog-agent/pkg/util/startstop"
)

func main() {
	os.Exit(run())
}

func run() int {
	var (
		hostname    = flag.String("hostname", "", "hostname to report (required)")
		site        = flag.String("site", "", "Datadog site (required when sending events)")
		policiesDir = flag.String("policies", "pkg/security/darwin/policies", "policy directory")
		logLevel    = flag.String("log-level", "info", "log level")
		localOnly   = flag.Bool("local-only", false, "collect locally without a Datadog sender")
		pktapIfaces = flag.String("pktap-interfaces", "", "comma-separated macOS interfaces to observe in local mode")
		pktapFilter = flag.String("pktap-filter", "", "BPF expression limiting the TCP handshakes collected by pktap")
	)
	flag.Parse()

	events := eventSubscriptions(flag.Args(), *localOnly)

	// Without an explicit hostname the intake cannot attribute events, and there
	// is no core agent here to resolve one.
	if *hostname == "" {
		fmt.Fprintln(os.Stderr, "-hostname is required: without it the intake cannot attribute events")
		return 2
	}

	var pktap *darwin.PktapConfig
	if *pktapIfaces != "" || *pktapFilter != "" {
		if !*localOnly || *pktapIfaces == "" || *pktapFilter == "" {
			fmt.Fprintln(os.Stderr, "pktap requires -local-only, -pktap-interfaces, and -pktap-filter")
			return 2
		}
		needed := map[string]bool{"exec": true, "fork": true, "exit": true}
		for _, event := range events {
			delete(needed, event)
		}
		if len(needed) != 0 {
			fmt.Fprintln(os.Stderr, "pktap requires exec, fork, and exit events")
			return 2
		}
		pktap = &darwin.PktapConfig{Interfaces: *pktapIfaces, Filter: *pktapFilter}
	}

	apiKey := os.Getenv("DD_API_KEY")
	if !*localOnly && (*site == "" || apiKey == "") {
		fmt.Fprintln(os.Stderr, "-site and DD_API_KEY are required when sending events")
		return 2
	}

	cfg := pkgconfigsetup.Datadog()
	if !*localOnly {
		cfg.Set("api_key", apiKey, pkgconfigmodel.SourceAgentRuntime)
		cfg.Set("site", *site, pkgconfigmodel.SourceAgentRuntime)
	}
	pkgconfigsetup.SystemProbe().Set(
		"runtime_security_config.use_secruntime_track", true, pkgconfigmodel.SourceAgentRuntime)

	if err := logsetup.SetupLogger("CWS-MACOS-POC", *logLevel, "", "", false, true, false, cfg); err != nil {
		fmt.Fprintf(os.Stderr, "logger: %v\n", err)
		return 1
	}
	defer log.Flush()

	stopper := startstop.NewSerialStopper()
	defer stopper.Stop()

	var sender darwin.EventSender
	if !*localOnly {
		directSender, err := module.NewDirectEventMsgSender(
			stopper,
			logscompression.NewComponent(),
			*hostname,
			// A noop secrets component rather than nil: the reporter dereferences it.
			&secretnooptypes.SecretNoop{},
		)
		if err != nil {
			fmt.Fprintf(os.Stderr, "sender: %v\n", err)
			return 1
		}
		for _, status := range directSender.GetEndpointsStatus() {
			log.Info(status)
		}
		sender = directSender
	}

	collector, err := darwin.NewCollector(darwin.CollectorConfig{
		Events:      events,
		PoliciesDir: *policiesDir,
		Hostname:    *hostname,
		Sender:      sender,
		Pktap:       pktap,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "collector: %v\n", err)
		return 1
	}

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	if err := collector.Run(ctx); err != nil {
		log.Errorf("collector: %v", err)
		return 1
	}
	return 0
}

func eventSubscriptions(events []string, localOnly bool) []string {
	if len(events) != 0 {
		return events
	}
	events = []string{"exec", "fork", "exit"}
	if !localOnly {
		// The bundled file rules use open and create events.
		events = append(events, "open", "create")
	}
	return events
}
