// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package store

import (
	"context"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/client-go/tools/cache"

	"github.com/DataDog/datadog-agent/pkg/clusteragent/clusterchecks/types"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

const (
	// defaultSharedWatchRestartDelay batches subscriptions that arrive together,
	// such as several shards scheduled by one dispatch, into one relist.
	defaultSharedWatchRestartDelay = 2 * time.Second
	// defaultSharedWatchIdleTimeout keeps an unused watch alive briefly so a
	// rebalance that unschedules and reschedules a shard does not relist.
	defaultSharedWatchIdleTimeout = 30 * time.Second
)

type watchOpKind int

const (
	opAdd watchOpKind = iota
	opUpdate
	opDelete
)

// watchOp is one pending store call for a single object.
type watchOp struct {
	kind watchOpKind
	obj  interface{}
}

// pendingReplace is a full list waiting to be applied.
type pendingReplace struct {
	list            []interface{}
	resourceVersion string
}

// pendingEvents holds the events a subscriber's worker has not applied yet,
// merged so that only the latest state of each object is kept. Metrics only
// reflect an object's latest state, so applying superseded updates would be
// wasted work. Memory is bounded by the objects the subscriber owns, plus at
// most one list, whatever the event rate.
type pendingEvents struct {
	mu      sync.Mutex
	replace *pendingReplace
	ops     map[string]watchOp
}

// setReplace records a full list. It supersedes everything pending.
func (p *pendingEvents) setReplace(list []interface{}, resourceVersion string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.replace = &pendingReplace{list: list, resourceVersion: resourceVersion}
	p.ops = nil
}

// set records op as the latest event for key, replacing any earlier one.
func (p *pendingEvents) set(key string, op watchOp) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.ops == nil {
		p.ops = make(map[string]watchOp)
	}
	p.ops[key] = op
}

// take returns and clears everything pending.
func (p *pendingEvents) take() (*pendingReplace, map[string]watchOp) {
	p.mu.Lock()
	defer p.mu.Unlock()
	replace, ops := p.replace, p.ops
	p.replace, p.ops = nil, nil
	return replace, ops
}

// objectKey identifies an object the way MetricsStore does, by UID, falling
// back to its namespace and name.
func objectKey(obj interface{}) string {
	if tombstone, ok := obj.(cache.DeletedFinalStateUnknown); ok {
		if tombstone.Obj != nil {
			if o, err := meta.Accessor(tombstone.Obj); err == nil && o.GetUID() != "" {
				return "uid:" + string(o.GetUID())
			}
		}
		return "key:" + tombstone.Key
	}
	o, err := meta.Accessor(obj)
	if err != nil {
		return ""
	}
	if uid := o.GetUID(); uid != "" {
		return "uid:" + string(uid)
	}
	if o.GetNamespace() == "" {
		return "key:" + o.GetName()
	}
	return "key:" + o.GetNamespace() + "/" + o.GetName()
}

// StartWatchFunc starts a reflector that feeds sink with objects from
// namespace until ctx is cancelled. An empty namespace watches all namespaces.
// The reflector must not list or watch objects from excludedNamespaces; see
// NamespaceExclusionFieldSelector.
type StartWatchFunc func(ctx context.Context, sink cache.Store, namespace string, excludedNamespaces []string)

// AcceptFunc reports whether a subscriber owns objects from namespace. An
// empty namespace denotes a cluster-scoped object.
type AcceptFunc func(namespace string) bool

// SharedWatchManager owns cluster-wide reflectors shared by every KSM shard in
// this process. Each reflector feeds a fan-out store that routes objects to the
// subscribers that own them; objects no local subscriber owns are dropped.
//
// To avoid receiving and decoding objects only to drop them, each reflector
// asks the API server to leave out the namespaces that no local subscriber
// owns, up to maxExcludedNamespaces of them. The namespaces are learned from
// the watch's own lists and events, so the first list of a watch is
// unfiltered, and the watch restarts once with the exclusions applied.
//
// Beyond the cap, the busiest namespaces are excluded. Each watch measures
// the load of the namespaces it observes; the manager reports it to the
// Cluster Agent, which merges the reports of every runner, and ranks with
// that cluster-wide load when it has a recent one. See namespace_load.go.
type SharedWatchManager struct {
	ctx          context.Context
	restartDelay time.Duration
	idleTimeout  time.Duration

	maxExcludedNamespaces    int
	exclusionRefreshInterval time.Duration

	mu      sync.Mutex
	watches map[string]*sharedWatch

	now func() time.Time
	// loadMu guards the cluster-wide load, per kind and namespace, received
	// at clusterLoadsAt. It is never held while taking another lock.
	loadMu         sync.Mutex
	clusterLoads   map[string]map[string]types.NamespaceLoad
	clusterLoadsAt time.Time
}

