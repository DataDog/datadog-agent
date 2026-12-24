// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

package manifest

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/DataDog/datadog-agent/pkg/redact"
)

// Trim removes from an object what no manifest sends, in place: its field manager history, and the values of its
// sensitive annotations and labels like the last applied configuration. It is the transform of the informers, so
// that their caches never hold them, and the builder expects trimmed objects.
func Trim(obj interface{}) (interface{}, error) {
	switch o := obj.(type) {
	case *unstructured.Unstructured:
		unstructured.RemoveNestedField(o.Object, "metadata", "managedFields")
		// GetAnnotations and GetLabels return copies.
		if annotations := o.GetAnnotations(); len(annotations) > 0 {
			redact.RemoveSensitiveAnnotationsAndLabels(annotations, nil)
			o.SetAnnotations(annotations)
		}
		if labels := o.GetLabels(); len(labels) > 0 {
			redact.RemoveSensitiveAnnotationsAndLabels(nil, labels)
			o.SetLabels(labels)
		}
	case *metav1.PartialObjectMetadata:
		o.ManagedFields = nil
		redact.RemoveSensitiveAnnotationsAndLabels(o.Annotations, o.Labels)
	}
	return obj, nil
}
