// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux && bpf

package modules

import (
	"context"
	"errors"
	"fmt"

	ddgostatsd "github.com/DataDog/datadog-go/v5/statsd"
	"google.golang.org/grpc"

	coreconfig "github.com/DataDog/datadog-agent/comp/core/config"
	statsdimpl "github.com/DataDog/datadog-agent/comp/dogstatsd/statsd/impl"
	pkgconfighelper "github.com/DataDog/datadog-agent/pkg/config/helper"
	pkgconfigsetup "github.com/DataDog/datadog-agent/pkg/config/setup"
	configutils "github.com/DataDog/datadog-agent/pkg/config/utils"
	dimod "github.com/DataDog/datadog-agent/pkg/dyninst/module"
	"github.com/DataDog/datadog-agent/pkg/ebpf"
	"github.com/DataDog/datadog-agent/pkg/system-probe/api/module"
	sysconfigtypes "github.com/DataDog/datadog-agent/pkg/system-probe/config/types"
	ddgrpc "github.com/DataDog/datadog-agent/pkg/util/grpc"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

func init() { registerModule(DynamicInstrumentation) }

// DynamicInstrumentation is a system probe module which allows you to add instrumentation into
// running Go services without restarts.
var DynamicInstrumentation = &module.Factory{
	Name: sysconfigtypes.DynamicInstrumentationModule,
	Fn: func(agentConfiguration *sysconfigtypes.Config, deps module.FactoryDependencies) (_ module.Module, retErr error) {
		if err := dynamicInstrumentationIPCReady(deps); err != nil {
			return nil, err
		}
		if agentConfiguration != nil && agentConfiguration.DynamicInstrumentationAutoEnabled && !deps.CoreConfig.GetBool("remote_configuration.enabled") {
			return nil, errors.New("automatic DI requires core-Agent remote_configuration.enabled")
		}
		config, err := dimod.NewConfig(agentConfiguration)
		if err != nil {
			return nil, fmt.Errorf("invalid dynamic instrumentation module configuration: %w", err)
		}
		ipcAddress, err := pkgconfighelper.GetIPCAddress(pkgconfigsetup.Datadog())
		if err != nil {
			return nil, fmt.Errorf("failed to get ipc address: %w", err)
		}
		client, conn, err := ddgrpc.GetDDAgentSecureClientWithConn(
			context.Background(),
			ipcAddress,
			pkgconfighelper.GetIPCPort(pkgconfigsetup.Datadog()),
			deps.Ipc.GetTLSClientConfig().Clone(),
			grpc.WithPerRPCCredentials(ddgrpc.NewBearerTokenAuth(deps.Ipc.GetAuthToken())),
		)
		if err != nil {
			return nil, fmt.Errorf("failed to create gRPC client for RC subscription: %w", err)
		}

		defer func() {
			if retErr != nil {
				_ = conn.Close()
			}
		}()

		opts := []dimod.Option{
			dimod.WithStatsd(deps.Statsd),
			dimod.WithWorkloadMeta(deps.WMeta),
		}
		metricProbeStatsd, err := newMetricProbeStatsdClient(deps.CoreConfig)
		if err != nil {
			log.Warnf("metric probes will not report metrics: failed to create statsd client: %v", err)
		} else {
			opts = append(opts, dimod.WithMetricProbeStatsd(metricProbeStatsd))
		}
		m, err := dimod.NewModule(config, client, opts...)
		if err != nil {
			if metricProbeStatsd != nil {
				_ = metricProbeStatsd.Close()
			}
			if errors.Is(err, ebpf.ErrNotImplemented) {
				return nil, module.ErrNotEnabled
			}
			return nil, err
		}

		return &dynamicInstrumentationModule{Module: m, closeClient: conn.Close}, nil
	},
	NeedsEBPF: func() bool {
		return true
	},
}

// Standalone system-probe intentionally uses a no-op IPC component without
// credentials. Missing credentials or TLS configuration are module prerequisites,
// never a reason to attempt an unauthenticated connection or panic.
func dynamicInstrumentationIPCReady(deps module.FactoryDependencies) error {
	if deps.SysprobeConfig == nil || !deps.SysprobeConfig.GetBool("system_probe_config.core_agent_ipc.enabled") ||
		deps.Ipc == nil || deps.Ipc.GetTLSClientConfig() == nil || deps.Ipc.GetAuthToken() == "" {
		return errors.New("dynamic instrumentation requires authenticated core-Agent IPC")
	}
	return nil
}

type dynamicInstrumentationModule struct {
	module.Module
	closeClient func() error
}

func (m *dynamicInstrumentationModule) Close() {
	m.Module.Close()
	_ = m.closeClient()
}

// newMetricProbeStatsdClient reports metrics about other processes without
// inheriting system-probe's container, pod, or service identity.
func newMetricProbeStatsdClient(cfg coreconfig.Component) (ddgostatsd.ClientInterface, error) {
	provides, err := statsdimpl.NewComponent()
	if err != nil {
		return nil, err
	}
	return provides.Comp.CreateForHostPort(
		configutils.GetBindHost(cfg),
		cfg.GetInt("dogstatsd_port"),
		ddgostatsd.WithoutOriginDetection(),
		ddgostatsd.WithoutEntityID(),
		ddgostatsd.WithoutEnvTags(),
	)
}
