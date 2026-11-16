// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build !serverless

package agentimpl

import (
	"errors"
	"fmt"
	"time"

	"github.com/spf13/afero"

	log "github.com/DataDog/datadog-agent/comp/core/log/def"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	"github.com/DataDog/datadog-agent/comp/logs-library/client"
	"github.com/DataDog/datadog-agent/comp/logs-library/client/http"
	"github.com/DataDog/datadog-agent/comp/logs-library/diagnostic"
	"github.com/DataDog/datadog-agent/comp/logs-library/metrics"
	"github.com/DataDog/datadog-agent/comp/logs-library/pipeline"
	"github.com/DataDog/datadog-agent/comp/logs-library/sender/foldspace"
	"github.com/DataDog/datadog-agent/comp/logs-library/tagfilter"
	"github.com/DataDog/datadog-agent/comp/logs/agent/config"
	integrations "github.com/DataDog/datadog-agent/comp/logs/integrations/def"
	"github.com/DataDog/datadog-agent/pkg/config/model"
	"github.com/DataDog/datadog-agent/pkg/logs/launchers"
	"github.com/DataDog/datadog-agent/pkg/logs/launchers/container"
	filelauncher "github.com/DataDog/datadog-agent/pkg/logs/launchers/file"
	integrationLauncher "github.com/DataDog/datadog-agent/pkg/logs/launchers/integration"
	"github.com/DataDog/datadog-agent/pkg/logs/launchers/journald"
	"github.com/DataDog/datadog-agent/pkg/logs/launchers/listener"
	"github.com/DataDog/datadog-agent/pkg/logs/launchers/windowsevent"
	"github.com/DataDog/datadog-agent/pkg/logs/schedulers"
	"github.com/DataDog/datadog-agent/pkg/logs/status"
	"github.com/DataDog/datadog-agent/pkg/logs/tailers/file"
	"github.com/DataDog/datadog-agent/pkg/logs/types"
	"github.com/DataDog/datadog-agent/pkg/logs/util/opener"
	"github.com/DataDog/datadog-agent/pkg/util/option"
)

func (a *logAgent) configureTagFilters() {
	// Invalid patterns degrade to filtering less and must not block startup.
	tagFilters, report, err := config.GlobalTagFilters(a.config)
	if err != nil {
		report.Warnings = append(report.Warnings, fmt.Sprintf("Invalid tag_filters setting: %v", err))
	}
	for _, warning := range report.Warnings {
		a.log.Warn(warning)
	}
	for _, rejected := range report.Rejected {
		a.log.Warnf("tag_filters: %s", rejected.Reason)
	}
	// status warnings are registered after status.Init in startTagFiltering.
	a.tagFilterReport = report
	a.tagFilters = tagFilters
}

func (a *logAgent) startTagFiltering() {
	a.reportTagFilterWarnings()
	a.tagFilterSubscriberDone = make(chan struct{})
	startTagFilterSubscriber(a.sources, a.tagFilters, a.tagFilterSubscriberDone)
}

// NewAgent returns a new Logs Agent
func (a *logAgent) SetupPipeline(processingRules []*config.ProcessingRule, tagFilters *tagfilter.Filters, wmeta option.Option[workloadmeta.Component], integrationsLogs integrations.Component, fingerprintConfig types.FingerprintConfig) {
	destinationsCtx := client.NewDestinationsContext()
	diagnosticMessageReceiver := diagnostic.NewBufferedMessageReceiver(nil, a.hostname, a.config)

	// setup the pipeline provider that Provides pairs of processor and sender
	pipelineProvider := buildPipelineProvider(a, processingRules, tagFilters, diagnosticMessageReceiver, destinationsCtx)

	// setup the launchers
	lnchrs := launchers.NewLaunchers(a.sources, pipelineProvider, a.auditor, a.tracker)

	a.addLauncherInstances(lnchrs, wmeta, integrationsLogs, fingerprintConfig)

	a.schedulers = schedulers.NewSchedulers(a.sources, a.services)
	a.destinationsCtx = destinationsCtx
	a.pipelineProvider = pipelineProvider
	a.launchers = lnchrs
	a.diagnosticMessageReceiver = diagnosticMessageReceiver
}

