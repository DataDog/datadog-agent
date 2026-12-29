// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2021-present Datadog, Inc.

//go:build otlp

package otlp

import (
	"context"
	"fmt"

	"go.opentelemetry.io/collector/component"
	"go.opentelemetry.io/collector/config/configtelemetry"
	"go.opentelemetry.io/collector/confmap"
	"go.opentelemetry.io/collector/exporter"
	"go.opentelemetry.io/collector/exporter/debugexporter"
	"go.opentelemetry.io/collector/exporter/otlpexporter"
	"go.opentelemetry.io/collector/extension"
	"go.opentelemetry.io/collector/otelcol"
	"go.opentelemetry.io/collector/processor"
	"go.opentelemetry.io/collector/processor/batchprocessor"
	"go.opentelemetry.io/collector/receiver"
	"go.opentelemetry.io/collector/receiver/otlpreceiver"
	"go.opentelemetry.io/collector/service/telemetry/otelconftelemetry"
	"go.uber.org/atomic"
	"go.uber.org/multierr"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"

	"github.com/DataDog/datadog-agent/comp/core/config"
	hostnameinterface "github.com/DataDog/datadog-agent/comp/core/hostname/hostnameinterface/def"
	tagger "github.com/DataDog/datadog-agent/comp/core/tagger/def"
	telemetry "github.com/DataDog/datadog-agent/comp/core/telemetry/def"
	"github.com/DataDog/datadog-agent/comp/otelcol/otlp/components/exporter/logsagentexporter"
	"github.com/DataDog/datadog-agent/comp/otelcol/otlp/components/exporter/serializerexporter"
	"github.com/DataDog/datadog-agent/comp/otelcol/otlp/components/processor/infraattributesprocessor"
	"github.com/DataDog/datadog-agent/comp/otelcol/otlp/datatype"
	"github.com/DataDog/datadog-agent/comp/otelcol/otlp/internal/configutils"
	"github.com/DataDog/datadog-agent/pkg/hosttags"
	"github.com/DataDog/datadog-agent/pkg/logs/message"
	"github.com/DataDog/datadog-agent/pkg/serializer"
	"github.com/DataDog/datadog-agent/pkg/util/flavor"
	"github.com/DataDog/datadog-agent/pkg/util/log"
	zapAgent "github.com/DataDog/datadog-agent/pkg/util/log/zap"
	"github.com/DataDog/datadog-agent/pkg/util/otel"
	"github.com/DataDog/datadog-agent/pkg/version"
)

var pipelineError = atomic.NewError(nil)

func getComponents(
	s serializer.MetricSerializer,
	logsAgentChannel chan *message.Message,
	tagger tagger.Component,
	hostname hostnameinterface.Component,
	telemetry telemetry.Component,
) (
	otelcol.Factories,
	error,
) {
	var errs []error

	serializerexporter.InitTelemetry(telemetry)
	logsagentexporter.InitTelemetry(telemetry)

	extensions, err := otelcol.MakeFactoryMap[extension.Factory]()
	if err != nil {
		errs = append(errs, err)
	}

	receivers, err := otelcol.MakeFactoryMap[receiver.Factory](
		otlpreceiver.NewFactory(),
	)
	if err != nil {
		errs = append(errs, err)
	}

	store := serializerexporter.TelemetryStore{}
	if telemetry != nil {
		store.OTLPIngestMetrics = telemetry.NewGauge(
			"runtime",
			"datadog_agent_otlp_ingest_metrics",
			[]string{"version", "command", "host"},
			"Usage metric of OTLP metrics in OTLP ingestion",
		)
	}
	exporterFactories := []exporter.Factory{
		otlpexporter.NewFactory(),
		serializerexporter.NewFactoryForAgent(s, hostname.Get, hosttags.NewHostTagProvider().GetHostTags, store),
		debugexporter.NewFactory(),
	}

	if logsAgentChannel != nil {
		exporterFactories = append(exporterFactories, logsagentexporter.NewFactory(logsAgentChannel, otel.NewDisabledGatewayUsage()))
	}

	exporters, err := otelcol.MakeFactoryMap[exporter.Factory](exporterFactories...)
	if err != nil {
		errs = append(errs, err)
	}

	processorFactories := []processor.Factory{batchprocessor.NewFactory()}
	if tagger != nil {
		processorFactories = append(processorFactories, infraattributesprocessor.NewFactoryForAgent(tagger, hostname.Get))
	}
	processors, err := otelcol.MakeFactoryMap[processor.Factory](processorFactories...)
	if err != nil {
		errs = append(errs, err)
	}

	factories := otelcol.Factories{
		Extensions: extensions,
		Receivers:  receivers,
		Processors: processors,
		Exporters:  exporters,
		Telemetry:  otelconftelemetry.NewFactory(),
	}

	return factories, multierr.Combine(errs...)
}

