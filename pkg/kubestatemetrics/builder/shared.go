// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

package builder

import (
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime/schema"
	clientset "k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"

	"github.com/DataDog/datadog-agent/pkg/util/kubernetes/sharedinformers"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

// WithSharedInformers makes the stores of the resources that other checks also
// watch read from the process-wide shared informers instead of their own
// reflectors.
func (b *Builder) WithSharedInformers(registry *sharedinformers.Registry) {
	b.sharedInformers = registry
}

func sharedGVR(expectedType interface{}) (schema.GroupVersionResource, bool) {
	switch expectedType.(type) {
	case *appsv1.Deployment:
		return appsv1.SchemeGroupVersion.WithResource("deployments"), true
	case *appsv1.ReplicaSet:
		return appsv1.SchemeGroupVersion.WithResource("replicasets"), true
	case *corev1.Pod:
		return corev1.SchemeGroupVersion.WithResource("pods"), true
	}
	return schema.GroupVersionResource{}, false
}

// startSharedInformer feeds the store from the shared informer of the resource,
// and reports whether it did. It does not when sharing is off, the resource is
// not shared, or the store lists from the API server cache, which the shared
// informers do not.
func (b *Builder) startSharedInformer(expectedType interface{}, store cache.Store, client interface{}, namespace, fieldSelector string, useAPIServerCache bool) bool {
	if b.sharedInformers == nil || useAPIServerCache {
		return false
	}
	gvr, ok := sharedGVR(expectedType)
	if !ok {
		return false
	}
	kubeClient, ok := client.(clientset.Interface)
	if !ok {
		return false
	}

	key := sharedinformers.Key{GVR: gvr, Namespace: namespace, FieldSelector: fieldSelector}
	handle, err := b.sharedInformers.Acquire(kubeClient, key)
	if err != nil {
		log.Warnf("Falling back to a dedicated reflector for %s: %v", key, err)
		return false
	}
	registration, err := handle.Informer.AddEventHandlerWithResyncPeriod(storeHandler{store: store}, 0)
	if err != nil {
		handle.Release()
		log.Warnf("Falling back to a dedicated reflector for %s: %v", key, err)
		return false
	}
	handle.Start()
	log.Debugf("Using the shared informer of %s", key)

	go func() {
		<-b.ctx.Done()
		if err := handle.Informer.RemoveEventHandler(registration); err != nil {
			log.Debugf("Failed to remove the handler of %s: %v", key, err)
		}
		handle.Release()
	}()
	return true
}

// storeHandler applies the events of an informer to a metrics store, like the
// reflector that the store has otherwise.
type storeHandler struct {
	store cache.Store
}

func (h storeHandler) OnAdd(obj interface{}, _ bool) {
	if err := h.store.Add(obj); err != nil {
		log.Debugf("Failed to add an object to the metrics store: %v", err)
	}
}

// OnUpdate skips the resyncs and relist replays of unchanged objects, which the
// dedicated reflector does not turn into updates either. A relist reports an
// object recreated with the same name as an update, so the metrics of the old
// UID are removed first.
func (h storeHandler) OnUpdate(oldObj, newObj interface{}) {
	o, oldErr := meta.Accessor(oldObj)
	n, newErr := meta.Accessor(newObj)
	if oldErr == nil && newErr == nil {
		if o.GetResourceVersion() == n.GetResourceVersion() {
			return
		}
		if o.GetUID() != n.GetUID() {
			h.OnDelete(oldObj)
		}
	}
	if err := h.store.Update(newObj); err != nil {
		log.Debugf("Failed to update an object in the metrics store: %v", err)
	}
}

func (h storeHandler) OnDelete(obj interface{}) {
	if tombstone, ok := obj.(cache.DeletedFinalStateUnknown); ok {
		obj = tombstone.Obj
	}
	if err := h.store.Delete(obj); err != nil {
		log.Debugf("Failed to delete an object from the metrics store: %v", err)
	}
}
