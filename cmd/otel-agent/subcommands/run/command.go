// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build otlp

package run

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"time"

	ddgostatsd "github.com/DataDog/datadog-go/v5/statsd"
	"go.opentelemetry.io/collector/confmap"

	agentConfig "github.com/DataDog/datadog-agent/cmd/otel-agent/config"
	"github.com/DataDog/datadog-agent/cmd/otel-agent/subcommands"
	agenttelemetryfx "github.com/DataDog/datadog-agent/comp/core/agenttelemetry/fx"
	coreconfig "github.com/DataDog/datadog-agent/comp/core/config"
	configsync "github.com/DataDog/datadog-agent/comp/core/configsync/def"
	configsyncfx "github.com/DataDog/datadog-agent/comp/core/configsync/fx"
	delegatedauthnoopfx "github.com/DataDog/datadog-agent/comp/core/delegatedauth/fx-noop"
	fxinstrumentation "github.com/DataDog/datadog-agent/comp/core/fxinstrumentation/fx"
	hostnameinterface "github.com/DataDog/datadog-agent/comp/core/hostname/hostnameinterface/def"
	"github.com/DataDog/datadog-agent/comp/core/hostname/remotehostnameimpl"
	ipc "github.com/DataDog/datadog-agent/comp/core/ipc/def"
	ipcfx "github.com/DataDog/datadog-agent/comp/core/ipc/fx"
	log "github.com/DataDog/datadog-agent/comp/core/log/def"
	logfx "github.com/DataDog/datadog-agent/comp/core/log/fx"
	logtracefx "github.com/DataDog/datadog-agent/comp/core/log/fx-trace"
	pid "github.com/DataDog/datadog-agent/comp/core/pid/def"
	pidfx "github.com/DataDog/datadog-agent/comp/core/pid/fx"
	pidimpl "github.com/DataDog/datadog-agent/comp/core/pid/impl"
	secrets "github.com/DataDog/datadog-agent/comp/core/secrets/def"
	secretsfx "github.com/DataDog/datadog-agent/comp/core/secrets/fx"
	secretsnoopfx "github.com/DataDog/datadog-agent/comp/core/secrets/fx-noop"
	tagger "github.com/DataDog/datadog-agent/comp/core/tagger/def"
	taggerfx "github.com/DataDog/datadog-agent/comp/core/tagger/fx"
	remoteTaggerFx "github.com/DataDog/datadog-agent/comp/core/tagger/fx-optional-remote"
	telemetryfx "github.com/DataDog/datadog-agent/comp/core/telemetry/fx"
	workloadfilterfx "github.com/DataDog/datadog-agent/comp/core/workloadfilter/fx"
	wmcatalog "github.com/DataDog/datadog-agent/comp/core/workloadmeta/collectors/catalog-otel"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	workloadmetafx "github.com/DataDog/datadog-agent/comp/core/workloadmeta/fx"
	workloadmetainit "github.com/DataDog/datadog-agent/comp/core/workloadmeta/init"
	compdef "github.com/DataDog/datadog-agent/comp/def"
	statsd "github.com/DataDog/datadog-agent/comp/dogstatsd/statsd/def"
	statsdotel "github.com/DataDog/datadog-agent/comp/dogstatsd/statsd/otel"
	connectionsforwarder "github.com/DataDog/datadog-agent/comp/forwarder/connectionsforwarder/def"
	connectionsforwarderimpl "github.com/DataDog/datadog-agent/comp/forwarder/connectionsforwarder/impl"
	defaultforwarder "github.com/DataDog/datadog-agent/comp/forwarder/defaultforwarder/def"
	defaultforwarderfx "github.com/DataDog/datadog-agent/comp/forwarder/defaultforwarder/fx"
	defaultforwarderimpl "github.com/DataDog/datadog-agent/comp/forwarder/defaultforwarder/impl"
	"github.com/DataDog/datadog-agent/comp/forwarder/defaultforwarder/transaction"
	"github.com/DataDog/datadog-agent/comp/forwarder/orchestrator/orchestratorinterface"
	logconfig "github.com/DataDog/datadog-agent/comp/logs/agent/config"
	inventoryagentfx "github.com/DataDog/datadog-agent/comp/metadata/inventoryagent/fx"
	collectorcontribFx "github.com/DataDog/datadog-agent/comp/otelcol/collector-contrib/fx"
	collectordef "github.com/DataDog/datadog-agent/comp/otelcol/collector/def"
	collectorfx "github.com/DataDog/datadog-agent/comp/otelcol/collector/fx"
	collectorimpl "github.com/DataDog/datadog-agent/comp/otelcol/collector/impl"
	converter "github.com/DataDog/datadog-agent/comp/otelcol/converter/def"
	converterfx "github.com/DataDog/datadog-agent/comp/otelcol/converter/fx"
	logsagentpipeline "github.com/DataDog/datadog-agent/comp/otelcol/logsagentpipeline/def"
	logsagentpipelinefx "github.com/DataDog/datadog-agent/comp/otelcol/logsagentpipeline/fx"
	"github.com/DataDog/datadog-agent/comp/otelcol/otlp/components/exporter/serializerexporter"
	"github.com/DataDog/datadog-agent/comp/otelcol/otlp/components/metricsclient"
	logscompressionfx "github.com/DataDog/datadog-agent/comp/serializer/logscompression/fx"
	metricscompression "github.com/DataDog/datadog-agent/comp/serializer/metricscompression/def"
	metricscompressionfx "github.com/DataDog/datadog-agent/comp/serializer/metricscompression/fx"
	traceagentfx "github.com/DataDog/datadog-agent/comp/trace/agent/fx"
	traceagentcomp "github.com/DataDog/datadog-agent/comp/trace/agent/impl"
	zstdfx "github.com/DataDog/datadog-agent/comp/trace/compression/fx-zstd"
	traceconfigdef "github.com/DataDog/datadog-agent/comp/trace/config/def"
	traceconfigimpl "github.com/DataDog/datadog-agent/comp/trace/config/impl"
	payloadmodifierfx "github.com/DataDog/datadog-agent/comp/trace/payload-modifier/fx"
	pkgconfigenv "github.com/DataDog/datadog-agent/pkg/config/env"
	configutils "github.com/DataDog/datadog-agent/pkg/config/utils"
	"github.com/DataDog/datadog-agent/pkg/serializer"
	"github.com/DataDog/datadog-agent/pkg/trace/telemetry"
	"github.com/DataDog/datadog-agent/pkg/util/compression"
	"github.com/DataDog/datadog-agent/pkg/util/defaultpaths"
	"github.com/DataDog/datadog-agent/pkg/util/fxutil"
	utilhttp "github.com/DataDog/datadog-agent/pkg/util/http"
	"github.com/DataDog/datadog-agent/pkg/util/option"

	"go.uber.org/fx"
)

