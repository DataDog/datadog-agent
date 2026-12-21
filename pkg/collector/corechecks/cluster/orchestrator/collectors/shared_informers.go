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

	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"

	"github.com/DataDog/datadog-agent/pkg/util/kubernetes/sharedinformers"
)

// SharedInformers gets the informers of a check instance from the process-wide
// registry, so that other checks of the process watch the same resources
// through them. The instance holds each informer until Release.
type SharedInformers struct {
	registry  *sharedinformers.Registry
	client    kubernetes.Interface
	namespace string

	mu        sync.Mutex
	informers map[sharedinformers.Key]cache.SharedIndexInformer
	releases  []func()
	released  bool
}

// NewSharedInformers returns the shared informers of a check instance.
func NewSharedInformers(registry *sharedinformers.Registry, client kubernetes.Interface, namespace string) *SharedInformers {
	return &SharedInformers{registry: registry, client: client, namespace: namespace, informers: map[sharedinformers.Key]cache.SharedIndexInformer{}}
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
	informer, release, err := s.registry.Acquire(s.client, key)
	if err != nil {
		return nil, false, err
	}
	wrapped := &sharedInformer{SharedIndexInformer: informer}
	s.informers[key] = wrapped
	s.releases = append(s.releases, release)
	return wrapped, true, nil
}

// Release releases the informers of the instance.
func (s *SharedInformers) Release() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.released = true
	for _, release := range s.releases {
		release()
	}
	s.releases = nil
	s.informers = map[sharedinformers.Key]cache.SharedIndexInformer{}
}

// sharedInformer is an informer that the registry runs: the check runs it as
// any other informer, but cannot stop it or change its transform.
type sharedInformer struct {
	cache.SharedIndexInformer
}

func (s *sharedInformer) Run(stopCh <-chan struct{}) { <-stopCh }

func (s *sharedInformer) RunWithContext(ctx context.Context) { <-ctx.Done() }

func (s *sharedInformer) SetTransform(cache.TransformFunc) error {
	return errors.New("the informer is shared")
}
