// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-2021 Datadog, Inc.

//go:build kubeapiserver

package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math/rand"
	"slices"
	"time"

	"go.uber.org/atomic"
	"go.yaml.in/yaml/v3"
	"k8s.io/apiextensions-apiserver/pkg/client/informers/externalversions"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	vpai "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/client/informers/externalversions"
	"k8s.io/client-go/dynamic/dynamicinformer"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/metadata/metadatainformer"
	"k8s.io/client-go/tools/cache"

	model "github.com/DataDog/agent-payload/v5/process"
	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/integration"
	configcomp "github.com/DataDog/datadog-agent/comp/core/config"
	tagger "github.com/DataDog/datadog-agent/comp/core/tagger/def"
	"github.com/DataDog/datadog-agent/comp/core/tagger/types"
	taggerutils "github.com/DataDog/datadog-agent/comp/core/tagger/utils"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	"github.com/DataDog/datadog-agent/pkg/aggregator/sender"
	"github.com/DataDog/datadog-agent/pkg/collector/check"
	"github.com/DataDog/datadog-agent/pkg/collector/check/stats"
	core "github.com/DataDog/datadog-agent/pkg/collector/corechecks"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/collectors"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/registry"
	"github.com/DataDog/datadog-agent/pkg/config/helper"
	pkgconfigsetup "github.com/DataDog/datadog-agent/pkg/config/setup"
	"github.com/DataDog/datadog-agent/pkg/orchestrator"
	orchcfg "github.com/DataDog/datadog-agent/pkg/orchestrator/config"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes/apiserver"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes/clustername"
	"github.com/DataDog/datadog-agent/pkg/util/log"
	"github.com/DataDog/datadog-agent/pkg/util/option"
	"github.com/DataDog/datadog-agent/pkg/version"
)

const (
	// CheckName is the name of the check
	CheckName = orchestrator.CheckName

	maximumWaitForAPIServer = 10 * time.Second
	collectionInterval      = 10 * time.Second
	defaultResyncInterval   = 300 * time.Second
)

// OrchestratorInstance is the config of the orchestrator check instance.
type OrchestratorInstance struct {
	LeaderSkip bool `yaml:"skip_leader_election"`
	// Collectors defines the resource type collectors.
	// Example: Enable services and nodes collectors.
	// collectors:
	//   - nodes
	//   - services
	Collectors []string `yaml:"collectors"`
	// CRDCollectors defines collectors for custom Kubernetes resource types.
	// crd_collectors:
	//   - datadoghq.com/v1alpha1/datadogmetrics
	//   - stable.example.com/v1/crontabs
	CRDCollectors           []string `yaml:"crd_collectors"`
	ExtraSyncTimeoutSeconds int      `yaml:"extra_sync_timeout_seconds"`
	Namespace               string   `yaml:"namespace"`
}

func (c *OrchestratorInstance) parse(data []byte) error {
	return yaml.Unmarshal(data, c)
}

// OrchestratorCheck wraps the config and the informers needed to run the check
type OrchestratorCheck struct {
	core.CheckBase
	orchestratorConfig          *orchcfg.OrchestratorConfig
	instance                    *OrchestratorInstance
	collectorBundle             *CollectorBundle
	wlmStore                    workloadmeta.Component
	cfg                         configcomp.Component
	tagger                      tagger.Component
	stopCh                      chan struct{}
	clusterID                   string
	groupID                     *atomic.Int32
	isCLCRunner                 bool
	resourceCounts              atomic.Pointer[map[string]int]
	apiClient                   *apiserver.APIClient
	orchestratorInformerFactory *collectors.OrchestratorInformerFactory
	agentVersion                *model.AgentVersion
	// manifests is the dedicated manifest pipeline, when it is enabled.
	manifests *manifestCollection
}

func newOrchestratorCheck(base core.CheckBase, instance *OrchestratorInstance, cfg configcomp.Component, wlmStore workloadmeta.Component, tagger tagger.Component) *OrchestratorCheck {
	agentVersion, err := version.Agent()
	if err != nil {
		log.Warnf("Failed to get agent version: %s", err)
	}

	return &OrchestratorCheck{
		CheckBase:   base,
		instance:    instance,
		wlmStore:    wlmStore,
		tagger:      tagger,
		cfg:         cfg,
		stopCh:      make(chan struct{}),
		groupID:     atomic.NewInt32(rand.Int31()),
		isCLCRunner: helper.IsCLCRunner(pkgconfigsetup.Datadog()),
		agentVersion: &model.AgentVersion{
			Major:  agentVersion.Major,
			Minor:  agentVersion.Minor,
			Patch:  agentVersion.Patch,
			Pre:    agentVersion.Pre,
			Meta:   agentVersion.Meta,
			Commit: agentVersion.Commit,
		},
	}
}

