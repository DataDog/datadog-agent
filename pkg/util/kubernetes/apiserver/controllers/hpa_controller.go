// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

package controllers

import (
	"fmt"
	"maps"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/dynamic/dynamicinformer"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/workqueue"

	"github.com/DataDog/datadog-agent/pkg/clusteragent/autoscaling/custommetrics"
	"github.com/DataDog/datadog-agent/pkg/errors"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes/autoscalers"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

const (
	// maxRetries is the maximum number of times we try to process an autoscaler before it is dropped out of the hpaQueue.
	maxRetries = 10
)

// pollerConfig holds the configuration of the metrics poller
type pollerConfig struct {
	gcPeriodSeconds int
	refreshPeriod   int
}

type metricsBatch struct {
	data map[string]custommetrics.ExternalMetricValue
	m    sync.Mutex
}

// autoscalersController is responsible for synchronizing horizontal pod autoscalers from the Kubernetes
// apiserver to determine the metrics that need to be provided by the custom metrics server.
// This controller also queries Datadog for the values of detected external metrics.
//
// The controller takes care to garbage collect any data while processing updates/deletes
// so that the cache does not contain data for deleted hpas
// This controller is used by the Datadog Cluster Agent and supports Kubernetes 1.10+.
type autoscalersController struct {
	autoscalersLister       cache.GenericLister
	autoscalersListerSynced cache.InformerSynced
	wpaEnabled              bool
	wpaLister               cache.GenericLister
	wpaListerSynced         cache.InformerSynced

	// Autoscalers that need to be added to the cache.
	hpaQueue workqueue.TypedRateLimitingInterface[string]
	wpaQueue workqueue.TypedRateLimitingInterface[string]

	eventRecorder record.EventRecorder

	// used in unit tests to wait until hpas are synced
	autoscalers chan interface{}

	toStore      metricsBatch
	hpaProc      autoscalers.ProcessorInterface
	store        custommetrics.Store
	clientSet    kubernetes.Interface
	poller       pollerConfig
	isLeaderFunc func() bool
	mu           sync.Mutex
}

// runHPA starts the controller to process events about Horizontal Pod Autoscalers
func (h *autoscalersController) runHPA(stopCh <-chan struct{}) {
	defer h.hpaQueue.ShutDown()

	log.Infof("Starting HPA Controller ... ")
	defer log.Infof("Stopping HPA Controller")

	if !cache.WaitForCacheSync(stopCh, h.autoscalersListerSynced) {
		return
	}

	// wait.Until only checks stopCh between two runs of the worker, and the worker
	// blocks in the queue's Get() until the queue is shut down: run it in the
	// background, and let the deferred ShutDown make it return once stopCh is closed.
	go wait.Until(h.worker, time.Second, stopCh)
	<-stopCh
}

// enableHPA adds the handlers to the autoscalersController to support HPAs.
// The dynamic informer factory is only used on clusters that don't serve autoscaling/v2.
func (h *autoscalersController) enableHPA(client kubernetes.Interface, informerFactory informers.SharedInformerFactory, dynamicInformerFactory dynamicinformer.DynamicSharedInformerFactory) error {
	hpaGVR, err := autoscalers.DiscoverHPAGroupVersionResource(client)
	if err != nil {
		return fmt.Errorf("unable to discover HPA GroupVersionResource: %w", err)
	}

	genericInformerFactory, err := autoscalers.HPAInformer(hpaGVR, informerFactory, dynamicInformerFactory)
	if err != nil {
		return fmt.Errorf("error creating generic informer: %w", err)
	}

	informer := genericInformerFactory.Informer()
	if _, err := informer.AddEventHandler(
		cache.ResourceEventHandlerFuncs{
			AddFunc:    h.addAutoscaler,
			UpdateFunc: h.updateAutoscaler,
			DeleteFunc: h.deleteAutoscaler,
		},
	); err != nil {
		return fmt.Errorf("error adding event handler to hpa informer: %w", err)
	}

	h.autoscalersLister = genericInformerFactory.Lister()
	h.autoscalersListerSynced = informer.HasSynced
	return nil
}

func (h *autoscalersController) worker() {
	for h.processNextHPA() {
	}
}

func (h *autoscalersController) processNextHPA() bool {
	key, quit := h.hpaQueue.Get()
	if quit {
		log.Infof("HPA controller hpaQueue is shutting down, stopping processing")
		return false
	}
	log.Tracef("Processing %s", key)
	defer h.hpaQueue.Done(key)

	err := h.syncHPA(key)
	h.handleErr(err, key)

	// Debug output for unit tests only
	if h.autoscalers != nil {
		h.autoscalers <- key
	}
	return true
}

func (h *autoscalersController) syncHPA(key interface{}) error {
	h.mu.Lock()
	defer h.mu.Unlock()

	ns, name, err := cache.SplitMetaNamespaceKey(key.(string))
	if err != nil {
		log.Errorf("Could not split the key: %v", err)
		return err
	}

	hpaCached, err := h.autoscalersLister.ByNamespace(ns).Get(name)
	switch {
	case errors.IsNotFound(err):
		// The object was deleted before we processed the add/update handle. Local store does not have the Ref data anymore. The GC will clean up the Global Store.
		log.Infof("HorizontalPodAutoscaler %v has been deleted but was not caught in the EventHandler. GC will cleanup.", key)
	case err != nil:
		log.Errorf("Unable to retrieve Horizontal Pod Autoscaler %v from store: %v", key, err)
	default:
		if hpaCached == nil {
			log.Errorf("Could not parse empty hpa %s/%s from local store", ns, name)
			return errIsEmpty
		}
		emList := autoscalers.InspectHPA(hpaCached)
		if len(emList) == 0 {
			return nil
		}
		newMetrics := h.hpaProc.ProcessEMList(emList)
		h.toStore.m.Lock()
		maps.Copy(h.toStore.data, newMetrics)
		h.toStore.m.Unlock()
		log.Tracef("Local batch cache of Ref is %v", h.toStore.data)
	}
	return err
}

func (h *autoscalersController) addAutoscaler(obj interface{}) {
	newAutoscaler, ok := obj.(metav1.Object)
	if !ok {
		log.Errorf("Expected a metav1.Object type, got: %v", obj)
		return
	}
	log.Debugf("Adding autoscaler %s/%s", newAutoscaler.GetNamespace(), newAutoscaler.GetName())
	h.eventRecorder.Event(obj.(runtime.Object), corev1.EventTypeNormal, autoscalerNowHandleMsgEvent, "")
	h.enqueue(newAutoscaler)
}

// the autoscalersController does not benefit from a diffing logic.
// Adding the new obj and dropping the previous one is sufficient.
// FIXME if the metric name or scope is changed in the Ref manifest we should propagate the change
// to the Global store here
func (h *autoscalersController) updateAutoscaler(old, obj interface{}) {
	newAutoscaler, ok := obj.(metav1.Object)
	if !ok {
		log.Errorf("Expected a metav1.Object type, got: %v", obj)
		return
	}

	oldAutoscaler, ok := old.(metav1.Object)
	if !ok {
		log.Errorf("Expected a metav1.Object type, got: %v", old)
		h.enqueue(newAutoscaler) // We still want to enqueue the newAutoscaler to get the new change
		return
	}

	if !autoscalers.AutoscalerMetricsUpdate(newAutoscaler, oldAutoscaler) {
		log.Tracef("Update received for the %s/%s, without a relevant change to the configuration", newAutoscaler.GetNamespace(), newAutoscaler.GetName())
		return
	}

	// Need to delete the old object from the local cache. If the labels have changed, the syncAutoscaler would not override the old key.
	toDelete := autoscalers.InspectHPA(oldAutoscaler)
	h.deleteFromLocalStore(toDelete)
	log.Tracef("Processing update event for autoscaler %s/%s with configuration: %s", newAutoscaler.GetNamespace(), newAutoscaler.GetName(), newAutoscaler.GetAnnotations())
	h.enqueue(newAutoscaler)
}

// Processing the Delete Events in the Eventhandler as obj is deleted from the local store thereafter.
// Only here can we retrieve the content of the Ref to properly process and delete it.
// FIXME we could have an update in the hpaQueue while processing the deletion, we should make
// sure we process them in order instead. For now, the gc logic allows us to recover.
func (h *autoscalersController) deleteAutoscaler(o interface{}) {
	h.mu.Lock()
	defer h.mu.Unlock()

	toDelete := &custommetrics.MetricsBundle{}

	var deletedAutoscaler metav1.Object

	switch obj := o.(type) {
	case metav1.Object:
		deletedAutoscaler = obj
	case cache.DeletedFinalStateUnknown:
		deletedAutoscaler = obj.Obj.(metav1.Object)
	default:
		log.Errorf("expected autoscaler or tombstone, got %#v", obj)
		return
	}

	toDelete.External = autoscalers.InspectHPA(deletedAutoscaler)

	h.deleteFromLocalStore(toDelete.External)
	log.Debugf("Deleting %s/%s from the local cache", deletedAutoscaler.GetNamespace(), deletedAutoscaler.GetName())

	if h.isLeaderFunc() {
		log.Infof("Deleting entries of metrics from Ref %s/%s in the Global Store", deletedAutoscaler.GetNamespace(), deletedAutoscaler.GetName())
		if err := h.store.DeleteExternalMetricValues(toDelete); err != nil {
			h.enqueue(deletedAutoscaler)
		}
	}
}
