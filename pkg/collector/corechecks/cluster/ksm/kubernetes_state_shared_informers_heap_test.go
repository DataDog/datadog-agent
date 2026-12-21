// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

package ksm

import (
	"flag"
	"fmt"
	"runtime"
	"runtime/metrics"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	kruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	fakeclientset "k8s.io/client-go/kubernetes/fake"

	ksmstore "github.com/DataDog/datadog-agent/pkg/kubestatemetrics/store"
)

var sharedHeapPods = flag.Int("shared-heap-pods", 0, "run the shared informers heap comparison with this many pods")

func heapTestPodSpec() corev1.PodSpec {
	mk := func(name string) corev1.Container {
		env := make([]corev1.EnvVar, 0, 15)
		for e := range 15 {
			env = append(env, corev1.EnvVar{Name: "ENV_VAR_" + strconv.Itoa(e), Value: "some-value-" + strconv.Itoa(e)})
		}
		return corev1.Container{Name: name, Image: "registry.example.com/org/" + name + ":1.2.3", Env: env,
			Ports:     []corev1.ContainerPort{{ContainerPort: 8080, Name: "http"}},
			Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{"cpu": resource.MustParse("100m"), "memory": resource.MustParse("256Mi")}, Limits: corev1.ResourceList{"memory": resource.MustParse("512Mi")}}}
	}
	return corev1.PodSpec{ServiceAccountName: "default", Containers: []corev1.Container{mk("app"), mk("sidecar")}}
}

func heapTestMeta(kind string, i int) metav1.ObjectMeta {
	now := metav1.NewTime(time.Unix(1765000000, 0))
	return metav1.ObjectMeta{
		Name: fmt.Sprintf("%s-%d", kind, i), Namespace: "ns-" + strconv.Itoa(i%50), UID: types.UID(fmt.Sprintf("%s-%d", kind, i)),
		ResourceVersion: strconv.Itoa(1000 + i), CreationTimestamp: now,
		Labels:      map[string]string{"app": "svc-" + strconv.Itoa(i%300), "team": "t" + strconv.Itoa(i%40), "env": "prod"},
		Annotations: map[string]string{"checksum/config": "3f1c2a9e8b7d60543f1c2a9e8b7d60543f1c2a9e8b7d6054", "deployment.kubernetes.io/revision": "3"},
		ManagedFields: []metav1.ManagedFieldsEntry{{Manager: "kube-controller-manager", Operation: "Update", APIVersion: "v1", Time: &now, FieldsType: "FieldsV1",
			FieldsV1: metav1.NewFieldsV1(`{"f:metadata":{"f:labels":{".":{},"f:app":{},"f:team":{}}},"f:spec":{"f:replicas":{},"f:template":{"f:spec":{"f:containers":{}}}}}`)}},
	}
}

func heapTestObjects(pods int) []kruntime.Object {
	spec := heapTestPodSpec()
	var objs []kruntime.Object
	for i := range pods {
		objs = append(objs, &corev1.Pod{ObjectMeta: heapTestMeta("pod", i), Spec: spec, Status: corev1.PodStatus{Phase: corev1.PodPending}})
	}
	for i := range pods / 2 {
		objs = append(objs, &appsv1.ReplicaSet{ObjectMeta: heapTestMeta("rs", i), Spec: appsv1.ReplicaSetSpec{Replicas: new(int32(2)), Template: corev1.PodTemplateSpec{Spec: spec}}})
	}
	for i := range pods / 10 {
		objs = append(objs, &appsv1.Deployment{ObjectMeta: heapTestMeta("deploy", i), Spec: appsv1.DeploymentSpec{Replicas: new(int32(2)), Template: corev1.PodTemplateSpec{Spec: spec}}})
	}
	return objs
}

func heapObjects() uint64 {
	s := []metrics.Sample{{Name: "/memory/classes/heap/objects:bytes"}}
	metrics.Read(s)
	return s[0].Value.Uint64()
}

// TestSharedInformersHeap compares the heap of both checks with the flag off
// and on. It runs only with -shared-heap-pods=N. The fake clientset copies
// objects instead of decoding them, so it understates the decode cost.
func TestSharedInformersHeap(t *testing.T) {
	if *sharedHeapPods == 0 {
		t.Skip("set -shared-heap-pods to run")
	}
	for _, tc := range []struct{ enabled, orchestrator bool }{{false, true}, {true, true}, {false, false}, {true, false}} {
		enabled := tc.enabled
		setupSharedTest(t, enabled)
		client := &sharedTestClient{Clientset: fakeclientset.NewSimpleClientset(heapTestObjects(*sharedHeapPods)...)}
		runtime.GC()
		base := heapObjects()
		var startAlloc runtime.MemStats
		runtime.ReadMemStats(&startAlloc)

		var peak atomic.Uint64
		done := make(chan struct{})
		var wg sync.WaitGroup
		wg.Go(func() {
			for {
				select {
				case <-done:
					return
				case <-time.After(2 * time.Millisecond):
					if h := heapObjects(); h > peak.Load() {
						peak.Store(h)
					}
				}
			}
		})

		start := time.Now()
		ksm := startKSM(t, client, &KSMConfig{PodCollectionMode: clusterUnassignedPodCollection}, []string{"deployments", "replicasets", "pods"})
		var o *orchestratorTestRun
		if tc.orchestrator {
			o = startOrchestrator(t, client, "deployments", "replicasets", "pods")
		}
		want := map[string]int{"kube_pod_info": *sharedHeapPods, "kube_replicaset_spec_replicas": *sharedHeapPods / 2, "kube_deployment_spec_replicas": *sharedHeapPods / 10}
		require.Eventually(t, func() bool {
			// The filter counts and rejects every family, so that polling
			// allocates nothing per object. Push calls it twice per family.
			got := map[string]int{}
			count := func(f ksmstore.DDMetricsFam) bool {
				if _, ok := want[f.Name]; ok {
					got[f.Name]++
				}
				return false
			}
			for _, stores := range ksm.check.allStores {
				for _, s := range stores {
					s.(*ksmstore.MetricsStore).Push(count, ksmstore.GetAllMetrics)
				}
			}
			for name, n := range want {
				if got[name] != 2*n {
					return false
				}
			}
			return true
		}, 5*time.Minute, 200*time.Millisecond)
		synced := time.Since(start)
		close(done)
		wg.Wait()

		runtime.GC()
		retained := heapObjects() - base
		var endAlloc runtime.MemStats
		runtime.ReadMemStats(&endAlloc)
		t.Logf("enabled=%v orchestrator=%v pods=%d: retained %d MiB, peak %d MiB, allocated %d MiB, synced in %s",
			enabled, tc.orchestrator, *sharedHeapPods, retained>>20, (peak.Load()-base)>>20, (endAlloc.TotalAlloc-startAlloc.TotalAlloc)>>20, synced.Round(time.Millisecond))
		ksm.check.Cancel()
		if o != nil {
			o.cancel()
		}
	}
}
