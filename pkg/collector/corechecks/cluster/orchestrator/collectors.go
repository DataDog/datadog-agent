// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

package orchestrator

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/cache"

	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/discovery"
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

// collectorSet decides what the check collects: it runs one collector for each selected resource that the API server
// serves, and follows the changes of the API.
type collectorSet struct {
	selection   discovery.Selection
	namespace   string
	syncTimeout time.Duration
	clusterID   string
	apiClient   *apiserver.APIClient
	discovery   *discovery.Discovery

	// mu protects what the shutdown of the check shares with its runs.
	mu       sync.Mutex
	stopped  bool
	queueing bool
	running  map[string]watcher.Collector
}

func newCollectorSet(instance *OrchestratorInstance, apiClient *apiserver.APIClient, d *discovery.Discovery, clusterID string) *collectorSet {
	return &collectorSet{
		selection:   instance.selection(),
		namespace:   instance.Namespace,
		syncTimeout: instance.extraSyncTimeout(),
		clusterID:   clusterID,
		apiClient:   apiClient,
		discovery:   d,
		running:     map[string]watcher.Collector{},
	}
}

// Refresh updates the collectors to what the API server serves now, and tries again the skipped ones from time to
// time. It returns the collectors that it stopped, whose last deleted objects are still to send, and warnings.
func (s *collectorSet) Refresh() (removed []watcher.Collector, warnings []string) {
	s.resumeSynced()
	refreshed, err := s.discovery.Update(s.selection.Groups())
	if err != nil {
		warnings = append(warnings, err.Error())
	}
	if s.discovery.IsEmpty() || (!refreshed && !s.hasSkippedRetryDue()) {
		return nil, warnings
	}

	targets, selectWarnings := s.discovery.Select(s.selection)
	return s.setTargets(targets), append(warnings, selectWarnings...)
}

// Sorted returns the collectors, sorted by target key.
func (s *collectorSet) Sorted() []watcher.Collector {
	s.mu.Lock()
	defer s.mu.Unlock()
	collectors := make([]watcher.Collector, 0, len(s.running))
	for _, c := range s.running {
		collectors = append(collectors, c)
	}
	slices.SortFunc(collectors, func(a, b watcher.Collector) int {
		return strings.Compare(a.Target().Key(), b.Target().Key())
	})
	return collectors
}

// QueueDeletions starts or stops queueing the deleted objects, in the current collectors and the next ones. Stopping
// drops the queues.
func (s *collectorSet) QueueDeletions(queue bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.queueing == queue {
		return
	}
	s.queueing = queue
	for _, c := range s.running {
		c.QueueDeletions(queue)
	}
}

func (s *collectorSet) isQueueing() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.queueing
}

// Stop stops the collectors, for good.
func (s *collectorSet) Stop() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stopped = true
	for _, c := range s.running {
		c.Stop()
	}
}

// hasSkippedRetryDue reports whether a skipped collector is due for another try.
func (s *collectorSet) hasSkippedRetryDue() bool {
	now := time.Now()
	return slices.ContainsFunc(s.Sorted(), func(c watcher.Collector) bool { return isRetryDue(c, now) })
}

// setTargets stops the collectors of the resources that are no longer served, which it returns, and starts those of
// the new targets. It also starts again the skipped collectors that are due for another try.
func (s *collectorSet) setTargets(targets []discovery.Target) (removed []watcher.Collector) {
	now := time.Now()
	keys := make(map[string]struct{}, len(targets))
	var added []discovery.Target
	s.mu.Lock()
	for _, target := range targets {
		keys[target.Key()] = struct{}{}
		c, found := s.running[target.Key()]
		if found && isRetryDue(c, now) {
			delete(s.running, target.Key())
			found = false
		}
		if !found {
			added = append(added, target)
		}
	}
	for key, c := range s.running {
		if _, found := keys[key]; !found {
			removed = append(removed, c)
			delete(s.running, key)
		}
	}
	s.mu.Unlock()

	for _, c := range removed {
		target := c.Target()
		log.Infof("Stopping the collector %s: the API server no longer serves its resource", target.Name())
		c.Stop()
	}

	started := s.startCollectors(added)

	s.mu.Lock()
	defer s.mu.Unlock()
	for _, c := range started {
		if s.stopped {
			// Stop ran while the informers synced, and only stopped the collectors that it found.
			c.Stop()
			continue
		}
		c.QueueDeletions(s.queueing)
		s.running[c.Target().Key()] = c
	}

	s.recordCollectors()
	return removed
}

// resumeSynced uses the collectors whose informer synced after the sync timeout.
func (s *collectorSet) resumeSynced() {
	s.mu.Lock()
	defer s.mu.Unlock()
	resumed := false
	for key, c := range s.running {
		skipped, ok := c.(*watcher.Skipped)
		if !ok {
			continue
		}
		if synced := skipped.Synced(); synced != nil {
			log.Infoc(fmt.Sprintf("Collector %s synced after the timeout, collecting it", synced.Target().Name()), orchestrator.ExtraLogContext...)
			s.running[key] = synced
			resumed = true
		}
	}
	if resumed {
		s.recordCollectors()
	}
}

