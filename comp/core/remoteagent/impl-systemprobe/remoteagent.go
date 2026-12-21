// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

// Package systemprobeimpl implements the remoteagent component interface
package systemprobeimpl

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"time"

	flarebuilder "github.com/DataDog/datadog-agent/comp/core/flare/builder"
	flaretypes "github.com/DataDog/datadog-agent/comp/core/flare/types"

	"github.com/DataDog/datadog-agent/comp/core/config"
	ipc "github.com/DataDog/datadog-agent/comp/core/ipc/def"
	log "github.com/DataDog/datadog-agent/comp/core/log/def"
	remoteagent "github.com/DataDog/datadog-agent/comp/core/remoteagent/def"
	"github.com/DataDog/datadog-agent/comp/core/remoteagent/flare"
	"github.com/DataDog/datadog-agent/comp/core/remoteagent/helper"
	sysprobeconfig "github.com/DataDog/datadog-agent/comp/core/sysprobeconfig/def"
	telemetry "github.com/DataDog/datadog-agent/comp/core/telemetry/def"
	compdef "github.com/DataDog/datadog-agent/comp/def"
	"github.com/DataDog/datadog-agent/comp/logs-library/metrics"
	"github.com/DataDog/datadog-agent/pkg/compliance/statusregistry"
	pbcore "github.com/DataDog/datadog-agent/pkg/proto/pbgo/core"
	"github.com/DataDog/datadog-agent/pkg/proto/pbgo/healthprovider"
	"github.com/DataDog/datadog-agent/pkg/security/flareregistry"
	"github.com/DataDog/datadog-agent/pkg/system-probe/api/module"
	"github.com/DataDog/datadog-agent/pkg/util/flavor"
)

// Requires defines the dependencies for the remoteagent component
type Requires struct {
	Lifecycle      compdef.Lifecycle
	Log            log.Component
	IPC            ipc.Component
	Config         config.Component
	SysProbeConfig sysprobeconfig.Component
	Telemetry      telemetry.Component

	// Flare providers of this agent's fx graph, run by the core agent's flares
	// through the remote-agent registry.
	FlareProviders []*flaretypes.FlareFiller `group:"flare"`
}

// Provides defines the output of the remoteagent component
type Provides struct {
	Comp remoteagent.Component
}

// NewComponent creates a new remoteagent component
func NewComponent(reqs Requires) (Provides, error) {
	// Check if the remoteAgentRegistry is enabled
	if !reqs.Config.GetBool("remote_agent.registry.enabled") {
		return Provides{}, nil
	}

	// Get the registry address
	registryAddress := net.JoinHostPort(reqs.Config.GetString("cmd_host"), reqs.Config.GetString("cmd_port"))

	remoteAgentServer, err := helper.NewUnimplementedRemoteAgentServer(reqs.IPC, reqs.Log, reqs.Config, reqs.Lifecycle, registryAddress, flavor.GetFlavor(), flavor.GetHumanReadableFlavor())
	if err != nil {
		return Provides{}, err
	}

	// Set the agent identity for log metrics partitioning so that
	// logs.bytes_sent is tagged with emitter="system-probe".
	metrics.SetAgentIdentity("system-probe")

	remoteagentImpl := &remoteagentImpl{
		healthReports:     module.HealthReports,
		log:               reqs.Log,
		ipc:               reqs.IPC,
		cfg:               reqs.Config,
		sysProbeConfig:    reqs.SysProbeConfig,
		telemetry:         reqs.Telemetry,
		remoteAgentServer: remoteAgentServer,
	}
	remoteagentImpl.flareProviders = append(reqs.FlareProviders, flaretypes.NewFiller(remoteagentImpl.fillFlare))

	pbcore.RegisterTelemetryProviderServer(remoteAgentServer.GetGRPCServer(), remoteagentImpl)
	pbcore.RegisterStatusProviderServer(remoteAgentServer.GetGRPCServer(), remoteagentImpl)
	pbcore.RegisterFlareProviderServer(remoteAgentServer.GetGRPCServer(), remoteagentImpl)
	healthprovider.RegisterProviderServer(remoteAgentServer.GetGRPCServer(), remoteagentImpl)

	remoteAgentServer.Start()

	provides := Provides{
		Comp: remoteagentImpl,
	}
	return provides, nil
}

type remoteagentImpl struct {
	healthReports  func(time.Time) []module.HealthReport
	log            log.Component
	ipc            ipc.Component
	cfg            config.Component
	sysProbeConfig sysprobeconfig.Component
	telemetry      telemetry.Component

	flareProviders []*flaretypes.FlareFiller

	remoteAgentServer *helper.UnimplementedRemoteAgentServer
	pbcore.UnimplementedTelemetryProviderServer
	pbcore.UnimplementedStatusProviderServer
	pbcore.UnimplementedFlareProviderServer
	healthprovider.UnimplementedProviderServer
}

func (r *remoteagentImpl) GetHealthIssues(_ context.Context, _ *healthprovider.GetHealthIssuesRequest) (*healthprovider.GetHealthIssuesResponse, error) {
	reports := r.healthReports(time.Now())
	response := &healthprovider.GetHealthIssuesResponse{Reports: make([]*healthprovider.HealthIssueReport, 0, len(reports))}
	for _, report := range reports {
		response.Reports = append(response.Reports, &healthprovider.HealthIssueReport{
			IssueName: report.IssueName,
			Context:   report.Context,
			Tags:      report.Tags,
		})
	}
	return response, nil
}