// buildEndpoints builds endpoints for the logs agent, either HTTP or TCP,
// dependent on configuration and connectivity
func buildEndpoints(coreConfig model.Reader) (*config.Endpoints, error) {
	httpConnectivity := config.HTTPConnectivityFailure
	if endpoints, err := buildHTTPEndpointsForConnectivityCheck(coreConfig); err == nil {
		httpConnectivity = http.CheckConnectivity(endpoints.Main, coreConfig)
	}

	// Publish HTTP connectivity check metric
	if httpConnectivity == config.HTTPConnectivitySuccess {
		metrics.TlmHTTPConnectivityCheck.Inc("success")
	} else {
		metrics.TlmHTTPConnectivityCheck.Inc("failure")
	}

	return config.BuildEndpointsWithVectorOverride(coreConfig, httpConnectivity, intakeTrackType, config.AgentJSONIntakeProtocol, config.DefaultIntakeOrigin)
}

// buildHTTPEndpointsForConnectivityCheck builds HTTP endpoints for connectivity testing only.
// Uses BuildEndpointsForDiagnostic to avoid registering config update callbacks since these
// endpoints are transient and will be discarded after the connectivity check.
func buildHTTPEndpointsForConnectivityCheck(coreConfig model.Reader) (*config.Endpoints, error) {
	return config.BuildEndpointsForDiagnostic(
		coreConfig,
		config.DefaultLogsConfigKeysWithVectorOverride(coreConfig),
		config.DefaultDiagnosticPrefix,
		config.DiagnosticHTTP,
		intakeTrackType,
		config.AgentJSONIntakeProtocol,
		config.DefaultIntakeOrigin,
	)
}

// checkHTTPConnectivityStatus performs an HTTP connectivity check and returns the status
func checkHTTPConnectivityStatus(endpoint config.Endpoint, coreConfig model.Reader) config.HTTPConnectivity {
	return http.CheckConnectivity(endpoint, coreConfig)
}

// buildHTTPEndpointsForRestart builds HTTP endpoints for restart without connectivity check
// This is used when we've already verified HTTP connectivity and are upgrading from TCP
func buildHTTPEndpointsForRestart(coreConfig model.Reader) (*config.Endpoints, error) {
	// Force HTTP endpoints since we already confirmed connectivity
	return config.BuildEndpointsWithVectorOverride(coreConfig, config.HTTPConnectivitySuccess, intakeTrackType, config.AgentJSONIntakeProtocol, config.DefaultIntakeOrigin)
}

// buildPipelineProvider builds a new pipeline provider with the given configuration
func buildPipelineProvider(a *logAgent, processingRules []*config.ProcessingRule, tagFilters *tagfilter.Filters, diagnosticMessageReceiver *diagnostic.BufferedMessageReceiver, destinationsCtx *client.DestinationsContext) pipeline.Provider {
	reportFoldspaceEndpoints(a.log, a.config, a.endpoints)
	pipelineProvider := pipeline.NewProvider(
		a.config.GetInt("logs_config.pipelines"),
		a.auditor,
		diagnosticMessageReceiver,
		processingRules,
		tagFilters,
		a.endpoints,
		destinationsCtx,
		NewStatusProvider(),
		a.hostname,
		a.config,
		a.compression,
		a.config.GetBool("logs_config.disable_distributed_senders"), // legacy
		false, // serverless
		a.secrets,
	)
	return pipelineProvider
}