type cliParams struct {
	*subcommands.GlobalParams

	// pidfilePath contains the value of the --pidfile flag.
	pidfilePath string
}

type orchestratorinterfaceimpl struct {
	f defaultforwarder.Forwarder
}

func newOrchestratorinterfaceimpl(f defaultforwarder.Forwarder) orchestratorinterface.Component {
	return &orchestratorinterfaceimpl{
		f: f,
	}
}

func (o *orchestratorinterfaceimpl) Get() (defaultforwarder.Forwarder, bool) {
	return o.f, true
}

func (o *orchestratorinterfaceimpl) Reset() {
	o.f = nil
}

// A negative CMD_PORT is used to tell the otel-agent not to contact the core agent.
// e.g. in gateway mode
func isCmdPortNegative(cfg coreconfig.Component) bool {
	return cfg.GetInt("cmd_port") <= 0
}

func runOTelAgentCommand(ctx context.Context, params *cliParams, opts ...fx.Option) error {
	acfg, err := agentConfig.NewConfigComponent(context.Background(), params.CoreConfPath, params.ConfPaths)
	if err != nil && err != agentConfig.ErrNoDDExporter {
		return err
	}
	if !acfg.GetBool("otelcollector.enabled") {
		fmt.Println("*** OpenTelemetry Collector is not enabled, exiting application ***. Set the config option `otelcollector.enabled` or the environment variable `DD_OTELCOLLECTOR_ENABLED` at true to enable it.")
		return nil
	}

	uris := buildConfigURIs(params)

	if err == agentConfig.ErrNoDDExporter && !acfg.GetBool("otel_standalone") {
		return fxutil.Run(
			fx.Supply(uris),
			fx.Provide(func() coreconfig.Component {
				return acfg
			}),
			fx.Provide(func(_ coreconfig.Component) log.Params {
				return log.ForDaemon(params.LoggerName, "log_file", defaultpaths.GetDefaultOTelAgentLogFile())
			}),
			logfx.Module(),
			ipcfx.ModuleReadWrite(),
			configsyncfx.Module(configsync.NewParams(params.SyncTimeout, true, params.SyncOnInitTimeout)),
			pidfx.Module(),
			fx.Supply(pidimpl.NewParams(params.pidfilePath)),
			converterfx.Module(),
			fx.Provide(func(cp converter.Component, _ configsync.Component) confmap.Converter {
				return cp
			}),
			remoteTaggerFx.Module(tagger.OptionalRemoteParams{Disable: isCmdPortNegative}, tagger.NewRemoteParams()),
			fx.Provide(func(h hostnameinterface.Component) (serializerexporter.SourceProviderFunc, error) {
				return h.Get, nil
			}),
			telemetryfx.Module(),
			remotehostnameimpl.Module(),
			collectorcontribFx.Module(),
			collectorfx.ModuleNoAgent(),
			fx.Options(opts...),
			delegatedauthnoopfx.Module(),
			fx.Invoke(func(_ collectordef.Component, _ pid.Component) {
			}),
			fxinstrumentation.Module(),
		)
	}

	if acfg.GetBool("otel_standalone") {
		return fxutil.Run(
			commonAgentFxOptions(ctx, params, acfg, uris, opts...),
			standaloneAgentFxOptions(params),
		)
	}
	return fxutil.Run(
		commonAgentFxOptions(ctx, params, acfg, uris, opts...),
		connectedAgentFxOptions(params),
	)
}

