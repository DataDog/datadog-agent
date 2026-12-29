// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build kubeapiserver && test

package registry

import (
	"testing"

	"github.com/google/go-cmp/cmp"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/scheme"
)

// TestTypedKindsInClientGoScheme checks that the client-go scheme knows every typed kind of the registry, because
// common.RedactSpec finds the pod templates to redact from that scheme. A kind outside it must have no pod template.
func TestTypedKindsInClientGoScheme(t *testing.T) {
	// These kinds are not in the client-go scheme, and have no pod template.
	want := []string{
		"/, Kind=Cluster",
		"apiextensions.k8s.io/v1, Kind=CustomResourceDefinition",
		"autoscaling.k8s.io/v1, Kind=VerticalPodAutoscaler",
	}
	var unknown []string
	for _, resource := range Resources() {
		if resource.IsCustomResource() {
			continue
		}
		for _, version := range resource.Versions {
			if gvk := (schema.GroupVersionKind{Group: resource.Group, Version: version, Kind: resource.Kind}); !scheme.Scheme.Recognizes(gvk) {
				unknown = append(unknown, gvk.String())
			}
		}
	}
	if diff := cmp.Diff(want, unknown); diff != "" {
		t.Errorf("typed kinds outside the client-go scheme mismatch (-want +got):\n%s", diff)
	}
}
