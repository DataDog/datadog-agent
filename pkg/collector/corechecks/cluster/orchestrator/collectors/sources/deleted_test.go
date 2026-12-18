// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver && test

package sources

import (
	"testing"

	"github.com/google/go-cmp/cmp"
	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/cache"
)

// TestDeletedResource checks that a deletion event gives its object, unwrapped from the last state of an object whose
// deletion the informer missed, and that an event without an object fails.
func TestDeletedResource(t *testing.T) {
	replicaSet := &appsv1.ReplicaSet{ObjectMeta: metav1.ObjectMeta{Name: "rs"}}
	type result struct {
		Resource interface{}
		Ok       bool
	}
	tests := []struct {
		name     string
		resource interface{}
		want     result
	}{
		{name: "nil resource", resource: nil, want: result{}},
		{name: "nil typed pointer", resource: (*appsv1.ReplicaSet)(nil), want: result{}},
		{name: "DeletedFinalStateUnknown with nil object", resource: cache.DeletedFinalStateUnknown{}, want: result{}},
		{
			name:     "DeletedFinalStateUnknown with ReplicaSet",
			resource: cache.DeletedFinalStateUnknown{Key: "default/rs", Obj: replicaSet},
			want:     result{Resource: replicaSet, Ok: true},
		},
		{name: "direct ReplicaSet", resource: replicaSet, want: result{Resource: replicaSet, Ok: true}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resource, err := DeletedResource(tt.resource)
			if diff := cmp.Diff(tt.want, result{Resource: resource, Ok: err == nil}); diff != "" {
				t.Errorf("deleted resource mismatch (-want +got):\n%s", diff)
			}
		})
	}
}