// commonAgentFxOptions returns FX options shared by both standalone and connected agent modes.
func commonAgentFxOptions(ctx context.Context, params *cliParams, acfg coreconfig.Component, uris []string, opts ...fx.Option) fx.Option {
	return fx.Options(
		ForwarderBundle(),
		logtracefx.Module(),
		inventoryagentfx.Module(),
		fx.Supply(metricsclient.NewStatsdClientWrapper(&ddgostatsd.NoOpClient{})),
		fx.Provide(func(client *metricsclient.StatsdClientWrapper) statsd.Component {
			return statsdotel.NewOTelStatsd(client)
		}),
		ipcfx.ModuleReadWrite(),
		collectorfx.Module(collectorimpl.NewParams(params.BYOC)),
		collectorcontribFx.Module(),
		converterfx.Module(),
		fx.Provide(func(cp converter.Component) confmap.Converter {
			return cp
		}),
		fx.Provide(func() (coreconfig.Component, error) {
			pkgconfigenv.DetectFeatures(acfg)
			return acfg, nil
		}),
		fxutil.ProvideOptional[coreconfig.Component](),
		workloadmetafx.Module(workloadmeta.Params{
			AgentType:  workloadmeta.NodeAgent,
			InitHelper: workloadmetainit.GetWorkloadmetaInit(),
		}),
		wmcatalog.GetCatalog(),
		workloadfilterfx.Module(),
		fx.Supply(uris),
		fx.Provide(func(h hostnameinterface.Component) (serializerexporter.SourceProviderFunc, error) {
			return h.Get, nil
		}),
		fx.Provide(func(_ coreconfig.Component) log.Params {
			return log.ForDaemon(params.LoggerName, "log_file", defaultpaths.GetDefaultOTelAgentLogFile())
		}),
		fx.Provide(func() logconfig.IntakeOrigin {
			return logconfig.DDOTIntakeOrigin
		}),
		logsagentpipelinefx.Module(),
		logscompressionfx.Module(),
		metricscompressionfx.Module(),
		// For FX to provide the compression.Compressor interface (used by serializer.NewSerializer)
		// implemented by the metricsCompression.Component
		fx.Provide(func(c metricscompression.Component) compression.Compressor {
			return c
		}),
		fx.Provide(serializer.NewSerializer),
		// For FX to provide the serializer.MetricSerializer from the serializer.Serializer
		fx.Provide(func(s *serializer.Serializer) serializer.MetricSerializer {
			return s
		}),
		fx.Provide(func(h serializerexporter.SourceProviderFunc, l log.Component) (string, error) {
			hn, err := h(context.Background())
			if err != nil {
				return "", err
			}
			l.Info("Using ", "hostname", hn)
			return hn, nil
		}),

		pidfx.Module(),
		fx.Supply(pidimpl.NewParams(params.pidfilePath)),
		fx.Provide(func(c defaultforwarder.Component, cfg coreconfig.Component, l log.Component, sec secrets.Component) (defaultforwarder.Forwarder, error) {
			if serializerexporter.IsSyncForwarderEnabled() {
				eds, err := configutils.GetMultipleEndpoints(cfg)
				if err != nil {
					return nil, fmt.Errorf("building sync forwarder endpoints: %w", err)
				}
				timeout := time.Duration(cfg.GetInt("forwarder_timeout")) * time.Second
				if timeout == 0 {
					timeout = serializerexporter.LegacyForwarderTimeout
				}
				return defaultforwarderimpl.NewOTelSyncForwarder(cfg, l, sec, eds, &http.Client{
					Timeout:   timeout,
					Transport: utilhttp.CreateHTTPTransport(cfg),
				})
			}
			return defaultforwarder.Forwarder(c), nil
		}),
		fx.Provide(newOrchestratorinterfaceimpl),
		fx.Options(opts...),
		fx.Invoke(func(_ collectordef.Component, _ defaultforwarder.Forwarder, _ option.Option[logsagentpipeline.Component], _ pid.Component) {
		}),
		telemetryfx.Module(),
		fx.Provide(func(cfg traceconfigdef.Component) telemetry.TelemetryCollector {
			return telemetry.NewCollector(cfg.Object())
		}),
		zstdfx.Module(),
		// ctx is required to be supplied from here, as Windows needs to inject its own context
		// to allow the agent to work as a service.
		fx.Provide(func() context.Context { return ctx }), // fx.Supply(ctx) fails with a missing type error.
		fx.Supply(traceconfigdef.Params{FailIfAPIKeyMissing: false}),
		fx.Supply(&traceagentcomp.Params{
			CPUProfile:               "",
			MemProfile:               "",
			PIDFilePath:              "",
			DisableInternalProfiling: true,
		}),
		payloadmodifierfx.NilModule(),
		traceagentfx.Module(),
		agenttelemetryfx.Module(),
		delegatedauthnoopfx.Module(),
		fxinstrumentation.Module(),
	)
}

