// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-2021 Datadog, Inc.

//go:build kubeapiserver

// Package orchestrator is the orchestrator check of the Cluster Agent. It sends the manifests of the Kubernetes
// resources: on each run, the leader lists the objects that its watchers store and sends those that changed, then the
// deleted ones.
package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/integration"
	configcomp "github.com/DataDog/datadog-agent/comp/core/config"
	tagger "github.com/DataDog/datadog-agent/comp/core/tagger/def"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	"github.com/DataDog/datadog-agent/pkg/aggregator/sender"
	"github.com/DataDog/datadog-agent/pkg/collector/check"
	core "github.com/DataDog/datadog-agent/pkg/collector/corechecks"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/discovery"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/manifest"
	"github.com/DataDog/datadog-agent/pkg/config/helper"
	pkgconfigsetup "github.com/DataDog/datadog-agent/pkg/config/setup"
	"github.com/DataDog/datadog-agent/pkg/orchestrator"
	orchcfg "github.com/DataDog/datadog-agent/pkg/orchestrator/config"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes/apiserver"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes/clustername"
	"github.com/DataDog/datadog-agent/pkg/util/log"
	"github.com/DataDog/datadog-agent/pkg/util/option"
)

const (
	// CheckName is the name of the check
	CheckName = orchestrator.CheckName

	maximumWaitForAPIServer = 10 * time.Second
	collectionInterval      = 10 * time.Second
	defaultExtraSyncTimeout = 60 * time.Second
)

// OrchestratorInstance is the config of the orchestrator check instance.
type OrchestratorInstance struct {
	LeaderSkip bool `yaml:"skip_leader_election"`
	// Collectors lists the collected resources, by name or by group, version and name. Without any, the
	// check collects the enabled resources of the registry, or only the crd_collectors when the list is set but empty.
	// collectors:
	//   - nodes
	//   - apps/v1/deployments
	Collectors []string `yaml:"collectors"`
	// CRDCollectors lists more resources by group, version and name, like custom resources.
	// crd_collectors:
	//   - datadoghq.com/v1alpha1/datadogmetrics
	CRDCollectors           []string `yaml:"crd_collectors"`
	ExtraSyncTimeoutSeconds int      `yaml:"extra_sync_timeout_seconds"`
	// Namespace limits the namespaced resources to one namespace.
	Namespace string `yaml:"namespace"`
}

func (c *OrchestratorInstance) parse(data []byte) error {
	return yaml.Unmarshal(data, c)
}

func (c *OrchestratorInstance) selection() discovery.Selection {
	return discovery.Selection{Collectors: c.Collectors, CRDCollectors: c.CRDCollectors}
}

func (c *OrchestratorInstance) extraSyncTimeout() time.Duration {
	if c.ExtraSyncTimeoutSeconds <= 0 {
		return defaultExtraSyncTimeout
	}
	return time.Duration(c.ExtraSyncTimeoutSeconds) * time.Second
}

// OrchestratorCheck is the orchestrator check. On the leader, each run sends what its collectors return.
type OrchestratorCheck struct {
	core.CheckBase
	instance    *OrchestratorInstance
	isCLCRunner bool
	// collectors is what to collect, set by Configure, and manifests is how to send it.
	collectors *collectorSet
	manifests  *manifestSender
}

// Factory creates a new check factory
func Factory(store workloadmeta.Component, cfg configcomp.Component, tagger tagger.Component) option.Option[func() check.Check] {
	return option.New(func() check.Check {
		isCLCRunner := helper.IsCLCRunner(pkgconfigsetup.Datadog())
		manifestTagger := manifest.NewTagger(tagger)
		if isCLCRunner {
			manifestTagger = manifest.NewCLCTagger(cfg, store, tagger)
		}
		return &OrchestratorCheck{
			CheckBase:   core.NewCheckBase(CheckName),
			instance:    &OrchestratorInstance{},
			isCLCRunner: isCLCRunner,
			manifests:   newManifestSender(manifestTagger),
		}
	})
}

// Interval returns the scheduling time for the check.
func (o *OrchestratorCheck) Interval() time.Duration {
	return collectionInterval
}