func (r *remoteagentImpl) GetStatusDetails(_ context.Context, _ *pbcore.GetStatusDetailsRequest) (*pbcore.GetStatusDetailsResponse, error) {
	text, registered, err := statusregistry.GetTextOrError()
	if !registered {
		return &pbcore.GetStatusDetailsResponse{}, nil
	}
	if err != nil {
		return &pbcore.GetStatusDetailsResponse{}, nil
	}
	return &pbcore.GetStatusDetailsResponse{
		NamedSections: map[string]*pbcore.StatusSection{
			"Compliance": {
				Fields: map[string]string{
					"": text,
				},
			},
		},
	}, nil
}

// WaitSessionID blocks until the remote agent is registered and a session ID is available.
// This allows components that need the session ID (e.g. config stream consumer) to wait for RAR registration.
func (r *remoteagentImpl) WaitSessionID(ctx context.Context) (string, error) {
	return r.remoteAgentServer.WaitSessionID(ctx)
}

// GetFlareFiles runs this agent's flare providers and returns the files they
// produced.
func (r *remoteagentImpl) GetFlareFiles(ctx context.Context, _ *pbcore.GetFlareFilesRequest) (*pbcore.GetFlareFilesResponse, error) {
	files, err := flare.Collect(ctx, r.log, r.flareProviders, r.cfg.GetDuration("flare_provider_timeout"))
	if err != nil {
		return nil, err
	}

	return &pbcore.GetFlareFilesResponse{
		Files: files,
	}, nil
}

// fillFlare collects flare data that lives in system-probe and ships it back
// to the Core Agent via the remote-agent registry. Each section is gated on its
// feature flag so disabled features don't bloat the flare.
func (r *remoteagentImpl) fillFlare(_ context.Context, fb flarebuilder.FlareBuilder) error {
	if r.sysProbeConfig.GetBool("runtime_security_config.enabled") {
		if policies, registered, err := flareregistry.GetLoadedPolicies(true); err != nil {
			r.log.Warnf("failed to get loaded runtime-security policies for flare: %v", err)
		} else if registered {
			if err := fb.AddFile("runtime-security-policies.json", policies); err != nil {
				r.log.Warnf("failed to add runtime-security policies to flare: %v", err)
			}
		}

		collectRuntimeSecurityKernelArtifacts(r.log, fb)
	}

	if r.cfg.GetBool("compliance_config.enabled") {
		collectComplianceFiles(r.log, r.cfg.GetString("compliance_config.dir"), fb)
	}

	return nil
}

// collectComplianceFiles walks complianceDir and adds every regular file (no
// symlinks, to avoid leaking sensitive linked content) under a
// "compliance.d/<basename>" key.
func collectComplianceFiles(logger log.Component, complianceDir string, fb flarebuilder.FlareBuilder) {
	if complianceDir == "" {
		return
	}
	entries, err := os.ReadDir(complianceDir)
	if err != nil {
		logger.Warnf("failed to list compliance directory %q for flare: %v", complianceDir, err)
		return
	}
	for _, entry := range entries {
		path := filepath.Join(complianceDir, entry.Name())
		info, err := os.Lstat(path)
		if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			continue
		}
		if err := fb.CopyFileTo(path, filepath.Join("compliance.d", entry.Name())); err != nil {
			logger.Warnf("failed to add compliance file %q to flare: %v", path, err)
			continue
		}
	}
}

func (r *remoteagentImpl) GetTelemetry(_ context.Context, _ *pbcore.GetTelemetryRequest) (*pbcore.GetTelemetryResponse, error) {
	prometheusText, err := r.telemetry.GatherText(telemetry.StaticMetricFilter(
		// Metrics to forward from system-probe to core agent.
		// The emitter tag is set to "system-probe" via metrics.SetAgentIdentity() above.
		"logs__bytes_sent",
		"logs__encoded_bytes_sent",

		// API server request telemetry for the token-authenticated endpoint. The system-probe
		// HTTP server is plain (non-TLS), so requests are tagged "no_tls" rather than mTLS/token.
		helper.APIServerRequestDurationMetric,

		// Windows Injector metrics (using double underscore format from telemetry component)
		"injector__processes_added_to_injection_tracker",
		"injector__processes_removed_from_injection_tracker",
		"injector__processes_skipped_subsystem",
		"injector__processes_skipped_container",
		"injector__processes_skipped_protected",
		"injector__processes_skipped_system",
		"injector__processes_skipped_excluded",
		"injector__injection_attempts",
		"injector__injection_attempt_failures",
		"injector__injection_max_time_us",
		"injector__injection_successes",
		"injector__injection_failures",
		"injector__pe_caching_failures",
		"injector__import_directory_restoration_failures",
		"injector__pe_memory_allocation_failures",
		"injector__pe_injection_context_allocated",
		"injector__pe_injection_context_cleanedup",
		"injector__crashes_during_injection",
		"injector__crashes_during_injection_by_exit_class",
		"injector__crashes_post_injection",
		"injector__boot_recovery_crash_boots_detected",
		"injector__boot_recovery_driver_self_disabled",
		"injector__boot_recovery_stability_timer_fired",
		"injector__processes_automatically_added_to_skip_list",
		"injector__processes_skipped_default",
		"injector__processes_skipped_custom",
		"injector__processes_skipped_crash_recovery",
		"injector__processes_skipped_signature_policy",
		"injector__processes_signature_policy_unknown",
		"injector__processes_skipped_short_name",

		// eBPF metrics
		"ebpf__core_load_success",
		"ebpf__core_load_error",
		"ebpf__core_remoteconfig_success",
		"ebpf__core_remoteconfig_error",
	))
	if err != nil {
		return nil, err
	}

	return &pbcore.GetTelemetryResponse{
		Payload: &pbcore.GetTelemetryResponse_PromText{
			PromText: prometheusText,
		},
	}, nil
}
