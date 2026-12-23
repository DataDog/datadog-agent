// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build windows

// Package run implements 'agent run' (and deprecated 'agent start').
package run

import (
	"context"
	_ "expvar"         // Blank import used because this isn't directly used in this file
	_ "net/http/pprof" // Blank import used because this isn't directly used in this file

	autoexit "github.com/DataDog/datadog-agent/comp/agent/autoexit/def"
	cloudfoundrycontainer "github.com/DataDog/datadog-agent/comp/agent/cloudfoundrycontainer/def"
	expvarserver "github.com/DataDog/datadog-agent/comp/agent/expvarserver/def"
	jmxlogger "github.com/DataDog/datadog-agent/comp/agent/jmxlogger/def"
	collector "github.com/DataDog/datadog-agent/comp/collector/collector/def"
	etwfx "github.com/DataDog/datadog-agent/comp/etw/fx"
	ndmrcconfig "github.com/DataDog/datadog-agent/comp/ndm/rcconfig/def"
	networkconfigmanagement "github.com/DataDog/datadog-agent/comp/networkconfigmanagement/def"
	traceroute "github.com/DataDog/datadog-agent/comp/networkpath/traceroute/def"
	etwtracer "github.com/DataDog/datadog-agent/comp/trace/etwtracer/def"
	etwtracerimpl "github.com/DataDog/datadog-agent/comp/trace/etwtracer/fx"

	winregistry "github.com/DataDog/datadog-agent/comp/checks/winregistry/def"
	winregistryfx "github.com/DataDog/datadog-agent/comp/checks/winregistry/fx"

	"go.uber.org/fx"

	"github.com/DataDog/datadog-agent/cmd/agent/command"
	"github.com/DataDog/datadog-agent/cmd/agent/common/signals"

	// checks implemented as components
	demultiplexer "github.com/DataDog/datadog-agent/comp/aggregator/demultiplexer/def"
	agentcrashdetect "github.com/DataDog/datadog-agent/comp/checks/agentcrashdetect/def"
	agentcrashdetectfx "github.com/DataDog/datadog-agent/comp/checks/agentcrashdetect/fx"
	windowseventlog "github.com/DataDog/datadog-agent/comp/checks/windowseventlog/def"
	windowseventlogfx "github.com/DataDog/datadog-agent/comp/checks/windowseventlog/fx"
	notableeventsfx "github.com/DataDog/datadog-agent/comp/notableevents/fx"
	trapserver "github.com/DataDog/datadog-agent/comp/snmptraps/server/def"
	traceconfigdef "github.com/DataDog/datadog-agent/comp/trace/config/def"
	traceconfigfx "github.com/DataDog/datadog-agent/comp/trace/config/fx"

	// core components
	internalAPI "github.com/DataDog/datadog-agent/comp/api/api/def"
	"github.com/DataDog/datadog-agent/comp/core"
	agenttelemetry "github.com/DataDog/datadog-agent/comp/core/agenttelemetry/def"
	autodiscovery "github.com/DataDog/datadog-agent/comp/core/autodiscovery/def"
	"github.com/DataDog/datadog-agent/comp/core/config"
	"github.com/DataDog/datadog-agent/comp/core/flare"
	guidef "github.com/DataDog/datadog-agent/comp/core/gui/def"
	"github.com/DataDog/datadog-agent/comp/core/hostname/hostnameinterface/def"
	ipc "github.com/DataDog/datadog-agent/comp/core/ipc/def"
	log "github.com/DataDog/datadog-agent/comp/core/log/def"
	secrets "github.com/DataDog/datadog-agent/comp/core/secrets/def"
	settings "github.com/DataDog/datadog-agent/comp/core/settings/def"
	"github.com/DataDog/datadog-agent/comp/core/status"
	sysprobeconfig "github.com/DataDog/datadog-agent/comp/core/sysprobeconfig/def"
	sysprobeconfigimpl "github.com/DataDog/datadog-agent/comp/core/sysprobeconfig/impl"
	tagger "github.com/DataDog/datadog-agent/comp/core/tagger/def"
	telemetry "github.com/DataDog/datadog-agent/comp/core/telemetry/def"
	workloadfilter "github.com/DataDog/datadog-agent/comp/core/workloadfilter/def"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	replay "github.com/DataDog/datadog-agent/comp/dogstatsd/replay/def"
	dogstatsdServer "github.com/DataDog/datadog-agent/comp/dogstatsd/server/def"
	defaultforwarder "github.com/DataDog/datadog-agent/comp/forwarder/defaultforwarder/def"
	healthplatformdef "github.com/DataDog/datadog-agent/comp/healthplatform/store/def"
	logsAgent "github.com/DataDog/datadog-agent/comp/logs/agent/def"
	integrations "github.com/DataDog/datadog-agent/comp/logs/integrations/def"
	haagentmetadata "github.com/DataDog/datadog-agent/comp/metadata/haagent/def"
	host "github.com/DataDog/datadog-agent/comp/metadata/host/def"
	inventoryagent "github.com/DataDog/datadog-agent/comp/metadata/inventoryagent/def"
	inventorychecks "github.com/DataDog/datadog-agent/comp/metadata/inventorychecks/def"
	inventoryhost "github.com/DataDog/datadog-agent/comp/metadata/inventoryhost/def"
	packagesigning "github.com/DataDog/datadog-agent/comp/metadata/packagesigning/def"
	runner "github.com/DataDog/datadog-agent/comp/metadata/runner/def"
	metriclookbackdef "github.com/DataDog/datadog-agent/comp/metriclookback/def"
	netflowServer "github.com/DataDog/datadog-agent/comp/netflow/server/def"
	otelcollector "github.com/DataDog/datadog-agent/comp/otelcol/collector/def"
	processAgent "github.com/DataDog/datadog-agent/comp/process/agent/def"
	publishermetadatacachefx "github.com/DataDog/datadog-agent/comp/publishermetadatacache/fx"
	rcclient "github.com/DataDog/datadog-agent/comp/remote-config/rcclient/def"
	snmpscanmanager "github.com/DataDog/datadog-agent/comp/snmpscanmanager/def"
	softwareinventoryfx "github.com/DataDog/datadog-agent/comp/softwareinventory/fx"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/gpu"
	"github.com/DataDog/datadog-agent/pkg/serializer"
	"github.com/DataDog/datadog-agent/pkg/status/health"
	"github.com/DataDog/datadog-agent/pkg/util/defaultpaths"
	"github.com/DataDog/datadog-agent/pkg/util/fxutil"
	"github.com/DataDog/datadog-agent/pkg/util/option"
	"github.com/DataDog/datadog-agent/pkg/util/winutil"
	// runtime init routines
)

