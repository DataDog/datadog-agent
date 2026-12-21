// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

package ksm

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/watch"
	clientfeatures "k8s.io/client-go/features"
	clientfeaturestesting "k8s.io/client-go/features/testing"
	"k8s.io/client-go/informers"
	fakeclientset "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"

	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/collectors"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/registry"
	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes/sharedinformers"
)

var sharedTestGVRs = map[string]schema.GroupVersionResource{
	"deployments": appsv1.SchemeGroupVersion.WithResource("deployments"),
	"replicasets": appsv1.SchemeGroupVersion.WithResource("replicasets"),
	"pods":        corev1.SchemeGroupVersion.WithResource("pods"),
}

// sharedTestClient is a fake clientset that counts the LIST and WATCH calls per
// resource.
type sharedTestClient struct {
	*fakeclientset.Clientset
	run *reflectorTestRun
}

func newSharedTestClient() *sharedTestClient {
	objects := append(reflectorTestObjects(), &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "pending", Namespace: "default", UID: "pending-uid"},
		Status:     corev1.PodStatus{Phase: corev1.PodPending},
	})
	c := &sharedTestClient{Clientset: fakeclientset.NewSimpleClientset(objects...), run: &reflectorTestRun{lists: map[string]int{}, stores: map[string]int{}}}
	c.PrependReactor("list", "*", func(action k8stesting.Action) (bool, runtime.Object, error) {
		c.run.mu.Lock()
		c.run.lists[action.GetResource().Resource]++
		c.run.mu.Unlock()
		return false, nil, nil
	})
	c.PrependWatchReactor("*", func(action k8stesting.Action) (bool, watch.Interface, error) {
		c.run.mu.Lock()
		c.run.lists["watch "+action.GetResource().Resource]++
		c.run.mu.Unlock()
		return false, nil, nil
	})
	return c
}

func (c *sharedTestClient) streams(resource string) (lists, watches int) {
	return c.run.listCount(resource), c.run.listCount("watch " + resource)
}

func setupSharedTest(t *testing.T, enabled bool) {
	cfg := configmock.New(t)
	cfg.SetInTest("kubernetes_shared_informers.enabled", enabled)
	clientfeaturestesting.SetFeatureDuringTest(t, clientfeatures.WatchListClient, false)
	// The informers of the previous test are released asynchronously.
	require.Eventually(t, func() bool {
		for _, gvr := range sharedTestGVRs {
			for _, fs := range []string{"", registry.UnassignedPodsFieldSelector} {
				if sharedinformers.Global().Refs(sharedinformers.Key{GVR: gvr, FieldSelector: fs}) != 0 {
					return false
				}
			}
		}
		return true
	}, 10*time.Second, 10*time.Millisecond)
}

func startKSM(t *testing.T, c *sharedTestClient, instance *KSMConfig, collectors []string) *reflectorTestRun {
	run := &reflectorTestRun{lists: map[string]int{}, stores: map[string]int{}}
	startKSMOnClient(t, run, c.Clientset, instance, collectors, false)
	return run
}

// orchestratorTestRun gets the informers of the orchestrator check the way
// its collectors do, and runs them the way the check does.
type orchestratorTestRun struct {
	factory   *collectors.OrchestratorInformerFactory
	informers map[string]cache.SharedIndexInformer
	stop      chan struct{}
}

