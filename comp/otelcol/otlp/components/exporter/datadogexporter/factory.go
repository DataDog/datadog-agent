// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2021-present Datadog, Inc.

// Package datadogexporter provides a factory for the Datadog exporter.
package datadogexporter

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"sync"
	"time"

	coreconfig "github.com/DataDog/datadog-agent/comp/core/config"
	logsagentpipeline "github.com/DataDog/datadog-agent/comp/otelcol/logsagentpipeline/def"
	"github.com/DataDog/datadog-agent/comp/otelcol/otlp/components/exporter/datadogexporter/internal/cnm"
	"github.com/DataDog/datadog-agent/comp/otelcol/otlp/components/exporter/logsagentexporter"
	"github.com/DataDog/datadog-agent/comp/otelcol/otlp/components/exporter/serializerexporter"
	"github.com/DataDog/datadog-agent/comp/otelcol/otlp/components/metricsclient"
	traceagent "github.com/DataDog/datadog-agent/comp/trace/agent/def"
	"github.com/DataDog/datadog-agent/pkg/logs/message"
	"github.com/DataDog/datadog-agent/pkg/opentelemetry-mapping-go/inframetadata"
	"github.com/DataDog/datadog-agent/pkg/opentelemetry-mapping-go/otlp/attributes"
	tracepb "github.com/DataDog/datadog-agent/pkg/proto/pbgo/trace"
	"github.com/DataDog/datadog-agent/pkg/serializer"
	"github.com/DataDog/datadog-agent/pkg/util/otel"

	datadogconfig "github.com/DataDog/datadog-agent/comp/otelcol/otlp/components/datadogconfig"
	"go.opentelemetry.io/collector/component"
	"go.opentelemetry.io/collector/config/configoptional"
	"go.opentelemetry.io/collector/config/configretry"
	"go.opentelemetry.io/collector/exporter"
	"go.opentelemetry.io/collector/exporter/exporterhelper"
	"go.opentelemetry.io/collector/featuregate"
	"google.golang.org/protobuf/proto"

	"go.uber.org/zap"
)

type factory struct {
	setupErr               error
	onceSetupTraceAgentCmp sync.Once

	onceReporter sync.Once
	reporter     *inframetadata.Reporter
	reporterErr  error

	registry       *featuregate.Registry
	s              serializer.MetricSerializer
	logsAgent      logsagentpipeline.Component
	h              serializerexporter.SourceProviderFunc
	traceagentcmp  traceagent.Component
	mclientwrapper *metricsclient.StatsdClientWrapper
	gatewayUsage   otel.GatewayUsage
	store          serializerexporter.TelemetryStore
	coreCfg        coreconfig.Component
	cnmSubmitter   CNMSubmitter
}

// CNMSubmitter sends CNM connection payloads to the process intake.
type CNMSubmitter = cnm.Submitter

// FactoryOption configures optional factory dependencies.
type FactoryOption func(*factory)

// WithCNMSubmitter enables the cnm section of the exporter config by providing the
// sender for CNM connection payloads.
func WithCNMSubmitter(s CNMSubmitter) FactoryOption {
	return func(f *factory) { f.cnmSubmitter = s }
}

// setupTraceAgentCmp sets up the trace agent component.
// It is needed in trace exporter to send trace and in metrics exporter to send apm stats.
// The set up happens only once, subsequent calls are no-op.
func (f *factory) setupTraceAgentCmp(set component.TelemetrySettings) error {
	f.onceSetupTraceAgentCmp.Do(func() {
		var attributesTranslator *attributes.Translator
		attributesTranslator, f.setupErr = attributes.NewTranslator(set)
		if f.setupErr != nil {
			return
		}
		f.traceagentcmp.SetOTelAttributeTranslator(attributesTranslator)
	})
	return f.setupErr
}

