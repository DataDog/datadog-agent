// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

package collectors

import (
	"context"
	"errors"
	"sync"
	"time"

	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"

	"github.com/DataDog/datadog-agent/pkg/util/kubernetes/sharedinformers"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

// SharedInformers gets the informers of a check instance from the process-wide
// registry, so that other checks of the process watch the same resources
// through them. The instance holds each informer until Release.
type SharedInformers struct {
	registry  *sharedinformers.Registry
	client    kubernetes.Interface
	namespace string

	mu        sync.Mutex
	informers map[sharedinformers.Key]*sharedInformer
	released  bool
}

// NewSharedInformers returns the shared informers of a check instance.
func NewSharedInformers(registry *sharedinformers.Registry, client kubernetes.Interface, namespace string) *SharedInformers {
	return &SharedInformers{registry: registry, client: client, namespace: namespace, informers: map[sharedinformers.Key]*sharedInformer{}}
}

// Informer returns the shared informer of a key in the namespace of the
// instance, and false when the key cannot be shared.
func (s *SharedInformers) Informer(key sharedinformers.Key) (cache.SharedIndexInformer, bool, error) {
	key.Namespace = s.namespace
	if !sharedinformers.Supported(key.GVR) {
		return nil, false, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.released {
		return nil, false, nil
	}
	if informer, ok := s.informers[key]; ok {
		return informer, true, nil
	}
	handle, err := s.registry.Acquire(s.client, key)
	if err != nil {
		return nil, false, err
	}
	informer := &sharedInformer{SharedIndexInformer: handle.Informer, handle: handle, registrations: map[cache.ResourceEventHandlerRegistration]struct{}{}}
	s.informers[key] = informer
	return informer, true, nil
}

// Release removes the handlers of the instance and releases its informers.
func (s *SharedInformers) Release() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.released = true
	for _, informer := range s.informers {
		informer.release()
	}
	s.informers = map[sharedinformers.Key]*sharedInformer{}
}

// sharedInformer is an informer that the registry runs: the check runs it as
// any other informer, but cannot stop it or change its transform. It removes
// the handlers of the check on release, because the informer outlives it.
type sharedInformer struct {
	cache.SharedIndexInformer
	handle *sharedinformers.Handle

	mu            sync.Mutex
	released      bool
	registrations map[cache.ResourceEventHandlerRegistration]struct{}
}

func (s *sharedInformer) Run(stopCh <-chan struct{}) {
	s.handle.Start()
	<-stopCh
}

func (s *sharedInformer) RunWithContext(ctx context.Context) {
	s.Run(ctx.Done())
}

func (s *sharedInformer) SetTransform(cache.TransformFunc) error {
	return errors.New("the informer is shared")
}

func (s *sharedInformer) AddEventHandler(handler cache.ResourceEventHandler) (cache.ResourceEventHandlerRegistration, error) {
	return s.track(func() (cache.ResourceEventHandlerRegistration, error) {
		return s.SharedIndexInformer.AddEventHandler(handler)
	})
}

func (s *sharedInformer) AddEventHandlerWithResyncPeriod(handler cache.ResourceEventHandler, resyncPeriod time.Duration) (cache.ResourceEventHandlerRegistration, error) {
	return s.track(func() (cache.ResourceEventHandlerRegistration, error) {
		return s.SharedIndexInformer.AddEventHandlerWithResyncPeriod(handler, resyncPeriod)
	})
}

func (s *sharedInformer) AddEventHandlerWithOptions(handler cache.ResourceEventHandler, options cache.HandlerOptions) (cache.ResourceEventHandlerRegistration, error) {
	return s.track(func() (cache.ResourceEventHandlerRegistration, error) {
		return s.SharedIndexInformer.AddEventHandlerWithOptions(handler, options)
	})
}

func (s *sharedInformer) RemoveEventHandler(registration cache.ResourceEventHandlerRegistration) error {
	s.mu.Lock()
	delete(s.registrations, registration)
	s.mu.Unlock()
	return s.SharedIndexInformer.RemoveEventHandler(registration)
}

// track adds a handler and records it, unless the informer is released.
func (s *sharedInformer) track(add func() (cache.ResourceEventHandlerRegistration, error)) (cache.ResourceEventHandlerRegistration, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.released {
		return nil, errors.New("the shared informer is released")
	}
	registration, err := add()
	if err == nil {
		s.registrations[registration] = struct{}{}
	}
	return registration, err
}

func (s *sharedInformer) release() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.released = true
	for registration := range s.registrations {
		if err := s.SharedIndexInformer.RemoveEventHandler(registration); err != nil {
			log.Debugf("Failed to remove an event handler: %v", err)
		}
	}
	s.registrations = nil
	s.handle.Release()
}
