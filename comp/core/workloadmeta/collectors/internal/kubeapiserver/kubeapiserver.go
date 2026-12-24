// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

// Package kubeapiserver implements the kubeapiserver Workloadmeta collector.
package kubeapiserver

import (
	"context"
	"math"
	"sync"
	"time"

	"go.uber.org/fx"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/apimachinery/pkg/version"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"

	"github.com/DataDog/datadog-agent/comp/core/config"
	"github.com/DataDog/datadog-agent/comp/core/workloadmeta/collectors/util"
	kubernetesresourceparsers "github.com/DataDog/datadog-agent/comp/core/workloadmeta/collectors/util/kubernetes_resource_parsers"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	"github.com/DataDog/datadog-agent/pkg/clusteragent/autoscaling/autoscalinggate"
	"github.com/DataDog/datadog-agent/pkg/clusteragent/gputopologygate"
	configutils "github.com/DataDog/datadog-agent/pkg/config/utils"
	"github.com/DataDog/datadog-agent/pkg/status/health"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes/apiserver"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes/apiserver/common"
	"github.com/DataDog/datadog-agent/pkg/util/log"
	"github.com/DataDog/datadog-agent/pkg/util/retry"
)

const (
	collectorID   = "kubeapiserver"
	componentName = "workloadmeta-kubeapiserver"
	noResync      = time.Duration(0)
)

type dependencies struct {
	fx.In

	Config          config.Component
	AutoscalingGate *autoscalinggate.Gate
	// GPUTopologyGate is only provided by the Cluster Agent
	GPUTopologyGate *gputopologygate.Gate `optional:"true"`
}

// storeGenerator returns a new store specific to a given resource
type storeGenerator func(workloadmeta.Component, config.Reader, kubernetes.Interface) (*cache.Reflector, *reflectorStore)

// syncedStore is implemented by both the reflector stores and the informer
// event handler registrations, so that the startup check can wait for them.
type syncedStore interface {
	HasSynced() bool
}

func shouldHavePodStore(cfg config.Reader) bool {
	return podsRequiredAtStartup(cfg) || cfg.GetBool("autoscaling.workload.enabled")
}

// podsRequiredAtStartup returns true when some feature needs the pod store to
// be available from startup. Workload autoscaling does not. It can defer the
// start via the autoscaling gate.
func podsRequiredAtStartup(cfg config.Reader) bool {
	metadataAsTags := configutils.GetMetadataAsTags(cfg)
	return cfg.GetBool("cluster_agent.collect_kubernetes_tags") ||
		cfg.GetBool("autoscaling.cluster.spot.enabled") ||
		// The kube metadata stream sends each node the KAI PodGroups and Kueue
		// Workloads of its pods, and the autoscalers of its workloads.
		shouldHaveKAIMetadata(cfg) ||
		shouldHaveKueueMetadata(cfg) ||
		shouldHaveAutoscalerStores(cfg) ||
		len(metadataAsTags.GetPodLabelsAsTags()) > 0 ||
		len(metadataAsTags.GetPodAnnotationsAsTags()) > 0
}

func shouldHaveDeploymentStore(cfg config.Reader) bool {
	metadataAsTags := configutils.GetMetadataAsTags(cfg)
	hasDeploymentsLabelsAsTags := len(metadataAsTags.GetResourcesLabelsAsTags()["deployments.apps"]) > 0
	hasDeploymentsAnnotationsAsTags := len(metadataAsTags.GetResourcesAnnotationsAsTags()["deployments.apps"]) > 0

	return cfg.GetBool("language_detection.enabled") && cfg.GetBool("language_detection.reporting.enabled") || hasDeploymentsLabelsAsTags || hasDeploymentsAnnotationsAsTags
}

func metadataCollectionGVRs(cfg config.Reader, discoveryClient discovery.DiscoveryInterface) ([]schema.GroupVersionResource, error) {
	return getGVRsForRequestedResources(discoveryClient, resourcesWithMetadataCollectionEnabled(cfg))
}

func resourcesWithMetadataCollectionEnabled(cfg config.Reader) []string {
	resources := append(
		resourcesWithRequiredMetadataCollection(cfg),
		resourcesWithExplicitMetadataCollectionEnabled(cfg)...,
	)

	// Remove duplicates and return
	return cleanDuplicateVersions(resources)
}