// standaloneAgentFxOptions returns FX options specific to standalone mode (DD_OTEL_STANDALONE=true).
// In standalone mode the otel-agent runs without a core Datadog Agent on the same host.
func standaloneAgentFxOptions(params *cliParams) fx.Option {
	return fx.Options(
		// Real secrets backend so ENC[] handles in OTel/DD config are resolved locally
		secretsfx.Module(),
		// Resolve hostname locally; no core agent to ask
		fx.Provide(newStandaloneHostname),
		// Trace config using the locally resolved hostname, since the trace config can't
		// get it from a core agent.
		// TODO: consider adding configsync.Component as an explicit dependency for traceconfig
		//       to avoid this sort of dependency tree hack.
		fx.Provide(func(ctx context.Context, params traceconfigdef.Params, cfg coreconfig.Component, taggerComp tagger.Component, ipcComp ipc.Component, h hostnameinterface.Component, lc compdef.Lifecycle, _ configsync.Component) (traceconfigdef.Component, error) {
			if err := setStandaloneTraceHostname(ctx, cfg, h); err != nil {
				return nil, err
			}
			return newTraceConfig(params, cfg, taggerComp, ipcComp, lc)
		}),
		// No on-init config sync (no core agent to sync from); periodic sync is also
		// force-disabled in agent_config.go (agent_ipc.config_refresh_interval=0 via
		// SourceAgentRuntime) so it can't be re-enabled by an env var meant for a
		// colocated core agent.
		configsyncfx.Module(configsync.NewParams(params.SyncTimeout, false, params.SyncOnInitTimeout)),
		// Local workloadmeta-backed tagger so the infraattributes processor can enrich
		// spans with K8s tags (pod, namespace, deployment, ...) without a core agent
		taggerfx.Module(),
		// Forwarder for CNM payloads assembled by the Datadog exporter. Connected mode has
		// none: the core agent's system-probe provides CNM there.
		fx.Provide(newConnectionsForwarder),
	)
}

