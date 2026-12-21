// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

// Package sources defines the event sources that the collectors watch, and provides the ones that are not informers,
// like the deleted pods.
package sources

import "k8s.io/client-go/tools/cache"

// EventSource reports the events of resources, and stores them when it is an informer. The collector bundle adds the
// handlers of each collector to its source and runs it.
type EventSource interface {
	AddEventHandler(handler cache.ResourceEventHandler) (cache.ResourceEventHandlerRegistration, error)
	Run(stopCh <-chan struct{})
	// GetStore returns the store of the resources, or nil for a source that does not store them.
	GetStore() cache.Store
}
