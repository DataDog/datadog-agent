// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

package orchestrator

import (
	"context"
	"errors"
	"expvar"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"go.uber.org/atomic"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sdiscovery "k8s.io/client-go/discovery"
	"k8s.io/client-go/tools/cache"

	"github.com/DataDog/datadog-agent/pkg/aggregator/sender"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/collectors"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/collectors/k8s"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/collectors/sources"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/discovery"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/manifest"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/registry"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/watcher"
	"github.com/DataDog/datadog-agent/pkg/orchestrator"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes/apiserver"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

const (
	permissionCheckTimeout = 10 * time.Second
	// skippedRetryInterval is how often the check tries again a collector that it was not allowed to list.
	skippedRetryInterval = 15 * time.Minute
)

// errForbidden skips the collector of a resource that the check may not list, until its permissions change.
var errForbidden = errors.New("the check may not list this resource")

// isRetryDue reports whether a collector is skipped and due for another try. Only a missing permission is retried: a
// collector that failed to sync would block the run for the sync timeout on each try.
func isRetryDue(c watcher.Collector, now time.Time) bool {
	skipped, ok := c.(*watcher.Skipped)
	return ok && errors.Is(skipped.Reason, errForbidden) && now.Sub(skipped.Since) >= skippedRetryInterval
}

// manifestCollection is the dedicated manifest pipeline. It selects the resources from the API discovery, watches
// them, and sends the manifests of their changed and deleted objects, which it prepares like the existing pipeline.
type manifestCollection struct {
	check     *OrchestratorCheck
	runCfg    *collectors.CollectorRunConfig
	builder   *manifest.Builder
	discovery *discovery.Discovery
	retrier   *retrier
	// crdsChanged is set when a CRD of a selected group starts serving new versions.
	crdsChanged atomic.Bool
	// sendMu keeps the payload tags from changing while manifests are sent.
	sendMu sync.Mutex
	// startedInformers makes sure that the check starts a shared informer once, like the collector bundle.
	startedInformers map[cache.Store]struct{}

	// mu protects what Cancel shares with Run.
	mu         sync.Mutex
	canceled   bool
	leading    bool
	collectors map[string]watcher.Collector
}

func newManifestCollection(check *OrchestratorCheck, runCfg *collectors.CollectorRunConfig, deps registry.Dependencies) *manifestCollection {
	return &manifestCollection{
		check:            check,
		runCfg:           runCfg,
		builder:          manifest.NewBuilder(deps.Config, deps.Store, deps.Tagger),
		discovery:        discovery.NewFromAPIServer(),
		retrier:          newRetrier(collectionInterval, maxDiscoveryRetryDelay),
		collectors:       map[string]watcher.Collector{},
		startedInformers: map[cache.Store]struct{}{},
	}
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

// Run updates the collectors, then sends the manifests of their changed objects and of their deleted objects. The
// manifests of a run share payloads, which it sends when they are full and at the end of the run.
func (m *manifestCollection) Run(sender sender.Sender) {
	m.refreshCollectors()
	m.resumeSyncedCollectors()

	m.sendMu.Lock()
	defer m.sendMu.Unlock()
	b := m.newBatch(sender)
	defer b.flush()
	for _, c := range m.sortedCollectors() {
		m.collect(sender, b, c)
	}
}

// WithLock runs fn while no manifests are sent.
func (m *manifestCollection) WithLock(fn func()) {
	m.sendMu.Lock()
	defer m.sendMu.Unlock()
	fn()
}

// Cancel sends the deleted objects that the collectors queued, and stops them.
func (m *manifestCollection) Cancel() {
	m.stopLeading()
	m.mu.Lock()
	defer m.mu.Unlock()
	m.canceled = true
	for _, c := range m.collectors {
		c.Stop()
	}
}

// collect runs a collector and sends the manifests of its changed objects, then of its deleted objects.
func (m *manifestCollection) collect(sender sender.Sender, b *batch, c watcher.Collector) {
	target := c.Target()
	if skipped, ok := c.(*watcher.Skipped); ok {
		if !m.isQuiet(skipped) {
			m.warn(target, "Collector %s is skipped: %s", target.Name(), skipped.Reason)
		}
		// A loading collector can already queue deletions: the pods have their own deletion watch.
		m.sendDeleted(sender, b, c)
		return
	}
	collection, err := c.Collect()
	if err == nil {
		var sent int
		sent, err = m.process(sender, b, target, collection.Objects, false)
		// The existing pipeline sets the statistics unless manifests_only stops it. The misses are the manifests sent.
		if err == nil && m.runCfg.Config.ManifestsOnly {
			orchestrator.SetCacheStats(len(collection.Objects), sent, target.Resource.NodeType)
		}
	}
	if err != nil {
		m.warn(target, "Collector %s failed to run: %s", target.Name(), err)
	}
	m.sendDeletedObjects(sender, b, target, collection.Deleted)
}

// isQuiet reports whether a collector is skipped without a warning, like the collector bundle does for a forbidden
// built-in custom resource that the check configuration does not list.
func (m *manifestCollection) isQuiet(skipped *watcher.Skipped) bool {
	target := skipped.Target()
	return errors.Is(skipped.Reason, errForbidden) && target.Resource.IsCustomResource() && !m.check.instance.selection().Lists(target)
}

// warn reports a collector problem in the check status when only this pipeline runs the collector, which is every
// collector with manifests_only. The collector bundle reports the problems of the others.
func (m *manifestCollection) warn(target discovery.Target, format string, params ...interface{}) {
	if !isMetadataProducer(target.Resource) || m.runCfg.Config.ManifestsOnly {
		_ = m.check.Warnf(format, params...)
		return
	}
	log.Warnc(fmt.Sprintf("Dedicated manifest pipeline: "+format, params...), orchestrator.ExtraLogContext...)
}

// isMetadataProducer reports whether the existing pipeline sends a structured payload for a resource.
func isMetadataProducer(r registry.Resource) bool {
	return r.NewProcessor != nil && !r.ManifestOnly
}

// sendDeleted sends the manifests of the queued deleted objects of a collector, without its live objects, when the
// check stops leading or stops the collector: another leader may already send newer versions of the live objects.
func (m *manifestCollection) sendDeleted(sender sender.Sender, b *batch, c watcher.Collector) {
	m.sendDeletedObjects(sender, b, c.Target(), c.TakeDeleted())
}

func (m *manifestCollection) sendDeletedObjects(sender sender.Sender, b *batch, target discovery.Target, deleted []manifest.Object) {
	if len(deleted) == 0 {
		return
	}
	if _, err := m.process(sender, b, target, deleted, true); err != nil {
		log.Warnc(fmt.Sprintf("Failed to process the deleted objects of %s: %s", target.Name(), err), orchestrator.ExtraLogContext...)
	}
}

// process sends the manifests of objects of a target, in the batch of the run or directly for the resources that the
// registry keeps out of the manifest buffer, and returns their number.
func (m *manifestCollection) process(sender sender.Sender, b *batch, target discovery.Target, objects []manifest.Object, deleted bool) (int, error) {
	metadata := k8s.NewMetadata(target.Resource, target.Version, isMetadataProducer(target.Resource))
	ctx := k8s.NewProcessorContext(m.runCfg, metadata)
	ctx.ManifestProducer = true
	ctx.TerminatedResources = deleted
	manifests, err := m.builder.Build(ctx, objects)
	if err != nil {
		return 0, err
	}
	if metadata.SupportsManifestBuffering {
		b.add(manifests)
	} else if len(manifests) > 0 {
		sender.OrchestratorManifest(m.builder.Messages(ctx, manifests), m.runCfg.ClusterID)
	}
	return len(manifests), nil
}

func (m *manifestCollection) isLeading() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.leading
}

// startLeading starts queueing the deleted objects.
func (m *manifestCollection) startLeading() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.leading {
		return
	}
	m.leading = true
	for _, c := range m.collectors {
		c.QueueDeletions(true)
	}
}