// resourcesWithRequiredMetadataCollection returns the list of resources that we
// need to collect metadata from in order to make other enabled features work.
// Pods, Deployments and Nodes are excluded here because they have their own
// dedicated stores and informers in workloadmeta, and tag extraction for
// labels/annotations-as-tags reads directly from those (e.g. KindKubernetesNode)
// instead of the generic metadata store.
func resourcesWithRequiredMetadataCollection(cfg config.Reader) []string {
	// resources that we need to collect metadata from in order to make other enabled features work
	var res []string

	metadataAsTags := configutils.GetMetadataAsTags(cfg)

	for groupResource, labelsAsTags := range metadataAsTags.GetResourcesLabelsAsTags() {

		if isDedicatedGroupResource(groupResource) || len(labelsAsTags) == 0 {
			continue
		}
		requestedResource := groupResourceToGVRString(groupResource)
		if requestedResource != "" {
			res = append(res, requestedResource)
		}
	}

	for groupResource, annotationsAsTags := range metadataAsTags.GetResourcesAnnotationsAsTags() {
		if isDedicatedGroupResource(groupResource) || len(annotationsAsTags) == 0 {
			continue
		}
		requestedResource := groupResourceToGVRString(groupResource)
		if requestedResource != "" {
			res = append(res, requestedResource)
		}
	}

	for _, groupResource := range resourcesForAPMConfig(cfg) {
		requestedResource := groupResourceToGVRString(groupResource)
		if requestedResource != "" {
			res = append(res, requestedResource)
		}
	}

	for _, groupResource := range resourcesForCSIDetection(cfg) {
		requestedResource := groupResourceToGVRString(groupResource)
		if requestedResource != "" {
			res = append(res, requestedResource)
		}
	}

	return res
}

// resourcesWithExplicitMetadataCollectionEnabled returns the list of resources
// to collect metadata from according to the config options that configure
// metadata collection
// Pods, Deployments and Nodes are excluded if they have their separate stores and informers
// in order to avoid having two collectors collecting the same data.
func resourcesWithExplicitMetadataCollectionEnabled(cfg config.Reader) []string {
	if !cfg.GetBool("cluster_agent.kube_metadata_collection.enabled") {
		return nil
	}

	var resources []string
	requestedResources := cfg.GetStringSlice("cluster_agent.kube_metadata_collection.resources")
	for _, resource := range requestedResources {
		if group, _, resourceName := parseRequestedResource(resource); util.IsDedicatedResource(group, resourceName) {
			log.Debugf("skipping %s from metadata collection because a separate store is initialised in workload metadata store.", resource)
			continue
		}

		resources = append(resources, resource)
	}

	return resources
}

// resourcesForAPMConfig returns the list of resources to collect metadata from
// for the auto instrumentation configuration. Namespaces are collected in order
// to utilize namespace labels for target and remote policy matching, and to
// determine pod security policies to apply to restricted namespaces.
func resourcesForAPMConfig(cfg config.Reader) []string {
	// Both implicit and on-demand instrumentation can inject pods, so both need
	// namespace labels.
	if !cfg.GetBool("apm_config.instrumentation.enabled") && !cfg.GetBool("apm_config.instrumentation.on_demand") {
		return nil
	}

	return []string{"namespaces"}
}

// resourcesForCSIDetection returns the list of resources to collect metadata
// from for the APM auto-instrumentation library injection AutoProvider.
//
// The AutoProvider needs to know whether the Datadog CSI driver is registered
// in the cluster and has APM SSI capabilities advertised on its annotations,
// in order to choose between the CSI- and init-container-based library
// injection providers.
func resourcesForCSIDetection(cfg config.Reader) []string {
	if !cfg.GetBool("admission_controller.enabled") ||
		!cfg.GetBool("admission_controller.auto_instrumentation.enabled") {
		return nil
	}

	return []string{"csidrivers.storage.k8s.io"}
}

type collector struct {
	id                 string
	catalog            workloadmeta.AgentType
	config             config.Reader
	autoscalingGate    *autoscalinggate.Gate
	gpuTopologyGate    *gputopologygate.Gate
	startupHealthCheck *health.Handle
	deregisterOnStop   sync.Once
}

// NewCollector returns a kubeapiserver CollectorProvider that instantiates its colletor
func NewCollector(deps dependencies) (workloadmeta.CollectorProvider, error) {
	return workloadmeta.CollectorProvider{
		Collector: &collector{
			id:              collectorID,
			catalog:         workloadmeta.ClusterAgent,
			config:          deps.Config,
			autoscalingGate: deps.AutoscalingGate,
			gpuTopologyGate: deps.GPUTopologyGate,
			// Workloadmeta starts the collector in the background, and it can retry for a while.
			// Registering here keeps the cluster agent from being ready before it has started.
			startupHealthCheck: health.RegisterReadiness(componentName, health.Once),
		},
	}, nil
}

