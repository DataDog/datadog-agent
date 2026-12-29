// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package discoverer

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/util/workqueue"

	adtelemetry "github.com/DataDog/datadog-agent/comp/core/autodiscovery/telemetry"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

const (
	DefaultMaxAttempts = 5
	DefaultRetryDelay  = 10 * time.Second
	DefaultWorkerCount = 4
)

// jobKey uniquely identifies a discovery probe
type jobKey struct {
	svcID           string
	tplDigest       string
	integrationName string
}

// jobState is the per-key retry bookkeeping. A key has a jobState from its
// first Enqueue until its probe reaches a terminal outcome (success, give-up,
// permanent failure or service removal).
type jobState struct {
	// attempts counts failed probes in the current retry budget.
	attempts int
	// requested is set by Enqueue and cleared when a probe starts. If it is
	// still set when that probe finishes, a service update arrived during the
	// probe: the workqueue re-runs the key once the probe is done, and that run
	// must get a fresh budget instead of being treated as a stale retry.
	requested bool
}

// Config configures Worker construction
type Config struct {
	MaxAttempts int
	RetryDelay  time.Duration
	Workers     int
}

// Worker drives configuration-discovery probes asynchronously. It owns a
// delayed workqueue and a single goroutine that pops jobs, calls into the
// ConfigDiscoverer, and reports successful results back via the supplied
// ResultCallback.
type Worker struct {
	queue    workqueue.TypedDelayingInterface[jobKey]
	disco    ConfigDiscoverer
	services ServiceLookup
	onResult ResultCallback
	telStore *adtelemetry.Store

	maxAttempts int
	retryDelay  time.Duration
	workers     int

	m sync.Mutex
	// jobs tracks per-key retry state so we can give up at maxAttempts and
	// tell explicit requests apart from leftover delayed retries.
	jobs map[jobKey]*jobState

	started     bool
	stopCh      chan struct{}
	workerWG    sync.WaitGroup
	startStopMu sync.Mutex
}

// NewWorker constructs a Worker. disco should never be nil.
func NewWorker(disco ConfigDiscoverer, services ServiceLookup, onResult ResultCallback, cfg Config, telStore *adtelemetry.Store) *Worker {
	if cfg.MaxAttempts <= 0 {
		cfg.MaxAttempts = DefaultMaxAttempts
	}
	if cfg.RetryDelay <= 0 {
		cfg.RetryDelay = DefaultRetryDelay
	}
	if cfg.Workers <= 0 {
		cfg.Workers = DefaultWorkerCount
	}
	return &Worker{
		queue: workqueue.NewTypedDelayingQueueWithConfig(workqueue.TypedDelayingQueueConfig[jobKey]{
			Name: "ADConfigDiscoverer",
		}),
		disco:       disco,
		services:    services,
		onResult:    onResult,
		maxAttempts: cfg.MaxAttempts,
		retryDelay:  cfg.RetryDelay,
		workers:     cfg.Workers,
		jobs:        map[jobKey]*jobState{},
		telStore:    telStore,
	}
}

// Enqueue schedules a discovery probe for the given service / integration.
func (w *Worker) Enqueue(svcID, tplDigest, integrationName string) {
	k := jobKey{svcID: svcID, tplDigest: tplDigest, integrationName: integrationName}
	w.m.Lock()
	st, alreadyPending := w.jobs[k]
	if !alreadyPending {
		st = &jobState{}
		w.jobs[k] = st
		if w.telStore != nil {
			w.telStore.DiscoveryQueueDepth.Inc(integrationName, entityKindFromSvcID(svcID))
		}
	}
	st.requested = true
	w.m.Unlock()
	w.queue.Add(k)
}

// Start spins up the worker goroutines.
func (w *Worker) Start() {
	w.startStopMu.Lock()
	defer w.startStopMu.Unlock()
	if w.started {
		return
	}
	w.started = true
	w.stopCh = make(chan struct{})
	for range w.workers {
		w.workerWG.Add(1)
		go w.run()
	}
}

// Stop shuts the workqueue down and waits for all worker goroutines to exit.
func (w *Worker) Stop() {
	w.startStopMu.Lock()
	defer w.startStopMu.Unlock()
	if !w.started {
		return
	}
	w.started = false
	close(w.stopCh)
	w.queue.ShutDown()
	w.workerWG.Wait()
}

func (w *Worker) run() {
	defer w.workerWG.Done()
	wait.Until(func() {
		for w.processNext() {
		}
	}, time.Second, w.stopCh)
}