func startOrchestrator(t *testing.T, c *sharedTestClient, resources ...string) *orchestratorTestRun {
	unassigned := func(o *metav1.ListOptions) { o.FieldSelector = registry.UnassignedPodsFieldSelector }
	f := &collectors.OrchestratorInformerFactory{
		InformerFactory:              informers.NewSharedInformerFactory(c.Clientset, 300*time.Second),
		UnassignedPodInformerFactory: informers.NewSharedInformerFactoryWithOptions(c.Clientset, 300*time.Second, informers.WithTweakListOptions(unassigned)),
	}
	if sharedinformers.Enabled() {
		f.Shared = collectors.NewSharedInformers(sharedinformers.Global(), c.Clientset, "")
	}
	o := &orchestratorTestRun{factory: f, informers: map[string]cache.SharedIndexInformer{}, stop: make(chan struct{})}
	t.Cleanup(o.cancel)
	for _, name := range resources {
		gvr := sharedTestGVRs[name]
		r, ok := registry.Lookup(gvr.Group, name)
		require.True(t, ok, name)
		informer, err := r.NewInformer(f, r.GVR(gvr.Version))
		require.NoError(t, err)
		o.informers[name] = informer
		go informer.Run(o.stop)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	for name, informer := range o.informers {
		require.True(t, cache.WaitForCacheSync(ctx.Done(), informer.HasSynced), name)
	}
	return o
}

// cancel does what the check does on Cancel.
func (o *orchestratorTestRun) cancel() {
	select {
	case <-o.stop:
		return
	default:
	}
	close(o.stop)
	if o.factory.Shared != nil {
		o.factory.Shared.Release()
	}
}

// manifests returns what the orchestrator collects from the informer of a
// resource: its stored objects.
func (o *orchestratorTestRun) manifests(t *testing.T, name string) []string {
	var out []string
	for _, obj := range o.informers[name].GetStore().List() {
		b, err := json.Marshal(obj)
		require.NoError(t, err)
		out = append(out, string(b))
	}
	sort.Strings(out)
	return out
}

var ksmSharedSentinels = []string{"kube_deployment_spec_replicas", "kube_replicaset_spec_replicas", "kube_pod_info", "kube_deployment_ongoing_rollout_duration"}

// TestSharedInformersStreams counts the LIST and WATCH streams per resource
// when both checks run in one process, with the flag off and on.
func TestSharedInformersStreams(t *testing.T) {
	for _, tc := range []struct {
		enabled bool
		mode    podCollectionMode
		want    map[string]int
	}{
		{enabled: false, want: map[string]int{"deployments": 2, "replicasets": 2, "pods": 2}},
		// The orchestrator watches unassigned pods and KSM all pods: nothing to share.
		{enabled: true, want: map[string]int{"deployments": 1, "replicasets": 1, "pods": 2}},
		{enabled: false, mode: clusterUnassignedPodCollection, want: map[string]int{"deployments": 2, "replicasets": 2, "pods": 2}},
		{enabled: true, mode: clusterUnassignedPodCollection, want: map[string]int{"deployments": 1, "replicasets": 1, "pods": 1}},
	} {
		t.Run(fmt.Sprintf("enabled=%v,mode=%q", tc.enabled, tc.mode), func(t *testing.T) {
			setupSharedTest(t, tc.enabled)
			c := newSharedTestClient()
			collectorsList := []string{"deployments", "replicasets", "pods"}
			ksm := startKSM(t, c, &KSMConfig{PodCollectionMode: tc.mode}, collectorsList)
			startOrchestrator(t, c, "deployments", "replicasets", "pods")
			waitForSentinels(t, ksm, ksmSharedSentinels)

			for res, want := range tc.want {
				require.Eventually(t, func() bool {
					lists, watches := c.streams(res)
					return lists == want && watches == want
				}, 10*time.Second, 10*time.Millisecond, res)
			}
			assert.Never(t, func() bool {
				for res, want := range tc.want {
					if lists, watches := c.streams(res); lists > want || watches > want {
						return true
					}
				}
				return false
			}, 200*time.Millisecond, 10*time.Millisecond, "extra streams")
			for res, want := range tc.want {
				lists, watches := c.streams(res)
				t.Logf("%s: %d LIST, %d WATCH", res, lists, watches)
				assert.Equal(t, want, lists, "%s lists", res)
				assert.Equal(t, want, watches, "%s watches", res)
			}
		})
	}
}

// mutate changes the objects once the given number of watches per resource
// runs, because the fake tracker does not replay deletions.
func mutate(t *testing.T, c *sharedTestClient, watchers int) {
	for _, res := range []string{"deployments", "replicasets"} {
		require.Eventually(t, func() bool {
			_, watches := c.streams(res)
			return watches >= watchers
		}, 10*time.Second, 10*time.Millisecond, res)
	}
	ctx := t.Context()
	d, err := c.AppsV1().Deployments("default").Get(ctx, "web", metav1.GetOptions{})
	require.NoError(t, err)
	d.Spec.Replicas = new(int32(7))
	d.ResourceVersion = "2"
	_, err = c.AppsV1().Deployments("default").Update(ctx, d, metav1.UpdateOptions{})
	require.NoError(t, err)
	require.NoError(t, c.AppsV1().ReplicaSets("default").Delete(ctx, "web-abc", metav1.DeleteOptions{}))
	_, err = c.AppsV1().Deployments("default").Create(ctx, &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "api", Namespace: "default", UID: "api-uid"},
		Spec:       appsv1.DeploymentSpec{Replicas: new(int32(2))},
	}, metav1.CreateOptions{})
	require.NoError(t, err)
}

func mutated(snap []string) bool {
	names := map[string]bool{}
	for _, l := range snap {
		names[l] = true
	}
	return names[`kube_deployment_spec_replicas{deployment=api,namespace=default} 2`] &&
		names[`kube_deployment_spec_replicas{deployment=web,namespace=default} 7`] &&
		!names[`kube_replicaset_spec_replicas{namespace=default,replicaset=web-abc} 3`]
}