// GetFxOptions returns the FX framework options for the collector
func GetFxOptions() fx.Option {
	return fx.Provide(NewCollector)
}

func (c *collector) Start(ctx context.Context, wlmetaStore workloadmeta.Component) (err error) {
	// Start is called again after a retriable error.
	c.deregisterOnStop.Do(func() { context.AfterFunc(ctx, c.deregisterStartupHealthCheck) })
	defer func() {
		if err != nil && !retry.IsErrWillRetry(err) {
			c.deregisterStartupHealthCheck()
		}
	}()

	var objectStores []syncedStore

	apiserverClient, err := apiserver.GetAPIClient()
	if err != nil {
		return err
	}
	client := apiserverClient.InformerCl

	metadataclient, err := apiserverClient.MetadataClient()
	if err != nil {
		return err
	}

	// Initialize metadata collection informers
	gvrs, err := metadataCollectionGVRs(c.config, client.Discovery())

	if err != nil {
		log.Errorf("failed to discover Group and Version of requested resources: %v", err)
	} else {
		for _, gvr := range gvrs {
			reflector, store := newMetadataStore(wlmetaStore, c.config, metadataclient, gvr)
			// The csidrivers RBAC may be missing with older Helm charts or
			// Operators. It must not block readiness: without data, the
			// AutoProvider falls back to init containers.
			if gvr.Group != "storage.k8s.io" || gvr.Resource != "csidrivers" {
				objectStores = append(objectStores, store)
			}
			go reflector.Run(ctx.Done())
		}
	}

	nodeReflector, nodeStore := newNodeStore(wlmetaStore, c.config, client)
	objectStores = append(objectStores, nodeStore)
	go nodeReflector.Run(ctx.Done())

	warnIfGPUTopologyWithoutScheduler(c.config)
	warnIfGPUTopologyWithoutLeaderElection(c.config)
	gpuTopologyEnabled := shouldHaveGPUTopologyData(c.config)
	if gpuTopologyEnabled {
		c.gpuTopologyGate.AddStores(newGateStore(nodeStore))
	}

	// gpuTopologyPodStore is set on the GPU topology gate once every other
	// store it waits for is registered (see gputopologygate.Gate.SetPodStore).
	var gpuTopologyPodStore *reflectorStore
	if shouldHavePodStore(c.config) {
		autoscalingEnabled := c.config.GetBool("autoscaling.workload.enabled")
		lazyStart := !podsRequiredAtStartup(c.config) && autoscalingEnabled

		if lazyStart {
			// The store is intentionally not added to objectStores. It would
			// block the startup readiness check.
			go c.startPodStoreOnGate(ctx, wlmetaStore, client, newPodStore)
		} else {
			reflector, store := newPodStore(wlmetaStore, c.config, client)
			if gpuTopologyEnabled {
				// Kueue and KAI already need pods at startup, on every replica
				gpuTopologyPodStore = store
			}
			objectStores = append(objectStores, store)
			go reflector.Run(ctx.Done())
			if autoscalingEnabled {
				go c.markPodCollectionSyncedWhenReady(ctx, store)
			}
		}
	}

	if shouldHaveDeploymentStore(c.config) {
		reflector, store := newDeploymentStore(wlmetaStore, c.config, client)
		objectStores = append(objectStores, store)
		go reflector.Run(ctx.Done())
	}

	if shouldHaveKueueMetadata(c.config) {
		gvrs, err := getGVRsForRequestedResources(client.Discovery(), kueueQueueGVRStrings())
		if err != nil {
			log.Errorf("failed to discover Kueue queue resources: %v", err)
		} else {
			for _, gvr := range gvrs {
				queueType, err := kubernetesresourceparsers.QueueTypeForKueueResource(gvr.Resource)
				if err != nil {
					log.Errorf("failed to get Kueue queue type for %s: %v", gvr.Resource, err)
					continue
				}
				reflector, store, err := newKueueQueueStore(wlmetaStore, apiserverClient.DynamicInformerCl, gvr, queueType)
				if err != nil {
					log.Errorf("failed to create Kueue queue store for %s: %v", gvr.Resource, err)
					continue
				}
				objectStores = append(objectStores, store)
				go reflector.Run(ctx.Done())
			}
		}

		if gpuTopologyEnabled {
			// The GPU topology needs Topologies too. Both are probed first, so
			// that missing RBAC doesn't block readiness.
			objectStores = append(objectStores, startGPUTopologyKueueStores(ctx, wlmetaStore, client.Discovery(), apiserverClient.DynamicCl, apiserverClient.DynamicInformerCl, c.gpuTopologyGate)...)
		} else {
			gvrs, err = getGVRsForRequestedResources(client.Discovery(), kueueResourceFlavorGVRStrings())
			if err != nil {
				log.Errorf("failed to discover Kueue ResourceFlavor resources: %v", err)
			} else {
				for _, gvr := range gvrs {
					reflector, store, err := newKueueResourceFlavorStore(wlmetaStore, apiserverClient.DynamicInformerCl, gvr, false)
					if err != nil {
						log.Errorf("failed to create Kueue ResourceFlavor store for %s: %v", gvr.Resource, err)
						continue
					}
					objectStores = append(objectStores, store)
					go reflector.Run(ctx.Done())
				}
			}
		}

		gvrs, err = getGVRsForRequestedResources(client.Discovery(), kueueWorkloadGVRStrings())
		if err != nil {
			log.Errorf("failed to discover Kueue Workload resources: %v", err)
		} else {
			for _, gvr := range gvrs {
				reflector, store, err := newKueueWorkloadStore(wlmetaStore, apiserverClient.DynamicInformerCl, gvr, c.config)
				if err != nil {
					log.Errorf("failed to create Kueue Workload store for %s: %v", gvr.Resource, err)
					continue
				}
				objectStores = append(objectStores, store)
				go reflector.Run(ctx.Done())
			}
		}
	}

	if shouldHaveKAIMetadata(c.config) {
		gvrs, err := getGVRsForRequestedResources(client.Discovery(), kaiPodGroupGVRStrings())
		if err != nil {
			log.Errorf("failed to discover KAI PodGroup resources: %v", err)
		} else {
			for _, gvr := range gvrs {
				// Not added to objectStores: the PodGroups RBAC may be missing
				// with older Helm charts or Operators, and it must not block
				// readiness.
				reflector, _ := newKAIPodGroupStore(wlmetaStore, apiserverClient.DynamicInformerCl, gvr, c.config)
				go reflector.Run(ctx.Done())
			}
		}

		if gpuTopologyEnabled {
			// Probed first, so that missing RBAC is skipped with one warning.
			// Only the gpu_topology check waits for it, not the readiness.
			startGPUTopologyKAIStores(ctx, wlmetaStore, client.Discovery(), apiserverClient.DynamicCl, apiserverClient.DynamicInformerCl, c.gpuTopologyGate)
		}
	}

	if shouldHaveAutoscalerStores(c.config) {
		// Part of the readiness check, but kinds that can't be listed are
		// skipped and don't block readiness.
		objectStores = append(objectStores, startAutoscalerStores(ctx, wlmetaStore, client.Discovery(), apiserverClient.DynamicCl, apiserverClient.DynamicInformerCl)...)
	}

	if c.config.GetBool("cluster_checks.crd_collection") {
		log.Info("Enabling CRD informer for workloadmeta collector")
		handlerRegistration, err := setupCRDInformer(wlmetaStore, apiserverClient.APIExentionsInformerFactory)
		if err != nil {
			log.Errorf("failed to setup CRD informer: %v", err)
		} else {
			log.Debug("CRD informer configured for workloadmeta")
			objectStores = append(objectStores, handlerRegistration)
		}
	}
	go collectKubeCapabilities(ctx, apiserverClient.Cl.Discovery(), wlmetaStore)

	if gpuTopologyPodStore != nil {
		// Last, once the scheduler stores, started after the RBAC probes, are
		// registered: the gate isn't synced without a pod store, so it can't
		// open while a store it must wait for is still missing.
		c.gpuTopologyGate.SetPodStore(newGateStore(gpuTopologyPodStore))
	}

	go runStartupCheck(ctx, objectStores, c.startupHealthCheck)

	return nil
}