// stopLeading sends the queued deleted objects and stops queueing them, when the check loses its leadership or stops.
func (m *manifestCollection) stopLeading() {
	m.mu.Lock()
	if !m.leading {
		m.mu.Unlock()
		return
	}
	m.leading = false
	m.mu.Unlock()

	collectors := m.sortedCollectors()
	m.sendDeletedOf(collectors)
	for _, c := range collectors {
		c.QueueDeletions(false)
	}
}

// sendDeletedOf sends the queued deleted objects of collectors.
func (m *manifestCollection) sendDeletedOf(collectors []watcher.Collector) {
	sender, err := m.check.GetSender()
	if err != nil {
		_ = m.check.Warnf("Failed to get sender: %s", err)
		return
	}
	m.sendMu.Lock()
	defer m.sendMu.Unlock()
	b := m.newBatch(sender)
	for _, c := range collectors {
		m.sendDeleted(sender, b, c)
	}
	b.flush()
}

// sortedCollectors returns the collectors, sorted by target key.
func (m *manifestCollection) sortedCollectors() []watcher.Collector {
	m.mu.Lock()
	defer m.mu.Unlock()
	collectors := make([]watcher.Collector, 0, len(m.collectors))
	for _, c := range m.collectors {
		collectors = append(collectors, c)
	}
	slices.SortFunc(collectors, func(a, b watcher.Collector) int {
		return strings.Compare(a.Target().Key(), b.Target().Key())
	})
	return collectors
}