func getBuildInfo() (component.BuildInfo, error) {
	return component.BuildInfo{
		Command:     flavor.GetFlavor(),
		Description: flavor.GetFlavor(),
		Version:     version.AgentVersion,
	}, nil
}

// PipelineConfig is the config struct for an OTLP pipeline.
type PipelineConfig struct {
	// OTLPReceiverConfig is the OTLP receiver configuration.
	OTLPReceiverConfig map[string]interface{}
	// TracePort is the trace Agent OTLP port.
	TracePort uint
	// MetricsEnabled states whether OTLP metrics support is enabled.
	MetricsEnabled bool
	// TracesEnabled states whether OTLP traces support is enabled.
	TracesEnabled bool
	// LogsEnabled states whether OTLP logs support is enabled.
	LogsEnabled bool
	// Enable/disable InfraAttributes processor for Traces pipeline
	TracesInfraAttributesEnabled bool
	// TracesContainerTagPromotion controls how the InfraAttributes processor promotes
	// custom container tags into `_dd.tags.container` for the Traces pipeline.
	// Valid values: "off", "duplicate", "rename" (empty is treated as "off").
	TracesContainerTagPromotion string
	// LogsTagsAsDDTags controls whether the InfraAttributes processor writes custom
	// tags (e.g. from kubernetesResourcesLabelsAsTags/AnnotationsAsTags) as a
	// `ddtags` log record attribute (real Datadog log tags) instead of resource
	// attributes (log attributes) for the Logs pipeline.
	LogsTagsAsDDTags bool
	// MetricsInfraAttrsAsTags controls whether the InfraAttributes processor promotes
	// custom tags (e.g. from kubernetesResourcesLabelsAsTags/AnnotationsAsTags) so they
	// survive the metrics translator's allowlist and become metric tags for the Metrics
	// pipeline. Without it, custom tags that are not known DD/OTel conventions are dropped.
	MetricsInfraAttrsAsTags bool
	// MetricsTagCardinality is the tagger cardinality ("none", "low",
	// "orchestrator" or "high") the InfraAttributes processor uses for the
	// Metrics pipeline, from otlp_config.metrics.tag_cardinality. Empty leaves
	// the processor default (low).
	MetricsTagCardinality string
	// Logs contains configuration options for the logs
	Logs map[string]interface{}
	// Debug contains debug configurations.
	Debug map[string]interface{}
	// Metrics contains configuration options for the serializer metrics exporter
	Metrics map[string]interface{}
	// MetricsBatch contains configuration options for the sending queue batch
	MetricsBatch map[string]interface{}
}

// shouldSetLoggingSection reports whether the debug exporter should be attached to
// the OTLP ingest pipelines. FromAgentConfig populates Debug["verbosity"] whenever the
// user configures the otlp_config.debug section (defaulting it when the section is
// declared without a verbosity), so a missing verbosity here means the section was not
// configured and the exporter is not attached. An explicit "none" also leaves it
// detached. As a result, no per-batch debug logs are emitted unless the user opts in.
func (p *PipelineConfig) shouldSetLoggingSection() bool {
	v, ok := p.Debug["verbosity"]
	if !ok {
		return false
	}
	s, ok := v.(string)
	if !ok {
		return false
	}
	var level configtelemetry.Level
	err := level.UnmarshalText([]byte(s))
	return err == nil && s != "none"
}