// NewSharedWatchManager returns a manager whose reflectors stop when ctx ends.
func NewSharedWatchManager(ctx context.Context) *SharedWatchManager {
	return newSharedWatchManager(ctx, defaultSharedWatchRestartDelay, defaultSharedWatchIdleTimeout)
}

func newSharedWatchManager(ctx context.Context, restartDelay, idleTimeout time.Duration) *SharedWatchManager {
	return &SharedWatchManager{
		ctx:                      ctx,
		restartDelay:             restartDelay,
		idleTimeout:              idleTimeout,
		maxExcludedNamespaces:    defaultMaxExcludedNamespaces,
		exclusionRefreshInterval: defaultExclusionRefreshInterval,
		watches:                  make(map[string]*sharedWatch),
		now:                      time.Now,
	}
}

// Subscribe routes objects from the watch identified by key to sink when
// accept returns true for their namespace. Subscriptions with the same key
// must watch the same data; start is only used when no reflector exists yet.
// kind ("group/Kind") labels the namespace load the watch reports; an empty
// kind reports nothing.
//
// A reflector has no object cache, so a subscriber joining a running watch is
// served by restarting the reflector: its next list replaces every
// subscriber's contents, including the new one.
//
// Each subscription applies events to its sink on its own goroutine, so
// colocated shards generate metrics in parallel rather than one after another
// on the reflector goroutine. The reflector never waits for a subscriber.
func (m *SharedWatchManager) Subscribe(key, kind string, start StartWatchFunc, accept AcceptFunc, sink cache.Store) *SharedWatchSubscription {
	sub := &SharedWatchSubscription{
		accept: accept,
		sink:   sink,
		wake:   make(chan struct{}, 1),
		done:   make(chan struct{}),
	}
	go sub.work(m.ctx)

	m.mu.Lock()
	defer m.mu.Unlock()

	w, found := m.watches[key]
	if !found {
		w = &sharedWatch{
			manager:    m,
			key:        key,
			kind:       kind,
			start:      start,
			subs:       make(map[*SharedWatchSubscription]struct{}),
			namespaces: make(map[string]*namespaceLoad),
		}
		m.watches[key] = w
	}
	sub.watch = w

	w.mu.Lock()
	w.subs[sub] = struct{}{}
	w.mu.Unlock()

	if w.idleTimer != nil {
		w.idleTimer.Stop()
		w.idleTimer = nil
	}

	if w.cancel == nil {
		w.runLocked()
	} else {
		w.scheduleRestartLocked()
	}
	return sub
}

// WatchCount returns the number of reflectors currently owned by the manager.
func (m *SharedWatchManager) WatchCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.watches)
}

// SharedWatchSubscription is one subscriber's handle on a shared watch.
type SharedWatchSubscription struct {
	watch  *sharedWatch
	accept AcceptFunc
	sink   cache.Store
	synced atomic.Bool
	closed atomic.Bool

	// pending is filled by the fan-out store and drained by work. wake holds
	// at most one signal, so notifying never blocks. done is closed by
	// Unsubscribe.
	pending pendingEvents
	wake    chan struct{}
	done    chan struct{}
}

// work applies pending events to the sink until the subscription ends or the
// manager stops.
func (s *SharedWatchSubscription) work(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.done:
			return
		case <-s.wake:
			s.applyPending()
		}
	}
}

// applyPending applies a pending list first, then the per-object events that
// arrived after it. Events for different objects are independent, so their
// order does not matter.
func (s *SharedWatchSubscription) applyPending() {
	replace, ops := s.pending.take()
	if replace != nil {
		if err := s.sink.Replace(replace.list, replace.resourceVersion); err != nil {
			log.Debugf("shared KSM watch %s failed to replace subscriber contents: %s", s.watch.key, err)
		} else {
			s.synced.Store(true)
		}
	}
	for _, op := range ops {
		var err error
		switch op.kind {
		case opAdd:
			err = s.sink.Add(op.obj)
		case opUpdate:
			err = s.sink.Update(op.obj)
		case opDelete:
			err = s.sink.Delete(op.obj)
		}
		if err != nil {
			log.Debugf("shared KSM watch %s failed to apply event: %s", s.watch.key, err)
		}
	}
}

