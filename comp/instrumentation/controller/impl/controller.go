// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

package controllerimpl

import (
	"context"
	"fmt"
	"sync"

	datadoghq "github.com/DataDog/datadog-operator/api/datadoghq/v1alpha1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/dynamic/dynamicinformer"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"

	coretelemetry "github.com/DataDog/datadog-agent/comp/core/telemetry/def"
	"github.com/DataDog/datadog-agent/pkg/clusteragent/instrumentation"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

const (
	maxRetries = 3
)

// controller watches DatadogInstrumentation CRs and dispatches section events to product handlers.
type controller struct {
	statusClient dynamic.Interface
	lister       cache.GenericLister
	synced       cache.InformerSynced
	workqueue    workqueue.TypedRateLimitingInterface[string]
	handlers     []instrumentation.Handler
	isLeader     func() bool
	telemetry    *controllerTelemetry

	lastSeenMu sync.Mutex
	lastSeen   map[string]*datadoghq.DatadogInstrumentation
}

// newController creates a DatadogInstrumentation controller backed by a dynamic informer.
func newController(statusClient dynamic.Interface, informer dynamicinformer.DynamicSharedInformerFactory, handlers []instrumentation.Handler, isLeader func() bool, telemetryComp coretelemetry.Component) (*controller, error) {
	datadogInstrumentationInformer := informer.ForResource(instrumentation.DatadogInstrumentationGVR)
	c := &controller{
		statusClient: statusClient,
		lister:       datadogInstrumentationInformer.Lister(),
		synced:       datadogInstrumentationInformer.Informer().HasSynced,
		workqueue:    workqueue.NewTypedRateLimitingQueueWithConfig(workqueue.DefaultTypedItemBasedRateLimiter[string](), workqueue.TypedRateLimitingQueueConfig[string]{Name: "datadoginstrumentations"}),
		handlers:     handlers,
		isLeader:     isLeader,
		telemetry:    newControllerTelemetry(telemetryComp),
		lastSeen:     make(map[string]*datadoghq.DatadogInstrumentation),
	}

	if _, err := datadogInstrumentationInformer.Informer().AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    c.handleAdd,
		UpdateFunc: c.handleUpdate,
		DeleteFunc: c.handleDelete,
	}); err != nil {
		return nil, fmt.Errorf("cannot add event handler to DatadogInstrumentation informer: %w", err)
	}

	return c, nil
}

// Run starts the controller with a single worker.
func (c *controller) Run(ctx context.Context) {
	log.Infof("Starting DatadogInstrumentation Controller (waiting for cache sync)")
	if !cache.WaitForCacheSync(ctx.Done(), c.synced) {
		log.Errorf("Failed to wait for DatadogInstrumentation caches to sync")
		return
	}
	workerDone := make(chan struct{})
	go func() {
		defer close(workerDone)
		c.worker(ctx)
	}()

	log.Infof("Started DatadogInstrumentation Controller (cache sync finished)")
	<-ctx.Done()
	log.Infof("Stopping DatadogInstrumentation Controller")
	c.workqueue.ShutDown()
	// Wait for the in-flight reconcile so stopping the component leaves no handler running.
	<-workerDone
}

func (c *controller) worker(ctx context.Context) {
	for c.process(ctx) {
	}
}

func (c *controller) process(ctx context.Context) bool {
	key, shutdown := c.workqueue.Get()
	if shutdown {
		log.Infof("DatadogInstrumentation controller caught stop signal in workqueue")
		return false
	}
	defer c.workqueue.Done(key)

	if err := c.reconcile(ctx, key); err == nil {
		c.workqueue.Forget(key)
	} else {
		numRequeues := c.workqueue.NumRequeues(key)
		if numRequeues >= maxRetries {
			c.workqueue.Forget(key)
			log.Errorf("Max retries reached for DatadogInstrumentation: %s, err: %v", key, err)
		} else {
			c.workqueue.AddRateLimited(key)
			log.Warnf("Couldn't reconcile DatadogInstrumentation (attempt #%d): %s, err: %v", numRequeues, key, err)
		}
	}
	return true
}