// Factory creates a new check factory
func Factory(wlm workloadmeta.Component, cfg configcomp.Component, tagger tagger.Component) option.Option[func() check.Check] {
	return option.New(func() check.Check { return newCheck(cfg, wlm, tagger) })
}

func newCheck(cfg configcomp.Component, wlm workloadmeta.Component, tagger tagger.Component) check.Check {
	return newOrchestratorCheck(
		core.NewCheckBase(CheckName),
		&OrchestratorInstance{},
		cfg,
		wlm,
		tagger,
	)
}

// Interval returns the scheduling time for the check.
func (o *OrchestratorCheck) Interval() time.Duration {
	return collectionInterval
}

// Configure configures the orchestrator check
func (o *OrchestratorCheck) Configure(senderManager sender.SenderManager, integrationConfigDigest uint64, config, initConfig integration.Data, source string, provider string) error {
	o.BuildID(integrationConfigDigest, config, initConfig)

	err := o.CommonConfigure(senderManager, initConfig, config, source, provider)
	if err != nil {
		return err
	}

	// Retrieves tags on the check config (applicable when scheduled on CLC)
	checkConfigExtraTags, err := getTags(initConfig, config)
	if err != nil {
		return fmt.Errorf("could not parse tags from check config: %w", err)
	}

	// Retrieves tags from the tagger (applicable when scheduled on DCA)
	taggerExtraTags, err := o.tagger.GlobalTags(types.LowCardinality)
	if err != nil {
		return fmt.Errorf("could not get global tags from tagger: %w", err)
	}

	extraTags := make([]string, 0, len(checkConfigExtraTags)+len(taggerExtraTags))
	extraTags = append(extraTags, checkConfigExtraTags...)
	extraTags = append(extraTags, taggerExtraTags...)

	// On a Cluster Check Runner the dispatched check configuration can already
	// carry the mark, so append it only when it is absent.
	extraTags = taggerutils.AppendUniqueTags(extraTags, o.tagger.GetInfraTags()...)

	o.orchestratorConfig = orchcfg.NewDefaultOrchestratorConfig(extraTags)

	err = o.orchestratorConfig.Load()
	if err != nil {
		return err
	}

	if !o.orchestratorConfig.OrchestrationCollectionEnabled {
		return errors.New("orchestrator check is configured but the feature is disabled")
	}
	if o.orchestratorConfig.KubeClusterName == "" {
		return errors.New("orchestrator check is configured but the cluster name is empty")
	}

	// load instance level config
	err = o.instance.parse(config)
	if err != nil {
		_ = log.Errorc("could not parse check instance config", orchestrator.ExtraLogContext...)
		return err
	}

	o.clusterID, err = clustername.GetClusterID()
	if err != nil {
		return err
	}

	// Reuse the common API Server client to share the cache
	// Due to how init is done, we cannot use GetAPIClient in `Run()` method
	// So we are waiting for a reasonable amount of time here in case.
	// We cannot wait forever as there's no way to be notified of shutdown
	apiCtx, apiCancel := context.WithTimeout(context.Background(), maximumWaitForAPIServer)
	defer apiCancel()

	o.apiClient, err = apiserver.WaitForAPIClient(apiCtx)
	if err != nil {
		return err
	}

	o.orchestratorInformerFactory = newInformerFactory(o.orchestratorConfig, o.apiClient, o.instance.Namespace)

	// With manifests_only, the bundle sends nothing, so the check does not create it.
	if !o.orchestratorConfig.ManifestsOnly {
		o.collectorBundle = NewCollectorBundle(o)
	}
	if o.orchestratorConfig.ManifestPipelineEnabled {
		log.Infoc("Sending manifests from the dedicated manifest pipeline", orchestrator.ExtraLogContext...)
		deps := registry.Dependencies{Config: o.cfg, Store: o.wlmStore, Tagger: o.tagger}
		o.manifests = newManifestCollection(o, newCollectorRunConfig(o), deps)
	}

	return nil
}

// Run runs the orchestrator check
func (o *OrchestratorCheck) Run() error {
	defer o.updateResourceCounts()

	o.refreshInfraTags()

	if ok, err := o.IsLeader(); !ok {
		o.disableDeletions()
		return err
	}

	o.enableDeletions()

	if o.collectorBundle != nil {
		o.collectorBundle.RefreshDiscovery()

		// Initialize collectors
		o.collectorBundle.Initialize()
	}

	// access serializer
	sender, err := o.GetSender()
	if err != nil {
		return err
	}

	// Run all collectors.
	if o.collectorBundle != nil {
		o.collectorBundle.Run(sender)
	}
	if o.manifests != nil {
		o.manifests.Run(sender)
	}

	return nil
}