func (w *Worker) processNext() bool {
	key, quit := w.queue.Get()
	if quit {
		return false
	}
	defer w.queue.Done(key)

	// A key without state already reached a terminal outcome. This entry is a
	// leftover delayed retry from a chain that overlapped with a re-Enqueue, so
	// skip it. Without this, the stale entry would retry forever.
	if !w.startProbe(key) {
		return true
	}

	// If service is not found, drop the attempt permanently.
	svc, ok := w.services.LookupService(key.svcID)
	if !ok {
		w.recordResult(key.integrationName, "service_not_found", key.svcID)
		w.finish(key)
		return true
	}

	serviceJSON, hasHost, err := marshalService(svc)
	if err != nil {
		log.Debugf("marshalling service %s failed: %v", key.svcID, err)
		w.requeueOrDrop(key)
		return true
	}
	if !hasHost {
		// No reachable host yet — typical during container startup. Retry.
		log.Debugf("service %s has no host yet, retrying", key.svcID)
		w.requeueOrDrop(key)
		return true
	}

	resultJSON, err := w.disco.DiscoverConfig(key.integrationName, serviceJSON)
	if err != nil {
		if _, ok := errors.AsType[PermFail](err); ok {
			log.Debugf("DiscoveryConfig for integration %s on service %s failed permanently: %v", key.integrationName, key.svcID, err)
			w.recordResult(key.integrationName, "permanent_failure", key.svcID)
			w.finish(key)
			return true
		}
		log.Debugf("DiscoveryConfig for integration %s on service %s failed: %v", key.integrationName, key.svcID, err)
		w.requeueOrDrop(key)
		return true
	}
	if resultJSON == "" {
		log.Debugf("DiscoveryConfig for integration %s returned empty result for %s", key.integrationName, key.svcID)
		w.requeueOrDrop(key)
		return true
	}

	configs, err := parseDiscoveryResult(key.integrationName, resultJSON)
	if err != nil {
		log.Warnf("DiscoveryConfig for integration %s returned invalid result for %s: %v", key.integrationName, key.svcID, err)
		w.requeueOrDrop(key)
		return true
	}
	if len(configs) == 0 {
		log.Debugf("DiscoveryConfig for integration %s returned no configs for %s", key.integrationName, key.svcID)
		w.requeueOrDrop(key)
		return true
	}

	w.recordResult(key.integrationName, "success", key.svcID)
	w.finish(key)
	w.onResult(key.svcID, key.tplDigest, configs)
	return true
}

// startProbe marks the start of a probe for key. It returns false when the key
// has no state, meaning the queue entry is a leftover delayed retry.
func (w *Worker) startProbe(key jobKey) bool {
	w.m.Lock()
	defer w.m.Unlock()
	st, tracked := w.jobs[key]
	if !tracked {
		return false
	}
	st.requested = false
	return true
}

func (w *Worker) requeueOrDrop(key jobKey) {
	w.m.Lock()
	st, tracked := w.jobs[key]
	attempt := 0
	if tracked {
		st.attempts++
		attempt = st.attempts
	}
	w.m.Unlock()
	if !tracked {
		return
	}
	if attempt >= w.maxAttempts {
		log.Debugf("Giving up on DiscoveryConfig for integration %s for service %s after %d attempts",
			key.integrationName, key.svcID, attempt)
		w.recordResult(key.integrationName, "max_attempts_exceeded", key.svcID)
		w.finish(key)
		return
	}
	w.queue.AddAfter(key, w.retryDelay)
}

// finish handles a terminal outcome for key. Normally it releases the key's
// state. If Enqueue was called while the probe ran, the workqueue re-runs the
// key once the probe is done; keep the state with a fresh budget so that run
// probes the updated service.
func (w *Worker) finish(key jobKey) {
	w.m.Lock()
	defer w.m.Unlock()
	st, tracked := w.jobs[key]
	if !tracked {
		return
	}
	if st.requested {
		st.attempts = 0
		return
	}
	delete(w.jobs, key)
	if w.telStore != nil {
		w.telStore.DiscoveryQueueDepth.Dec(key.integrationName, entityKindFromSvcID(key.svcID))
	}
}

// recordResult increments the discovery results counter for the given
// integration name, result type, and entity kind derived from svcID.
// It is a no-op when telemetry is not wired.
func (w *Worker) recordResult(integrationName, result, svcID string) {
	if w.telStore != nil {
		w.telStore.DiscoveryResults.Inc(integrationName, result, entityKindFromSvcID(svcID))
	}
}

// entityKindFromSvcID extracts the scheme prefix from a service ID of the form
// "<kind>://<id>" (e.g. "process", "docker", "containerd")
func entityKindFromSvcID(svcID string) string {
	if entityKind, _, ok := strings.Cut(svcID, "://"); ok {
		return entityKind
	}
	return "unknown"
}

// runOnce is exported for tests so they can drive the worker synchronously.
func (w *Worker) runOnce(ctx context.Context) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		w.processNext()
	}()
	select {
	case <-done:
	case <-ctx.Done():
	}
}
