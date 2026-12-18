// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

package manifestpipeline

import (
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
)

// withDeletionTimestamp returns a copy of a deleted resource with a deletion time when it has none, so that the informer
// cache keeps its object.
func withDeletionTimestamp(resource interface{}, now time.Time) interface{} {
	object, ok := resource.(runtime.Object)
	if !ok {
		return resource
	}
	if accessor, err := meta.Accessor(object); err != nil || accessor.GetDeletionTimestamp() != nil {
		return resource
	}
	deletionTimestamp := metav1.NewTime(now)
	// Through metav1.Object, the linker would keep the setter of every API type of the binary.
	switch stamped := object.DeepCopyObject().(type) {
	case *unstructured.Unstructured:
		stamped.SetDeletionTimestamp(&deletionTimestamp)
		return stamped
	case metav1.ObjectMetaAccessor:
		if objectMeta, ok := stamped.GetObjectMeta().(*metav1.ObjectMeta); ok {
			objectMeta.SetDeletionTimestamp(&deletionTimestamp)
			return stamped
		}
	}
	return resource
}
