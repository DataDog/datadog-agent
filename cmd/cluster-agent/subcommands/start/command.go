// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build !windows && kubeapiserver

// Package start implements 'cluster-agent start'.
package start

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/DataDog/datadog-agent/cmd/agent/common"
	"github.com/DataDog/datadog-agent/cmd/agent/common/signals"
	admissioncmd "github.com/DataDog/datadog-agent/cmd/cluster-agent/admission"
	"github.com/DataDog/datadog-agent/cmd/cluster-agent/api"
	dcav1 "github.com/DataDog/datadog-agent/cmd/cluster-agent/api/v1"
	"github.com/DataDog/datadog-agent/cmd/cluster-agent/command"
	"github.com/DataDog/datadog-agent/cmd/cluster-agent/custommetrics"
	demultiplexer "github.com/DataDog/datadog-agent/comp/aggregator/demultiplexer/def"
	demultiplexerimpl "github.com/DataDog/datadog-agent/comp/aggregator/demultiplexer/impl"
	datadogclient "github.com/DataDog/datadog-agent/comp/autoscaling/datadogclient/def"
	datadogclientmodule "github.com/DataDog/datadog-agent/comp/autoscaling/datadogclient/fx"
	collector "github.com/DataDog/datadog-agent/comp/collector/collector/def"
	collectorimpl "github.com/DataDog/datadog-agent/comp/collector/collector/impl"
	"github.com/DataDog/datadog-agent/comp/core"
	agenttelemetryfx "github.com/DataDog/datadog-agent/comp/core/agenttelemetry/fx"
	autodiscovery "github.com/DataDog/datadog-agent/comp/core/autodiscovery/def"
	adfx "github.com/DataDog/datadog-agent/comp/core/autodiscovery/fx"
	"github.com/DataDog/datadog-agent/comp/core/config"
	delegatedauth "github.com/DataDog/datadog-agent/comp/core/delegatedauth/def"
	diagnose "github.com/DataDog/datadog-agent/comp/core/diagnose/def"
	diagnosefx "github.com/DataDog/datadog-agent/comp/core/diagnose/fx"
	healthprobe "github.com/DataDog/datadog-agent/comp/core/healthprobe/def"
	healthprobefx "github.com/DataDog/datadog-agent/comp/core/healthprobe/fx"
	"github.com/DataDog/datadog-agent/comp/core/hostname/hostnameimpl"
	hostnameinterface "github.com/DataDog/datadog-agent/comp/core/hostname/hostnameinterface/def"
	ipc "github.com/DataDog/datadog-agent/comp/core/ipc/def"
	ipcfx "github.com/DataDog/datadog-agent/comp/core/ipc/fx"
	log "github.com/DataDog/datadog-agent/comp/core/log/def"
	secrets "github.com/DataDog/datadog-agent/comp/core/secrets/def"
	settings "github.com/DataDog/datadog-agent/comp/core/settings/def"
	settingsfx "github.com/DataDog/datadog-agent/comp/core/settings/fx"
	"github.com/DataDog/datadog-agent/comp/core/status"
	"github.com/DataDog/datadog-agent/comp/core/status/statusimpl"
	tagger "github.com/DataDog/datadog-agent/comp/core/tagger/def"
	localTaggerfx "github.com/DataDog/datadog-agent/comp/core/tagger/fx"
	telemetry "github.com/DataDog/datadog-agent/comp/core/telemetry/def"
	workloadfilter "github.com/DataDog/datadog-agent/comp/core/workloadfilter/def"
	workloadfilterfx "github.com/DataDog/datadog-agent/comp/core/workloadfilter/fx"
	wmcatalog "github.com/DataDog/datadog-agent/comp/core/workloadmeta/collectors/catalog-clusteragent"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	workloadmetafx "github.com/DataDog/datadog-agent/comp/core/workloadmeta/fx"
	workloadmetainit "github.com/DataDog/datadog-agent/comp/core/workloadmeta/init"
	filterlistfx "github.com/DataDog/datadog-agent/comp/filterlist/fx"
	"github.com/DataDog/datadog-agent/comp/forwarder"
	defaultforwarder "github.com/DataDog/datadog-agent/comp/forwarder/defaultforwarder/def"
	eventplatform "github.com/DataDog/datadog-agent/comp/forwarder/eventplatform/def"
	eventplatformfx "github.com/DataDog/datadog-agent/comp/forwarder/eventplatform/fx"
	eventplatformreceiverimpl "github.com/DataDog/datadog-agent/comp/forwarder/eventplatformreceiver/impl"
	orchestratordef "github.com/DataDog/datadog-agent/comp/forwarder/orchestrator/def"
	orchestratorForwarderFx "github.com/DataDog/datadog-agent/comp/forwarder/orchestrator/fx"
	haagentfx "github.com/DataDog/datadog-agent/comp/haagent/fx"
	healthplatform "github.com/DataDog/datadog-agent/comp/healthplatform"
	healthplatformdef "github.com/DataDog/datadog-agent/comp/healthplatform/store/def"
	kubeactionsbundle "github.com/DataDog/datadog-agent/comp/kubeactions"
	helmactions "github.com/DataDog/datadog-agent/comp/kubeactions/helmactions/def"
	kubeactionscomp "github.com/DataDog/datadog-agent/comp/kubeactions/kubeactions/def"
	traceroute "github.com/DataDog/datadog-agent/comp/networkpath/traceroute/def"
	remotetraceroutefx "github.com/DataDog/datadog-agent/comp/networkpath/traceroute/fx-remote"
	"github.com/DataDog/datadog-agent/pkg/clusteragent/appsec"

	adproviders "github.com/DataDog/datadog-agent/comp/core/autodiscovery/providers"
	instrumentationbundle "github.com/DataDog/datadog-agent/comp/instrumentation"
	instrumentationstore "github.com/DataDog/datadog-agent/comp/instrumentation/common"
	integrations "github.com/DataDog/datadog-agent/comp/logs/integrations/def"
	metadatarunner "github.com/DataDog/datadog-agent/comp/metadata/runner/def"
	metadatarunnerfx "github.com/DataDog/datadog-agent/comp/metadata/runner/fx"
	privateactionrunner "github.com/DataDog/datadog-agent/comp/privateactionrunner/impl"
	rccomp "github.com/DataDog/datadog-agent/comp/remote-config/rcservice/def"
	rcservicefx "github.com/DataDog/datadog-agent/comp/remote-config/rcservice/fx"
	rcstatusfx "github.com/DataDog/datadog-agent/comp/remote-config/rcstatus/fx"
	rctelemetryreporterfx "github.com/DataDog/datadog-agent/comp/remote-config/rctelemetryreporter/fx"
	logscompression "github.com/DataDog/datadog-agent/comp/serializer/logscompression/def"
	logscompressionfx "github.com/DataDog/datadog-agent/comp/serializer/logscompression/fx"
	metricscompressionfx "github.com/DataDog/datadog-agent/comp/serializer/metricscompression/fx"
	"github.com/DataDog/datadog-agent/pkg/aggregator"
	"github.com/DataDog/datadog-agent/pkg/clusteragent"
	admissionpkg "github.com/DataDog/datadog-agent/pkg/clusteragent/admission"
	"github.com/DataDog/datadog-agent/pkg/clusteragent/admission/mutate/autoinstrumentation/libraryinjection"
	admissionpatch "github.com/DataDog/datadog-agent/pkg/clusteragent/admission/patch"
	apidca "github.com/DataDog/datadog-agent/pkg/clusteragent/api"
	"github.com/DataDog/datadog-agent/pkg/clusteragent/autoscaling/autoscalinggate"
	"github.com/DataDog/datadog-agent/pkg/clusteragent/autoscaling/cluster"
	clusterspot "github.com/DataDog/datadog-agent/pkg/clusteragent/autoscaling/cluster/spot"
	autoscalingrc "github.com/DataDog/datadog-agent/pkg/clusteragent/autoscaling/remoteconfig"
	"github.com/DataDog/datadog-agent/pkg/clusteragent/autoscaling/workload"
	"github.com/DataDog/datadog-agent/pkg/clusteragent/autoscaling/workload/provider"
	pkgclusterchecks "github.com/DataDog/datadog-agent/pkg/clusteragent/clusterchecks"
	"github.com/DataDog/datadog-agent/pkg/clusteragent/gputopologygate"
	"github.com/DataDog/datadog-agent/pkg/clusteragent/kubeactions"
	"github.com/DataDog/datadog-agent/pkg/clusteragent/kubeinfo"
	clusteragentMetricsStatus "github.com/DataDog/datadog-agent/pkg/clusteragent/metricsstatus"
	orchestratorStatus "github.com/DataDog/datadog-agent/pkg/clusteragent/orchestrator"
	pkgcollector "github.com/DataDog/datadog-agent/pkg/collector"
	rcclient "github.com/DataDog/datadog-agent/pkg/config/remote/client"
	commonsettings "github.com/DataDog/datadog-agent/pkg/config/settings"
	configUtils "github.com/DataDog/datadog-agent/pkg/config/utils"
	"github.com/DataDog/datadog-agent/pkg/diagnose/connectivity"
	clusterAgentFlare "github.com/DataDog/datadog-agent/pkg/flare/clusteragent"
	parDeployment "github.com/DataDog/datadog-agent/pkg/privateactionrunner/deployment"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/enrollment"
	"github.com/DataDog/datadog-agent/pkg/remoteconfig/state"
	"github.com/DataDog/datadog-agent/pkg/serializer"
	hostnameStatus "github.com/DataDog/datadog-agent/pkg/status/clusteragent/hostname"
	endpointsStatus "github.com/DataDog/datadog-agent/pkg/status/endpoints"
	"github.com/DataDog/datadog-agent/pkg/status/health"
	pkgcommon "github.com/DataDog/datadog-agent/pkg/util/common"
	"github.com/DataDog/datadog-agent/pkg/util/coredump"
	"github.com/DataDog/datadog-agent/pkg/util/defaultpaths"
	"github.com/DataDog/datadog-agent/pkg/util/fxutil"
	"github.com/DataDog/datadog-agent/pkg/util/hostname"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes/apiserver"
	apicommon "github.com/DataDog/datadog-agent/pkg/util/kubernetes/apiserver/common"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes/apiserver/controllers"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes/apiserver/leaderelection"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes/cloudprovider"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes/clustername"
	pkglog "github.com/DataDog/datadog-agent/pkg/util/log"
	"github.com/DataDog/datadog-agent/pkg/util/option"
	"github.com/DataDog/datadog-agent/pkg/version"
	ddgostatsd "github.com/DataDog/datadog-go/v5/statsd"
	"github.com/spf13/cobra"
	"go.uber.org/fx"
	v1 "k8s.io/api/core/v1"
	"k8s.io/client-go/kubernetes/scheme"
	corev1 "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/tools/record"

	doqueryactions "github.com/DataDog/datadog-agent/comp/dataobs/queryactions/def"
	doqueryactionsfx "github.com/DataDog/datadog-agent/comp/dataobs/queryactions/fx"
	dcametadata "github.com/DataDog/datadog-agent/comp/metadata/clusteragent/def"
	dcametadatafx "github.com/DataDog/datadog-agent/comp/metadata/clusteragent/fx"
	clusterchecksmetadata "github.com/DataDog/datadog-agent/comp/metadata/clusterchecks/def"
	clusterchecksmetadatafx "github.com/DataDog/datadog-agent/comp/metadata/clusterchecks/fx"

	"github.com/DataDog/datadog-agent/pkg/clusteragent/languagedetection"

	// Core checks

	corecheckLoader "github.com/DataDog/datadog-agent/pkg/collector/corechecks"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/agentprofiling"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/gputopology"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/helm"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/ksm"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/kubernetesapiserver"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/schedulerevents"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/schedulergoodput"
	"github.com/DataDog/datadog-agent/pkg/collector/python"
	proccontainers "github.com/DataDog/datadog-agent/pkg/process/util/containers"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
)

