// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

package collectors

import (
	"context"
	"testing"

	"github.com/google/go-cmp/cmp"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/tools/cache"
)

// countingInformer counts the runs of an informer.
type countingInformer struct {
	cache.SharedIndexInformer
	runs int
}

func (i *countingInformer) Run(<-chan struct{}) { i.runs++ }

func (i *countingInformer) RunWithContext(context.Context) { i.runs++ }

// TestSharedInformersRunOnce checks that the pipelines that share an informer start it once, because client-go logs a
// warning on each later run.
func TestSharedInformersRunOnce(t *testing.T) {
	s := NewSharedInformers(InformerClients{}, "", 0)
	key := SharedInformerKey{GVR: schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}}
	created := []*countingInformer{}
	newInformer := func() cache.SharedIndexInformer {
		informer := &countingInformer{}
		created = append(created, informer)
		return informer
	}

	stop := make(chan struct{})
	defer close(stop)
	s.Informer(key, newInformer).Run(stop)
	s.Informer(key, newInformer).Run(stop)
	s.Informer(key, newInformer).RunWithContext(context.Background())

	got := []int{}
	for _, informer := range created {
		got = append(got, informer.runs)
	}
	if diff := cmp.Diff([]int{1}, got); diff != "" {
		t.Errorf("informer runs mismatch (-want +got):\n%s", diff)
	}
}
