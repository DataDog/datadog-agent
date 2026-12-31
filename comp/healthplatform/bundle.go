// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

// Package healthplatform implements the "healthplatform" bundle, providing the
// health platform component for detecting and reporting agent health issues.
//
// The health platform collects health signals from various agent components,
// persists detected issues, and forwards reports to the Datadog intake.
//
// This bundle does not depend on any other bundles. Its shared selfident
// provider optionally consumes workloadmeta's fx module when wired, to resolve
// this agent's DaemonSet/cluster identity (see
// comp/healthplatform/issueregistry/utils/selfident).
package healthplatform

import (
	"context"

	"go.uber.org/fx"

	"github.com/DataDog/datadog-agent/comp/core/config"
	log "github.com/DataDog/datadog-agent/comp/core/log/def"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	egressdef "github.com/DataDog/datadog-agent/comp/healthplatform/egress/def"
	egressfx "github.com/DataDog/datadog-agent/comp/healthplatform/egress/fx"
	forwarderfx "github.com/DataDog/datadog-agent/comp/healthplatform/forwarder/fx"
	registrydef "github.com/DataDog/datadog-agent/comp/healthplatform/issueregistry/def"
	registryfx "github.com/DataDog/datadog-agent/comp/healthplatform/issueregistry/fx"
	"github.com/DataDog/datadog-agent/comp/healthplatform/issueregistry/utils/selfident"
	admisconfig "github.com/DataDog/datadog-agent/comp/healthplatform/issues/ad-misconfiguration"
	"github.com/DataDog/datadog-agent/comp/healthplatform/issues/admissionprobe"
	"github.com/DataDog/datadog-agent/comp/healthplatform/issues/docker"
	"github.com/DataDog/datadog-agent/comp/healthplatform/issues/gpuenvironment/sysprobedata"
	"github.com/DataDog/datadog-agent/comp/healthplatform/issues/gpupodresources"
	"github.com/DataDog/datadog-agent/comp/healthplatform/issues/invalidconfig"
	"github.com/DataDog/datadog-agent/comp/healthplatform/issues/invalidsysprobeconfig"
	"github.com/DataDog/datadog-agent/comp/healthplatform/issues/logsdropped"
	"github.com/DataDog/datadog-agent/comp/healthplatform/issues/missedbytes"
	"github.com/DataDog/datadog-agent/comp/healthplatform/issues/missingclcrunners"
	"github.com/DataDog/datadog-agent/comp/healthplatform/issues/rofspermissions"
	remotehealthdef "github.com/DataDog/datadog-agent/comp/healthplatform/remotehealth/def"
	remotehealthfx "github.com/DataDog/datadog-agent/comp/healthplatform/remotehealth/fx"
	runnerdef "github.com/DataDog/datadog-agent/comp/healthplatform/runner/def"
	runnerfx "github.com/DataDog/datadog-agent/comp/healthplatform/runner/fx"
	schedulerdef "github.com/DataDog/datadog-agent/comp/healthplatform/scheduler/def"
	schedulerfx "github.com/DataDog/datadog-agent/comp/healthplatform/scheduler/fx"
	statusfx "github.com/DataDog/datadog-agent/comp/healthplatform/status/fx"
	storedef "github.com/DataDog/datadog-agent/comp/healthplatform/store/def"
	corefx "github.com/DataDog/datadog-agent/comp/healthplatform/store/fx"
	remotefx "github.com/DataDog/datadog-agent/comp/healthplatform/store/remote/fx"
	remotenoopfx "github.com/DataDog/datadog-agent/comp/healthplatform/store/remote/fx-noop"
	"github.com/DataDog/datadog-agent/pkg/util/fxutil"
)

// team: fleet-remediation

type bundleOptions struct {
	remoteModule fx.Option
}

// Option changes the components included in the Health Platform bundle.
type Option func(*bundleOptions)

// WithRemoteIssueRestoration enables restoration from the Agent Health API.
func WithRemoteIssueRestoration() Option {
	return func(options *bundleOptions) {
		options.remoteModule = remotefx.Module()
	}
}