func newFactoryWithRegistry(
	registry *featuregate.Registry,
	traceagentcmp traceagent.Component,
	s serializer.MetricSerializer,
	logsagent logsagentpipeline.Component,
	h serializerexporter.SourceProviderFunc,
	mclientwrapper *metricsclient.StatsdClientWrapper,
	gatewayUsage otel.GatewayUsage,
	store serializerexporter.TelemetryStore,
	coreCfg coreconfig.Component,
	opts ...FactoryOption,
) exporter.Factory {
	f := &factory{
		registry:       registry,
		s:              s,
		logsAgent:      logsagent,
		traceagentcmp:  traceagentcmp,
		h:              h,
		mclientwrapper: mclientwrapper,
		gatewayUsage:   gatewayUsage,
		store:          store,
		coreCfg:        coreCfg,
	}
	for _, opt := range opts {
		opt(f)
	}

	return exporter.NewFactory(
		Type,
		CreateDefaultConfig,
		exporter.WithMetrics(f.createMetricsExporter, MetricsStability),
		exporter.WithTraces(f.createTracesExporter, TracesStability),
		exporter.WithLogs(f.createLogsExporter, LogsStability),
	)
}

// NewFactory creates a Datadog exporter factory
func NewFactory(
	traceagentcmp traceagent.Component,
	s serializer.MetricSerializer,
	logsAgent logsagentpipeline.Component,
	h serializerexporter.SourceProviderFunc,
	mclientwrapper *metricsclient.StatsdClientWrapper,
	gatewayUsage otel.GatewayUsage,
	store serializerexporter.TelemetryStore,
	coreCfg coreconfig.Component,
	opts ...FactoryOption,
) exporter.Factory {
	return newFactoryWithRegistry(featuregate.GlobalRegistry(), traceagentcmp, s, logsAgent, h, mclientwrapper, gatewayUsage, store, coreCfg, opts...)
}

// CreateDefaultConfig creates the default exporter configuration
func CreateDefaultConfig() component.Config {
	ddcfg := datadogconfig.CreateDefaultConfig().(*datadogconfig.Config)
	ddcfg.Traces.TracesConfig.ComputeTopLevelBySpanKind = true
	ddcfg.Logs.Endpoint = "https://agent-http-intake.logs.datadoghq.com"
	ddcfg.QueueSettings = configoptional.Some(exporterhelper.NewDefaultQueueConfig()) // TODO: remove this line with next collector version upgrade
	return ddcfg
}

func addEmbeddedCollectorConfigWarnings(cfg *datadogconfig.Config) {
	if cfg.Hostname != "" {
		cfg.AddWarningf("hostname \"%s\" is ignored in the embedded collector", cfg.Hostname)
	}
	if cfg.OnlyMetadata {
		cfg.AddWarningf("only_metadata should not be enabled and is ignored in the embedded collector")
	}
}

// createTracesExporter creates a trace exporter based on this config.
func (f *factory) createTracesExporter(
	ctx context.Context,
	set exporter.Settings,
	c component.Config,
) (exporter.Traces, error) {
	cfg, err := datadogconfig.CheckAndCastConfig(c)
	if err != nil {
		return nil, err
	}
	// add warnings for embedded collector-specific checks to config
	addEmbeddedCollectorConfigWarnings(cfg)
	// log all warnings found during configuration loading
	cfg.LogWarnings(set.Logger)

	err = f.setupTraceAgentCmp(set.TelemetrySettings)
	if err != nil {
		return nil, fmt.Errorf("failed to set up trace agent component: %w", err)
	}

	otelmclient, err := metricsclient.InitializeMetricClient(set.MeterProvider, metricsclient.ExporterSourceTag)
	if err != nil {
		return nil, err
	}
	f.mclientwrapper.SetDelegate(otelmclient)

	if _, err = f.Reporter(set, cfg.HostMetadata.ReporterPeriod, cfg.HostMetadata.Enabled); err != nil {
		return nil, err
	}

	if cfg.OnlyMetadata {
		return nil, errors.New("datadog::only_metadata should not be set in OTel Agent")
	}

	tracex := newTracesExporter(ctx, set, cfg, f.traceagentcmp, f.gatewayUsage, f.store.DDOTTraces, f.store.DDOTGWUsage, f.reporter)

	return exporterhelper.NewTraces(
		ctx,
		set,
		cfg,
		tracex.consumeTraces,
		// explicitly disable since we rely on http.Client timeout logic.
		exporterhelper.WithTimeout(exporterhelper.TimeoutConfig{Timeout: 0 * time.Second}),
		// We don't do retries on traces because of deduping concerns on APM Events.
		exporterhelper.WithRetry(configretry.BackOffConfig{Enabled: false}),
		exporterhelper.WithQueue(queueSettingsWithoutBatch(cfg.QueueSettings, set.Logger)),
	)
}

