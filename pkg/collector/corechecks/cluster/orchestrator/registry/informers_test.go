// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver && test

package registry

import (
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestTrimSecretMetadata(t *testing.T) {
	secret := &metav1.PartialObjectMetadata{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "secret",
			Namespace: "namespace",
			Labels: map[string]string{
				"app": "my-app",
				"kubectl.kubernetes.io/last-applied-configuration": "label-value",
			},
			Annotations: map[string]string{
				"annotation": "my-annotation",
				"kubectl.kubernetes.io/last-applied-configuration": `{"kind":"Secret"}`,
				"consul.hashicorp.com/original-pod":                "pod-spec",
			},
			ManagedFields: []metav1.ManagedFieldsEntry{
				{Manager: "kubectl", Operation: metav1.ManagedFieldsOperationApply},
			},
		},
	}

	obj, err := trimSecretMetadata(secret)
	require.NoError(t, err)

	expected := &metav1.PartialObjectMetadata{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "secret",
			Namespace:   "namespace",
			Labels:      map[string]string{"app": "my-app"},
			Annotations: map[string]string{"annotation": "my-annotation"},
		},
	}
	if diff := cmp.Diff(expected, obj); diff != "" {
		t.Errorf("trimmed secret mismatch (-want +got):\n%s", diff)
	}
}