// refreshCollectors updates the collectors to the targets of the API discovery. It refreshes the discovery while it is
// incomplete or after a CRD change, following the backoff of the retrier, and otherwise only retries the skipped
// collectors from time to time.
func (m *manifestCollection) refreshCollectors() {
	switch {
	case !m.isDiscoveryComplete() || m.crdsChanged.Load():
		if !m.refreshDiscovery() {
			return
		}
	case !m.hasSkippedRetryDue():
		return
	}
	if m.discovery.IsEmpty() {
		return
	}

	targets, warnings := m.discovery.Select(m.check.instance.selection())
	for _, warning := range warnings {
		_ = m.check.Warnf("%s", warning)
	}
	m.setCollectors(targets)
}

// refreshDiscovery refreshes the API discovery, unless the retrier delays it. It reports whether it refreshed.
func (m *manifestCollection) refreshDiscovery() bool {
	if !m.retrier.CanRun() {
		m.retrier.SkipRun()
		log.Debugf("Kubernetes API discovery is incomplete or a CRD changed, skipping %d more check run(s) before refreshing: %s", m.retrier.RunsToSkip(), m.retrier.LastError())
		return false
	}

	// Swap before refreshing so a CRD changing during the refresh triggers another one.
	crdsChanged := m.crdsChanged.Swap(false)
	updated, err := m.discovery.Refresh()
	failed := !m.isDiscoveryComplete() || (err != nil && !k8sdiscovery.IsGroupDiscoveryFailedError(err))
	if updated || !failed {
		m.retrier.Reset()
	}
	if failed {
		// A total failure leaves the cache untouched, so a CRD change is retried instead of dropped.
		if crdsChanged {
			m.crdsChanged.Store(true)
		}
		m.retrier.Fail(err)
		_ = m.check.Warnf("Kubernetes API discovery failed, skipping %d check run(s) before retrying: %s", m.retrier.RunsToSkip(), err)
	}
	return true
}

// hasSkippedRetryDue reports whether a skipped collector is due for another try.
func (m *manifestCollection) hasSkippedRetryDue() bool {
	now := time.Now()
	return slices.ContainsFunc(m.sortedCollectors(), func(c watcher.Collector) bool { return isRetryDue(c, now) })
}

// isDiscoveryComplete reports whether the discovery succeeded for every selected API group.
func (m *manifestCollection) isDiscoveryComplete() bool {
	if m.discovery.IsEmpty() {
		return false
	}
	groups := m.check.instance.selection().Groups()
	for _, gv := range m.discovery.Failed() {
		if _, selected := groups[gv.Group]; selected {
			return false
		}
	}
	return true
}