// queueSettingsWithoutBatch returns a copy of qCfg with batching cleared.
//
// Batching gains traces nothing (the trace agent batches internally) and costs a copy:
// exporterhelper marks the exporter MutatesData when sending_queue.batch is set, which
// makes the fanout consumer deep-copy every ptrace.Traces for the datadog connector
// sharing the pipeline. Metrics and logs keep theirs.
//
// Must not write through to cfg.QueueSettings, which backs all three signals;
// configoptional.Optional holds its value inline, so qCfg is already a copy.
func queueSettingsWithoutBatch(qCfg configoptional.Optional[exporterhelper.QueueBatchConfig], logger *zap.Logger) configoptional.Optional[exporterhelper.QueueBatchConfig] {
	q := qCfg.Get()
	if q == nil || !q.Batch.HasValue() {
		return qCfg
	}
	logger.Info("sending_queue::batch is ignored for traces: the trace agent batches internally")
	withoutBatch := *q
	withoutBatch.Batch = configoptional.None[exporterhelper.BatchConfig]()
	return configoptional.Some(withoutBatch)
}

// createMetricsExporter creates a metrics exporter based on this config.
func (f *factory) createMetricsExporter(
	ctx context.Context,
	set exporter.Settings,
	c component.Config,
) (exporter.Metrics, error) {
	cfg, err := datadogconfig.CheckAndCastConfig(c)
	if err != nil {
		return nil, err
	}
	// add warnings for embedded collector-specific checks to config
	addEmbeddedCollectorConfigWarnings(cfg)
	// log all warnings found during configuration loading
	cfg.LogWarnings(set.Logger)

	if cfg.CNM.Enabled && f.cnmSubmitter == nil {
		return nil, errCNMUnsupported
	}

	if err := f.setupTraceAgentCmp(set.TelemetrySettings); err != nil {
		return nil, fmt.Errorf("failed to set up trace agent component: %w", err)
	}
	otelmclient, err := metricsclient.InitializeMetricClient(set.MeterProvider, metricsclient.ExporterSourceTag)
	if err != nil {
		return nil, err
	}
	f.mclientwrapper.SetDelegate(otelmclient)

	if _, err = f.Reporter(set, cfg.HostMetadata.ReporterPeriod, cfg.HostMetadata.Enabled); err != nil {
		return nil, err
	}

	var wg sync.WaitGroup // waits for consumeStatsPayload to exit
	statsIn := make(chan []byte, 1000)
	statsv := set.BuildInfo.Command + set.BuildInfo.Version
	ctx, cancel := context.WithCancel(ctx) // cancel() runs on shutdown
	f.consumeStatsPayload(ctx, &wg, statsIn, statsv, fmt.Sprintf("datadogexporter-%s-%s", set.BuildInfo.Command, set.BuildInfo.Version), set.Logger)

	// otel.ddot_collector.metrics.running* billing metrics are only emitted when
	// otel-agent runs standalone (DD_OTEL_STANDALONE=true); in connected mode the
	// core/cluster Agent already reports its own running state.
	standalone := f.coreCfg != nil && f.coreCfg.GetBool("otel_standalone")
	sf := serializerexporter.NewFactoryForOTelAgent(f.s, f.h, statsIn, f.gatewayUsage, f.store, f.reporter, standalone)
	ex := buildMetricsExporterConfig(cfg, func(context.Context) error {
		cancel()  // first cancel context
		wg.Wait() // then wait for shutdown
		close(statsIn)
		return nil
	})
	exp, err := sf.CreateMetrics(ctx, set, ex)
	if err != nil || !cfg.CNM.Enabled {
		return exp, err
	}
	cnmExp, err := newCNMMetricsExporter(exp, cnm.Settings{
		Interval:           cfg.CNM.EffectiveInterval(),
		MaxConnsPerMessage: cfg.CNM.EffectiveMaxConnsPerMessage(),
		Hostname:           f.h,
		Submitter:          f.cnmSubmitter,
		Logger:             set.Logger,
	})
	if err != nil {
		// Shutdown runs the shutdown func above, which stops the stats consumer.
		return nil, errors.Join(err, exp.Shutdown(ctx))
	}
	return cnmExp, nil
}

