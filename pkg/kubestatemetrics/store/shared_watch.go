// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package store

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/client-go/tools/cache"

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
type StartWatchFunc func(ctx context.Context, sink cache.Store, namespace string)

// AcceptFunc reports whether a subscriber owns objects from namespace. An
// empty namespace denotes a cluster-scoped object.
type AcceptFunc func(namespace string) bool

// SharedWatchManager owns cluster-wide reflectors shared by every KSM shard in
// this process. Each reflector feeds a fan-out store that routes objects to the
// subscribers that own them; objects no local subscriber owns are dropped.
type SharedWatchManager struct {
	ctx          context.Context
	restartDelay time.Duration
	idleTimeout  time.Duration

	mu      sync.Mutex
	watches map[string]*sharedWatch
}

// NewSharedWatchManager returns a manager whose reflectors stop when ctx ends.
func NewSharedWatchManager(ctx context.Context) *SharedWatchManager {
	return newSharedWatchManager(ctx, defaultSharedWatchRestartDelay, defaultSharedWatchIdleTimeout)
}

func newSharedWatchManager(ctx context.Context, restartDelay, idleTimeout time.Duration) *SharedWatchManager {
	return &SharedWatchManager{
		ctx:          ctx,
		restartDelay: restartDelay,
		idleTimeout:  idleTimeout,
		watches:      make(map[string]*sharedWatch),
	}
}

// Subscribe routes objects from the watch identified by key to sink when
// accept returns true for their namespace. Subscriptions with the same key
// must watch the same data; start is only used when no reflector exists yet.
//
// A reflector has no object cache, so a subscriber joining a running watch is
// served by restarting the reflector: its next list replaces every
// subscriber's contents, including the new one.
//
// Each subscription applies events to its sink on its own goroutine, so
// colocated shards generate metrics in parallel rather than one after another
// on the reflector goroutine. The reflector never waits for a subscriber.
func (m *SharedWatchManager) Subscribe(key string, start StartWatchFunc, accept AcceptFunc, sink cache.Store) *SharedWatchSubscription {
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
		w = &sharedWatch{manager: m, key: key, start: start, subs: make(map[*SharedWatchSubscription]struct{})}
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
}

// sharedWatch is one reflector and its subscribers. Lifecycle fields are
// guarded by manager.mu; subs and generation are guarded by mu, which routing
// holds for reading so subscription changes never interleave with a delivery.
type sharedWatch struct {
	manager *SharedWatchManager
	key     string
	start   StartWatchFunc

	// guarded by manager.mu
	cancel       context.CancelFunc
	restartTimer *time.Timer
	idleTimer    *time.Timer

	mu         sync.RWMutex
	subs       map[*SharedWatchSubscription]struct{}
	generation uint64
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

	ctx, cancel := context.WithCancel(w.manager.ctx)
	w.cancel = cancel
	log.Debugf("starting shared KSM watch %s (generation %d)", w.key, generation)
	w.start(ctx, &fanoutStore{watch: w, generation: generation}, "")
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
	for sub := range f.watch.subs {
		if sub.accept(namespace) {
			sub.pending.set(key, watchOp{kind: kind, obj: obj})
			sub.notify()
		}
	}
	return nil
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
	return nil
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