// recordCollectors records the collectors and why the skipped ones do not run. The caller holds mu.
func (s *collectorSet) recordCollectors() {
	states := make(map[string]error, len(s.running))
	for key, c := range s.running {
		states[key] = nil
		if skipped, ok := c.(*watcher.Skipped); ok {
			states[key] = skipped.Reason
		}
	}
	orchestrator.RecordCollectors(states)
}

// startCollectors starts the collectors of targets and waits for their informers. A collector that the check may not
// list, or whose informer does not sync, is skipped. The derived targets start last, so that they share the watchers
// of their sources.
func (s *collectorSet) startCollectors(targets []discovery.Target) []watcher.Collector {
	targets = slices.Clone(targets)
	slices.SortStableFunc(targets, func(a, b discovery.Target) int {
		return cmp.Compare(boolToInt(a.Resource.DerivedFrom != nil), boolToInt(b.Resource.DerivedFrom != nil))
	})

	collectors := make([]watcher.Collector, 0, len(targets))
	watchers := s.runningWatchers()
	informers := map[apiserver.InformerName]cache.SharedInformer{}
	for _, target := range targets {
		c, err := s.newCollector(target, watchers)
		if err != nil {
			collectors = append(collectors, watcher.NewSkipped(target, err, time.Time{}))
			continue
		}
		collectors = append(collectors, c)
		if w, ok := c.(*watcher.Watcher); ok {
			watchers[target.Key()] = w
		}
		if target.Kind == "CustomResourceDefinition" {
			s.discovery.WatchCRDs(c.Informer(), s.selection.Groups())
		}
		// Queue before starting, so that the deletions during the sync are not lost.
		c.QueueDeletions(s.isQueueing())
		c.Start()
		informers[apiserver.InformerName(target.Key())] = c.Informer()
	}

	syncErrors := apiserver.SyncInformersReturnErrors(informers, s.syncTimeout)
	now := time.Now()
	for i, c := range collectors {
		target := c.Target()
		if err := syncErrors[apiserver.InformerName(target.Key())]; err != nil {
			// The informer keeps loading, and the check collects the target once it synced.
			c = watcher.NewUnsynced(c, err, now)
			collectors[i] = c
		}
		skipped, ok := c.(*watcher.Skipped)
		if !ok {
			continue
		}
		skipped.Since = now
		// Many installations do not grant access to the custom resources that the check collects by default.
		skipped.Quiet = errors.Is(skipped.Reason, errForbidden) && target.Resource.AddedWith == registry.CRDCollector && !s.selection.Lists(target)
		if skipped.Quiet {
			log.Infoc(fmt.Sprintf("Collector %s is skipped: %s", target.Name(), skipped.Reason), orchestrator.ExtraLogContext...)
		}
	}
	return collectors
}

// runningWatchers returns the watchers of the running collectors, by target key.
func (s *collectorSet) runningWatchers() map[string]*watcher.Watcher {
	watchers := map[string]*watcher.Watcher{}
	for _, c := range s.Sorted() {
		if w, ok := c.(*watcher.Watcher); ok {
			watchers[c.Target().Key()] = w
		}
	}
	return watchers
}

// newCollector returns the collector of a target, or the reason to skip it. A derived target shares the running
// watcher of its source, when the check collects that source too.
func (s *collectorSet) newCollector(target discovery.Target, watchers map[string]*watcher.Watcher) (watcher.Collector, error) {
	clients := watcher.Clients{Dynamic: s.apiClient.DynamicInformerCl, Metadata: s.apiClient.MetadataInformerCl}
	if target.Resource.DerivedFrom == nil {
		if err := s.checkPermission(target); err != nil {
			return nil, err
		}
		return watcher.New(target, clients, s.namespace), nil
	}

	source, found := s.discovery.Source(target)
	if !found {
		return nil, fmt.Errorf("the API server does not serve %s", target.Resource.DerivedFrom)
	}
	if nodes, found := watchers[source.Key()]; found {
		return watcher.NewCluster(target, nodes, false, s.apiClient.Cl, s.clusterID), nil
	}
	if err := s.checkPermission(source); err != nil {
		return nil, err
	}
	nodes := watcher.New(source, clients, "")
	return watcher.NewCluster(target, nodes, true, s.apiClient.Cl, s.clusterID), nil
}

// checkPermission fails when the check may not list a target, in its namespace unless the resource is cluster-scoped,
// so that the check skips it instead of waiting for an informer that cannot sync.
func (s *collectorSet) checkPermission(target discovery.Target) error {
	namespace := s.namespace
	if !target.Namespaced {
		namespace = metav1.NamespaceAll
	}
	ctx, cancel := context.WithTimeout(context.Background(), permissionCheckTimeout)
	defer cancel()
	options := metav1.ListOptions{Limit: 1}
	var err error
	if target.Resource.Watch.MetadataOnly {
		_, err = s.apiClient.MetadataInformerCl.Resource(target.GVR).Namespace(namespace).List(ctx, options)
	} else {
		_, err = s.apiClient.DynamicCl.Resource(target.GVR).Namespace(namespace).List(ctx, options)
	}
	if apierrors.IsForbidden(err) {
		return errForbidden
	}
	return nil
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