func (s *SharedWatchSubscription) notify() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// HasSynced reports whether a full list including this subscriber has been
// delivered. Until then the sink may be missing objects.
func (s *SharedWatchSubscription) HasSynced() bool {
	return s.synced.Load()
}

// Sink returns the store this subscription feeds.
func (s *SharedWatchSubscription) Sink() cache.Store {
	return s.sink
}

// Unsubscribe stops routing objects to the sink. The reflector stops after
// the idle timeout if no subscriber remains. Pending events not yet applied
// are dropped. Unsubscribe is idempotent.
func (s *SharedWatchSubscription) Unsubscribe() {
	if s.closed.Swap(true) {
		return
	}
	w := s.watch
	m := w.manager

	m.mu.Lock()
	defer m.mu.Unlock()

	w.mu.Lock()
	delete(w.subs, s)
	remaining := len(w.subs)
	w.mu.Unlock()
	close(s.done)

	if remaining == 0 && w.idleTimer == nil {
		w.idleTimer = time.AfterFunc(m.idleTimeout, w.stopIfIdle)
	}
	if remaining > 0 {
		// The namespaces this subscriber owned may now be excluded.
		w.refreshExclusionsLocked(0)
	}
}

// sharedWatch is one reflector and its subscribers. Lifecycle fields are
// guarded by manager.mu; subs and generation are guarded by mu, which routing
// holds for reading so subscription changes never interleave with a delivery.
type sharedWatch struct {
	manager *SharedWatchManager
	key     string
	kind    string
	start   StartWatchFunc

	// guarded by manager.mu
	cancel       context.CancelFunc
	restartTimer *time.Timer
	idleTimer    *time.Timer
	refreshTimer *time.Timer
	// excluded is the sorted list of namespaces the running reflector leaves
	// out, set when it started at excludedAt. exclusionInformed reports
	// whether any namespace was known then; until one is, the first list
	// refreshes the exclusions without waiting for the refresh interval.
	excluded          []string
	excludedAt        time.Time
	exclusionInformed bool

	mu         sync.RWMutex
	subs       map[*SharedWatchSubscription]struct{}
	generation uint64

	// nsMu guards namespaces and refreshPending. It is taken after mu when
	// both are held. namespaces maps each namespace seen in this watch to
	// the load it observes there. Excluded namespaces keep the object count
	// they had before they were excluded.
	nsMu           sync.Mutex
	namespaces     map[string]*namespaceLoad
	refreshPending bool
}

// runLocked starts a new reflector generation. The caller holds manager.mu.
func (w *sharedWatch) runLocked() {
	if w.cancel != nil {
		w.cancel()
	}

	w.mu.Lock()
	w.generation++
	generation := w.generation
	w.mu.Unlock()

	if w.refreshTimer != nil {
		w.refreshTimer.Stop()
		w.refreshTimer = nil
	}
	excluded := w.desiredExclusions()
	w.nsMu.Lock()
	w.exclusionInformed = len(w.namespaces) > 0
	w.nsMu.Unlock()
	w.excluded = excluded
	w.excludedAt = time.Now()
	excludedSet := make(map[string]struct{}, len(excluded))
	for _, namespace := range excluded {
		excludedSet[namespace] = struct{}{}
	}

	ctx, cancel := context.WithCancel(w.manager.ctx)
	w.cancel = cancel
	if len(excluded) > 0 {
		log.Infof("starting shared KSM watch %s (generation %d), excluding %d namespaces no local shard owns", w.key, generation, len(excluded))
		log.Debugf("shared KSM watch %s excludes namespaces %v", w.key, excluded)
	} else {
		log.Debugf("starting shared KSM watch %s (generation %d)", w.key, generation)
	}
	w.start(ctx, &fanoutStore{watch: w, generation: generation, excluded: excludedSet}, "", excluded)
}

// desiredExclusions returns the namespaces the reflector should leave out:
// the known namespaces that no subscriber accepts. The caller holds
// manager.mu.
func (w *sharedWatch) desiredExclusions() []string {
	w.mu.RLock()
	accepts := make([]AcceptFunc, 0, len(w.subs))
	for sub := range w.subs {
		accepts = append(accepts, sub.accept)
	}
	w.mu.RUnlock()

	scores, _ := w.namespaceScores(w.manager.now())
	return namespacesToExclude(scores, accepts, w.manager.maxExcludedNamespaces, w.excluded)
}