// Commands returns a slice of subcommands for the 'cluster-agent' command.
func Commands(globalParams *command.GlobalParams) []*cobra.Command {
	startCmd := &cobra.Command{
		Use:   "start",
		Short: "Start the Cluster Agent",
		Long:  `Runs Datadog Cluster agent in the foreground`,
		RunE: func(_ *cobra.Command, _ []string) error {
			// TODO: once the cluster-agent is represented as a component, and
			// not a function (start), this will use `fxutil.Run` instead of
			// `fxutil.OneShot`.
			return fxutil.OneShot(start,
				fx.Supply(globalParams),
				fx.Supply(core.BundleParams{
					ConfigParams: config.NewClusterAgentParams(globalParams.ConfFilePath, config.WithExtraConfFiles(globalParams.ExtraConfFilePath)),
					LogParams:    log.ForDaemon(command.LoggerName, "log_file", defaultpaths.GetDefaultDCALogFile()),
				}),
				core.Bundle(core.WithSecrets()),
				hostnameimpl.Module(),
				forwarder.Bundle(defaultforwarder.NewParams(defaultforwarder.WithResolvers(), defaultforwarder.WithDisableAPIKeyChecking())),
				filterlistfx.Module(),
				demultiplexerimpl.Module(demultiplexerimpl.NewDefaultParams()),
				orchestratorForwarderFx.Module(orchestratordef.NewDefaultParams()),
				eventplatformfx.Module(eventplatform.NewDefaultParams()),
				eventplatformreceiverimpl.Module(),
				// setup workloadmeta
				wmcatalog.GetCatalog(),
				workloadmetafx.Module(workloadmeta.Params{
					InitHelper: workloadmetainit.GetWorkloadmetaInit(),
					AgentType:  workloadmeta.ClusterAgent,
				}), // TODO(components): check what this must be for cluster-agent-cloudfoundry
				fx.Supply(autoscalinggate.New()),
				fx.Supply(gputopologygate.New()),
				fx.Supply(context.Background()),
				localTaggerfx.Module(),
				workloadfilterfx.Module(),
				fx.Supply(
					status.Params{
						PythonVersionGetFunc: python.GetPythonVersion,
					},
					status.NewInformationProvider(leaderelection.Provider{}),
					status.NewInformationProvider(clusteragentMetricsStatus.Provider{}),
					status.NewInformationProvider(admissionpkg.Provider{}),
					status.NewInformationProvider(endpointsStatus.Provider{}),
					status.NewInformationProvider(pkgclusterchecks.Provider{}),
					status.NewInformationProvider(orchestratorStatus.Provider{}),
					status.NewInformationProvider(workload.Provider{}),
				),
				fx.Provide(func(config config.Component, hostname hostnameinterface.Component) status.HeaderInformationProvider {
					return status.NewHeaderInformationProvider(hostnameStatus.NewProvider(config, hostname))
				}),
				fx.Provide(func(wmeta workloadmeta.Component, hostname hostnameinterface.Component) status.HeaderInformationProvider {
					return status.NewHeaderInformationProvider(kubeinfo.NewProvider(wmeta, hostname))
				}),
				// Shared by the status section below and the client built in start().
				fx.Provide(autoscalingrc.NewEndpointStatus),
				// Renders nothing unless autoscaling.endpoint.url is set.
				fx.Provide(func(config config.Component, endpointStatus *autoscalingrc.EndpointStatus) status.InformationProvider {
					return status.NewInformationProvider(autoscalingrc.NewProvider(config, endpointStatus))
				}),
				fx.Provide(func() option.Option[integrations.Component] {
					return option.None[integrations.Component]()
				}),
				agenttelemetryfx.Module(),
				healthplatform.Bundle(healthplatform.WithRemoteIssueRestoration()),

				statusimpl.Module(),
				collectorimpl.Module(),
				fx.Provide(func() option.Option[serializer.MetricSerializer] {
					return option.None[serializer.MetricSerializer]()
				}),
				adfx.Module(),
				instrumentationbundle.Bundle(),
				rcservicefx.Module(),
				rcstatusfx.Module(),
				rctelemetryreporterfx.Module(),
				fx.Provide(func(config config.Component) healthprobe.Options {
					return healthprobe.Options{
						Port:           config.GetInt("health_port"),
						LogsGoroutines: config.GetBool("log_all_goroutines_when_unhealthy"),
					}
				}),
				healthprobefx.Module(),
				fx.Provide(func(c config.Component) settings.Params {
					return settings.Params{
						Settings: map[string]settings.RuntimeSetting{
							"log_level":                      commonsettings.NewLogLevelRuntimeSetting(),
							"runtime_mutex_profile_fraction": commonsettings.NewRuntimeMutexProfileFraction(),
							"runtime_block_profile_rate":     commonsettings.NewRuntimeBlockProfileRate(),
							"internal_profiling_goroutines":  commonsettings.NewProfilingGoroutines(),
							"internal_profiling_period":      commonsettings.NewProfilingPeriod(),
							"internal_profiling":             commonsettings.NewProfilingRuntimeSetting("internal_profiling", "datadog-cluster-agent"),
						},
						Config: c,
					}
				}),
				settingsfx.Module(),
				datadogclientmodule.Module(),
				// InitSharedContainerProvider must be called before the application starts so the workloadmeta collector can be initiailized correctly.
				// Since the tagger depends on the workloadmeta collector, we can not make the tagger a dependency of workloadmeta as it would create a circular dependency.
				// TODO: (component) - once we remove the dependency of workloadmeta component from the tagger component
				// we can include the tagger as part of the workloadmeta component.
				fx.Invoke(func(wmeta workloadmeta.Component, tagger tagger.Component, filterStore workloadfilter.Component) {
					proccontainers.InitSharedContainerProvider(wmeta, tagger, filterStore)
				}),
				haagentfx.Module(),
				logscompressionfx.Module(),
				metricscompressionfx.Module(),
				diagnosefx.Module(),

				fx.Provide(func(demuxInstance demultiplexer.Component) serializer.MetricSerializer {
					return demuxInstance.Serializer()
				}),
				metadatarunnerfx.Module(),
				dcametadatafx.Module(),

				clusterchecksmetadatafx.Module(),
				doqueryactionsfx.ClusterModule(),
				ipcfx.ModuleReadWrite(),
				remotetraceroutefx.Module(),
				kubeactionsbundle.Bundle(),
			)
		},
	}

	return []*cobra.Command{startCmd}
}

