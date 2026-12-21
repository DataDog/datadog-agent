// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

package builder

import (
	"testing"

	"github.com/stretchr/testify/assert"
	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/kube-state-metrics/v2/pkg/metric"

	"github.com/DataDog/datadog-agent/pkg/kubestatemetrics/store"
)

func TestStoreHandler(t *testing.T) {
	generated := 0
	s := store.NewMetricsStore(func(obj interface{}) []metric.FamilyInterface {
		generated++
		d := obj.(*appsv1.Deployment)
		return []metric.FamilyInterface{&metric.Family{Name: "replicas", Metrics: []*metric.Metric{{Value: float64(*d.Spec.Replicas)}}}}
	}, "*v1.Deployment")
	h := storeHandler{store: s}
	replicas := func() []float64 {
		var out []float64
		for _, fam := range s.Push(store.GetAllFamilies, store.GetAllMetrics)["replicas"] {
			for _, m := range fam.ListMetrics {
				out = append(out, m.Val)
			}
		}
		return out
	}
	deploy := func(rv string, n int32) *appsv1.Deployment {
		return &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "web", UID: "uid", ResourceVersion: rv}, Spec: appsv1.DeploymentSpec{Replicas: &n}}
	}

	h.OnAdd(deploy("1", 1), true)
	assert.Equal(t, []float64{1}, replicas())

	h.OnUpdate(deploy("1", 1), deploy("1", 1))
	assert.Equal(t, 1, generated, "a resync must not regenerate metrics")

	h.OnUpdate(deploy("1", 1), deploy("2", 3))
	assert.Equal(t, []float64{3}, replicas())

	recreated := deploy("5", 4)
	recreated.UID = "new-uid"
	h.OnUpdate(deploy("2", 3), recreated)
	assert.Equal(t, []float64{4}, replicas(), "the metrics of the old UID must go")

	h.OnDelete(cache.DeletedFinalStateUnknown{Key: "web", Obj: recreated})
	assert.Empty(t, replicas())
}