// connectedAgentFxOptions returns FX options specific to connected mode (DD_OTEL_STANDALONE=false).
// In connected mode the otel-agent runs alongside a core Datadog Agent on the same host.
func connectedAgentFxOptions(params *cliParams) fx.Option {
	return fx.Options(
		// No local metadata runner; core agent handles host metadata
		// Noop secrets; core agent resolves ENC[] handles
		secretsnoopfx.Module(),
		// Ask core agent for hostname first, fall back to local resolution
		remotehostnameimpl.Module(),
		// Trace config getting its hostname from the core agent
		// TODO: consider adding configsync.Component as an explicit dependency for traceconfig
		//       to avoid this sort of dependency tree hack.
		fx.Provide(func(params traceconfigdef.Params, cfg coreconfig.Component, taggerComp tagger.Component, ipcComp ipc.Component, lc compdef.Lifecycle, _ configsync.Component) (traceconfigdef.Component, error) {
			return newTraceConfig(params, cfg, taggerComp, ipcComp, lc)
		}),
		// Sync config from core agent on init and periodically
		configsyncfx.Module(configsync.NewParams(params.SyncTimeout, true, params.SyncOnInitTimeout)),
		// Remote tagger proxying tag lookups to core agent
		remoteTaggerFx.Module(tagger.OptionalRemoteParams{Disable: isCmdPortNegative}, tagger.NewRemoteParams()),
	)
}

// newConnectionsForwarder builds the process-intake forwarder for CNM payloads in standalone
// mode. Its API key and site come from the Datadog exporter config. If it can't be built, a
// stand-in fails each CNM submission with the reason, so startup and other signals carry on.
func newConnectionsForwarder(lc compdef.Lifecycle, cfg coreconfig.Component, logger log.Component, secretsComp secrets.Component) connectionsforwarder.Component {
	provides, err := connectionsforwarderimpl.NewComponent(connectionsforwarderimpl.Requires{
		Lifecycle: lc,
		Config:    cfg,
		Logger:    logger,
		Secrets:   secretsComp,
	})
	if err != nil {
		// Only matters with cnm::enabled, where every submission reports it.
		logger.Debugf("Cannot create the connections forwarder for CNM payloads: %v", err)
		return unavailableForwarder{err: fmt.Errorf("connections forwarder unavailable: %w", err)}
	}
	return provides.Comp
}