// requestExclusionRefreshLocked asks, without blocking, for the exclusions of
// generation to be compared with the desired ones. The caller holds nsMu.
func (w *sharedWatch) requestExclusionRefreshLocked(generation uint64) {
	if w.refreshPending {
		return
	}
	w.refreshPending = true
	go func() {
		m := w.manager
		m.mu.Lock()
		defer m.mu.Unlock()
		w.refreshExclusionsLocked(generation)
	}()
}

// refreshExclusionsLocked restarts the reflector when the namespaces it should
// exclude differ from the ones it excludes. A restart relists, so after the
// first informed start it happens at most once per refresh interval. A
// generation of 0 means the current one. The caller holds manager.mu.
func (w *sharedWatch) refreshExclusionsLocked(generation uint64) {
	w.nsMu.Lock()
	w.refreshPending = false
	w.nsMu.Unlock()

	// A stopped watch has nothing to refresh, and a scheduled restart
	// recomputes the exclusions anyway.
	if w.cancel == nil || w.restartTimer != nil {
		return
	}
	w.mu.RLock()
	current := w.generation
	w.mu.RUnlock()
	if generation != 0 && generation != current {
		return
	}

	desired := w.desiredExclusions()
	if slices.Equal(desired, w.excluded) {
		return
	}
	m := w.manager
	if w.exclusionInformed {
		if wait := m.exclusionRefreshInterval - time.Since(w.excludedAt); wait > 0 {
			if w.refreshTimer == nil {
				w.refreshTimer = time.AfterFunc(wait, func() {
					m.mu.Lock()
					defer m.mu.Unlock()
					w.refreshTimer = nil
					w.refreshExclusionsLocked(0)
				})
			}
			return
		}
	}
	log.Debugf("shared KSM watch %s will restart to exclude %d namespaces instead of %d", w.key, len(desired), len(w.excluded))
	w.scheduleRestartLocked()
}

func (w *sharedWatch) scheduleRestartLocked() {
	if w.restartTimer != nil {
		return
	}
	w.restartTimer = time.AfterFunc(w.manager.restartDelay, func() {
		m := w.manager
		m.mu.Lock()
		defer m.mu.Unlock()
		w.restartTimer = nil
		// A stopped watch has no reflector to restart.
		if w.cancel == nil {
			return
		}
		w.runLocked()
	})
}

func (w *sharedWatch) stopIfIdle() {
	m := w.manager
	m.mu.Lock()
	defer m.mu.Unlock()

	w.idleTimer = nil
	w.mu.RLock()
	idle := len(w.subs) == 0
	w.mu.RUnlock()
	if !idle {
		return
	}

	if w.restartTimer != nil {
		w.restartTimer.Stop()
		w.restartTimer = nil
	}
	if w.refreshTimer != nil {
		w.refreshTimer.Stop()
		w.refreshTimer = nil
	}
	if w.cancel != nil {
		w.cancel()
		w.cancel = nil
	}
	if m.watches[w.key] == w {
		delete(m.watches, w.key)
	}
	log.Debugf("stopped idle shared KSM watch %s", w.key)
}

// fanoutStore is the cache.Store a shared reflector writes into. It only
// filters and records pending events, which never blocks; each subscriber's
// worker applies them. Deliveries from a superseded generation are dropped,
// so a cancelled reflector that is still finishing a list cannot overwrite the
// new generation's data. A new generation starts with a list, which
// supersedes whatever the previous generation left pending.
type fanoutStore struct {
	watch      *sharedWatch
	generation uint64
	// excluded holds the namespaces this generation's reflector leaves out.
	excluded map[string]struct{}

	// lastResourceVersion is the resource version of the last list or
	// bookmark. The reflector does not read it back; it only satisfies
	// cache.Store.
	lastResourceVersion atomic.Value
}

var _ cache.Store = (*fanoutStore)(nil)

func objectNamespace(obj interface{}) (string, bool) {
	if tombstone, ok := obj.(cache.DeletedFinalStateUnknown); ok {
		namespace, _, err := cache.SplitMetaNamespaceKey(tombstone.Key)
		return namespace, err == nil
	}
	o, err := meta.Accessor(obj)
	if err != nil {
		return "", false
	}
	return o.GetNamespace(), true
}

func (f *fanoutStore) route(kind watchOpKind, obj interface{}) error {
	namespace, ok := objectNamespace(obj)
	key := objectKey(obj)
	if !ok || key == "" {
		log.Debugf("shared KSM watch %s dropped object %T without metadata", f.watch.key, obj)
		return nil
	}

	f.watch.mu.RLock()
	defer f.watch.mu.RUnlock()
	if f.generation != f.watch.generation {
		return nil
	}
	accepted := false
	for sub := range f.watch.subs {
		if sub.accept(namespace) {
			accepted = true
			sub.pending.set(key, watchOp{kind: kind, obj: obj})
			sub.notify()
		}
	}
	if namespace != "" {
		f.recordEvent(namespace, kind, accepted)
	}
	return nil
}

