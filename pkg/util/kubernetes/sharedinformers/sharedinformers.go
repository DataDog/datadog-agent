// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

// Package sharedinformers lets the checks that run in the same process share
// one informer per watched resource, instead of each opening its own LIST and
// WATCH. It is experimental and gated by kubernetes_shared_informers.enabled.
package sharedinformers

import (
	"fmt"
	"sync"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	appsinformers "k8s.io/client-go/informers/apps/v1"
	coreinformers "k8s.io/client-go/informers/core/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"

	pkgconfigsetup "github.com/DataDog/datadog-agent/pkg/config/setup"
)

// ResyncPeriod is the resync period of the shared informers, the one the
// orchestrator check uses. Handlers that do not need resyncs register with 0.
const ResyncPeriod = 300 * time.Second

var (
	pods        = schema.GroupVersionResource{Version: "v1", Resource: "pods"}
	deployments = schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}
	replicasets = schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "replicasets"}
)

// Key identifies a shared informer: two consumers share one only when they
// watch the same objects.
type Key struct {
	GVR           schema.GroupVersionResource
	Namespace     string
	FieldSelector string
	LabelSelector string
}

func (k Key) String() string {
	return fmt.Sprintf("%s ns=%q fields=%q labels=%q", k.GVR, k.Namespace, k.FieldSelector, k.LabelSelector)
}

// Enabled reports whether the checks share their informers.
func Enabled() bool {
	return pkgconfigsetup.Datadog().GetBool("kubernetes_shared_informers.enabled")
}

// Supported reports whether a resource can be shared.
func Supported(gvr schema.GroupVersionResource) bool {
	return gvr == pods || gvr == deployments || gvr == replicasets
}

// Registry holds the shared informers of a process.
type Registry struct {
	mu      sync.Mutex
	entries map[Key]*entry
}

type entry struct {
	client   kubernetes.Interface
	informer cache.SharedIndexInformer
	refs     int
	started  bool
	stop     chan struct{}
}

// NewRegistry returns an empty registry.
func NewRegistry() *Registry {
	return &Registry{entries: map[Key]*entry{}}
}

var global = NewRegistry()

// Global returns the registry of the process.
func Global() *Registry { return global }

// Handle is the hold of a consumer on a shared informer.
type Handle struct {
	Informer cache.SharedIndexInformer

	registry *Registry
	key      Key
	entry    *entry
	once     sync.Once
}

// Acquire returns the informer of a key, creating it on the first acquire. It
// fails when another client holds the key. A consumer adds its handlers, then
// starts the informer, so that they see every event from the first list.
func (r *Registry) Acquire(client kubernetes.Interface, key Key) (*Handle, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	e, ok := r.entries[key]
	if ok && e.client != client {
		return nil, fmt.Errorf("the informer of %s is held with another client", key)
	}
	if !ok {
		informer, err := newInformer(client, key)
		if err != nil {
			return nil, err
		}
		e = &entry{client: client, informer: informer, stop: make(chan struct{})}
		r.entries[key] = e
	}
	e.refs++
	return &Handle{Informer: e.informer, registry: r, key: key, entry: e}, nil
}

// Start runs the informer, unless it already runs.
func (h *Handle) Start() {
	h.registry.mu.Lock()
	defer h.registry.mu.Unlock()
	if h.entry.started || h.entry.refs == 0 {
		return
	}
	h.entry.started = true
	go h.entry.informer.Run(h.entry.stop)
}

// Release drops the hold, and stops the informer after the last release. It is
// safe to call more than once.
func (h *Handle) Release() {
	h.once.Do(func() {
		h.registry.mu.Lock()
		defer h.registry.mu.Unlock()
		h.entry.refs--
		if h.entry.refs == 0 {
			close(h.entry.stop)
			delete(h.registry.entries, h.key)
		}
	})
}

// Refs returns the number of holders of a key.
func (r *Registry) Refs(key Key) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	if e, ok := r.entries[key]; ok {
		return e.refs
	}
	return 0
}

func newInformer(client kubernetes.Interface, key Key) (cache.SharedIndexInformer, error) {
	indexers := cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc}
	tweak := func(o *metav1.ListOptions) {
		o.FieldSelector = key.FieldSelector
		o.LabelSelector = key.LabelSelector
	}
	switch key.GVR {
	case pods:
		return coreinformers.NewFilteredPodInformer(client, key.Namespace, ResyncPeriod, indexers, tweak), nil
	case deployments:
		return appsinformers.NewFilteredDeploymentInformer(client, key.Namespace, ResyncPeriod, indexers, tweak), nil
	case replicasets:
		return appsinformers.NewFilteredReplicaSetInformer(client, key.Namespace, ResyncPeriod, indexers, tweak), nil
	}
	return nil, fmt.Errorf("shared informers do not support %s", key.GVR)
}