// setCollectors stops the collectors of the resources that are no longer served, after sending their deleted objects,
// and starts those of the new targets. It also starts again the skipped collectors that are due for another try.
func (m *manifestCollection) setCollectors(targets []discovery.Target) {
	now := time.Now()
	keys := make(map[string]struct{}, len(targets))
	var added []discovery.Target
	m.mu.Lock()
	for _, target := range targets {
		keys[target.Key()] = struct{}{}
		c, found := m.collectors[target.Key()]
		if found && isRetryDue(c, now) {
			delete(m.collectors, target.Key())
			found = false
		}
		if !found {
			added = append(added, target)
		}
	}
	var removed []watcher.Collector
	for key, c := range m.collectors {
		if _, found := keys[key]; !found {
			removed = append(removed, c)
			delete(m.collectors, key)
		}
	}
	m.mu.Unlock()

	if len(removed) > 0 {
		m.sendDeletedOf(removed)
		for _, c := range removed {
			name := c.Target().Name()
			log.Infof("Stopping the collector %s: the API server no longer serves its resource", name)
			c.Stop()
			skippedResourcesExpVars.Delete(name)
		}
	}

	started := m.startCollectors(added)

	m.mu.Lock()
	defer m.mu.Unlock()
	for _, c := range started {
		if m.canceled {
			// Cancel ran while the informers synced, and only stopped the collectors that it found.
			c.Stop()
			continue
		}
		c.QueueDeletions(m.leading)
		m.collectors[c.Target().Key()] = c
	}
}

// resumeSyncedCollectors uses the collectors whose informer synced after the sync timeout.
func (m *manifestCollection) resumeSyncedCollectors() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for key, c := range m.collectors {
		skipped, ok := c.(*watcher.Skipped)
		if !ok {
			continue
		}
		if synced := skipped.Synced(); synced != nil {
			name := synced.Target().Name()
			log.Infoc(fmt.Sprintf("Dedicated manifest pipeline: collector %s synced after the timeout, collecting it", name), orchestrator.ExtraLogContext...)
			m.collectors[key] = synced
			skippedResourcesExpVars.Delete(name)
		}
	}
}

// startCollectors starts the collectors of targets and waits for their informers. A collector that the check may not
// list, or whose informer does not sync, is skipped.
func (m *manifestCollection) startCollectors(targets []discovery.Target) []watcher.Collector {
	collectors := make([]watcher.Collector, 0, len(targets))
	informers := map[apiserver.InformerName]cache.SharedInformer{}
	for _, target := range targets {
		c, err := m.newCollector(target)
		if err != nil {
			skipped := watcher.NewSkipped(target, err, time.Time{})
			if m.isQuiet(skipped) {
				log.Infof("Skipping built-in collector due to insufficient permissions: %s", target.GVR.String())
			}
			collectors = append(collectors, skipped)
			continue
		}
		collectors = append(collectors, c)
		informer := c.Informer()
		// Queue before starting, so that the deletions during the sync are not lost.
		c.QueueDeletions(m.isLeading())
		c.Start()
		if _, started := m.startedInformers[informer.GetStore()]; !started {
			m.startedInformers[informer.GetStore()] = struct{}{}
			if target.Kind == "CustomResourceDefinition" {
				m.watchCRDChanges(informer)
			}
			// The factory shares the informer, which cannot run again once stopped, so it runs until the check stops.
			go informer.Run(m.check.stopCh)
		}
		informers[apiserver.InformerName(target.Key())] = informer
	}

	syncErrors := apiserver.SyncInformersReturnErrors(informers, m.check.instance.extraSyncTimeout())
	now := time.Now()
	for i, c := range collectors {
		target := c.Target()
		if err := syncErrors[apiserver.InformerName(target.Key())]; err != nil {
			c = watcher.NewUnsynced(c, err, now)
			collectors[i] = c
		}
		skipped, ok := c.(*watcher.Skipped)
		if !ok {
			skippedResourcesExpVars.Delete(target.Name())
			continue
		}
		skipped.Since = now
		reason := &expvar.String{}
		reason.Set(skipped.Reason.Error())
		skippedResourcesExpVars.Set(target.Name(), reason)
		tlmSkippedResources.Inc(target.Name())
	}
	return collectors
}

// newCollector returns the collector of a target, or the reason to skip it. A derived target lists the informer of its
// source.
func (m *manifestCollection) newCollector(target discovery.Target) (watcher.Collector, error) {
	if target.Resource.DerivedFrom == nil {
		if err := m.checkPermission(target); err != nil {
			return nil, err
		}
		return m.newWatcher(target)
	}

	source, found := m.discovery.Source(target)
	if !found {
		return nil, fmt.Errorf("the API server does not serve %s", target.Resource.DerivedFrom)
	}
	if err := m.checkPermission(source); err != nil {
		return nil, err
	}
	nodes, err := m.newWatcher(source)
	if err != nil {
		return nil, err
	}
	return watcher.NewCluster(target, nodes, m.runCfg.APIClient.Cl, m.runCfg.ClusterID), nil
}