// Bundle defines the fx options for the health platform bundle.
func Bundle(options ...Option) fxutil.BundleOptions {
	params := &bundleOptions{remoteModule: remotenoopfx.Module()}
	for _, option := range options {
		option(params)
	}

	return fxutil.Bundle(
		admissionprobe.Module(),
		docker.Module(),
		sysprobedata.Module(),
		gpupodresources.Module(),
		invalidconfig.Module(),
		invalidsysprobeconfig.Module(),
		logsdropped.Module(),
		missedbytes.Module(),
		missingclcrunners.Module(),
		rofspermissions.Module(),
		fx.Provide(newSelfIdent),
		registryfx.Module(),
		remotehealthfx.Module(),
		runnerfx.Module(),
		schedulerfx.Module(),
		forwarderfx.Module(),
		egressfx.Module(),
		params.remoteModule,
		corefx.Module(),
		statusfx.Module(),
		fx.Provide(newIssueLimits),
		fx.Invoke(bootstrapBuiltInHealthChecks),
	)
}

// autodiscoveryNewIssueLimit bounds the pending new issues of each Autodiscovery issue type, which has one issue per
// misconfigured pod or template: hosts reported up to 110 at once, where other reporters had at most 7.
const autodiscoveryNewIssueLimit = 1000

// newIssueLimits raises the bound on pending new issues for reporters whose issues grow with the workload.
func newIssueLimits() storedef.NewIssueLimitsProvider {
	return storedef.NewIssueLimitsProvider{Limits: storedef.NewIssueLimits{
		admisconfig.AnnotationIssueType: autodiscoveryNewIssueLimit,
		admisconfig.TemplateIssueType:   autodiscoveryNewIssueLimit,
	}}
}

func newSelfIdent(in struct {
	fx.In
	Wmeta workloadmeta.Component `optional:"true"`
}) *selfident.SelfIdent {
	return selfident.New(in.Wmeta)
}

// bootstrapBuiltInHealthChecks registers all built-in health checks at startup
// and forces the egress component to be instantiated (its lifecycle hooks drive the
// periodic store→intake flush).
// Once checks run in background goroutines so they do not block OnStart;
// periodic checks are registered with the scheduler.
func bootstrapBuiltInHealthChecks(
	cfg config.Component,
	logger log.Component,
	registry registrydef.Component,
	runner runnerdef.Component,
	scheduler schedulerdef.Component,
	store storedef.Component,
	_ egressdef.Component,
	_ remotehealthdef.Component,
	lc fx.Lifecycle,
) {
	if !cfg.GetBool("health_platform.enabled") {
		return
	}
	lc.Append(fx.Hook{
		OnStart: func(_ context.Context) error {
			for _, once := range registry.GetBuiltInStartupHealthChecks() {
				go func() {
					newIDs, err := runner.Run(once.Source, once.Fn)
					if err != nil {
						logger.Warnf("built-in once-check %q failed at startup: %v", once.Source, err)
						return
					}
					// Resolve any issues from this source that were active
					// (e.g. persisted from a prior run) but are no longer reported.
					newSet := make(map[string]struct{}, len(newIDs))
					for _, id := range newIDs {
						newSet[id] = struct{}{}
					}
					for _, t := range once.IssueNames {
						for _, id := range store.GetActiveIssueIDsByIssueName(t) {
							if _, still := newSet[id]; !still {
								_ = store.ResolveIssue(id)
							}
						}
					}
				}()
			}
			for _, check := range registry.GetBuiltInPeriodicHealthChecks() {
				var initialIDs []string
				for _, t := range check.IssueNames {
					initialIDs = append(initialIDs, store.GetActiveIssueIDsByIssueName(t)...)
				}
				if err := scheduler.Schedule(check.Source, check.Fn, check.Interval, initialIDs); err != nil {
					logger.Warnf("failed to schedule built-in health check %q: %v", check.Source, err)
				}
			}
			return nil
		},
	})
}