func start(log log.Component,
	config config.Component,
	delegatedAuth delegatedauth.Component,
	taggerComp tagger.Component,
	telemetry telemetry.Component,
	demultiplexer demultiplexer.Component,
	epForwarder eventplatform.Component,
	filterStore workloadfilter.Component,
	wmeta workloadmeta.Component,
	ac autodiscovery.Component,
	dc option.Option[datadogclient.Component],
	secretResolver secrets.Component,
	statusComponent status.Component,
	collector collector.Component,
	rcService option.Option[rccomp.Component],
	logReceiver option.Option[integrations.Component],
	_ healthprobe.Component,
	settings settings.Component,
	compression logscompression.Component,
	datadogConfig config.Component,
	ipc ipc.Component,
	diagnoseComp diagnose.Component,
	dcametadataComp dcametadata.Component,
	hostnameGetter hostnameinterface.Component,
	clusterChecksMetadataComp clusterchecksmetadata.Component,
	_ metadatarunner.Component,
	tracerouteComp traceroute.Component,
	eventPlatform eventplatform.Component,
	healthPlatform healthplatformdef.Component,
	autoscalingGate *autoscalinggate.Gate,
	serviceTemplateStore *instrumentationstore.ServiceCheckTemplateStore,
	checkStore *instrumentationstore.CheckStore,
	apmTargetStore *instrumentationstore.APMTargetStore,
	instrHandlers instrumentationstore.Handlers,
	refreshTaggerGlobalTags option.Option[func(context.Context)],
	helmactions helmactions.Component,
	kubeActions kubeactionscomp.Component,
	autoscalingEndpointStatus *autoscalingrc.EndpointStatus,
	gpuTopologyGate *gputopologygate.Gate,
	doClusterQueryActions doqueryactions.ClusterComponent,
) error {
	stopCh := make(chan struct{})

	// The leader engine can be created while registering other subcommands, so use the
	// process-wide context shared by those commands.
	mainCtx, mainCtxCancel := pkgcommon.GetMainCtxCancel()
	defer mainCtxCancel()

	signalCh := make(chan os.Signal, 1)
	signal.Notify(signalCh, os.Interrupt, syscall.SIGTERM)

	// Starting Cluster Agent sequence
	// Initialization order is important for multiple reasons, see comments

	if err := coredump.Setup(config); err != nil {
		pkglog.Warnf("Can't setup core dumps: %v, core dumps might not be available after a crash", err)
	}

	// Setup Internal Profiling
	common.SetupInternalProfiling(settings, config, "")

	if !config.IsConfigured("api_key") {
		return errors.New("no API key configured, exiting")
	}

	// Autoscaling can read its configuration from another Datadog endpoint. It is
	// validated where the client is built: with no autoscaling product enabled
	// the setting is unused and must not fail startup.
	autoscalingEndpointConfigured := autoscalingrc.IsConfigured(config)

	// Expose the registered metrics via HTTP. /metrics must stay reachable on
	// all interfaces so the node agent can scrape cluster-agent telemetry, but
	// the pprof/expvar handlers that main.go registers on http.DefaultServeMux
	// must not: gate everything under /debug/ to loopback callers only.
	metricsMux := http.NewServeMux()
	metricsMux.Handle("/metrics", telemetry.Handler())
	debugHandler := loopbackOnly(http.DefaultServeMux)
	metricsMux.Handle("/debug", debugHandler)
	metricsMux.Handle("/debug/", debugHandler)
	metricsPort := config.GetInt("metrics_port")
	metricsServer := &http.Server{
		Addr:    fmt.Sprintf("0.0.0.0:%d", metricsPort),
		Handler: metricsMux,
	}

	go func() {
		err := metricsServer.ListenAndServe()
		if err != nil && err != http.ErrServerClosed {
			pkglog.Errorf("Error creating expvar server on port %v: %v", metricsPort, err)
		}
	}()

	// Create the Leader election engine and initialize it
	leaderelection.CreateGlobalLeaderEngine(mainCtx)
	le, err := leaderelection.GetLeaderEngine()
	if err != nil {
		return err
	}

	// Setup the leader forwarder for autoscaling failover store, language detection and cluster checks
	if config.GetBool("cluster_checks.enabled") ||
		(config.GetBool("language_detection.enabled") && config.GetBool("language_detection.reporting.enabled")) ||
		config.GetBool("autoscaling.failover.enabled") {
		apidca.NewGlobalLeaderForwarder(
			config.GetInt("cluster_agent.cmd_port"),
			config.GetInt("cluster_agent.max_leader_connections"),
		)
	}

	// Register Diagnose functions
	diagnoseCatalog := diagnose.GetCatalog()

	diagnoseCatalog.Register(diagnose.AutodiscoveryConnectivity, func(_ diagnose.Config) []diagnose.Diagnosis {
		return connectivity.DiagnoseMetadataAutodiscoveryConnectivity()
	})

	// Starting server early to ease investigations
	if err := api.StartServer(mainCtx, wmeta, taggerComp, ac, statusComponent, settings, config, ipc, diagnoseComp, dcametadataComp, clusterChecksMetadataComp, telemetry); err != nil {
		return fmt.Errorf("Error while starting agent API, exiting: %v", err)
	}

	// Getting connection to APIServer, it's done before Hostname resolution
	// as hostname resolution may call APIServer
	pkglog.Info("Waiting to obtain APIClient connection")
	apiCl, err := apiserver.WaitForAPIClient(mainCtx) // make sure we can connect to the apiserver
	if err != nil {
		return fmt.Errorf("Fatal error: Cannot connect to the apiserver: %v", err)
	}
	pkglog.Infof("Got APIClient connection")

	go kubeinfo.WarnOnUnsupportedVersion(mainCtx, wmeta)

	// Get hostname as aggregator requires hostname
	hname, err := hostname.Get(mainCtx)
	if err != nil {
		return fmt.Errorf("Error while getting hostname, exiting: %v", err)
	}
	pkglog.Infof("Hostname is: %s", hname)

	// If a cluster-agent looses the connectivity to DataDog, we still want it to remain ready so that its endpoint remains in the service because:
	// * It is still able to serve metrics to the WPA controller and
	// * The metrics reported are reported as stale so that there is no "lie" about the accuracy of the reported metrics.
	// Serving stale data is better than serving no data at all.
	demultiplexer.AddAgentStartupTelemetry(version.AgentVersion + " - Datadog Cluster Agent")

	// Create event recorder
	eventBroadcaster := record.NewBroadcaster()
	eventBroadcaster.StartLogging(pkglog.Infof)
	eventBroadcaster.StartRecordingToSink(&corev1.EventSinkImpl{Interface: apiCl.Cl.CoreV1().Events("")})
	eventRecorder := eventBroadcaster.NewRecorder(scheme.Scheme, v1.EventSource{Component: "datadog-cluster-agent"})

	if config.GetBool("instrumentation_crd_controller.enabled") {
		// Resolving this after the API client is ready also caches it for the checks
		// handler, which only reads the cached value so admission never blocks.
		useEndpointSlices := apiserver.UseEndpointSlices()
		setupInstrumentationCRDHandler(ac, checkStore, serviceTemplateStore, useEndpointSlices)
	} else {
		pkglog.Debug("DatadogInstrumentation CRD controller is disabled")
	}

	ctx := controllers.ControllerContext{
		InformerFactory:             apiCl.InformerFactory,
		APIExentionsInformerFactory: apiCl.APIExentionsInformerFactory,
		DynamicClient:               apiCl.DynamicInformerCl,
		DynamicUpdateClient:         apiCl.DynamicCl,
		DynamicInformerFactory:      apiCl.DynamicInformerFactory,
		Client:                      apiCl.InformerCl,
		IsLeaderFunc:                le.IsLeader,
		EventRecorder:               eventRecorder,
		WorkloadMeta:                wmeta,
		StopCh:                      stopCh,
		DatadogClient:               dc,
	}

	if aggErr := controllers.StartControllers(&ctx); aggErr != nil {
		for _, err := range aggErr.Errors() {
			pkglog.Warnf("Error while starting controller: %v", err)
		}
	}

	clusterName := clustername.GetRFC1123CompliantClusterName(context.TODO(), hname)
	// Generate and persist a cluster ID
	// this must be a UUID, and ideally be stable for the lifetime of a cluster,
	// so we store it in a configmap that we try and read before generating a new one.
	clusterID, err := apicommon.GetOrCreateClusterID(apiCl.Cl.CoreV1())
	if err != nil {
		pkglog.Errorf("Failed to generate or retrieve the cluster ID, err: %v", err)
	}
	if clusterID != "" {
		// Tagger may have computed static global tags before the cluster ID was available.
		if refreshTags, ok := refreshTaggerGlobalTags.Get(); ok {
			refreshTags(mainCtx)
		}
	}
	if clusterName == "" {
		if config.GetBool("autoscaling.workload.enabled") || config.GetBool("autoscaling.cluster.enabled") {
			return errors.New("Failed to start: autoscaling is enabled but no cluster name detected, exiting")
		}
		pkglog.Warn("Failed to auto-detect a Kubernetes cluster name. We recommend you set it manually via the cluster_name config option")
	}
	// determine kube distribution for that node.
	kubeDistro := cloudprovider.DCAGetName(mainCtx)

	pkglog.Infof("Cluster ID: %s, Cluster Name: %s, Kube Distribution: %s", clusterID, clusterName, kubeDistro)

	// Setup APM tracing
	if config.GetBool("cluster_agent.tracing.enabled") {
		sampleRate := config.GetFloat64("cluster_agent.tracing.sample_rate")
		if sampleRate < 0.0 || sampleRate > 1.0 {
			pkglog.Warnf("Invalid cluster_agent.tracing.sample_rate: %f (must be between 0.0 and 1.0), using default 0.1", sampleRate)
			sampleRate = 0.1
		}

		opts := []tracer.StartOption{
			tracer.WithService("datadog-cluster-agent"),
			tracer.WithServiceVersion(version.AgentVersion),
			tracer.WithSampler(tracer.NewRateSampler(sampleRate)),
			tracer.WithGlobalTag("cluster_name", clusterName),
			tracer.WithLogStartup(false),
		}
		if env := config.GetString("cluster_agent.tracing.env"); env != "" {
			opts = append(opts, tracer.WithEnv(env))
		}
		if clusterID != "" {
			opts = append(opts, tracer.WithGlobalTag("cluster_id", clusterID))
		}
		if err := tracer.Start(opts...); err != nil {
			return fmt.Errorf("failed to start APM tracing: %w", err)
		}
		pkglog.Infof("APM tracing enabled for Cluster Agent (sample_rate=%.2f)", sampleRate)
		defer tracer.Stop()
	}

	autoscalingProducts := []string{}
	if config.GetBool("autoscaling.workload.enabled") {
		autoscalingProducts = append(autoscalingProducts, state.ProductContainerAutoscalingSettings, state.ProductContainerAutoscalingValues)
	}
	if config.GetBool("autoscaling.cluster.enabled") {
		autoscalingProducts = append(autoscalingProducts, state.ProductClusterAutoscalingValues)
	}
	if autoscalingEndpointConfigured && len(autoscalingProducts) == 0 {
		log.Warnf("%s is set but no autoscaling product is enabled, so the endpoint is unused", autoscalingrc.URLSetting)
	}

	// Initialize and start remote configuration client
	var rcClient *rcclient.Client
	rcserv, isSet := rcService.Get()
	rcEnabled := configUtils.IsRemoteConfigEnabled(config)
	doClusterQueryActionsEnabled, _ := doClusterQueryActions.CheckPrerequisites(clusterID, rcEnabled && isSet)
	if rcEnabled && isSet {
		// We explicitly don't add the `ProductActionPlatformRunnerKeys` here as it will be added automatically from the subscribe call.
		// Adding it here will create a race condition where the notification can be fired before the subscription
		// preventing the PAR component to finish its startup.
		products := []string{state.ProductAgentConfig}
		if config.GetBool("admission_controller.auto_instrumentation.patcher.enabled") {
			products = append(products, state.ProductAPMTracing)
		}
		if !autoscalingEndpointConfigured {
			// Otherwise the autoscaling client below serves them.
			products = append(products, autoscalingProducts...)
		}
		if config.GetBool("kubeactions.enabled") && config.GetBool("kubeactions.remote_config.enabled") {
			products = append(products, state.ProductK8SActions)
		}
		if config.GetBool("admission_controller.auto_instrumentation.enabled") || config.GetBool("apm_config.instrumentation.enabled") {
			products = append(products, state.ProductGradualRollout)
		}
		if config.GetBool("apm_config.instrumentation.on_demand") {
			products = append(products, state.ProductApmPolicies)
		}
		if doClusterQueryActionsEnabled {
			products = append(products, state.ProductDOQueryActions)
		}

		var err error
		rcClient, err = initializeRemoteConfigClient(rcserv, config, clusterName, clusterID, products...)
		if err != nil {
			doClusterQueryActionsEnabled = false
			log.Errorf("Failed to start remote-configuration: %v", err)
		} else {
			subscribeAgentConfig(rcClient, config)
			subscribeAgentTask(rcClient, config, statusComponent, diagnoseComp, ipc)
			if doClusterQueryActionsEnabled {
				doClusterQueryActions.Subscribe(rcClient)
			}
			rcClient.Start()
			defer func() {
				rcClient.Close()
			}()
		}
	}

	// Set up check collector
	registerChecks(wmeta, taggerComp, config, statusComponent, diagnoseComp, ipc, gpuTopologyGate)
	ac.AddScheduler("check", pkgcollector.InitCheckScheduler(option.New(collector), demultiplexer, logReceiver, taggerComp, filterStore), true)

	// start the autoconfig, this will immediately run any configured check
	if err := ac.LoadAndRun(mainCtx); err != nil {
		return err
	}

	if config.GetBool("cluster_checks.enabled") {
		// Start the cluster check Autodiscovery
		var activeClusterQA doqueryactions.ClusterComponent
		if doClusterQueryActionsEnabled {
			activeClusterQA = doClusterQueryActions
		}
		clusterCheckHandler, err := setupClusterCheck(mainCtx, ac, taggerComp, healthPlatform, activeClusterQA)
		if err == nil {
			api.ModifyAPIRouter(func(r *http.ServeMux) {
				dcav1.InstallChecksEndpoints(r, clusteragent.ServerContext{ClusterCheckHandler: clusterCheckHandler})
			})
			// Set cluster checks handler in clusterchecks component
			clusterChecksMetadataComp.SetClusterHandler(clusterCheckHandler)
		} else {
			pkglog.Errorf("Error while setting up cluster check Autodiscovery, CLC API endpoints won't be available, err: %v", err)
		}
	} else {
		pkglog.Debug("Cluster check Autodiscovery disabled")
	}

	wg := sync.WaitGroup{}
	// Autoscaler Controller Goroutine
	if config.GetBool("external_metrics_provider.enabled") {
		// Start the k8s custom metrics server. This is a blocking call
		wg.Add(1)
		go func() {
			defer wg.Done()

			errServ := custommetrics.RunServer(mainCtx, apiCl, dc)
			if errServ != nil {
				pkglog.Errorf("Error in the External Metrics API Server: %v", errServ)
			}
		}()
	}

	// Autoscaling Product
	//
	// The default client unless autoscaling.endpoint.url points autoscaling at
	// another Datadog endpoint; the config retrievers consume either the same way,
	// so this holds whichever one through their subscription interface.
	var autoscalingRCClient workload.RcClient = rcClient
	// Set only when autoscaling has a client of its own, which it owns: it must
	// not poll before the retrievers have subscribed, and it has to be closed.
	var autoscalingOwnRCClient *autoscalingrc.Client
	if len(autoscalingProducts) > 0 {
		// With its own endpoint autoscaling ignores the default client, so a
		// missing one is not a reason to refuse to start. Remote configuration
		// disabled wholesale still is: an autoscaling setting must not undo it.
		if !autoscalingEndpointConfigured && rcClient == nil {
			return errors.New("Remote config is disabled or failed to initialize, remote config is a required dependency for autoscaling")
		}
		if autoscalingEndpointConfigured && !rcEnabled {
			return fmt.Errorf("%s is set but remote configuration is disabled; autoscaling cannot receive recommendations", autoscalingrc.URLSetting)
		}

		if autoscalingEndpointConfigured {
			client, err := autoscalingrc.NewClient(config, hostnameGetter.GetSafe(mainCtx), clusterName, clusterID, autoscalingProducts, autoscalingEndpointStatus)
			if err != nil {
				// No fallback: that is how a deployment ends up autoscaling on
				// another organization's data.
				return fmt.Errorf("unable to start the autoscaling configuration endpoint client: %w", err)
			}
			defer client.Close()
			autoscalingRCClient = client
			autoscalingOwnRCClient = client
		}
	}

	var pp workload.PodPatcher
	if config.GetBool("autoscaling.workload.enabled") {
		if !config.GetBool("admission_controller.enabled") {
			log.Error("Admission controller is disabled, vertical autoscaling requires the admission controller to be enabled. Vertical scaling will be disabled.")
		}

		if patcher, err := provider.StartWorkloadAutoscaling(mainCtx, clusterID, clusterName, le.IsLeader, apiCl, autoscalingRCClient, wmeta, taggerComp, demultiplexer, autoscalingGate); err == nil {
			pp = patcher
		} else {
			return fmt.Errorf("Error while starting workload autoscaling: %v", err)
		}
	}

	if config.GetBool("autoscaling.cluster.enabled") {
		if err := cluster.StartClusterAutoscaling(mainCtx, clusterID, clusterName, le.IsLeader, apiCl, autoscalingRCClient, demultiplexer); err != nil {
			return fmt.Errorf("Error while starting cluster autoscaling: %w", err)
		}
	}

	if autoscalingOwnRCClient != nil {
		// Every autoscaling config retriever has subscribed by now; an update is
		// delivered only to the listeners registered when it arrives. Mirrors how
		// the default client is started after subscribeAgentConfig.
		autoscalingOwnRCClient.Start()
	}

	var sh clusterspot.PodHandler
	if config.GetBool("autoscaling.cluster.spot.enabled") {
		if scheduler, err := clusterspot.StartSpotScheduling(mainCtx, clusterID, wmeta, apiCl, le.IsLeader, demultiplexer, taggerComp); err == nil {
			sh = scheduler
		} else {
			return fmt.Errorf("Error while starting spot scheduling: %w", err)
		}
	}

	// Kubernetes Actions (remote-config delivery path). The Private Action Runner
	// delivery path is gated separately by private_action_runner.enabled.
	var kubeactionsRetriever *kubeactions.ConfigRetriever
	if config.GetBool("kubeactions.enabled") && config.GetBool("kubeactions.remote_config.enabled") {
		if rcClient == nil {
			return errors.New("remote config is disabled or failed to initialize, remote config is a required dependency for kubeactions")
		}
		log.Infof("[KubeActions] Starting with cluster_id=%s, cluster_name=%s", clusterID, clusterName)

		if kubeactionsRetriever, err = kubeactions.Setup(mainCtx, apiCl.Cl, apiCl.DynamicCl, clusterName, clusterID, le.IsLeader, rcClient, epForwarder, demultiplexer); err != nil {
			return fmt.Errorf("Error while starting kubernetes actions: %v", err)
		}
		log.Info("Kubernetes actions subsystem started successfully")
	}

	// Compliance
	if config.GetBool("compliance_config.enabled") {
		wg.Add(1)
		go func() {
			defer wg.Done()

			if err := runCompliance(mainCtx, demultiplexer, wmeta, filterStore, apiCl, compression, le.IsLeader, secretResolver); err != nil {
				pkglog.Errorf("Error while running compliance agent: %v", err)
			}
		}()
	}

	if config.GetBool("language_detection.enabled") && config.GetBool("cluster_agent.language_detection.patcher.enabled") {
		if err = languagedetection.Start(mainCtx, le.IsLeader, wmeta, log, config); err != nil {
			log.Errorf("Cannot start language detection patcher: %v", err)
		}
	}

	if config.GetBool("appsec.proxy.enabled") && config.GetBool("cluster_agent.appsec.injector.enabled") {
		// Should be run before admissionpkg.StartControllers
		if err := appsec.Start(mainCtx, log, config, le.Subscribe); err != nil {
			log.Errorf("Cannot start appsec injector: %v", err)
		}
	} else {
		appsec.Cleanup(mainCtx, log, config, le.Subscribe)
	}

	if config.GetBool("private_action_runner.enabled") {
		drain, err := startPrivateActionRunner(mainCtx, config, delegatedAuth, hostnameGetter, rcClient, le, log, taggerComp, tracerouteComp, eventPlatform, ipc, demultiplexer, helmactions, kubeActions)
		if err != nil {
			log.Errorf("Cannot start private action runner: %v", err)
		} else {
			defer drain()
		}
	}

	var startErr error
	if config.GetBool("admission_controller.enabled") {
		if config.GetBool("admission_controller.auto_instrumentation.patcher.enabled") {
			patchCtx := admissionpatch.ControllerContext{
				LeadershipStateSubscribeFunc: le.Subscribe,
				K8sClient:                    apiCl.Cl,
				DynamicClient:                apiCl.DynamicCl,
				RcClient:                     rcClient,
				ClusterName:                  clusterName,
				ClusterID:                    clusterID,
				StopCh:                       stopCh,
			}
			if err := admissionpatch.StartControllers(patchCtx); err != nil {
				log.Errorf("Cannot start auto instrumentation patcher: %v", err)
			}
		} else {
			log.Info("Auto instrumentation patcher is disabled")
		}

		var csiDriverWatcher libraryinjection.CSIDriverWatcher
		if config.GetBool("admission_controller.auto_instrumentation.enabled") {
			csiDriverWatcher = libraryinjection.NewCSIDriverWatcher(mainCtx, wmeta)
		}

		startupCtx, stopStartupCtx := signal.NotifyContext(mainCtx, os.Interrupt, syscall.SIGTERM)
		admissionCtx := admissionpkg.ControllerContext{
			StartupCtx:                   startupCtx,
			LeadershipStateSubscribeFunc: le.Subscribe,
			SecretInformers:              apiCl.CertificateSecretInformerFactory,
			ValidatingInformers:          apiCl.WebhookConfigInformerFactory,
			MutatingInformers:            apiCl.WebhookConfigInformerFactory,
			DynamicInformer:              apiCl.DynamicInformerFactory,
			Client:                       apiCl.Cl,
			StopCh:                       stopCh,
			Demultiplexer:                demultiplexer,
			FilterStore:                  filterStore,
			InstrumentationHandlers:      instrHandlers,
			CSIDriverWatcher:             csiDriverWatcher,
			DDITargets:                   apmTargetStore,
			RcClient:                     rcClient,
		}

		// Registered before starting the controllers so that the replica isn't
		// ready until the webhook server listens.
		webhookReadiness := health.RegisterReadiness("admission-controller-webhook")
		webhooks, err := admissionpkg.StartControllers(admissionCtx, datadogConfig, wmeta, pp, sh, healthPlatform)
		interrupted := startupCtx.Err() != nil
		stopStartupCtx()
		if err != nil {
			if interrupted {
				pkglog.Infof("Admission controller startup interrupted: %v", err)
			} else {
				// No admission controller was started, and this replica could
				// otherwise become leader with nothing to rotate the certificate.
				startErr = fmt.Errorf("could not start admission controller: %w", err)
			}
		} else {
			// Set up the k8s admission webhook server
			secretsLister := apiCl.CertificateSecretInformerFactory.Core().V1().Secrets().Lister()
			server := admissioncmd.NewServer(secretsLister)

			for _, webhookConf := range webhooks {
				server.Register(webhookConf.Endpoint(), webhookConf.Name(), webhookConf.WebhookType(), webhookConf.WebhookFunc(), apiCl.DynamicCl, apiCl.Cl)
			}

			// Start the k8s admission webhook server
			wg.Add(1)
			go func() {
				defer wg.Done()

				errServ := server.Run(mainCtx, webhookReadiness)
				if errServ != nil {
					pkglog.Errorf("Error in the Admission Controller Webhook Server: %v", errServ)
				}
			}()
		}
	} else {
		pkglog.Info("Admission controller is disabled")
	}

	if startErr == nil {
		pkglog.Infof("All components started. Cluster Agent now running.")

		// Block here until we receive the interrupt signal or a stop request
		select {
		case <-signalCh:
		case <-signals.Stopper:
		}
	} else {
		pkglog.Errorf("%v, stopping the Cluster Agent", startErr)
	}

	// retrieve the agent health before stopping the components
	// GetReadyNonBlocking has a 100ms timeout to avoid blocking
	health, err := health.GetReadyNonBlocking()
	if err != nil {
		pkglog.Warnf("Cluster Agent health unknown: %s", err)
	} else if len(health.Unhealthy) > 0 {
		pkglog.Warnf("Some components were unhealthy: %v", health.Unhealthy)
	}

	// Cancel the main context to stop components
	mainCtxCancel()
	le.WaitForLeaderElection()

	// If kubeactions are enabled, stop the config retriever
	if kubeactionsRetriever != nil {
		kubeactionsRetriever.Stop()
	}

	// wait for the External Metrics Server and the Admission Webhook Server to
	// stop properly
	wg.Wait()

	close(stopCh)

	if err := metricsServer.Shutdown(context.Background()); err != nil {
		pkglog.Errorf("Error shutdowning metrics server on port %d: %v", metricsPort, err)
	}

	pkglog.Info("See ya!")
	pkglog.Flush()

	return startErr
}