// newWatcher returns the watcher of a target, on the informer that the check shares with the existing pipeline.
func (m *manifestCollection) newWatcher(target discovery.Target) (*watcher.Watcher, error) {
	informer, err := target.Resource.NewInformer(m.runCfg.OrchestratorInformerFactory, target.GVR)
	if err != nil {
		return nil, fmt.Errorf("unable to get the informer of %s: %w", target.Name(), err)
	}
	var deletions sources.EventSource
	if newDeletions := target.Resource.Watch.Deletions; newDeletions != nil {
		deletions = newDeletions(m.runCfg)
	}
	return watcher.New(target, informer, deletions), nil
}

// checkPermission fails when the check may not list a target, in its namespace unless the resource is cluster-scoped,
// so that the check skips it instead of waiting for an informer that cannot sync.
func (m *manifestCollection) checkPermission(target discovery.Target) error {
	namespace := m.runCfg.Namespace
	if !target.Namespaced {
		namespace = metav1.NamespaceAll
	}
	ctx, cancel := context.WithTimeout(context.Background(), permissionCheckTimeout)
	defer cancel()
	// The metadata client needs the same permission, and does not read the content of sensitive resources.
	_, err := m.runCfg.APIClient.MetadataInformerCl.Resource(target.GVR).Namespace(namespace).List(ctx, metav1.ListOptions{Limit: 1})
	if apierrors.IsForbidden(err) {
		return errForbidden
	}
	return nil
}

// watchCRDChanges flags the check for a rediscovery when a CRD of a selected group changes what the API discovery
// serves, including in the initial list, which is the only report of the CRDs installed before the check leads.
func (m *manifestCollection) watchCRDChanges(informer cache.SharedIndexInformer) {
	groups := m.check.instance.selection().Groups()
	_, err := informer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: func(obj interface{}) {
			if crdChanged(groups, nil, obj) {
				m.crdsChanged.Store(true)
			}
		},
		UpdateFunc: func(oldObj, newObj interface{}) {
			if crdChanged(groups, oldObj, newObj) {
				m.crdsChanged.Store(true)
			}
		},
		DeleteFunc: func(obj interface{}) {
			if tombstone, ok := obj.(cache.DeletedFinalStateUnknown); ok {
				obj = tombstone.Obj
			}
			if crdChanged(groups, obj, nil) {
				m.crdsChanged.Store(true)
			}
		},
	})
	if err != nil {
		log.Warnf("Failed to watch the CRD changes, custom resources added or removed later will not be followed until the check restarts: %s", err)
	}
}

// crdChanged reports whether a CRD of a selected group changes the versions that the API discovery serves: it is
// established, deleted, or serves other versions. A CRD is only in the discovery once established.
func crdChanged(groups map[string]struct{}, oldObj, newObj interface{}) bool {
	oldGroup, oldVersions := servedVersions(oldObj)
	newGroup, newVersions := servedVersions(newObj)
	_, oldSelected := groups[oldGroup]
	_, newSelected := groups[newGroup]
	if !oldSelected && !newSelected {
		return false
	}
	return !slices.Equal(oldVersions, newVersions)
}

// servedVersions returns the group of a CRD and its sorted served versions, which are empty until it is established.
func servedVersions(obj interface{}) (group string, served []string) {
	crd, ok := obj.(*apiextensionsv1.CustomResourceDefinition)
	if !ok || crd == nil {
		return "", nil
	}
	established := slices.ContainsFunc(crd.Status.Conditions, func(c apiextensionsv1.CustomResourceDefinitionCondition) bool {
		return c.Type == apiextensionsv1.Established && c.Status == apiextensionsv1.ConditionTrue
	})
	if !established {
		return crd.Spec.Group, nil
	}
	for _, version := range crd.Spec.Versions {
		if version.Served {
			served = append(served, version.Name)
		}
	}
	slices.Sort(served)
	return crd.Spec.Group, served
}