// Configure configures the orchestrator check
func (o *OrchestratorCheck) Configure(senderManager sender.SenderManager, integrationConfigDigest uint64, config, initConfig integration.Data, source string, provider string) error {
	o.BuildID(integrationConfigDigest, config, initConfig)
	if err := o.CommonConfigure(senderManager, initConfig, config, source, provider); err != nil {
		return err
	}

	// The check configuration has tags on a Cluster Check Runner.
	checkTags, err := getTags(initConfig, config)
	if err != nil {
		return fmt.Errorf("could not parse tags from check config: %w", err)
	}

	orchestratorConfig := orchcfg.NewDefaultOrchestratorConfig(nil)
	if err := orchestratorConfig.Load(); err != nil {
		return err
	}
	if !orchestratorConfig.OrchestrationCollectionEnabled {
		return errors.New("orchestrator check is configured but the feature is disabled")
	}
	if orchestratorConfig.KubeClusterName == "" {
		return errors.New("orchestrator check is configured but the cluster name is empty")
	}

	if err := o.instance.parse(config); err != nil {
		_ = log.Errorc("could not parse check instance config", orchestrator.ExtraLogContext...)
		return err
	}

	clusterID, err := clustername.GetClusterID()
	if err != nil {
		return err
	}

	// Run cannot wait for the API server: there is no way to be notified of the shutdown.
	apiCtx, apiCancel := context.WithTimeout(context.Background(), maximumWaitForAPIServer)
	defer apiCancel()
	apiClient, err := apiserver.WaitForAPIClient(apiCtx)
	if err != nil {
		return err
	}

	if err := o.manifests.Configure(orchestratorConfig, checkTags, clusterID); err != nil {
		return err
	}
	o.collectors = newCollectorSet(o.instance, apiClient, discovery.NewFromAPIServer(), clusterID)
	return nil
}

// Run sends the manifests of the collected resources, on the leader.
func (o *OrchestratorCheck) Run() error {
	if leader, err := o.IsLeader(); !leader {
		o.stopLeading()
		return err
	}
	o.collectors.QueueDeletions(true)

	removed, warnings := o.collectors.Refresh()
	o.warn(warnings)

	sender, err := o.GetSender()
	if err != nil {
		return err
	}
	o.manifests.SendDeleted(sender, removed)
	o.warn(o.manifests.Send(sender, o.collectors.Sorted()))
	return nil
}

// Cancel sends the deleted objects that the check queued, and stops its collectors.
func (o *OrchestratorCheck) Cancel() {
	log.Infoc(fmt.Sprintf("Shutting down informers used by the check '%s'", o.ID()), orchestrator.ExtraLogContext...)
	// A check that failed to configure has no collectors.
	if o.collectors == nil {
		return
	}
	o.stopLeading()
	o.collectors.Stop()
}

// stopLeading sends the queued deleted objects and stops queueing them, when the check loses its leadership or stops.
func (o *OrchestratorCheck) stopLeading() {
	if !o.collectors.isQueueing() {
		return
	}
	if sender, err := o.GetSender(); err != nil {
		_ = o.Warnf("Failed to get sender: %s", err)
	} else {
		o.manifests.SendDeleted(sender, o.collectors.Sorted())
	}
	o.collectors.QueueDeletions(false)
}

func (o *OrchestratorCheck) warn(warnings []string) {
	for _, warning := range warnings {
		_ = o.Warnf("%s", warning)
	}
}

// getTags extracts tags from the configurations
func getTags(initConfig, config integration.Data) ([]string, error) {
	initCommonOptions := integration.CommonInstanceConfig{}
	if err := yaml.Unmarshal(initConfig, &initCommonOptions); err != nil {
		return nil, err
	}
	commonOptions := integration.CommonInstanceConfig{}
	if err := yaml.Unmarshal(config, &commonOptions); err != nil {
		return nil, err
	}
	return append(slices.Clone(commonOptions.Tags), initCommonOptions.Tags...), nil
}

// IsLeader checks if the orchestrator check is running on the leader node
func (o *OrchestratorCheck) IsLeader() (bool, error) {
	// A dedicated Cluster Check Runner skips the leader election when the check says so.
	if o.isCLCRunner && o.instance.LeaderSkip {
		return true, nil
	}
	if !pkgconfigsetup.Datadog().GetBool("leader_election") {
		return false, log.Errorc("Leader Election not enabled. The cluster-agent will not run the check.", orchestrator.ExtraLogContext...)
	}
	leader, err := cluster.RunLeaderElection()
	if err != nil {
		if err == apiserver.ErrNotLeader {
			log.Debugf("Not leader (leader is %q). Skipping the Orchestrator check", leader)
			return false, nil
		}
		log.Warn("Leader Election error. Not running the Orchestrator check.")
		return false, err
	}
	log.Tracef("Current leader: %q, running the Orchestrator check", leader)
	return true, nil
}