// loopbackOnly serves h only for requests originating from a loopback address;
// any other client receives a 404. The check uses the transport-level
// RemoteAddr, not forwardable headers, so it cannot be spoofed by an off-host
// caller. This keeps the pprof/expvar debug handlers reachable for local
// tooling (e.g. the cluster-agent flare) while hiding them on the network.
func loopbackOnly(h http.Handler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		host, _, err := net.SplitHostPort(r.RemoteAddr)
		if err != nil {
			host = r.RemoteAddr
		}
		if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
			http.NotFound(w, r)
			return
		}
		h.ServeHTTP(w, r)
	}
}

func setupInstrumentationCRDHandler(ac autodiscovery.Component, checkStore *instrumentationstore.CheckStore, serviceTemplateStore *instrumentationstore.ServiceCheckTemplateStore, useEndpointSlices bool) {
	api.ModifyAPIRouter(func(r *http.ServeMux) {
		dcav1.InstallInstrumentationChecksEndpoints(r, checkStore)
	})

	if useEndpointSlices {
		epSlicesCRProvider, err := adproviders.NewKubeEndpointSlicesCRConfigProvider(serviceTemplateStore)
		if err != nil {
			pkglog.Warnf("Failed to create EndpointSlices CR config provider: %v", err)
		} else {
			ac.AddConfigProvider(epSlicesCRProvider, true, 10*time.Second)
		}
	}
}