// rebuildTransientComponents recreates only the components that need to change during a restart.
//
// Components recreated (transient):
//   - destinationsCtx: New context for new transport connections
//   - pipelineProvider: New pipeline with updated endpoints and configuration
//   - launchers: New launchers connected to the new pipeline
func (a *logAgent) rebuildTransientComponents(processingRules []*config.ProcessingRule, tagFilters *tagfilter.Filters, wmeta option.Option[workloadmeta.Component], integrationsLogs integrations.Component, fingerprintConfig types.FingerprintConfig) {
	destinationsCtx := client.NewDestinationsContext()
	pipelineProvider := buildPipelineProvider(a, processingRules, tagFilters, a.diagnosticMessageReceiver, destinationsCtx)

	// recreate launchers with new pipelineProvider
	// use OLD: sources, auditor, tracker
	lnchers := launchers.NewLaunchers(a.sources, pipelineProvider, a.auditor, a.tracker)
	a.addLauncherInstances(lnchers, wmeta, integrationsLogs, fingerprintConfig)

	// update agent with new components
	// schedulers, sources, tracker, auditor, diagnosticMessageReceiver remain unchanged
	a.destinationsCtx = destinationsCtx
	a.pipelineProvider = pipelineProvider
	a.launchers = lnchers
}

func (a *logAgent) addLauncherInstances(lnchrs *launchers.Launchers, wmeta option.Option[workloadmeta.Component], integrationsLogs integrations.Component, fingerprintConfig types.FingerprintConfig) {
	fileLimits := a.config.GetInt("logs_config.open_files_limit")
	fileValidatePodContainer := a.config.GetBool("logs_config.validate_pod_container_id")
	fileScanPeriod := time.Duration(a.config.GetFloat64("logs_config.file_scan_period") * float64(time.Second))
	fileWildcardSelectionMode := a.config.GetString("logs_config.file_wildcard_selection_mode")
	fileOpener := opener.NewFileOpener()
	fingerprinter := file.NewFingerprinterWithUnreliableMount(fingerprintConfig, fileOpener, config.UnreliableMountEnabled(a.config))
	lnchrs.AddLauncher(filelauncher.NewLauncher(
		fileLimits,
		filelauncher.DefaultSleepDuration,
		fileValidatePodContainer,
		fileScanPeriod,
		fileWildcardSelectionMode,
		a.flarecontroller,
		a.tagger,
		fileOpener,
		fingerprinter,
	))
	lnchrs.AddLauncher(listener.NewLauncher(a.config.GetInt("logs_config.frame_size")))
	lnchrs.AddLauncher(journald.NewLauncher(a.flarecontroller, a.tagger))
	lnchrs.AddLauncher(windowsevent.NewLauncher())
	lnchrs.AddLauncher(container.NewLauncher(a.sources, wmeta, a.tagger))
	lnchrs.AddLauncher(integrationLauncher.NewLauncher(
		afero.NewOsFs(),
		a.sources, integrationsLogs))

}

// validateFoldspace returns a startup error when foldspace would run on
// endpoints but cannot: the binary lacks the foldspace tag, or the endpoints do
// not map onto foldspace senders. Endpoints that cannot carry foldspace at all
// are not an error; reportFoldspaceEndpoints reports them.
func validateFoldspace(coreConfig model.Reader, endpoints *config.Endpoints) error {
	if !config.FoldspaceActive(coreConfig, endpoints) {
		return nil
	}
	if !foldspace.BuiltWithFoldspace {
		return errors.New("logs_config.foldspace.enabled is set but this agent was not built with the foldspace tag")
	}
	_, err := foldspace.BuildDestinationConfig(coreConfig, endpoints)
	return err
}

// reportFoldspaceEndpoints logs an error and shows a status warning when
// foldspace is enabled but endpoints cannot carry it, in which case the pipeline
// sends logs without foldspace. It clears the warning when endpoints can carry
// it, as after an upgrade from TCP to HTTP.
func reportFoldspaceEndpoints(logger log.Component, coreConfig model.Reader, endpoints *config.Endpoints) {
	reason := config.FoldspaceIncompatibility(endpoints)
	if !config.FoldspaceEnabled(coreConfig) || reason == "" {
		status.RemoveGlobalWarning(foldspaceDisabled)
		return
	}
	message := fmt.Sprintf("logs_config.foldspace.enabled is set, but foldspace is disabled because %s. Logs are sent without foldspace.", reason)
	logger.Error(message)
	status.AddGlobalWarning(foldspaceDisabled, message)
}