func (f *factory) consumeStatsPayload(ctx context.Context, wg *sync.WaitGroup, statsIn <-chan []byte, tracerVersion string, agentVersion string, logger *zap.Logger) {
	for i := 0; i < runtime.NumCPU(); i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-ctx.Done():
					return
				case msg := <-statsIn:
					sp := &tracepb.StatsPayload{}

					err := proto.Unmarshal(msg, sp)
					if err != nil {
						logger.Error("failed to unmarshal stats payload", zap.Error(err))
						continue
					}
					for _, csp := range sp.Stats {
						if csp.TracerVersion == "" {
							csp.TracerVersion = tracerVersion
						}
					}
					// The DD Connector doesn't set the agent version, so we'll set it here
					sp.AgentVersion = agentVersion
					f.traceagentcmp.SendStatsPayload(sp)
				}
			}
		}()
	}
}

// buildMetricsExporterConfig translates a datadogconfig.Config into the
// serializerexporter.ExporterConfig used to drive metrics export. Extracted
// as a pure function so it can be unit-tested independently of the factory.
func buildMetricsExporterConfig(cfg *datadogconfig.Config, shutdownFunc component.ShutdownFunc) *serializerexporter.ExporterConfig {
	// Carry user-configured HTTP settings (proxy, TLS, headers, timeout …)
	// into the serializer exporter. Apply a 20 s default when the user hasn't
	// set an explicit timeout so the HTTP client stays bounded even without
	// context propagation inside OTelSyncForwarder.
	httpCfg := cfg.ClientConfig
	if httpCfg.Timeout == 0 {
		httpCfg.Timeout = 20 * time.Second
	}
	return &serializerexporter.ExporterConfig{
		Metrics:       serializerexporter.MetricsConfig{Metrics: cfg.Metrics},
		TimeoutConfig: exporterhelper.TimeoutConfig{Timeout: httpCfg.Timeout},
		HTTPConfig:    httpCfg,
		// Start from the legacy forwarder retry budget (2-64s / 15 min) so DDOT
		// retries for as long as the async forwarder used to. Fields that differ
		// from the OTel default are treated as explicit user overrides and take
		// precedence; fields equal to the OTel default are assumed unconfigured.
		RetryConfig: mergeRetryConfig(serializerexporter.DefaultAgentRetryConfig(), cfg.BackOffConfig),
		// API carries the key and site so that when UseSyncForwarder is enabled
		// the DDOT path can create its own serializer/forwarder rather than reusing
		// the agent's shared serializer (which has an async forwarder).
		API:              cfg.API,
		HostMetadata:     cfg.HostMetadata,
		QueueBatchConfig: cfg.QueueSettings,
		ShutdownFunc:     shutdownFunc,
	}
}