// startPodStoreOnGate blocks until the autoscaling gate is enabled or the
// context is cancelled. On gate enable, it starts the pod reflector.
func (c *collector) startPodStoreOnGate(ctx context.Context, wlmetaStore workloadmeta.Component, client kubernetes.Interface, newStore storeGenerator) {
	if !c.autoscalingGate.WaitForEnable(ctx) {
		return
	}

	log.Debug("Autoscaling gate enabled, starting workloadmeta pod reflector lazily")
	reflector, store := newStore(wlmetaStore, c.config, client)
	go reflector.Run(ctx.Done())

	c.markPodCollectionSyncedWhenReady(ctx, store)
}

func (c *collector) markPodCollectionSyncedWhenReady(ctx context.Context, store *reflectorStore) {
	if !cache.WaitForCacheSync(ctx.Done(), store.HasSynced) {
		return
	}
	c.autoscalingGate.MarkPodCollectionSynced()
}

func (c *collector) Pull(_ context.Context) error {
	return nil
}

func (c *collector) GetID() string {
	return c.id
}

func (c *collector) GetTargetCatalog() workloadmeta.AgentType {
	return c.catalog
}

var (
	// kubeCapabilitiesTimeout bounds the retries to get the cluster version and feature gates.
	kubeCapabilitiesTimeout = 15 * time.Second
	// kubeCapabilitiesBackoff is the retry policy to get the cluster version, until the collector stops.
	kubeCapabilitiesBackoff = wait.Backoff{
		Duration: 30 * time.Second,
		Factor:   2,
		Jitter:   0.1,
		Steps:    math.MaxInt32,
		Cap:      10 * time.Minute,
	}
)

