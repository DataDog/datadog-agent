// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

//go:build linux

package receiver

import (
	"context"
	"fmt"

	"go.opentelemetry.io/collector/component"
	"go.opentelemetry.io/collector/consumer/xconsumer"
	"go.opentelemetry.io/collector/receiver"
	"go.opentelemetry.io/collector/receiver/xreceiver"
	ebpfcollector "go.opentelemetry.io/ebpf-profiler/collector"
)

// NewFactory creates a factory for the receiver.
func NewFactory(profilerName string) receiver.Factory {
	return xreceiver.NewFactory(
		component.MustNewType("profiling"),
		func() component.Config { return defaultConfig(profilerName) },
		xreceiver.WithProfiles(createProfilesReceiver, component.StabilityLevelAlpha))
}

func createProfilesReceiver(
	ctx context.Context,
	rs receiver.Settings,
	baseCfg component.Config,
	nextConsumer xconsumer.Profiles) (xreceiver.Profiles, error) {
	logger := rs.Logger
	config, ok := baseCfg.(Config)
	if !ok {
		return nil, fmt.Errorf("invalid config type. Expected %T, got %T", Config{}, baseCfg)
	}

	logger.Info(fmt.Sprintf("Go symbolization disabled: %v, Go labels disabled: %v",
		config.EbpfCollectorConfig.Interpreters.Go.IsSymbolizationDisabled(),
		config.EbpfCollectorConfig.Interpreters.Go.IsLabelsDisabled()))

	if !config.SymbolUploader.Enabled {
		return ebpfcollector.BuildProfilesReceiver()(ctx, rs, config.EbpfCollectorConfig, nextConsumer)
	}

	executableReporter, err := newExecutableReporter(&config.SymbolUploader)
	if err != nil {
		return nil, err
	}
	profiles, err := ebpfcollector.BuildProfilesReceiver(
		ebpfcollector.WithExecutableReporter(executableReporter),
		ebpfcollector.WithOnShutdown(executableReporter.Stop))(ctx, rs, config.EbpfCollectorConfig, nextConsumer)
	if err != nil {
		return nil, err
	}
	return &profilesReceiver{Profiles: profiles, executableReporter: executableReporter}, nil
}

// profilesReceiver starts the symbol uploader in Start instead of at creation.
// The collector can create a receiver and never start it.
type profilesReceiver struct {
	xreceiver.Profiles
	executableReporter *executableReporter
}

// Start starts the symbol uploader before the profiler, so that no executable report is dropped.
// The wrapped receiver stops the uploader in Shutdown through its OnShutdown hook.
func (r *profilesReceiver) Start(ctx context.Context, host component.Host) error {
	r.executableReporter.Start()
	return r.Profiles.Start(ctx, host)
}