// unavailableForwarder stands in for a connections forwarder that couldn't be built.
type unavailableForwarder struct{ err error }

func (f unavailableForwarder) SubmitConnectionChecks(transaction.BytesPayloads, http.Header) (chan defaultforwarder.Response, error) {
	return nil, f.err
}

// newTraceConfig creates the trace config component.
// TODO: this would be much better if we could leverage traceconfig.Module, which
// needs a new parameter to handle this.
func newTraceConfig(params traceconfigdef.Params, cfg coreconfig.Component, taggerComp tagger.Component, ipcComp ipc.Component, lc compdef.Lifecycle) (traceconfigdef.Component, error) {
	provides, err := traceconfigimpl.NewComponent(traceconfigimpl.Requires{
		Params: params,
		Config: cfg,
		Tagger: taggerComp,
		IPC:    ipcComp,
		Lc:     lc,
	})
	return provides.Comp, err
}

// ForwarderBundle returns the fx.Option for the forwarder bundle.
// TODO: cleanup the forwarder instantiation with fx.
// This is a bit of a hack because we need to enforce configsync.Component
// is passed to newForwarder to enforce the correct instantiation order. Currently, the
// new forwarder.BundleWithProvider makes a few assumptions in its generic prototype, and
// this is the current workaround to leverage it.
func ForwarderBundle() fx.Option {
	return defaultforwarderfx.ModuleWithOptionTMP(
		fx.Provide(func(_ configsync.Component) defaultforwarder.Params {
			return defaultforwarder.NewParams()
		}))
}

func buildConfigURIs(params *cliParams) []string {
	// Apply overrides
	uris := append([]string{}, params.ConfPaths...)

	// Add fleet policy config when a fleet policies directory is configured.
	// On Windows, managed procmgr children omit DD_FLEET_POLICIES_DIR from processes.d and
	// resolve the directory via registry with a stable managed-path fallback (see paths.FleetPoliciesDirForManagedProcess).
	if fleetPoliciesDir := resolveFleetPoliciesDir(); fleetPoliciesDir != "" {
		resolvedFleetPoliciesDir, err := filepath.EvalSymlinks(fleetPoliciesDir)
		if err != nil {
			if os.IsNotExist(err) {
				// Expected behavior
				fmt.Printf("Fleet policies directory does not exist: %s\n", fleetPoliciesDir)
			} else {
				fmt.Printf("Warning: failed to resolve symlinks for fleet policies dir %s: %v\n", fleetPoliciesDir, err)
			}
			resolvedFleetPoliciesDir = fleetPoliciesDir
		}

		// Make it absolute
		absFleetPoliciesDir, err := filepath.Abs(resolvedFleetPoliciesDir)
		if err != nil {
			fmt.Printf("Warning: failed to get absolute path for fleet policies dir %s: %v\n", resolvedFleetPoliciesDir, err)
			uris = append(uris, params.Sets...)
			return uris
		}

		fleetConfigPath := filepath.Join(absFleetPoliciesDir, "otel-config.yaml")

		_, err = os.Stat(fleetConfigPath)
		if err != nil && !os.IsNotExist(err) {
			fmt.Printf("Warning: failed to access fleet policy config %s: %v\n", fleetConfigPath, err)
		}

		if err == nil {
			uris = append(uris, "file:"+fleetConfigPath)
			fmt.Printf("Using fleet policy config: %s\n", fleetConfigPath)
		}

	}

	uris = append(uris, params.Sets...)

	return uris
}

// resolveFleetPoliciesDir returns DD_FLEET_POLICIES_DIR when set, otherwise a
// platform-specific fleet policies directory (registry or stable managed dir on Windows).
func resolveFleetPoliciesDir() string {
	if v := os.Getenv("DD_FLEET_POLICIES_DIR"); v != "" {
		return v
	}
	return fleetPoliciesDirFromPlatform()
}