// StartAgentWithDefaults is a temporary way for the windows service to use startAgent.
// Starts the agent in the background and then returns.
//
// @ctxChan
//   - After starting the agent the background goroutine waits for a context from
//     this channel, then stops the agent when the context is cancelled.
//
// @extraOptions
//   - Additional fx options for the agent, e.g. core Agent-only components.
//
// Returns an error channel that can be used to wait for the agent to stop and get the result.
func StartAgentWithDefaults(ctxChan <-chan context.Context, extraOptions ...fx.Option) (<-chan error, error) {
	errChan := make(chan error)

	// run startAgent in an app, so that the log and config components get initialized
	go func() {
		err := fxutil.OneShot(func(
			log log.Component,
			config config.Component,
			flare flare.Component,
			telemetry telemetry.Component,
			sysprobeConf sysprobeconfig.Component,
			server dogstatsdServer.Component,
			_ replay.Component,
			wmeta workloadmeta.Component,
			filterStore workloadfilter.Component,
			taggerComp tagger.Component,
			ac autodiscovery.Component,
			rcclient rcclient.Component,
			_ defaultforwarder.Component,
			_ option.Option[logsAgent.Component],
			_ processAgent.Component,
			_ runner.Component,
			_ serializer.MetricSerializer,
			_ otelcollector.Component,
			demultiplexer demultiplexer.Component,
			metricLookback metriclookbackdef.Component,
			_ host.Component,
			_ inventoryagent.Component,
			_ inventoryhost.Component,
			_ haagentmetadata.Component,
			_ secrets.Component,
			invChecks inventorychecks.Component,
			logsReceiver option.Option[integrations.Component],
			_ netflowServer.Component,
			_ trapserver.Component,
			_ internalAPI.Component,
			_ packagesigning.Component,
			_ status.Component,
			collector collector.Component,
			_ cloudfoundrycontainer.Component,
			_ autoexit.Component,
			_ expvarserver.Component,
			jmxlogger jmxlogger.Component,
			settings settings.Component,
			_ option.Option[guidef.Component],
			agenttelemetryComponent agenttelemetry.Component,
			hostname hostnameinterface.Component,
			ipc ipc.Component,
			snmpScanManager snmpscanmanager.Component,
			traceroute traceroute.Component,
			healthplatformComp healthplatformdef.Component,
			ncmComp option.Option[networkconfigmanagement.Component],
			ndmDevices option.Option[ndmrcconfig.Component],
			gpuReadiness *gpu.Readiness,
			startupReadiness *health.Handle,

		) error {
			defer StopAgentWithDefaults(config, sysprobeConf)

			err := startAgent(
				log,
				flare,
				telemetry,
				server,
				wmeta,
				filterStore,
				taggerComp,
				ac,
				rcclient,
				demultiplexer,
				metricLookback,
				invChecks,
				logsReceiver,
				collector,
				config,
				sysprobeConf,
				jmxlogger,
				settings,
				agenttelemetryComponent,
				hostname,
				ipc,
				snmpScanManager,
				traceroute,
				healthplatformComp,
				ncmComp,
				ndmDevices,
				gpuReadiness,
				startupReadiness,
			)
			if err != nil {
				return err
			}

			// notify outer that startAgent finished
			errChan <- err
			// wait for context
			ctx := <-ctxChan

			// Wait for stop signal
			select {
			case <-signals.Stopper:
				log.Info("Received stop command, shutting down...")
			case <-signals.ErrorStopper:
				_ = log.Critical("The Agent has encountered an error, shutting down...")
			case <-ctx.Done():
				log.Info("Received stop from service manager, shutting down...")
			}

			return nil
		},
			// no config file path specification in this situation
			fx.Supply(core.BundleParams{
				ConfigParams:         config.NewAgentParams(""),
				SysprobeConfigParams: sysprobeconfigimpl.NewParams(),
				LogParams:            log.ForDaemon(command.LoggerName, "log_file", defaultpaths.GetDefaultLogFile()),
			}),
			getSharedFxOption(),
			getPlatformModules(),
			fx.Options(extraOptions...),
		)
		// notify caller that fx.OneShot is done
		errChan <- err
	}()

	// Wait for startAgent to complete, or for an error
	err := <-errChan
	if err != nil {
		// startAgent or fx.OneShot failed, caller does not need errChan
		return nil, err
	}

	// startAgent succeeded. provide errChan to caller so they can wait for fxutil.OneShot to stop
	return errChan, nil
}

