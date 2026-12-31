// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package redact

import (
	"reflect"
	"slices"
	"sync"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
)

// ScrubObject scrubs a Kubernetes object of any kind for its manifest: a pod, the pod templates of a typed object, or
// the content of an unstructured object. Like the other scrub functions, it changes the object, so callers scrub a copy.
func ScrubObject(obj runtime.Object, scrubber *DataScrubber) {
	switch r := obj.(type) {
	case *unstructured.Unstructured:
		ScrubCRManifest(r, scrubber)
	case *v1.Pod:
		ScrubPod(r, scrubber)
	default:
		scrubPodTemplates(obj, scrubber)
	}
}

// scrubPodTemplates scrubs the pod templates of a typed object, at any depth, like the job template of a cron job.
func scrubPodTemplates(obj runtime.Object, scrubber *DataScrubber) {
	v := reflect.ValueOf(obj)
	if v.Kind() != reflect.Pointer || v.IsNil() {
		return
	}
	for _, path := range podTemplatePaths(v.Type()) {
		template, err := v.Elem().FieldByIndexErr(path)
		if err != nil {
			continue // A nil pointer leads to the template.
		}
		if template.Kind() == reflect.Pointer {
			if template.IsNil() {
				continue
			}
			template = template.Elem()
		}
		ScrubPodTemplateSpec(template.Addr().Interface().(*v1.PodTemplateSpec), scrubber)
	}
}

var (
	podTemplatePathCache sync.Map // reflect.Type -> [][]int
	podTemplateType      = reflect.TypeFor[v1.PodTemplateSpec]()
)

// podTemplatePaths returns the field indexes of the pod templates of a pointer type, found once per type.
func podTemplatePaths(t reflect.Type) [][]int {
	if paths, ok := podTemplatePathCache.Load(t); ok {
		return paths.([][]int)
	}
	paths := findPodTemplates(t, nil, map[reflect.Type]bool{})
	podTemplatePathCache.Store(t, paths)
	return paths
}

func findPodTemplates(t reflect.Type, index []int, visiting map[reflect.Type]bool) [][]int {
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t.Kind() != reflect.Struct || visiting[t] {
		return nil
	}
	visiting[t] = true
	defer delete(visiting, t)

	var paths [][]int
	for i := 0; i < t.NumField(); i++ {
		field := t.Field(i)
		if !field.IsExported() {
			continue
		}
		path := append(slices.Clone(index), i)
		if field.Type == podTemplateType || field.Type == reflect.PointerTo(podTemplateType) {
			paths = append(paths, path)
			continue
		}
		paths = append(paths, findPodTemplates(field.Type, path, visiting)...)
	}
	return paths
}
