// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build kubeapiserver

// Package gputopologygate tells the Cluster Agent gpu_topology check whether
// the workloadmeta data it reads is complete.
//
// The kubeapiserver workloadmeta collector registers the stores the check
// needs: nodes, pods, Kueue ResourceFlavors and Topologies, and KAI Scheduler
// Topologies. Until the pod
// store's first LIST is done, every node would look free, so the check must
// not report anything before Synced is true.
package gputopologygate

import "sync"

// Store is a store whose initial LIST can be waited for.
type Store interface {
	HasSynced() bool
}

// Gate holds the stores the gpu_topology check needs.
type Gate struct {
	mu       sync.Mutex
	stores   []Store
	podStore Store
}

// New returns a Gate with no store. It isn't synced until a pod store is set.
func New() *Gate {
	return &Gate{}
}

// AddStores registers stores, other than the pod store, that must be synced.
// A store that couldn't be started (missing CRD or RBAC) isn't registered, so
// it doesn't block the check forever.
func (g *Gate) AddStores(stores ...Store) {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.stores = append(g.stores, stores...)
}

// SetPodStore sets the pod store. It must be called after every other store is
// registered with AddStores: until then, Synced is false, so the gate can't
// open while a store is still missing (e.g. while the scheduler RBAC is probed).
func (g *Gate) SetPodStore(store Store) {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.podStore = store
}

// Synced returns true when the pod store runs and it and every other
// registered store finished their initial LIST.
func (g *Gate) Synced() bool {
	if g == nil {
		return false
	}

	g.mu.Lock()
	defer g.mu.Unlock()
	if g.podStore == nil || !g.podStore.HasSynced() {
		return false
	}
	for _, store := range g.stores {
		if !store.HasSynced() {
			return false
		}
	}
	return true
}