// Pipeline is an OTLP pipeline.
type Pipeline struct {
	col *otelcol.Collector
}

// CollectorStatus is an alias to the datatype, for convenience
type CollectorStatus = datatype.CollectorStatus

// NewPipeline defines a new OTLP pipeline.
func NewPipeline(
	cfg PipelineConfig,
	s serializer.MetricSerializer,
	logsAgentChannel chan *message.Message,
	tagger tagger.Component,
	hostname hostnameinterface.Component,
	telemetry telemetry.Component,
) (*Pipeline, error) {
	buildInfo, err := getBuildInfo()
	if err != nil {
		return nil, fmt.Errorf("failed to get build info: %w", err)
	}
	zapCore := zapAgent.NewZapCore()
	// Replace default core to use Agent logger
	options := []zap.Option{
		zap.WrapCore(func(zapcore.Core) zapcore.Core {
			return zapCore
		}),
	}

	cfgMap, err := buildMap(cfg)
	if err != nil {
		return nil, fmt.Errorf("failed to build configuration provider: %w", err)
	}

	col, err := otelcol.NewCollector(otelcol.CollectorSettings{
		Factories: func() (otelcol.Factories, error) {
			return getComponents(s, logsAgentChannel, tagger, hostname, telemetry)
		},
		BuildInfo:               buildInfo,
		DisableGracefulShutdown: true,
		ConfigProviderSettings: otelcol.ConfigProviderSettings{
			ResolverSettings: confmap.ResolverSettings{
				URIs: []string{"map:hardcoded"},
				ProviderFactories: []confmap.ProviderFactory{
					configutils.NewProviderFactory(cfgMap),
				},
				ProviderSettings: confmap.ProviderSettings{
					Logger: zap.New(zapCore),
				},
			},
		},
		LoggingOptions: options,
		// see https://github.com/DataDog/datadog-agent/commit/3f4a78e5f2e276c8cdd90fa7e60455a2374d41d0
		SkipSettingGRPCLogger: true,
	})
	if err != nil {
		return nil, err
	}

	return &Pipeline{col}, nil
}

func recoverAndStoreError() {
	if r := recover(); r != nil {
		err := fmt.Errorf("OTLP pipeline had a panic: %v", r)
		pipelineError.Store(err)
		log.Errorf("%s", err.Error())
	}
}

// Run the OTLP pipeline.
func (p *Pipeline) Run(ctx context.Context) error {
	defer recoverAndStoreError()
	return p.col.Run(ctx)
}

// Stop the OTLP pipeline.
func (p *Pipeline) Stop() {
	p.col.Shutdown()
}

// NewPipelineFromAgentConfig creates a new pipeline from the given agent configuration, metric serializer and logs channel. It returns
// any potential failure.
func NewPipelineFromAgentConfig(
	cfg config.Component,
	s serializer.MetricSerializer,
	logsAgentChannel chan *message.Message,
	tagger tagger.Component,
	hostname hostnameinterface.Component,
	telemetry telemetry.Component,
) (*Pipeline, error) {
	pcfg, err := FromAgentConfig(cfg)
	if err != nil {
		pipelineError.Store(fmt.Errorf("config error: %w", err))
		return nil, pipelineError.Load()
	}
	if err := checkAndUpdateCfg(cfg, pcfg, logsAgentChannel); err != nil {
		return nil, err
	}
	p, err := NewPipeline(pcfg, s, logsAgentChannel, tagger, hostname, telemetry)
	if err != nil {
		pipelineError.Store(fmt.Errorf("failed to build pipeline: %w", err))
		return nil, pipelineError.Load()
	}

	return p, nil
}

// GetCollectorStatus get the collector status and error message (if there is one)
func (p *Pipeline) GetCollectorStatus() CollectorStatus {
	statusMessage, errMessage := "Failed to start", ""
	if p != nil {
		statusMessage = p.col.GetState().String()
	}
	err := pipelineError.Load()
	if err != nil {
		// If the pipeline is nil then it failed to start so we return the error.
		errMessage = err.Error()
	}
	return CollectorStatus{Status: statusMessage, ErrorMessage: errMessage}
}
