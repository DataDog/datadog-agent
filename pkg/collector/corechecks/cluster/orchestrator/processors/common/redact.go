// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build kubeapiserver

package common

import (
	"reflect"
	"slices"
	"sync"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/kubernetes/scheme"

	"github.com/DataDog/datadog-agent/pkg/redact"
)

// RedactSpec redacts the sensitive data of a resource beyond its labels and annotations: the pod templates of a
// pod-based workload, and the whole content of an unstructured object. It leaves the other kinds unchanged.
func RedactSpec(resource interface{}, scrubber *redact.DataScrubber) {
	if r, ok := resource.(*unstructured.Unstructured); ok {
		redact.ScrubCRManifest(r, scrubber)
		return
	}
	v := reflect.ValueOf(resource)
	if v.Kind() != reflect.Pointer || v.IsNil() {
		return
	}
	for _, path := range podTemplatePaths()[v.Type()] {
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
		redact.ScrubPodTemplateSpec(template.Addr().Interface().(*corev1.PodTemplateSpec), scrubber)
	}
}

// podTemplatePaths returns the field indexes of the pod templates of the Kubernetes kinds of the client-go scheme, by
// pointer type, for the kinds that have pod templates. It is built once, on first use.
var podTemplatePaths = sync.OnceValue(func() map[reflect.Type][][]int {
	paths := map[reflect.Type][][]int{}
	for _, t := range scheme.Scheme.AllKnownTypes() {
		if found := findPodTemplates(t, nil, map[reflect.Type]bool{}); len(found) > 0 {
			paths[reflect.PointerTo(t)] = found
		}
	}
	return paths
})

var podTemplateType = reflect.TypeFor[corev1.PodTemplateSpec]()

// findPodTemplates returns the field indexes of the pod templates of a struct type, through nested structs and
// pointers. visiting holds the types of the current path, so that recursive types end the walk.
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