// startedInformer is an informer that the check runs, and the name of what it stores.
type startedInformer struct {
	resource string
	informer cache.SharedInformer
}

// updateResourceCounts is part of the run because the next one can start informers while the stats are read.
func (o *OrchestratorCheck) updateResourceCounts() {
	// Both pipelines can use the same informers.
	informers := map[cache.Store]startedInformer{}
	if o.collectorBundle != nil {
		maps.Copy(informers, o.collectorBundle.startedInformers)
	}
	if o.manifests != nil {
		maps.Copy(informers, o.manifests.startedInformers)
	}
	counts := map[string]int{}
	unsynced := map[string]bool{}
	for store, started := range informers {
		// Before the count, which could be partial otherwise.
		unsynced[started.resource] = unsynced[started.resource] || !started.informer.HasSynced()
		// Custom resources of several groups can have the same name.
		counts[started.resource] += len(store.ListKeys())
	}
	maps.DeleteFunc(counts, func(resource string, _ int) bool { return unsynced[resource] })
	o.resourceCounts.Store(&counts)
}

// GetSenderStats returns the stats from the last run of the check, with the number of objects in its informers.
func (o *OrchestratorCheck) GetSenderStats() (stats.SenderStats, error) {
	senderStats, err := o.CheckBase.GetSenderStats()
	if counts := o.resourceCounts.Load(); counts != nil {
		senderStats.ResourceCounts = *counts
	}
	return senderStats, err
}

// enableDeletions starts queueing the deleted resources in the pipelines that send them.
func (o *OrchestratorCheck) enableDeletions() {
	// Enable terminated resource bundle to start buffering terminated resources
	if o.collectorBundle != nil {
		o.collectorBundle.EnableTerminatedResourceBundle()
	}
	if o.manifests != nil {
		o.manifests.startLeading()
	}
}

// disableDeletions sends the queued deleted resources and stops queueing them, when the check loses its leadership or
// stops.
func (o *OrchestratorCheck) disableDeletions() {
	if o.collectorBundle != nil {
		o.collectorBundle.GetTerminatedResourceBundle().Disable()
	}
	if o.manifests != nil {
		o.manifests.stopLeading()
	}
}

// refreshInfraTags adds the infrastructure mode tags to the payload tags when
// they were not available at Configure time. On a Cluster Check Runner they come
// from the Cluster Agent's tagger stream, which can connect after the check is
// configured.
//
// Other goroutines read the tags in two places: the manifest buffer, which only
// runs inside a collector bundle run and so never overlaps this call, and the
// terminated resource flush that Cancel triggers, which the bundle lock covers.
// The dedicated manifest pipeline has the same flush and its own lock.
func (o *OrchestratorCheck) refreshInfraTags() {
	infraTags := o.tagger.GetInfraTags()
	missing := slices.ContainsFunc(infraTags, func(tag string) bool {
		return !slices.Contains(o.orchestratorConfig.ExtraTags, tag)
	})
	if !missing {
		return
	}

	update := func() {
		o.orchestratorConfig.ExtraTags = taggerutils.AppendUniqueTags(o.orchestratorConfig.ExtraTags, infraTags...)
	}
	locked := update
	if o.manifests != nil {
		locked = func() { o.manifests.WithLock(update) }
	}
	if o.collectorBundle != nil {
		o.collectorBundle.GetTerminatedResourceBundle().withLock(locked)
	} else {
		locked()
	}
	log.Infoc(fmt.Sprintf("Adding infrastructure mode tags %v to orchestrator payloads", infraTags), orchestrator.ExtraLogContext...)
}

// Cancel cancels the orchestrator check
func (o *OrchestratorCheck) Cancel() {
	log.Infoc(fmt.Sprintf("Shutting down informers used by the check '%s'", o.ID()), orchestrator.ExtraLogContext...)
	close(o.stopCh)
	// flush and disable terminated resource bundle
	if o.collectorBundle != nil {
		o.collectorBundle.GetTerminatedResourceBundle().Disable()
	}
	if o.manifests != nil {
		o.manifests.Cancel()
	}
}