// Re-register the ctrl handler because Go uses SetConsoleCtrlHandler and Python uses posix signal calls.
// This is only needed when using the embedded Python module.
// When Python imports the signal module, it overrides the ctrl handler set by Go and installs the Windows posix signal handler.
// Linux uses the POSIX signal handler for both Go and Python, so this is not an issue on Linux.
// As Python checks if the signal handler is not the default handler before overwritting it.
// If CPython adds a way to avoid overriding the ctrl handler, we can remove this workaround.
// If Go adds support to use the posix signal handler on Windows, we can remove this workaround.
// All calls to signal.Notify will no longer work after the Python module is started.
func reRegisterCtrlHandler(log log.Component, _ collector.Component) {
	log.Info("Re-registering Ctrl+C handler")
	err := winutil.SetConsoleCtrlHandler(func(ctrlType uint32) bool {
		switch ctrlType {
		case winutil.CtrlCEvent, winutil.CtrlBreakEvent:
			signals.Stopper <- true
		}
		return true
	}, true)
	if err != nil {
		log.Error(err)
	}
}

func getPlatformModules() fx.Option {
	return fx.Options(
		agentcrashdetectfx.Module(),
		etwtracerimpl.Module(),
		windowseventlogfx.Module(),
		winregistryfx.Module(),
		etwfx.Module(),
		traceconfigfx.Module(),
		softwareinventoryfx.Module(),
		publishermetadatacachefx.Module(),
		notableeventsfx.Module(),
		fx.Replace(traceconfigdef.Params{
			FailIfAPIKeyMissing: false,
		}),
		// Force the instantiation of the components
		fx.Invoke(func(_ agentcrashdetect.Component) {}),
		fx.Invoke(func(_ etwtracer.Component) {}),
		fx.Invoke(func(_ windowseventlog.Component) {}),
		fx.Invoke(func(_ winregistry.Component) {}),
		fx.Invoke(reRegisterCtrlHandler),
	)
}