// mergeRetryConfig blends user-provided OTel retry settings onto legacy agent
// defaults. Fields equal to the OTel defaults are treated as "not explicitly
// configured" and the agent default is preserved; fields that differ from the
// OTel default are treated as explicit user overrides.
func mergeRetryConfig(base configretry.BackOffConfig, user configretry.BackOffConfig) configretry.BackOffConfig {
	otel := configretry.NewDefaultBackOffConfig()
	if user.Enabled != otel.Enabled {
		base.Enabled = user.Enabled
	}
	if user.InitialInterval != otel.InitialInterval {
		base.InitialInterval = user.InitialInterval
	}
	if user.RandomizationFactor != otel.RandomizationFactor {
		base.RandomizationFactor = user.RandomizationFactor
	}
	if user.Multiplier != otel.Multiplier {
		base.Multiplier = user.Multiplier
	}
	if user.MaxInterval != otel.MaxInterval {
		base.MaxInterval = user.MaxInterval
	}
	if user.MaxElapsedTime != otel.MaxElapsedTime {
		base.MaxElapsedTime = user.MaxElapsedTime
	}
	return base
}

// orchestratorForwardingEnabled reports whether k8s object logs should be routed
// to the orchestrator intake (only in standalone mode), and whether an enabled
// orchestrator_explorer is being ignored (connected mode) and should be warned about.
func orchestratorForwardingEnabled(standalone, orchestratorExplorerEnabled bool) (enabled, warnIgnored bool) {
	return standalone && orchestratorExplorerEnabled, orchestratorExplorerEnabled && !standalone
}

// createLogsExporter creates a logs exporter based on the config.
func (f *factory) createLogsExporter(
	ctx context.Context,
	set exporter.Settings,
	c component.Config,
) (exporter.Logs, error) {
	cfg, err := datadogconfig.CheckAndCastConfig(c)
	if err != nil {
		return nil, err
	}
	// add warnings for embedded collector-specific checks to config
	addEmbeddedCollectorConfigWarnings(cfg)
	// log all warnings found during configuration loading
	cfg.LogWarnings(set.Logger)

	var logch chan *message.Message
	if provider := f.logsAgent.GetPipelineProvider(); provider != nil {
		logch = provider.NextPipelineChan()
	}

	if _, err := f.Reporter(set, cfg.HostMetadata.ReporterPeriod, cfg.HostMetadata.Enabled); err != nil {
		return nil, err
	}

	lf := logsagentexporter.NewFactoryWithType(logch, Type, f.gatewayUsage, f.store.DDOTGWUsage, f.reporter)
	timeout := exporterhelper.TimeoutConfig{Timeout: 0}
	retry := configretry.NewDefaultBackOffConfig()
	queue := cfg.QueueSettings
	if logsagentexporter.IsSyncSenderEnabled() {
		syncSender, err := f.newLogsSyncSender()
		if err != nil {
			return nil, fmt.Errorf("failed to create the logs sync sender: %w", err)
		}
		if syncSender != nil {
			if f.coreCfg != nil && f.coreCfg.GetBool("multi_region_failover.enabled") {
				set.Logger.Warn("multi_region_failover is enabled but the " + logsagentexporter.SyncSenderGateID + " feature gate does not support it: logs are not sent to the failover region")
			}
			lf = logsagentexporter.NewFactoryWithSyncSender(syncSender, Type, f.gatewayUsage, f.store.DDOTGWUsage, f.reporter)
			timeout = exporterhelper.TimeoutConfig{Timeout: cfg.ClientConfig.Timeout}
			retry = cfg.BackOffConfig
			queue = logsagentexporter.SyncSenderQueueConfig(queue, f.logsSenderConcurrency(), f.logsBatchSize(), cfg.IsQueueNumConsumersSet())
		} else {
			set.Logger.Warn("the " + logsagentexporter.SyncSenderGateID + " feature gate is enabled but the logs agent cannot send synchronously; logs use the asynchronous pipeline")
		}
	}

	// Orchestrator Explorer (Kubernetes Resources) collection via the
	// k8sobjectsreceiver is only enabled in standalone mode. In connected mode
	// the core/cluster agent already collects and ships orchestrator data, so
	// enabling it here as well would duplicate manifests.
	standalone := f.coreCfg != nil && f.coreCfg.GetBool("otel_standalone")
	orchestratorEnabled, warnIgnored := orchestratorForwardingEnabled(standalone, cfg.OrchestratorExplorer.Enabled)
	if warnIgnored {
		set.Logger.Warn("orchestrator_explorer is enabled on the datadog exporter but will be ignored: it is only supported in standalone mode (DD_OTEL_STANDALONE=true); in connected mode the Datadog cluster agent collects orchestrator data")
	}
	if orchestratorEnabled && f.h == nil {
		set.Logger.Warn("orchestrator_explorer is enabled but no hostname source provider is available; Kubernetes object forwarding will be disabled")
		orchestratorEnabled = false
	}

	lc := &logsagentexporter.Config{
		OtelSource:    "otel_agent",
		LogSourceName: logsagentexporter.LogSourceName,
		QueueSettings: queue,
		TimeoutConfig: timeout,
		RetryConfig:   retry,
		HostMetadata:  cfg.HostMetadata,
		// OrchestratorConfig routes logs from the k8sobjectsreceiver to the
		// orchestrator intake (Orchestrator Explorer / Kubernetes Resources).
		// It only takes effect when orchestrator_explorer.enabled is set, the
		// otel-agent runs standalone, AND a k8sobjects receiver feeds this
		// exporter's logs pipeline.
		OrchestratorConfig: logsagentexporter.OrchestratorConfig{
			Hostname: newHostnameService(f.h),
			Key:      string(cfg.API.Key),
			Site:     cfg.API.Site,
			Endpoint: cfg.OrchestratorExplorer.Endpoint,
			Enabled:  orchestratorEnabled,
		},
	}
	return lf.CreateLogs(ctx, set, lc)
}

