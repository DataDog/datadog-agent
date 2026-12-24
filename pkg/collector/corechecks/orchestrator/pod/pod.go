// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.
//go:build kubelet && kubeapiserver

// Package pod is used for the orchestrator pod check
package pod

import (
	"context"
	"errors"
	"fmt"

	"github.com/benbjohnson/clock"
	"go.uber.org/atomic"

	model "github.com/DataDog/agent-payload/v5/process"
	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/integration"
	"github.com/DataDog/datadog-agent/comp/core/config"
	tagger "github.com/DataDog/datadog-agent/comp/core/tagger/def"
	taggerutils "github.com/DataDog/datadog-agent/comp/core/tagger/utils"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	"github.com/DataDog/datadog-agent/pkg/aggregator/sender"
	"github.com/DataDog/datadog-agent/pkg/collector/check"
	core "github.com/DataDog/datadog-agent/pkg/collector/corechecks"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/manifest"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/processors"
	k8sProcessors "github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/processors/k8s"
	utilTypes "github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/util"
	"github.com/DataDog/datadog-agent/pkg/orchestrator"
	oconfig "github.com/DataDog/datadog-agent/pkg/orchestrator/config"
	"github.com/DataDog/datadog-agent/pkg/process/checks"
	"github.com/DataDog/datadog-agent/pkg/util/hostname"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes/clustername"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes/kubelet"
	"github.com/DataDog/datadog-agent/pkg/util/log"
	"github.com/DataDog/datadog-agent/pkg/util/option"
	"github.com/DataDog/datadog-agent/pkg/util/retry"
	"github.com/DataDog/datadog-agent/pkg/version"
)

// CheckName is the name of the check
const CheckName = "orchestrator_pod"

var groupID atomic.Int32

func nextGroupID() int32 {
	groupID.Add(1)
	return groupID.Load()
}

// Check doesn't need additional fields
type Check struct {
	core.CheckBase
	hostName     string
	clusterID    string
	sender       sender.Sender
	processor    *processors.Processor
	config       *oconfig.OrchestratorConfig
	systemInfo   *model.SystemInfo
	store        workloadmeta.Component
	cfg          config.Component
	tagger       tagger.Component
	agentVersion *model.AgentVersion

	// manifestBuilder builds the pod manifests in the dedicated manifest pipeline, when it is enabled.
	manifestBuilder *manifest.Builder
}

// Factory creates a new check factory
func Factory(store workloadmeta.Component, cfg config.Component, tagger tagger.Component) option.Option[func() check.Check] {
	return option.New(
		func() check.Check {
			return newCheck(store, cfg, tagger)
		},
	)
}

func newCheck(store workloadmeta.Component, cfg config.Component, tagger tagger.Component) check.Check {
	extraTags := cfg.GetStringSlice(oconfig.OrchestratorNSKey("extra_tags"))
	// A deployment that still sets the mark through orchestrator_explorer.extra_tags
	// must not emit it twice.
	extraTags = taggerutils.AppendUniqueTags(extraTags, tagger.GetInfraTags()...)
	return &Check{
		CheckBase: core.NewCheckBase(CheckName),
		config:    oconfig.NewDefaultOrchestratorConfig(extraTags),
		store:     store,
		cfg:       cfg,
		tagger:    tagger,
	}
}