func setupClusterCheck(ctx context.Context, ac autodiscovery.Component, tagger tagger.Component, healthPlatform healthplatformdef.Component, clusterQA doqueryactions.ClusterComponent) (*pkgclusterchecks.Handler, error) {
	handler, err := pkgclusterchecks.NewHandler(ac, tagger, healthPlatform)
	if err != nil {
		return nil, err
	}
	if clusterQA != nil {
		handler.SetSchedulerWrapperFactory(clusterQA.SchedulerWrapperFactory())
		handler.SetPlacementPredicate(clusterQA.PlacementPredicate())
		handler.SetRunnerChangeCallback(clusterQA.OnRunnersChanged)
		clusterQA.AttachRunnerSnapshots(handler.GetRunnerSnapshots)
	}
	go handler.Run(ctx)

	pkglog.Info("Started cluster check Autodiscovery")
	return handler, nil
}

func startPrivateActionRunner(
	ctx context.Context,
	config config.Component,
	delegatedAuth delegatedauth.Component,
	hostnameGetter hostnameinterface.Component,
	rcClient *rcclient.Client,
	le *leaderelection.LeaderEngine,
	log log.Component,
	tagger tagger.Component,
	tracerouteComp traceroute.Component,
	eventPlatform eventplatform.Component,
	ipc ipc.Component,
	demux demultiplexer.Component,
	ha helmactions.Component,
	ka kubeactionscomp.Component,
) (func(), error) {
	if err := parDeployment.EnsureSupported(config); err != nil {
		return nil, err
	}
	if rcClient == nil {
		return nil, errors.New("Remote config is disabled or failed to initialize, remote config is a required dependency for private action runner")
	}
	if !config.GetBool("leader_election") {
		return nil, errors.New("leader election is not enabled on the Cluster Agent. The private action runner needs leader election for identity coordination across replicas")
	}
	le.StartLeaderElectionRun()

	// The Cluster Agent has no local DogStatsD server, so submit PAR metrics
	// in-process directly to the demultiplexer.
	metricsClient, err := aggregator.NewStatsdDirect(demux, hostnameGetter)
	if err != nil {
		log.Warnf("Private action runner: failed to create in-process metrics client, metrics disabled: %v", err)
		metricsClient = &ddgostatsd.NoOpClient{}
	}

	// No packet capture uploader: its only user, the packet capture bundle, is
	// not registered in the Cluster Agent.
	app, err := privateactionrunner.NewPrivateActionRunner(ctx, config, delegatedAuth, hostnameGetter, rcClient, log, tagger, tracerouteComp, eventPlatform, nil, ipc, metricsClient, ha, ka, enrollment.NewIdentityStorage(config, le))
	if err != nil {
		return nil, err
	}
	// Start the private action runner asynchronously
	errChan := app.StartAsync(ctx)

	go func() {
		// We could ignore this error but it's better to log it for debugging purposes
		if err := <-errChan; err != nil {
			log.Errorf("Failed to start private action runner: %v", err)
		}
	}()
	return func() {
		if err := app.Stop(context.Background()); err != nil {
			log.Errorf("Error stopping private action runner: %v", err)
		}
	}, nil
}