const (
	// defaultLogsPipelines and logsSendersPerPipeline mirror the defaults of logs_config.pipelines
	// and of the concurrency of each logs pipeline sender.
	defaultLogsPipelines   = 4
	logsSendersPerPipeline = 10
	defaultLogsBatchSize   = 1000
)

// newLogsSyncSender returns the sync sender of the logs agent, or nil if it cannot send synchronously.
func (f *factory) newLogsSyncSender() (logsagentpipeline.SyncSender, error) {
	syncSenderFactory, ok := f.logsAgent.(logsagentpipeline.SyncSenderFactory)
	if !ok {
		return nil, nil
	}
	return syncSenderFactory.NewSyncSender()
}

// logsSenderConcurrency returns the number of concurrent sends of the asynchronous logs pipeline,
// which the sync sender inherits through the sending queue consumers.
func (f *factory) logsSenderConcurrency() int {
	pipelines := defaultLogsPipelines
	perPipeline := logsSendersPerPipeline
	if f.coreCfg != nil {
		pipelines = max(1, f.coreCfg.GetInt("logs_config.pipelines"))
		if configured := f.coreCfg.GetInt("logs_config.batch_max_concurrent_send"); configured > 0 {
			perPipeline = configured
		}
	}
	return pipelines * perPipeline
}

// logsBatchSize returns the maximum number of log records in an intake payload.
func (f *factory) logsBatchSize() int {
	if f.coreCfg != nil {
		if size := f.coreCfg.GetInt("logs_config.batch_max_size"); size > 0 {
			return size
		}
	}
	return defaultLogsBatchSize
}

// Reporter builds and returns an *inframetadata.Reporter.
func (f *factory) Reporter(params exporter.Settings, reporterPeriod time.Duration, enableHostMetadata bool) (*inframetadata.Reporter, error) {
	if !enableHostMetadata {
		return nil, nil
	}
	f.onceReporter.Do(func() {
		r, err := inframetadata.NewReporter(params.Logger, serializerexporter.NewPusher(f.s), reporterPeriod)
		if err != nil {
			f.reporterErr = fmt.Errorf("failed to build host metadata reporter: %w", err)
		} else {
			f.reporter = r
		}
		// No need to do f.reporter.Run() in DDOT because DDOT only *pushes* host metadata from OTel resource attributes.
		// DDOT should never periodically report host metadata from source providers, unlike in OSS.
	})
	return f.reporter, f.reporterErr
}
