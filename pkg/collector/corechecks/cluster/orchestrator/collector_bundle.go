// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

//nolint:revive // TODO(CAPP) Fix revive linter
package orchestrator

import (
	"context"
	"expvar"
	"fmt"
	"slices"
	"sync/atomic"
	"time"

	"k8s.io/apiextensions-apiserver/pkg/apihelpers"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8sdiscovery "k8s.io/client-go/discovery"
	"k8s.io/client-go/tools/cache"

	telemetryimpl "github.com/DataDog/datadog-agent/comp/core/telemetry/impl"
	"github.com/DataDog/datadog-agent/pkg/aggregator/sender"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/collectors"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/collectors/inventory"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/collectors/k8s"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/collectors/sources"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/discovery"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/registry"
	utilTypes "github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/util"
	pkgconfigsetup "github.com/DataDog/datadog-agent/pkg/config/setup"
	"github.com/DataDog/datadog-agent/pkg/orchestrator"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes/apiserver"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

const (
	defaultExtraSyncTimeout = 60 * time.Second
	defaultMaximumCRDs      = 100
	maxDiscoveryRetryDelay  = 15 * time.Minute
)

var (
	skippedResourcesExpVars = expvar.NewMap("orchestrator-skipped-resources")

	tlmSkippedResources = telemetryimpl.GetCompatComponent().NewCounter("orchestrator", "skipped_resources", []string{"name"}, "Skipped resources in orchestrator check")
)

// CollectorBundle is a container for a group of collectors. It provides a way
// to easily run them all.
type CollectorBundle struct {
	check                 *OrchestratorCheck
	collectors            []k8s.Collector
	collectedGroups       map[string]struct{}
	discoverCollectors    bool
	discoveryRetrier      *retrier
	extraSyncTimeout      time.Duration
	inventory             *inventory.CollectorInventory
	stopCh                chan struct{}
	runCfg                *collectors.CollectorRunConfig
	manifestBuffer        *ManifestBuffer
	collectorDiscovery    *discovery.DiscoveryCollector
	activatedCollectors   map[string]struct{}
	initializedCollectors map[string]struct{}
	// startedInformers makes sure an informer shared by several collectors is started once.
	// It is keyed by the informer store because client-go typed informer factories return a
	// new wrapper around the same shared informer on each Informer() call.
	startedInformers map[cache.Store]struct{}
	// unsyncedInformers has the informers that did not sync in time, by collector. They keep loading.
	unsyncedInformers        map[apiserver.InformerName]cache.SharedInformer
	terminatedResourceBundle *TerminatedResourceBundle
	// crdsChanged is set by the CRD informer when a CRD of a collected group starts serving new versions.
	crdsChanged atomic.Bool
}

// NewCollectorBundle creates a new bundle from the check configuration.
//
// If collectors are declared in the check instance configuration then it'll
// only select those. This needs to match what is found in
// https://github.com/kubernetes/kube-state-metrics/blob/09539977815728349522b58154d800e4b517ec9c/internal/store/builder.go#L176-L206
// in order to share/split easily the collector configuration with the KSM core
// check.
//
// If that's not the case then it'll select all available collectors that are
// marked as stable.
func NewCollectorBundle(chk *OrchestratorCheck) *CollectorBundle {
	runCfg := newCollectorRunConfig(chk)
	terminatedResourceRunCfg := &collectors.CollectorRunConfig{
		K8sCollectorRunConfig: runCfg.K8sCollectorRunConfig,
		ClusterID:             runCfg.ClusterID,
		Config:                runCfg.Config,
		MsgGroupRef:           runCfg.MsgGroupRef,
		AgentVersion:          runCfg.AgentVersion,
		TerminatedResources:   true,
	}

	manifestBuffer := NewManifestBuffer(chk)
	terminatedResourceBundle := NewTerminatedResourceBundle(chk, terminatedResourceRunCfg, manifestBuffer)

	bundle := &CollectorBundle{
		discoverCollectors:       chk.orchestratorConfig.CollectorDiscoveryEnabled,
		check:                    chk,
		inventory:                inventory.NewCollectorInventory(chk.cfg, chk.wlmStore, chk.tagger),
		runCfg:                   runCfg,
		stopCh:                   chk.stopCh,
		manifestBuffer:           manifestBuffer,
		collectorDiscovery:       discovery.NewDiscoveryCollectorForInventory(),
		discoveryRetrier:         newRetrier(collectionInterval, maxDiscoveryRetryDelay),
		activatedCollectors:      map[string]struct{}{},
		initializedCollectors:    map[string]struct{}{},
		startedInformers:         map[cache.Store]struct{}{},
		unsyncedInformers:        map[apiserver.InformerName]cache.SharedInformer{},
		terminatedResourceBundle: terminatedResourceBundle,
	}

	bundle.prepare()

	return bundle
}

// newCollectorRunConfig returns the run configuration of the collectors of a check.
func newCollectorRunConfig(chk *OrchestratorCheck) *collectors.CollectorRunConfig {
	return &collectors.CollectorRunConfig{
		K8sCollectorRunConfig: collectors.K8sCollectorRunConfig{
			APIClient:                   chk.apiClient,
			OrchestratorInformerFactory: chk.orchestratorInformerFactory,
			Namespace:                   chk.instance.Namespace,
		},
		ClusterID:    chk.clusterID,
		Config:       chk.orchestratorConfig,
		MsgGroupRef:  chk.groupID,
		AgentVersion: chk.agentVersion,
	}
}

// prepare initializes the collector bundle internals before it can be used.
func (cb *CollectorBundle) prepare() {
	cb.prepareExtraSyncTimeout()
	cb.prepareCollectedGroups()

	if _, err := cb.collectorDiscovery.Refresh(); !cb.isDiscoveryComplete() {
		cb.discoveryRetrier.Fail(err)
		_ = cb.check.Warnf("Kubernetes API discovery failed, skipping %d check run(s) before retrying: %s", cb.discoveryRetrier.RunsToSkip(), err)
	}

	cb.prepareCollectors()
}

// prepareCollectors selects the bundle collectors and merges them with the ones selected before.
func (cb *CollectorBundle) prepareCollectors() {
	previous := cb.collectors
	cb.collectors = nil
	cb.activatedCollectors = map[string]struct{}{}

	cb.selectCollectors()
	cb.mergeCollectors(previous)
}

// selectCollectors fills the bundle collector list.
func (cb *CollectorBundle) selectCollectors() {
	// we still need to collect non crd resources except if otherwise configured
	if ok := cb.importCRDCollectorsFromCheckConfig(); ok {
		if cb.skipImportingDefaultCollectors() {
			return
		}
	}

	defer cb.importBuiltinCollectors()

	if ok := cb.importCollectorsFromCheckConfig(); ok {
		return
	}
	if ok := cb.importCollectorsFromDiscovery(); ok {
		return
	}

	cb.importCollectorsFromInventory()
}

// mergeCollectors merges the newly selected collectors into the ones selected before, which take precedence. A newly
// selected collector is dropped when one selected before collects the same group and resource, whatever their
// versions.
func (cb *CollectorBundle) mergeCollectors(previous []k8s.Collector) {
	if len(previous) == 0 {
		return
	}

	previousByResourceKey := make(map[string]struct{}, len(previous))
	for _, collector := range previous {
		previousByResourceKey[collectorResourceKey(collector)] = struct{}{}
	}

	merged := slices.Clone(previous)
	for _, collector := range cb.collectors {
		if _, found := previousByResourceKey[collectorResourceKey(collector)]; !found {
			merged = append(merged, collector)
		}
	}

	cb.collectors = merged
}

// skipImportingDefaultCollectors skips importing the default collectors if the collector list is explicitly set to an
// empty string. Example:
/*
init_config:
instances:
  - collectors: []
    crd_collectors:
      - datadoghq.com/v1alpha1/datadogmetrics
*/
func (cb *CollectorBundle) skipImportingDefaultCollectors() bool {
	return cb.check.instance.Collectors != nil && len(cb.check.instance.Collectors) == 0
}

// addCollectorFromConfig appends a collector to the bundle based on the
// collector name specified in the check configuration.
//
// ## Normal Groups
// The following configuration keys are accepted:
//   - <collector_name> (e.g "cronjobs")
//   - <apigroup_and_version>/<collector_name> (e.g. "batch/v1/cronjobs")
//
// ## CRDs
// The following configuration keys are accepted:
//   - <apigroup_and_version>/<collector_name> (e.g. "batch/v1/cronjobs")
func (cb *CollectorBundle) addCollectorFromConfig(collectorName string, isCRD bool) {
	var (
		collector k8s.Collector
		err       error
	)

	groupVersion, resource := utilTypes.SplitCollectorName(collectorName)

	if isCRD {
		if groupVersion == "" {
			_ = cb.check.Warnf("Unsupported crd collector definition: %s. Definition needs to be of <apigroup_and_version>/<collector_name> (e.g. \"batch/v1/cronjobs\")", collectorName)
			return
		}

		if cb.skipResources(groupVersion, resource) {
			return
		}

		if c, _ := cb.inventory.CollectorForVersion(resource, groupVersion); c != nil {
			_ = cb.check.Warnf("Ignoring CRD collector %s: use builtin collection instead", collectorName)

			return
		}
		collector, err = cb.collectorDiscovery.VerifyForCRDInventory(resource, groupVersion, cb.inventory)
	} else {
		collector, err = cb.collectorDiscovery.VerifyForInventory(resource, groupVersion, cb.inventory)
	}

	if err != nil {
		_ = cb.check.Warnf("Unsupported collector: %s: %s", collectorName, err)
		return
	}

	// this is to stop multiple crds and/or people setting resources as custom resources which we already collect
	// I am using the fullName for now on purpose in case we have the same resource across 2 different groups setup
	if _, ok := cb.activatedCollectors[collector.Metadata().FullName()]; ok {
		_ = cb.check.Warnf("collector %s has already been added", collectorName) // Before using unstable info
		return
	}

	if !collector.Metadata().IsStable && !isCRD {
		_ = cb.check.Warnf("Using unstable collector: %s", collector.Metadata().FullName())
	}

	cb.activatedCollectors[collector.Metadata().FullName()] = struct{}{}
	cb.collectors = append(cb.collectors, collector)
}

// importCollectorsFromCheckConfig tries to fill the bundle with the list of
// collectors specified in the orchestrator check configuration. Returns true if
// at least one collector was set, false otherwise.
func (cb *CollectorBundle) importCollectorsFromCheckConfig() bool {
	if len(cb.check.instance.Collectors) == 0 {
		return false
	}
	for _, c := range cb.check.instance.Collectors {
		cb.addCollectorFromConfig(c, false)
	}
	return true
}

// importCRDCollectorsFromCheckConfig tries to fill the crd bundle with the list of
// collectors specified in the orchestrator crd check configuration. Returns true if
// at least one collector was set, false otherwise.
func (cb *CollectorBundle) importCRDCollectorsFromCheckConfig() bool {
	if len(cb.check.instance.CRDCollectors) == 0 {
		return false
	}

	crdCollectors := cb.check.instance.CRDCollectors
	if len(cb.check.instance.CRDCollectors) > defaultMaximumCRDs {
		crdCollectors = cb.check.instance.CRDCollectors[:defaultMaximumCRDs]
		cb.check.Warnf("Too many crd collectors are configured, will only collect the first %d collectors", defaultMaximumCRDs)
	}

	for _, c := range crdCollectors {
		cb.addCollectorFromConfig(c, true)
	}
	return true
}

// importCollectorsFromDiscovery fills the bundle with the collectors discovered
// through resources available from the API server. Returns false only when
// collector discovery is disabled.
func (cb *CollectorBundle) importCollectorsFromDiscovery() bool {
	if !cb.discoverCollectors {
		return false
	}
	if !cb.collectorDiscovery.IsNotEmpty() {
		return true
	}

	groups, resources := cb.collectorDiscovery.GroupsAndResources()
	collectors, err := discovery.NewAPIServerDiscoveryProvider().Discover(cb.inventory, groups, resources)
	if err != nil {
		_ = cb.check.Warnf("Kubernetes collector discovery failed: %s", err)
		return true
	}

	cb.collectors = append(cb.collectors, collectors...)

	return true
}

// importCollectorsFromInventory fills the bundle with the list of
// stable collectors with default versions.
func (cb *CollectorBundle) importCollectorsFromInventory() {
	cb.collectors = cb.inventory.StableCollectors()
}

// prepareExtraSyncTimeout initializes the bundle extra sync timeout.
func (cb *CollectorBundle) prepareExtraSyncTimeout() {
	// No extra timeout set in the check configuration.
	// Use the default.
	if cb.check.instance.ExtraSyncTimeoutSeconds <= 0 {
		cb.extraSyncTimeout = defaultExtraSyncTimeout
		return
	}

	// Custom extra timeout.
	cb.extraSyncTimeout = time.Duration(cb.check.instance.ExtraSyncTimeoutSeconds) * time.Second
}

// Initialize is used to initialize collectors part of the bundle that are not
// initialized yet.
// During initialization informers are created, started and their cache is
// synced.
func (cb *CollectorBundle) Initialize() {
	informersToSync := make(map[apiserver.InformerName]cache.SharedInformer)

	for _, collector := range cb.collectors {
		// The dedicated manifest pipeline watches the kinds that only send manifests.
		if cb.runCfg.Config.ManifestPipelineEnabled && !collector.Metadata().IsMetadataProducer {
			continue
		}
		collectorFullName := collector.Metadata().FullName()
		if _, found := cb.initializedCollectors[collectorFullName]; found {
			continue
		}
		// Like the watchers of the dedicated manifest pipeline, a dynamic informer takes its scope from the API
		// discovery, so the collector waits for a discovery.
		if cb.runCfg.Config.ManifestPipelineEnabled {
			if !cb.collectorDiscovery.IsNotEmpty() {
				continue
			}
			collector.SetClusterScoped(cb.collectorDiscovery.ClusterScoped(collector.GVR()))
		}
		cb.initializedCollectors[collectorFullName] = struct{}{}

		// init metrics
		setSkippedReason(collectorFullName, "")

		collector.Init(cb.runCfg)

		// A collector whose Init failed has nothing to watch.
		source := collector.Source()
		if source == nil {
			continue
		}

		// Each collector adds its handlers, also to an informer that an earlier collector shares, so that the order of the
		// collectors does not matter.
		cb.addEventHandlers(collector, source)

		// An event source that does not store the resources has nothing to sync.
		if source.GetStore() == nil {
			go source.Run(cb.stopCh)
			continue
		}
		informer, ok := source.(cache.SharedInformer)
		if !ok {
			cb.skipCollector(apiserver.InformerName(collectorFullName), fmt.Errorf("the source of %s is not an informer", collectorFullName))
			continue
		}

		// Every collector waits for its informer, also when an earlier collector started it.
		informersToSync[apiserver.InformerName(collectorFullName)] = informer

		store := informer.GetStore()
		if _, found := cb.startedInformers[store]; !found {
			cb.startedInformers[store] = struct{}{}

			// we run each enabled informer individually, because starting them through the factory
			// would prevent us from restarting them again if the check is unscheduled/rescheduled
			// see https://github.com/kubernetes/client-go/blob/3511ef41b1fbe1152ef5cab2c0b950dfd607eea7/informers/factory.go#L64-L66

			go informer.Run(cb.stopCh)
		}
	}

	errors := apiserver.SyncInformersReturnErrors(informersToSync, cb.extraSyncTimeout)

	for informerName, err := range errors {
		if err != nil {
			cb.skipCollector(informerName, err)
			cb.unsyncedInformers[informerName] = informersToSync[informerName]
		}
	}
}

// resumeSyncedCollectors stops skipping the collectors whose informer synced after the sync timeout.
func (cb *CollectorBundle) resumeSyncedCollectors() {
	for informerName, informer := range cb.unsyncedInformers {
		if !informer.HasSynced() {
			continue
		}
		delete(cb.unsyncedInformers, informerName)
		for _, collector := range cb.collectors {
			if apiserver.InformerName(collector.Metadata().FullName()) == informerName {
				collector.Metadata().IsSkipped = false
				collector.Metadata().SkippedReason = ""
			}
		}
		setSkippedReason(string(informerName), "")
		log.Infoc(fmt.Sprintf("Collector %s synced after the timeout, collecting it", informerName), orchestrator.ExtraLogContext...)
	}
}

// addEventHandlers adds the event handlers of a collector to its source.
func (cb *CollectorBundle) addEventHandlers(collector k8s.Collector, source sources.EventSource) {
	if collector.Metadata().SupportsTerminatedResourceCollection {
		if _, err := source.AddEventHandler(cache.ResourceEventHandlerFuncs{
			DeleteFunc: cb.terminatedResourceHandler(collector),
		}); err != nil {
			log.Warnf("Failed to add delete event handler for %s: %s", collector.Metadata().FullName(), err)
		}
	}

	if collector.Metadata().Name == utilTypes.CrdName {
		if _, err := source.AddEventHandler(cb.crdChangeHandler()); err != nil {
			log.Warnf("Failed to add CRD change handler, custom resources added later will not be collected until the check restarts: %s", err)
		}
	}
}

// setSkippedReason sets why a collector is skipped in the Agent status. The check instances of a process share the expvar
// map, which is safe for concurrent use.
func setSkippedReason(collectorFullName, reason string) {
	value := &expvar.String{}
	value.Set(reason)
	skippedResourcesExpVars.Set(collectorFullName, value)
}

func (cb *CollectorBundle) skipCollector(informerName apiserver.InformerName, err error) {
	for _, collector := range cb.collectors {
		collectorFullName := collector.Metadata().FullName()
		if apiserver.InformerName(collectorFullName) == informerName {
			collector.Metadata().IsSkipped = true
			collector.Metadata().SkippedReason = err.Error()

			// emit metrics
			setSkippedReason(collectorFullName, err.Error())
			tlmSkippedResources.Inc(collectorFullName)
		}
	}
}

// RefreshDiscovery refreshes the API discovery while [CollectorBundle.isDiscoveryComplete] reports false or after a CRD
// change, and adds the collectors it makes available, following the backoff of [CollectorBundle.discoveryRetrier].
func (cb *CollectorBundle) RefreshDiscovery() {
	if cb.isDiscoveryComplete() && !cb.crdsChanged.Load() {
		return
	}

	if !cb.discoveryRetrier.CanRun() {
		cb.discoveryRetrier.SkipRun()
		log.Debugf("Kubernetes API discovery is incomplete or a CRD changed, skipping %d more check run(s) before refreshing: %s", cb.discoveryRetrier.RunsToSkip(), cb.discoveryRetrier.LastError())
		return
	}

	// Swap before refreshing so a CRD changing during the refresh triggers another one.
	crdsChanged := cb.crdsChanged.Swap(false)

	updated, err := cb.collectorDiscovery.Refresh()
	// A total failure leaves the cache untouched, so count it as failed to retry a CRD change instead of dropping it.
	failed := !cb.isDiscoveryComplete() || (err != nil && !k8sdiscovery.IsGroupDiscoveryFailedError(err))
	if updated || !failed {
		cb.discoveryRetrier.Reset()
	}
	if failed {
		if crdsChanged {
			cb.crdsChanged.Store(true)
		}
		cb.discoveryRetrier.Fail(err)
		_ = cb.check.Warnf("Kubernetes API discovery retry failed, skipping %d check run(s) before retrying: %s", cb.discoveryRetrier.RunsToSkip(), err)
	}

	if updated {
		cb.prepareCollectors()
	}
}

// crdChangeHandler returns the CRD informer handler flagging the bundle for a custom resource refresh.
func (cb *CollectorBundle) crdChangeHandler() cache.ResourceEventHandler {
	return cache.ResourceEventHandlerFuncs{
		// Initial list CRDs count too: CRDs installed between preparing the bundle and leading are only reported there.
		AddFunc: func(obj interface{}) {
			if cb.servesNewVersions(nil, obj) {
				cb.crdsChanged.Store(true)
			}
		},
		UpdateFunc: func(oldObj, newObj interface{}) {
			if cb.servesNewVersions(oldObj, newObj) {
				cb.crdsChanged.Store(true)
			}
		},
	}
}

// servesNewVersions reports whether a CRD of a collected group is established and serves versions it did not before.
// CRDs are only in the API discovery once established, so a newly created CRD triggers on the update establishing it.
func (cb *CollectorBundle) servesNewVersions(oldObj, newObj interface{}) bool {
	newCRD, ok := newObj.(*apiextensionsv1.CustomResourceDefinition)
	if !ok || !apihelpers.IsCRDConditionTrue(newCRD, apiextensionsv1.Established) {
		return false
	}
	if _, found := cb.collectedGroups[newCRD.Spec.Group]; !found {
		return false
	}

	// A CRD seen for the first time, or becoming established, serves all its versions newly.
	oldCRD, ok := oldObj.(*apiextensionsv1.CustomResourceDefinition)
	if !ok || !apihelpers.IsCRDConditionTrue(oldCRD, apiextensionsv1.Established) {
		return true
	}
	oldVersions := servedCRDVersions(oldCRD)
	return slices.ContainsFunc(servedCRDVersions(newCRD), func(version string) bool {
		return !slices.Contains(oldVersions, version)
	})
}

func servedCRDVersions(crd *apiextensionsv1.CustomResourceDefinition) []string {
	versions := make([]string, 0, len(crd.Spec.Versions))
	for _, version := range crd.Spec.Versions {
		if version.Served {
			versions = append(versions, version.Name)
		}
	}
	return versions
}

// Run is used to sequentially run all collectors in the bundle.
func (cb *CollectorBundle) Run(sender sender.Sender) {
	cb.resumeSyncedCollectors()

	// With the dedicated manifest pipeline, the bundle sends only the structured metadata.
	sendsManifests := cb.runCfg.Config.IsManifestCollectionEnabled && !cb.runCfg.Config.ManifestPipelineEnabled

	// Start a thread to buffer manifests and kill it when the check is finished.
	if sendsManifests && cb.manifestBuffer.Cfg.BufferedManifestEnabled {
		cb.manifestBuffer.Start(sender)
		defer cb.manifestBuffer.Stop()
	}

	for _, collector := range cb.collectors {
		// These collectors only send manifests, so only the dedicated manifest pipeline runs them.
		if cb.runCfg.Config.ManifestPipelineEnabled && !collector.Metadata().IsMetadataProducer {
			continue
		}
		if collector.Metadata().IsSkipped {
			_ = cb.check.Warnf("Collector %s is skipped: %s", collector.Metadata().FullName(), collector.Metadata().SkippedReason)
			continue
		}

		runStartTime := time.Now()

		result, err := collector.Run(cb.runCfg)
		if err != nil {
			_ = cb.check.Warnf("Collector %s failed to run: %s", collector.Metadata().FullName(), err.Error())
			continue
		}

		runDuration := time.Since(runStartTime)
		log.Debugf("Collector %s run stats: listed=%d processed=%d messages=%d duration=%s", collector.Metadata().FullName(), result.ResourcesListed, result.ResourcesProcessed, len(result.Result.MetadataMessages), runDuration)

		nt := collector.Metadata().NodeType
		// A collector that stores nothing lists nothing, and would reset the stats of its node type, like the terminated
		// pods those of the pods.
		if source := collector.Source(); source != nil && source.GetStore() != nil {
			orchestrator.SetCacheStats(result.ResourcesListed, len(result.Result.MetadataMessages), nt)
		}

		if collector.Metadata().IsMetadataProducer { // for CR and CRD we don't have metadata but only manifests
			sender.OrchestratorMetadata(result.Result.MetadataMessages, cb.check.clusterID, int(nt))
		}

		if sendsManifests {
			if cb.manifestBuffer.Cfg.BufferedManifestEnabled && collector.Metadata().SupportsManifestBuffering {
				BufferManifestProcessResult(result.Result.ManifestMessages, cb.manifestBuffer)
			} else {
				sender.OrchestratorManifest(result.Result.ManifestMessages, cb.check.clusterID)
			}
		}
	}

	cb.terminatedResourceBundle.Run()
}

// isDiscoveryComplete reports whether resources have been discovered and the discovery did not fail for an API group
// that can hold collected resources.
func (cb *CollectorBundle) isDiscoveryComplete() bool {
	return cb.collectorDiscovery.IsNotEmpty() && len(cb.relevantFailedGroupVersions()) == 0
}

// prepareCollectedGroups initializes the API groups the bundle can collect resources from.
func (cb *CollectorBundle) prepareCollectedGroups() {
	cb.collectedGroups = cb.inventory.Groups()

	for _, builtinCustomResource := range newBuiltinCRDConfigs() {
		if builtinCustomResource.enabled {
			cb.collectedGroups[builtinCustomResource.group] = struct{}{}
		}
	}

	for _, collectorName := range cb.check.instance.CRDCollectors {
		groupVersion, _ := utilTypes.SplitCollectorName(collectorName)
		if groupVersion == "" {
			continue
		}
		if gv, err := schema.ParseGroupVersion(groupVersion); err == nil {
			cb.collectedGroups[gv.Group] = struct{}{}
		}
	}
}

// relevantFailedGroupVersions returns the API group versions the discovery failed for that can hold collected
// resources.
func (cb *CollectorBundle) relevantFailedGroupVersions() []schema.GroupVersion {
	var relevant []schema.GroupVersion
	for _, gv := range cb.collectorDiscovery.FailedGroupVersions() {
		if _, found := cb.collectedGroups[gv.Group]; found {
			relevant = append(relevant, gv)
		}
	}
	return relevant
}

func (cb *CollectorBundle) skipResources(groupVersion, resource string) bool {
	if groupVersion == "v1" && resource == "secrets" {
		cb.check.Warnf("Skipping collector: %s/%s, we don't support collecting it for now as it can contain sensitive data", groupVersion, resource)
		return true
	}
	return false
}

func (cb *CollectorBundle) terminatedResourceHandler(collector k8s.Collector) func(obj interface{}) {
	return func(obj interface{}) {
		cb.terminatedResourceBundle.Add(collector, obj)
	}
}

// GetTerminatedResourceBundle returns the terminated resource bundle.
func (cb *CollectorBundle) GetTerminatedResourceBundle() *TerminatedResourceBundle {
	return cb.terminatedResourceBundle
}

// EnableTerminatedResourceBundle enables the terminated resource bundle if the feature is enabled.
func (cb *CollectorBundle) EnableTerminatedResourceBundle() {
	if pkgconfigsetup.Datadog().GetBool("orchestrator_explorer.terminated_resources.enabled") {
		cb.terminatedResourceBundle.Enable()
	}
}

// importBuiltinCollectors imports the builtin collectors into the bundle.
func (cb *CollectorBundle) importBuiltinCollectors() {
	// add builtin CR collectors
	builtinCollectors := cb.getBuiltinCustomResourceCollectors()

	// add the collectors that come with the selected ones, like the terminated pods with the pods
	builtinCollectors = append(builtinCollectors, cb.companionCollectors()...)

	// add builtin collectors and check if they are already activated
	for _, collector := range builtinCollectors {
		if _, ok := cb.activatedCollectors[collector.Metadata().FullName()]; ok {
			log.Debugf("collector %s has already been added", collector.Metadata().FullName())
			continue
		}

		cb.activatedCollectors[collector.Metadata().FullName()] = struct{}{}
		log.Debugf("import builtin collector: %s", collector.Metadata().FullName())
		cb.collectors = append(cb.collectors, collector)
	}
}

// builtinCRDConfig represents the configuration for a built-in custom resource definition.
type builtinCRDConfig struct {
	// group is the API group name for the custom resource
	group string
	// kind is the resource kind name
	kind string
	// enabled indicates whether collection of this CRD is enabled
	enabled bool
	// preferredVersion is the preferred API version we want to collect for this custom resource
	preferredVersion string
	// fallbackVersions is a list of versions that we can fall back to in order when preferredVersion is unavailable
	fallbackVersions []string
}

// newBuiltinCRDConfig creates a new builtinCRDConfig.
func newBuiltinCRDConfig(group, kind string, enabled bool, preferredVersion string, fallbackVersions ...string) builtinCRDConfig {
	return builtinCRDConfig{
		group:            group,
		preferredVersion: preferredVersion,
		fallbackVersions: fallbackVersions,
		kind:             kind,
		enabled:          enabled,
	}
}

// newBuiltinCRDConfigs returns the configuration of the custom resources of the registry.
func newBuiltinCRDConfigs() []builtinCRDConfig {
	var configs []builtinCRDConfig
	for _, resource := range registry.Resources() {
		if !resource.IsCustomResource() {
			continue
		}
		var fallbackVersions []string
		if len(resource.Versions) > 1 {
			fallbackVersions = resource.Versions[1:]
		}
		configs = append(configs, newBuiltinCRDConfig(resource.Group, resource.Resource, resource.IsEnabled(), resource.Versions[0], fallbackVersions...))
	}
	return configs
}

// getBuiltinCustomResourceCollectors returns the list of builtin custom resource collectors.
func (cb *CollectorBundle) getBuiltinCustomResourceCollectors() []k8s.Collector {
	// Check if the CRD collector is present, if not, return an empty list
	// This is to ensure that we only collect CRs if the CRD collector is present
	if !cb.hasCRDCollector() {
		return []k8s.Collector{}
	}

	crCollectors := make([]k8s.Collector, 0, 10)
	for _, builtinCustomResource := range newBuiltinCRDConfigs() {
		crCollectors = append(crCollectors, cb.collectorsForBuiltinCRD(builtinCustomResource)...)
	}

	crCollectors = filterCRCollectorsByPermission(crCollectors, cb.isForbidden)

	return crCollectors
}

// collectorsForBuiltinCRD returns the list of collectors for a built-in CRD.
func (cb *CollectorBundle) collectorsForBuiltinCRD(builtinCustomResource builtinCRDConfig) []k8s.Collector {
	if !builtinCustomResource.enabled {
		return nil
	}

	version, ok := cb.collectorDiscovery.OptimalVersion(builtinCustomResource.group, builtinCustomResource.preferredVersion, builtinCustomResource.fallbackVersions)
	if !ok {
		log.Infof("Skipping built-in CR collector: no supported version found for %s/%s (preferred: %s, fallback: %s)",
			builtinCustomResource.group, builtinCustomResource.kind, builtinCustomResource.preferredVersion, builtinCustomResource.fallbackVersions)
		return nil
	}

	crCollectors := make([]k8s.Collector, 0, 10)
	crs := cb.collectorDiscovery.List(builtinCustomResource.group, version, builtinCustomResource.kind)
	for _, c := range crs {
		collector, err := cb.collectorDiscovery.VerifyForCRDInventory(c.Kind, c.GroupVersion, cb.inventory)
		if err != nil {
			log.Infof("Unsupported built-in CR collector: %s/%s: %s", c.GroupVersion, c.Kind, err)
			continue
		}

		crCollectors = append(crCollectors, collector)
	}
	return crCollectors
}

// hasCRDCollector returns true if the CRD collector is present.
func (cb *CollectorBundle) hasCRDCollector() bool {
	for _, collector := range cb.collectors {
		if collector.Metadata().Name == utilTypes.CrdName {
			return true
		}
	}
	return false
}

// companionCollectors returns the enabled collectors that come with a selected collector, like the terminated pods
// with the pods, when the API server serves the resource that they watch.
func (cb *CollectorBundle) companionCollectors() []k8s.Collector {
	selected := make(map[string]struct{}, len(cb.collectors))
	for _, collector := range cb.collectors {
		selected[collector.Metadata().Name] = struct{}{}
	}

	var companions []k8s.Collector
	for _, resource := range registry.Resources() {
		_, withBase := selected[resource.AddedWith]
		_, alreadySelected := selected[resource.Resource]
		if resource.AddedWith == "" || !withBase || alreadySelected {
			continue
		}
		collector, err := cb.collectorDiscovery.VerifyForInventory(resource.Resource, "", cb.inventory)
		if err != nil {
			log.Warnf("Unable to add the %s collector: %s", resource.Resource, err)
			continue
		}
		if collector.Metadata().IsStable {
			companions = append(companions, collector)
		}
	}
	return companions
}

// isForbidden runs a single List request to check if cluster agent is forbidden to list the given resource, in the
// configured namespace unless the resource is cluster-scoped.
func (cb *CollectorBundle) isForbidden(gvr schema.GroupVersionResource, clusterScoped bool) bool {
	namespace := cb.runCfg.Namespace
	if clusterScoped {
		namespace = metav1.NamespaceAll
	}
	_, err := cb.runCfg.APIClient.DynamicCl.Resource(gvr).Namespace(namespace).List(context.Background(), metav1.ListOptions{Limit: 1})
	return errors.IsForbidden(err)
}

// filterCRCollectorsByPermission filters collectors based on permissions, keeping only those with sufficient access.
func filterCRCollectorsByPermission(crCollectors []k8s.Collector, isForbidden func(gvr schema.GroupVersionResource, clusterScoped bool) bool) []k8s.Collector {
	filteredCollectors := make([]k8s.Collector, 0, len(crCollectors))
	for _, c := range crCollectors {
		if isForbidden(c.GVR(), c.ClusterScoped()) {
			log.Infof("Skipping built-in collector due to insufficient permissions: %s", c.GVR().String())
			continue
		}
		filteredCollectors = append(filteredCollectors, c)
	}
	return filteredCollectors
}

// collectorResourceKey identifies the resource a collector collects, whatever its version.
func collectorResourceKey(collector k8s.Collector) string {
	return collector.Metadata().Group + "/" + collector.Metadata().Name
}