// recordEvent adds an event to the load of namespace. When no subscriber owns
// a namespace new to the watch, the reflector may be restarted to exclude it.
// The caller holds watch.mu for reading.
func (f *fanoutStore) recordEvent(namespace string, kind watchOpKind, accepted bool) {
	w := f.watch
	now := w.manager.now()
	w.nsMu.Lock()
	defer w.nsMu.Unlock()
	load, known := w.namespaces[namespace]
	if !known {
		load = &namespaceLoad{}
		w.namespaces[namespace] = load
	}
	load.recordEvent(kind, now)
	if !known && !accepted {
		w.requestExclusionRefreshLocked(f.generation)
	}
}

// Add implements cache.Store.
func (f *fanoutStore) Add(obj interface{}) error {
	return f.route(opAdd, obj)
}

// Update implements cache.Store.
func (f *fanoutStore) Update(obj interface{}) error {
	return f.route(opUpdate, obj)
}

// Delete implements cache.Store.
func (f *fanoutStore) Delete(obj interface{}) error {
	return f.route(opDelete, obj)
}

// Replace implements cache.Store. Every subscriber receives its subset, even
// an empty one, so objects deleted while the watch was down are cleared.
func (f *fanoutStore) Replace(list []interface{}, resourceVersion string) error {
	f.lastResourceVersion.Store(resourceVersion)
	namespaces := make([]string, len(list))
	valid := make([]bool, len(list))
	for i, obj := range list {
		namespaces[i], valid[i] = objectNamespace(obj)
	}

	f.watch.mu.RLock()
	defer f.watch.mu.RUnlock()
	if f.generation != f.watch.generation {
		return nil
	}
	for sub := range f.watch.subs {
		subset := make([]interface{}, 0)
		for i, obj := range list {
			if valid[i] && sub.accept(namespaces[i]) {
				subset = append(subset, obj)
			}
		}
		sub.pending.setReplace(subset, resourceVersion)
		sub.notify()
	}
	f.recordNamespaces(namespaces, valid)
	return nil
}

// recordNamespaces replaces the known namespaces with those of a full list,
// keeping the namespaces this generation excludes, since a list cannot show
// them, and the decayed event counts of the namespaces still listed. It then
// asks for the exclusions to be refreshed. The caller holds watch.mu for
// reading.
func (f *fanoutStore) recordNamespaces(namespaces []string, valid []bool) {
	counts := make(map[string]int)
	for i, namespace := range namespaces {
		if valid[i] && namespace != "" {
			counts[namespace]++
		}
	}

	w := f.watch
	w.nsMu.Lock()
	defer w.nsMu.Unlock()
	for namespace := range w.namespaces {
		_, excluded := f.excluded[namespace]
		_, listed := counts[namespace]
		if !excluded && !listed {
			delete(w.namespaces, namespace)
		}
	}
	for namespace, count := range counts {
		load, known := w.namespaces[namespace]
		if !known {
			load = &namespaceLoad{}
			w.namespaces[namespace] = load
		}
		load.objects = count
	}
	w.requestExclusionRefreshLocked(f.generation)
}

// Bookmark implements cache.Store. Subscriber sinks do not need bookmarks.
func (f *fanoutStore) Bookmark(resourceVersion string) {
	f.lastResourceVersion.Store(resourceVersion)
}

// LastStoreSyncResourceVersion implements cache.Store.
func (f *fanoutStore) LastStoreSyncResourceVersion() string {
	rv, _ := f.lastResourceVersion.Load().(string)
	return rv
}

// Resync implements cache.Store. The fan-out store holds no objects to replay.
func (f *fanoutStore) Resync() error { return nil }

// List implements cache.Store. Objects live only in subscriber sinks.
func (f *fanoutStore) List() []interface{} { return nil }

// ListKeys implements cache.Store.
func (f *fanoutStore) ListKeys() []string { return nil }

// Get implements cache.Store.
func (f *fanoutStore) Get(interface{}) (interface{}, bool, error) { return nil, false, nil }

// GetByKey implements cache.Store.
func (f *fanoutStore) GetByKey(string) (interface{}, bool, error) { return nil, false, nil }