// runBoth runs KSM and the orchestrator on one client with the flag set, then
// applies the same changes, and returns their outputs before and after.
func runBoth(t *testing.T, enabled bool) (ksmBefore, ksmAfter []string, orch map[string][]string) {
	setupSharedTest(t, enabled)
	c := newSharedTestClient()
	ksm := startKSM(t, c, &KSMConfig{PodCollectionMode: clusterUnassignedPodCollection}, []string{"deployments", "replicasets", "pods"})
	o := startOrchestrator(t, c, "deployments", "replicasets", "pods")
	ksmBefore = waitForSentinels(t, ksm, ksmSharedSentinels)

	watchers := 2
	if enabled {
		watchers = 1
	}
	mutate(t, c, watchers)
	require.Eventually(t, func() bool { return mutated(ksm.snapshot()) }, 10*time.Second, 10*time.Millisecond)
	require.Eventually(t, func() bool { return len(o.informers["deployments"].GetStore().List()) == 2 }, 10*time.Second, 10*time.Millisecond)
	require.Eventually(t, func() bool { return len(o.informers["replicasets"].GetStore().List()) == 0 }, 10*time.Second, 10*time.Millisecond)

	orch = map[string][]string{}
	for name := range o.informers {
		orch[name] = o.manifests(t, name)
	}
	ksm.check.Cancel()
	o.cancel()
	return ksmBefore, ksm.snapshot(), orch
}

// TestSharedInformersEquivalence pins that both checks see the same data with
// the flag on: the KSM metrics and the objects the orchestrator collects.
func TestSharedInformersEquivalence(t *testing.T) {
	offBefore, offAfter, offOrch := runBoth(t, false)
	onBefore, onAfter, onOrch := runBoth(t, true)

	assert.Equal(t, offBefore, onBefore)
	assert.Equal(t, offAfter, onAfter)
	assert.Equal(t, offOrch, onOrch)
	assert.NotEmpty(t, onOrch["pods"])
}

// TestSharedInformersLifecycle stops either check while the other runs, and
// starts KSM after the orchestrator.
func TestSharedInformersLifecycle(t *testing.T) {
	deploymentsKey := sharedinformers.Key{GVR: sharedTestGVRs["deployments"]}

	t.Run("KSM stops first", func(t *testing.T) {
		setupSharedTest(t, true)
		c := newSharedTestClient()
		ksm := startKSM(t, c, &KSMConfig{}, []string{"deployments", "replicasets"})
		o := startOrchestrator(t, c, "deployments", "replicasets")
		waitForSentinels(t, ksm, []string{"kube_deployment_spec_replicas"})
		assert.Equal(t, 2, sharedinformers.Global().Refs(deploymentsKey))

		ksm.check.Cancel()
		require.Eventually(t, func() bool { return sharedinformers.Global().Refs(deploymentsKey) == 1 }, 10*time.Second, 10*time.Millisecond)
		mutate(t, c, 1)
		require.Eventually(t, func() bool { return len(o.informers["deployments"].GetStore().List()) == 2 }, 10*time.Second, 10*time.Millisecond)

		o.cancel()
		assert.Equal(t, 0, sharedinformers.Global().Refs(deploymentsKey))
	})

	t.Run("orchestrator stops first", func(t *testing.T) {
		setupSharedTest(t, true)
		c := newSharedTestClient()
		ksm := startKSM(t, c, &KSMConfig{}, []string{"deployments", "replicasets"})
		o := startOrchestrator(t, c, "deployments", "replicasets")
		waitForSentinels(t, ksm, []string{"kube_deployment_spec_replicas", "kube_replicaset_spec_replicas"})

		o.cancel()
		assert.Equal(t, 1, sharedinformers.Global().Refs(deploymentsKey))
		mutate(t, c, 1)
		require.Eventually(t, func() bool { return mutated(ksm.snapshot()) }, 10*time.Second, 10*time.Millisecond)
	})

	t.Run("KSM joins late", func(t *testing.T) {
		setupSharedTest(t, true)
		c := newSharedTestClient()
		startOrchestrator(t, c, "deployments", "replicasets")
		ksm := startKSM(t, c, &KSMConfig{}, []string{"deployments", "replicasets"})
		waitForSentinels(t, ksm, []string{"kube_deployment_spec_replicas", "kube_replicaset_spec_replicas", "kube_deployment_ongoing_rollout_duration"})

		lists, watches := c.streams("deployments")
		assert.Equal(t, 1, lists)
		assert.Equal(t, 1, watches)
	})
}
