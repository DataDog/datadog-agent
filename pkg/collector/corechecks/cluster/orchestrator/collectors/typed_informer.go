// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

package collectors

import (
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	vpav1 "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/apis/autoscaling.k8s.io/v1"
	"k8s.io/client-go/dynamic/dynamicinformer"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/cache"

	"github.com/DataDog/datadog-agent/pkg/util/log"
)

// typedScheme holds the Go types of the built-in resources that the check collects.
var typedScheme = NewTypedScheme()

// NewTypedScheme returns a scheme with the Go types of the built-in resources that the check collects.
func NewTypedScheme() *runtime.Scheme {
	scheme := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(apiextensionsv1.AddToScheme(scheme))
	utilruntime.Must(vpav1.AddToScheme(scheme))
	return scheme
}

// TypedInformer is a dynamic informer that stores typed objects, with a typed lister over its store. It implements the
// typed informer interfaces of client-go, such as DeploymentInformer, so collectors and handlers keep their types.
type TypedInformer[L any] struct {
	informer cache.SharedIndexInformer
	lister   L
}

// Informer returns the shared informer.
func (i TypedInformer[L]) Informer() cache.SharedIndexInformer {
	return i.informer
}

// Lister returns the typed lister.
func (i TypedInformer[L]) Lister() L {
	return i.lister
}

// NewTypedInformer returns the informer of a built-in resource from a dynamic informer factory, with a typed lister over
// its store. See NewTypedSharedInformer.
func NewTypedInformer[L any](factory dynamicinformer.DynamicSharedInformerFactory, gvr schema.GroupVersionResource, newLister func(cache.Indexer) L, transforms ...cache.TransformFunc) TypedInformer[L] {
	informer := NewTypedSharedInformer(factory, gvr, transforms...)
	return TypedInformer[L]{informer: informer, lister: newLister(informer.GetIndexer())}
}

// NewTypedSharedInformer returns the shared informer of a built-in resource from a dynamic informer factory, without
// any code for the resource. It converts each object to its Go type before storing it, then applies the transforms.
func NewTypedSharedInformer(factory dynamicinformer.DynamicSharedInformerFactory, gvr schema.GroupVersionResource, transforms ...cache.TransformFunc) cache.SharedIndexInformer {
	informer := factory.ForResource(gvr).Informer()
	transform := func(obj interface{}) (interface{}, error) {
		obj, err := toTyped(obj)
		for _, t := range transforms {
			if err != nil {
				break
			}
			obj, err = t(obj)
		}
		return obj, err
	}
	// A transform can only be set before the informer starts. Collectors that share an informer set the same one.
	if err := informer.SetTransform(transform); err != nil {
		log.Debugf("Unable to set the transform of the %s informer: %v", gvr, err)
	}
	return informer
}

// toTyped converts an unstructured object to its Go type. It clears the type metadata, as typed clients do.
func toTyped(obj interface{}) (interface{}, error) {
	u, ok := obj.(*unstructured.Unstructured)
	if !ok {
		return obj, nil
	}
	typed, err := typedScheme.New(u.GroupVersionKind())
	if err != nil {
		return nil, err
	}
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, typed); err != nil {
		return nil, err
	}
	typed.GetObjectKind().SetGroupVersionKind(schema.GroupVersionKind{})
	return typed, nil
}