// Configure the CPU check
// nil check to allow for overrides
func (c *Check) Configure(
	senderManager sender.SenderManager,
	integrationConfigDigest uint64,
	data integration.Data,
	initConfig integration.Data,
	source string,
	provider string,
) error {
	c.BuildID(integrationConfigDigest, data, initConfig)

	err := c.CommonConfigure(senderManager, initConfig, data, source, provider)
	if err != nil {
		return err
	}

	err = c.config.Load()
	if err != nil {
		return err
	}
	if !c.config.OrchestrationCollectionEnabled {
		log.Warn("orchestrator pod check is configured but the feature is disabled")
		return nil
	}
	if c.config.KubeClusterName == "" {
		return errors.New("orchestrator check is configured but the cluster name is empty")
	}

	// With manifests_only, the check sends only the manifests of the dedicated manifest pipeline.
	if c.processor == nil && !c.config.ManifestsOnly {
		c.processor = processors.NewProcessor(k8sProcessors.NewPodHandlers(c.cfg, c.store, c.tagger))
	}
	if c.manifestBuilder == nil && c.config.ManifestPipelineEnabled {
		c.manifestBuilder = manifest.NewBuilder(c.cfg, c.store, c.tagger)
	}

	if c.sender == nil {
		sender, err := c.GetSender()
		if err != nil {
			return err
		}
		c.sender = sender
	}

	if c.hostName == "" {
		hname, _ := hostname.Get(context.TODO())
		c.hostName = hname
	}

	c.systemInfo, err = checks.CollectSystemInfo()
	if err != nil {
		log.Warnf("Failed to collect system info: %s", err)
	}

	agentVersion, err := version.Agent()
	if err != nil {
		log.Warnf("Failed to get agent version: %s", err)
	}
	c.agentVersion = &model.AgentVersion{
		Major:  agentVersion.Major,
		Minor:  agentVersion.Minor,
		Patch:  agentVersion.Patch,
		Pre:    agentVersion.Pre,
		Commit: agentVersion.Commit,
	}

	return nil
}

// Run executes the check
func (c *Check) Run() error {
	if c.clusterID == "" {
		clusterID, err := clustername.GetClusterID()
		if err != nil {
			// Check if this is a temporary retry error from cluster agent client
			if retry.IsErrWillRetry(err) {
				log.Warnf("Cluster Agent not ready yet, skipping orchestrator_pod check run: %s", err)
				return nil
			}
			return err
		}
		c.clusterID = clusterID
	}

	kubeUtil, err := kubelet.GetKubeUtil()
	if err != nil {
		return err
	}

	podList, err := kubeUtil.GetRawLocalPodList(context.TODO())
	if err != nil {
		return err
	}

	groupID := nextGroupID()
	ctx := &processors.K8sProcessorContext{
		BaseProcessorContext: processors.BaseProcessorContext{
			Cfg:              c.config,
			Clock:            clock.New(),
			MsgGroupID:       groupID,
			NodeType:         orchestrator.K8sPod,
			ClusterID:        c.clusterID,
			ManifestProducer: c.manifestBuilder == nil,
			Kind:             kubernetes.PodKind,
			APIVersion:       utilTypes.PodVersion,
			CollectorGroup:   utilTypes.PodGroup,
			CollectorName:    utilTypes.PodName,
			CollectorTags:    []string{"kube_api_version:" + utilTypes.PodVersion},
			AgentVersion:     c.agentVersion,
		},
		HostName:   c.hostName,
		SystemInfo: c.systemInfo,
		GPUDevices: collectGPUDevices(c.store),
	}

	var manifestMessages []model.MessageBody
	if !c.config.ManifestsOnly {
		processResult, listed, processed := c.processor.Process(ctx, podList)
		if processed == -1 {
			return errors.New("unable to process pods: a panic occurred")
		}

		orchestrator.SetCacheStats(listed, processed, ctx.NodeType)

		c.sender.OrchestratorMetadata(processResult.MetadataMessages, c.clusterID, int(orchestrator.K8sPod))
		manifestMessages = processResult.ManifestMessages
	}
	if c.manifestBuilder != nil {
		// The dedicated manifest pipeline processes the pods again, with its own cache of sent pods.
		ctx.ManifestProducer = true
		pods := make([]manifest.Object, 0, len(podList))
		for _, pod := range podList {
			pods = append(pods, pod)
		}
		manifests, err := c.manifestBuilder.Build(ctx, pods)
		if err != nil {
			return fmt.Errorf("unable to process pod manifests: %w", err)
		}
		if c.config.ManifestsOnly {
			orchestrator.SetCacheStats(len(podList), len(manifests), ctx.NodeType)
		}
		manifestMessages = c.manifestBuilder.Messages(ctx, manifests)
	}
	c.sender.OrchestratorManifest(manifestMessages, c.clusterID)

	return nil
}