func initializeRemoteConfigClient(rcService rccomp.Component, config config.Component, clusterName, clusterID string, products ...string) (*rcclient.Client, error) {
	if clusterName == "" {
		pkglog.Warn("cluster-name won't be set for remote-config client")
	}

	if clusterID == "" {
		pkglog.Warn("Error retrieving cluster ID: cluster-id won't be set for remote-config client")
	}

	rcClient, err := rcclient.NewClient(rcService,
		rcclient.WithAgent("cluster-agent", version.AgentVersion),
		rcclient.WithCluster(clusterName, clusterID),
		rcclient.WithDirectorRootOverride(config.GetString("site"), config.GetString("remote_configuration.director_root")),
		rcclient.WithProducts(products...),
		rcclient.WithPollInterval(5*time.Second),
	)
	if err != nil {
		return nil, fmt.Errorf("unable to create local remote-config client: %w", err)
	}

	return rcClient, nil
}

func registerChecks(wlm workloadmeta.Component, tagger tagger.Component, cfg config.Component, statusComponent status.Component, diagnoseComp diagnose.Component, ipc ipc.Component, gpuTopologyGate *gputopologygate.Gate) {
	corecheckLoader.RegisterCheck(kubernetesapiserver.CheckName, kubernetesapiserver.Factory(tagger))
	corecheckLoader.RegisterCheck(ksm.CheckName, ksm.Factory(tagger, nil)) // wmeta is not used in KSM when running from cluster-agent, so we can pass nil here
	corecheckLoader.RegisterCheck(helm.CheckName, helm.Factory())
	corecheckLoader.RegisterCheck(orchestrator.CheckName, orchestrator.Factory(wlm, cfg, tagger))
	corecheckLoader.RegisterCheck(schedulerevents.CheckName, schedulerevents.Factory(wlm, tagger, cfg))
	corecheckLoader.RegisterCheck(gputopology.CheckName, gputopology.Factory(wlm, tagger, cfg, gpuTopologyGate))
	corecheckLoader.RegisterCheck(schedulergoodput.CheckName, schedulergoodput.Factory(wlm, tagger, cfg))
	corecheckLoader.RegisterCheck(agentprofiling.CheckName, agentprofiling.Factory(clusterAgentFlare.NewCreator(cfg, statusComponent, diagnoseComp, ipc), cfg))
}