func (c *controller) reconcile(ctx context.Context, key string) error {
	current, err := c.getCurrent(key)
	if err != nil {
		return err
	}
	old := c.getLastSeen(key)

	if old == nil && current == nil {
		return nil
	}

	statuses := make([]instrumentation.HandlerStatus, 0)

	for _, handler := range c.handlers {
		eventType, ok := classifySectionEvent(handler, old, current)
		if !ok {
			continue
		}

		eventCR := current
		if eventType == instrumentation.EventDelete {
			eventCR = old
		}
		status, err := handler.Handle(ctx, eventType, eventCR)
		success := err == nil && status.Status == metav1.ConditionTrue
		c.telemetry.recordReconciliation(handler.Name(), success)
		if err != nil {
			return err
		}
		statuses = append(statuses, status)
	}

	c.setLastSeen(key, current)

	// Only the leader writes status conditions back to the CR. All replicas run handlers because
	// some handlers must act on events regardless of leadership. Known gap: a handler error on a
	// follower will not be reflected in the CR status if the leader's handler succeeded.
	if !c.isLeader() {
		return nil
	}
	return updateStatusConditions(ctx, c.statusClient, current, statuses)
}

func (c *controller) getCurrent(key string) (*datadoghq.DatadogInstrumentation, error) {
	ns, name, err := cache.SplitMetaNamespaceKey(key)
	if err != nil {
		return nil, fmt.Errorf("invalid key %q: %w", key, err)
	}

	obj, err := c.lister.ByNamespace(ns).Get(name)
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}

	cr, err := instrumentation.DatadogInstrumentationFromObject(obj)
	if err != nil {
		return nil, err
	}
	return cr, nil
}

func (c *controller) getLastSeen(key string) *datadoghq.DatadogInstrumentation {
	c.lastSeenMu.Lock()
	defer c.lastSeenMu.Unlock()
	cr := c.lastSeen[key]
	if cr != nil {
		return cr.DeepCopy()
	}
	return nil
}

func (c *controller) setLastSeen(key string, cr *datadoghq.DatadogInstrumentation) {
	c.lastSeenMu.Lock()
	defer c.lastSeenMu.Unlock()
	if cr == nil {
		delete(c.lastSeen, key)
	} else {
		c.lastSeen[key] = cr.DeepCopy()
	}
}

func (c *controller) enqueueKey(obj interface{}) {
	key, err := cache.MetaNamespaceKeyFunc(obj)
	if err != nil {
		log.Warnf("Couldn't get key for DatadogInstrumentation object %v: %v", obj, err)
		return
	}
	c.workqueue.AddRateLimited(key)
}

func (c *controller) handleAdd(obj interface{}) {
	c.telemetry.resources.Inc()
	c.updateSectionResources(obj, 1)
	c.enqueueKey(obj)
}

func (c *controller) handleUpdate(oldObj, newObj interface{}) {
	oldAcc, oldErr := apimeta.Accessor(oldObj)
	newAcc, newErr := apimeta.Accessor(newObj)
	if oldErr == nil && newErr == nil && oldAcc.GetGeneration() == newAcc.GetGeneration() {
		return
	}
	c.updateSectionResources(oldObj, -1)
	c.updateSectionResources(newObj, 1)
	c.enqueueKey(newObj)
}

func (c *controller) handleDelete(obj interface{}) {
	c.telemetry.resources.Dec()
	c.updateSectionResources(obj, -1)
	if tombstone, ok := obj.(cache.DeletedFinalStateUnknown); ok {
		obj = tombstone.Obj
	}
	c.enqueueKey(obj)
}

// updateSectionResources tracks configured sections independently of reconciliation outcomes.
func (c *controller) updateSectionResources(obj interface{}, delta float64) {
	cr, err := instrumentation.DatadogInstrumentationFromObject(obj)
	if err != nil {
		log.Warnf("Couldn't update section resource telemetry: %v", err)
		return
	}
	for _, handler := range c.handlers {
		if handler.HasSection(cr) {
			c.telemetry.sectionResources.Add(delta, handler.Name())
		}
	}
}