// newInformerFactory returns the informers of the check. With the dedicated manifest pipeline, they are dynamic
// informers that store the objects like the typed ones, and that both pipelines share.
func newInformerFactory(cfg *orchcfg.OrchestratorConfig, apiClient *apiserver.APIClient, namespace string) *collectors.OrchestratorInformerFactory {
	if !cfg.ManifestPipelineEnabled {
		return getOrchestratorInformerFactory(apiClient, namespace)
	}
	clients := collectors.InformerClients{Dynamic: apiClient.DynamicInformerCl, Metadata: apiClient.MetadataInformerCl}
	return &collectors.OrchestratorInformerFactory{Shared: collectors.NewSharedInformers(clients, namespace, defaultResyncInterval)}
}

func getOrchestratorInformerFactory(apiClient *apiserver.APIClient, namespace string) *collectors.OrchestratorInformerFactory {
	unassignedPodsTweakListOptions := func(options *metav1.ListOptions) {
		options.FieldSelector = fields.OneTermEqualSelector("spec.nodeName", "").String()
	}
	helmReleasesTweakListOptions := func(options *metav1.ListOptions) {
		options.LabelSelector = registry.HelmReleaseLabelSelector
	}

	of := &collectors.OrchestratorInformerFactory{
		InformerFactory:              informers.NewSharedInformerFactoryWithOptions(apiClient.InformerCl, defaultResyncInterval, informers.WithNamespace(namespace)),
		CRDInformerFactory:           externalversions.NewSharedInformerFactory(apiClient.CRDInformerClient, defaultResyncInterval),
		DynamicInformerFactory:       dynamicinformer.NewFilteredDynamicSharedInformerFactory(apiClient.DynamicInformerCl, defaultResyncInterval, namespace, nil),
		VPAInformerFactory:           vpai.NewSharedInformerFactoryWithOptions(apiClient.VPAInformerClient, defaultResyncInterval, vpai.WithNamespace(namespace)),
		UnassignedPodInformerFactory: informers.NewSharedInformerFactoryWithOptions(apiClient.InformerCl, defaultResyncInterval, informers.WithNamespace(namespace), informers.WithTweakListOptions(unassignedPodsTweakListOptions)),
	}
	of.ClusterDynamicInformerFactory = of.DynamicInformerFactory
	if namespace != "" {
		of.ClusterDynamicInformerFactory = dynamicinformer.NewDynamicSharedInformerFactory(apiClient.DynamicInformerCl, defaultResyncInterval)
	}
	of.HelmReleaseConfigMapInformerFactory = informers.NewSharedInformerFactoryWithOptions(apiClient.InformerCl, defaultResyncInterval, informers.WithNamespace(namespace), informers.WithTweakListOptions(helmReleasesTweakListOptions))
	of.SecretMetadataInformerFactory = metadatainformer.NewFilteredSharedInformerFactory(apiClient.MetadataInformerCl, defaultResyncInterval, namespace, nil)

	// When enabled, Helm release ConfigMaps are reported by the Helm release collector, with their data.
	var configMapTweakListOptions metadatainformer.TweakListOptionsFunc
	if pkgconfigsetup.Datadog().GetBool("orchestrator_explorer.helm_releases.configmaps.enabled") {
		configMapTweakListOptions = func(options *metav1.ListOptions) {
			options.LabelSelector = registry.NonHelmReleaseLabelSelector
		}
	}
	of.ConfigMapMetadataInformerFactory = metadatainformer.NewFilteredSharedInformerFactory(apiClient.MetadataInformerCl, defaultResyncInterval, namespace, configMapTweakListOptions)

	return of
}

// getTags extracts tags from the configurations
func getTags(initConfig, config integration.Data) ([]string, error) {
	initCommonOptions := integration.CommonInstanceConfig{}
	err := yaml.Unmarshal(initConfig, &initCommonOptions)
	if err != nil {
		return nil, err
	}

	commonOptions := integration.CommonInstanceConfig{}
	err = yaml.Unmarshal(config, &commonOptions)
	if err != nil {
		return nil, err
	}

	var tags []string
	if commonOptions.Tags != nil {
		tags = append(tags, commonOptions.Tags...)
	}
	if initCommonOptions.Tags != nil {
		tags = append(tags, initCommonOptions.Tags...)
	}

	return tags, nil
}

// IsLeader checks if the orchestrator check is running on the leader node
func (o *OrchestratorCheck) IsLeader() (bool, error) {
	// If the check is configured as a cluster check, the cluster check worker needs to skip the leader election section.
	// we also do a safety check for dedicated runners to avoid trying the leader election
	if o.isCLCRunner && o.instance.LeaderSkip {
		return true, nil
	}

	// Only run if Leader Election is enabled.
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
