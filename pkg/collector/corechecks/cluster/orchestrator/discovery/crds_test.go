// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver && test

package discovery

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func crd(group string, established bool, served ...string) *unstructured.Unstructured {
	versions := make([]interface{}, 0, len(served))
	for _, name := range served {
		versions = append(versions, map[string]interface{}{"name": name, "served": true})
	}
	status := "False"
	if established {
		status = "True"
	}
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"spec":   map[string]interface{}{"group": group, "versions": versions},
		"status": map[string]interface{}{"conditions": []interface{}{map[string]interface{}{"type": "Established", "status": status}}},
	}}
}

func TestCRDChanged(t *testing.T) {
	groups := map[string]struct{}{"argoproj.io": {}}
	for _, tc := range []struct {
		name           string
		oldCRD, newCRD interface{}
		want           bool
	}{
		{"established on add", nil, crd("argoproj.io", true, "v1alpha1"), true},
		{"not yet established", nil, crd("argoproj.io", false, "v1alpha1"), false},
		{"becomes established", crd("argoproj.io", false, "v1alpha1"), crd("argoproj.io", true, "v1alpha1"), true},
		{"new served version", crd("argoproj.io", true, "v1alpha1"), crd("argoproj.io", true, "v1alpha1", "v1"), true},
		{"version no longer served", crd("argoproj.io", true, "v1alpha1", "v1"), crd("argoproj.io", true, "v1"), true},
		{"same versions in another order", crd("argoproj.io", true, "v1", "v1alpha1"), crd("argoproj.io", true, "v1alpha1", "v1"), false},
		{"deleted", crd("argoproj.io", true, "v1alpha1"), nil, true},
		{"other group", nil, crd("example.com", true, "v1"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, crdChanged(groups, tc.oldCRD, tc.newCRD))
		})
	}
}