func collectKubeCapabilities(ctx context.Context, discoveryCl discovery.DiscoveryInterface, wlmetaStore workloadmeta.Component) {
	var versionInfo *version.Info
	err := kubeCapabilitiesBackoff.DelayFunc().Until(ctx, true, false, func(context.Context) (bool, error) {
		var err error
		versionInfo, err = common.KubeServerVersion(discoveryCl, kubeCapabilitiesTimeout)
		if err != nil {
			log.Infof("Couldn't collect cluster version, will retry: %v", err)
			return false, nil
		}
		return true, nil
	})
	if err != nil {
		return
	}

	// Publish the version right away: feature gates need access to the API server
	// /metrics endpoint and can take until the timeout to fail.
	notifyKubeCapabilities(wlmetaStore, versionInfo, nil)

	featureGates, err := common.ClusterFeatureGates(ctx, discoveryCl, kubeCapabilitiesTimeout)
	if err != nil {
		log.Infof("Couldn't collect cluster feature gates: %v", err)
		return
	}

	wlmFeatureGates := make(map[string]workloadmeta.FeatureGate, len(featureGates))
	for name, featureGate := range featureGates {
		wlmFeatureGates[name] = workloadmeta.FeatureGate{
			Name:    featureGate.Name,
			Stage:   workloadmeta.FeatureGateStage(featureGate.Stage),
			Enabled: featureGate.Enabled,
		}
	}
	notifyKubeCapabilities(wlmetaStore, versionInfo, wlmFeatureGates)
}

func notifyKubeCapabilities(wlmetaStore workloadmeta.Component, versionInfo *version.Info, featureGates map[string]workloadmeta.FeatureGate) {
	wlmetaStore.Notify([]workloadmeta.CollectorEvent{
		{
			Type:   workloadmeta.EventTypeSet,
			Source: workloadmeta.SourceKubeAPIServer,
			Entity: &workloadmeta.KubeCapabilities{
				EntityID: workloadmeta.EntityID{
					Kind: workloadmeta.KindKubeCapabilities,
					ID:   workloadmeta.KubeCapabilitiesID,
				},
				EntityMeta: workloadmeta.EntityMeta{
					Name: workloadmeta.KubeCapabilitiesName,
				},
				Version:      versionInfo,
				FeatureGates: featureGates,
			},
		},
	})
}

func (c *collector) deregisterStartupHealthCheck() {
	if err := c.startupHealthCheck.Deregister(); err != nil {
		log.Debugf("Error de-registering the startup health check: %v", err)
	}
}

func runStartupCheck(ctx context.Context, stores []syncedStore, startupHealthCheck *health.Handle) {
	log.Infof("Starting startup health check waiting for %d k8s reflectors to sync", len(stores))

	// There is no way to ensure liveness correctly as it would need to be plugged inside the
	// inner loop of Reflector.
	// However, we add Startup when we got at least some data.

	// Checked synced, in its own scope to cleanly un-reference the syncTimer
	{
		syncTimer := time.NewTicker(time.Second)
	OUTER:
		for {
			select {
			case <-ctx.Done():
				break OUTER

			case <-syncTimer.C:
				allSynced := true
				for _, store := range stores {
					allSynced = allSynced && store.HasSynced()
				}

				if allSynced {
					break OUTER
				}
			}
		}
		syncTimer.Stop()
	}

	// Once synced, validate startup health check
	log.Infof("All (%d) K8S reflectors synced to workloadmeta", len(stores))

	// The handle starts full and the check is unhealthy until it is read.
	<-startupHealthCheck.C
}
