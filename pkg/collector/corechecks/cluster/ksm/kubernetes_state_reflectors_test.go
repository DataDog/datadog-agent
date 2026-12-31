// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

package ksm

import (
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	clientfeatures "k8s.io/client-go/features"
	clientfeaturestesting "k8s.io/client-go/features/testing"
	fakeclientset "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	taggerfxmock "github.com/DataDog/datadog-agent/comp/core/tagger/fx-mock"
	core "github.com/DataDog/datadog-agent/pkg/collector/corechecks"
	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	kubestatemetrics "github.com/DataDog/datadog-agent/pkg/kubestatemetrics/builder"
	ksmstore "github.com/DataDog/datadog-agent/pkg/kubestatemetrics/store"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes/apiserver"
)

var mergedResources = []string{"pods", "nodes", "jobs", "deployments", "replicasets", "statefulsets", "daemonsets", "horizontalpodautoscalers"}

func reflectorTestObjects() []runtime.Object {
	start := metav1.NewTime(time.Unix(1700000000, 0))
	end := metav1.NewTime(time.Unix(1700000100, 0))
	labels := map[string]string{"app": "web"}
	rsOwner := []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: "web-abc", UID: "rs-uid", Controller: new(true)}}
	deployOwner := []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "Deployment", Name: "web", UID: "deploy-uid", Controller: new(true)}}
	resources := corev1.ResourceRequirements{
		Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m"), corev1.ResourceMemory: resource.MustParse("64Mi"), "kubernetes.io/network-bandwidth": resource.MustParse("10M")},
		Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("200m"), corev1.ResourceMemory: resource.MustParse("128Mi"), "kubernetes.io/network-bandwidth": resource.MustParse("10M")},
	}
	rolloutAnnotations := map[string]string{"deployment.kubernetes.io/revision": "2"}

	return []runtime.Object{
		&corev1.Pod{
			Name:            "web-abc-1",
			Namespace:       "default",
			UID:             "pod-uid",
			Labels:          labels,
			OwnerReferences: rsOwner,
			Spec: corev1.PodSpec{
				NodeName:       "node-1",
				InitContainers: []corev1.Container{{Name: "sidecar", Image: "busybox", Resources: resources, RestartPolicy: new(corev1.ContainerRestartPolicyAlways)}},
				Containers:     []corev1.Container{{Name: "app", Image: "nginx", Resources: resources}},
			},
			Status: corev1.PodStatus{Phase: corev1.PodRunning},
		},
		&corev1.Node{
			Name:   "node-1",
			UID:    "node-uid",
			Labels: labels,
			Status: corev1.NodeStatus{
				Capacity:    corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("4"), "kubernetes.io/network-bandwidth": resource.MustParse("1G")},
				Allocatable: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("3"), "kubernetes.io/network-bandwidth": resource.MustParse("1G")},
			},
		},
		&batchv1.Job{
			Name:      "job",
			Namespace: "default",
			UID:       "job-uid",
			Labels:    labels,
			Status: batchv1.JobStatus{
				StartTime:      &start,
				CompletionTime: &end,
				Conditions:     []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue, LastTransitionTime: end}},
			},
		},
		&appsv1.Deployment{
			Name:        "web",
			Namespace:   "default",
			UID:         "deploy-uid",
			Labels:      labels,
			Generation:  2,
			Annotations: rolloutAnnotations,
			Spec:        appsv1.DeploymentSpec{Replicas: new(int32(3))},
			Status: appsv1.DeploymentStatus{
				ObservedGeneration: 1,
				Conditions:         []appsv1.DeploymentCondition{{Type: appsv1.DeploymentProgressing, Status: corev1.ConditionTrue, Reason: "ReplicaSetUpdated"}},
			},
		},
		&appsv1.ReplicaSet{
			Name:            "web-abc",
			Namespace:       "default",
			UID:             "rs-uid",
			Labels:          labels,
			OwnerReferences: deployOwner,
			Annotations:     rolloutAnnotations,
			Spec:            appsv1.ReplicaSetSpec{Replicas: new(int32(3))},
		},
		&appsv1.StatefulSet{
			Name:       "db",
			Namespace:  "default",
			UID:        "sts-uid",
			Labels:     labels,
			Generation: 2,
			Spec:       appsv1.StatefulSetSpec{Replicas: new(int32(3))},
			Status:     appsv1.StatefulSetStatus{ObservedGeneration: 1, CurrentRevision: "db-1", UpdateRevision: "db-2"},
		},
		&appsv1.DaemonSet{
			Name:       "agent",
			Namespace:  "default",
			UID:        "ds-uid",
			Labels:     labels,
			Generation: 2,
			Status:     appsv1.DaemonSetStatus{ObservedGeneration: 1, DesiredNumberScheduled: 3, UpdatedNumberScheduled: 1},
		},
		&autoscalingv2.HorizontalPodAutoscaler{
			Name:            "web",
			Namespace:       "default",
			UID:             "hpa-uid",
			Labels:          labels,
			OwnerReferences: deployOwner,
			Spec: autoscalingv2.HorizontalPodAutoscalerSpec{
				ScaleTargetRef: autoscalingv2.CrossVersionObjectReference{APIVersion: "apps/v1", Kind: "Deployment", Name: "web"},
				MinReplicas:    new(int32(1)),
				MaxReplicas:    5,
			},
		},
	}
}

type reflectorTestRun struct {
	check  *KSMCheck
	mu     sync.Mutex
	lists  map[string]int
	stores map[string]int
}

func (r *reflectorTestRun) listCount(resource string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.lists[resource]
}

// legacyCustomResources rebuilds the wiring used before the extended
// generators were merged: one extra store per enabled extended collector.
func legacyCustomResources(cr customResources) customResources {
	for _, f := range cr.factories {
		standard, ok := strings.CutSuffix(f.Name(), "_extended")
		if ok && slices.Contains(cr.collectors, standard) {
			cr.collectors = append(cr.collectors, kubestatemetrics.CustomResourceClientKey(f.Name(), f.ExpectedType()))
		}
	}
	cr.extraGenerators = nil
	return cr
}

func startReflectorTestRun(t *testing.T, instance *KSMConfig, collectors []string, legacy bool) *reflectorTestRun {
	t.Helper()
	configmock.New(t)
	// The fake clientset never sends the watch-list bookmark, so reflectors
	// would wait for it before falling back to List.
	clientfeaturestesting.SetFeatureDuringTest(t, clientfeatures.WatchListClient, false)

	client := fakeclientset.NewSimpleClientset(reflectorTestObjects()...)
	run := &reflectorTestRun{lists: map[string]int{}, stores: map[string]int{}}
	client.PrependReactor("list", "*", func(action k8stesting.Action) (bool, runtime.Object, error) {
		run.mu.Lock()
		run.lists[action.GetResource().Resource]++
		run.mu.Unlock()
		return false, nil, nil
	})

	k := newKSMCheck(core.NewCheckBase(CheckName), instance, nil, nil)
	instance.LabelJoins = defaultLabelJoins()
	k.processLabelJoins()
	c := &apiserver.APIClient{InformerCl: client, DynamicInformerCl: dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())}
	cr := k.discoverCustomResources(c, collectors, hpaV2APIResourceList())
	if legacy {
		cr = legacyCustomResources(cr)
	}

	builder := kubestatemetrics.New()
	builder.WithKubeClient(client)
	if instance.PodCollectionMode == clusterUnassignedPodCollection {
		builder.WithUnassignedPodsCollection()
	}
	require.NoError(t, k.startStores(builder, cr))
	t.Cleanup(k.Cancel)

	for _, stores := range k.allStores {
		for _, s := range stores {
			run.stores[s.(*ksmstore.MetricsStore).MetricsType]++
		}
	}
	run.check = k
	return run
}

// snapshot returns every emitted metric as "family{labels} value", sorted.
// Rollout and job durations depend on the wall clock, so their values are
// left out.
func (r *reflectorTestRun) snapshot() []string {
	var out []string
	for _, stores := range r.check.allStores {
		for _, s := range stores {
			for name, fams := range s.(*ksmstore.MetricsStore).Push(ksmstore.GetAllFamilies, ksmstore.GetAllMetrics) {
				for _, fam := range fams {
					for _, m := range fam.ListMetrics {
						keys := slices.Sorted(maps.Keys(m.Labels))
						labels := make([]string, 0, len(keys))
						for _, k := range keys {
							labels = append(labels, k+"="+m.Labels[k])
						}
						line := fmt.Sprintf("%s{%s}", name, strings.Join(labels, ","))
						if !strings.HasSuffix(name, "_duration") {
							line += fmt.Sprintf(" %g", m.Val)
						}
						out = append(out, line)
					}
				}
			}
		}
	}
	sort.Strings(out)
	return out
}

func familyNames(snapshot []string) map[string]bool {
	names := map[string]bool{}
	for _, line := range snapshot {
		names[line[:strings.IndexByte(line, '{')]] = true
	}
	return names
}

// One family per store that the test objects make emit something; each store
// holds one object, so seeing one of its families means it is synced. The
// replicaset extended generator only feeds the rollout tracker.
var sentinelFamilies = []string{
	"kube_pod_info",
	"kube_node_info",
	"kube_job_owner",
	"kube_deployment_spec_replicas",
	"kube_replicaset_spec_replicas",
	"kube_statefulset_replicas",
	"kube_daemonset_status_desired_number_scheduled",
	"kube_horizontalpodautoscaler_spec_max_replicas",
	"kube_pod_container_extended_resource_requests",
	"kube_pod_container_resource_with_owner_tag_requests",
	"kube_pod_init_container_resource_with_owner_tag_limits",
	"kube_node_status_extended_allocatable",
	"kube_job_duration",
	"kube_deployment_ongoing_rollout_duration",
	"kube_statefulset_ongoing_rollout_duration",
	"kube_daemonset_ongoing_rollout_duration",
	"kube_horizontalpodautoscaler_ownerref",
}

func reflectorBubble(t *testing.T, f func(t *testing.T)) {
	synctest.Test(t, func(t *testing.T) {
		// The allow/deny filter's regexp2 matches keep a package clock
		// goroutine alive for a minute; let the bubble's fake time outlast it.
		// Registered first so it runs after the check is canceled.
		t.Cleanup(func() { time.Sleep(2 * time.Minute) })
		f(t)
	})
}

// waitForSentinels runs inside a synctest bubble: once every goroutine is
// durably blocked, the reflectors have listed and are waiting on their watch.
func waitForSentinels(t *testing.T, run *reflectorTestRun, sentinels []string) []string {
	t.Helper()
	synctest.Wait()
	snap := run.snapshot()
	names := familyNames(snap)
	for _, s := range sentinels {
		if !names[s] {
			t.Fatalf("missing family %s, emitted: %s", s, strings.Join(slices.Sorted(maps.Keys(names)), " "))
		}
	}
	return snap
}

// TestExtendedGeneratorsShareTheStandardReflector pins that an enabled
// standard collector and its extended counterpart cost one List per resource
// type, not two, and emit exactly the metrics the two separate stores did.
func TestExtendedGeneratorsShareTheStandardReflector(t *testing.T) {
	reflectorBubble(t, func(t *testing.T) {
		legacy := startReflectorTestRun(t, &KSMConfig{}, mergedResources, true)
		legacySnap := waitForSentinels(t, legacy, sentinelFamilies)

		merged := startReflectorTestRun(t, &KSMConfig{}, mergedResources, false)
		mergedSnap := waitForSentinels(t, merged, sentinelFamilies)

		assert.Equal(t, legacySnap, mergedSnap)

		for _, res := range mergedResources {
			assert.Equal(t, 2, legacy.listCount(res), "legacy wiring lists %s twice", res)
			assert.Equal(t, 1, merged.listCount(res), "%s must be listed once", res)
		}

		// Delete callbacks are registered per store type, so one store per type
		// also means the rollout cleanup runs once per delete.
		for typ, n := range merged.stores {
			assert.Equal(t, 1, n, "stores of type %s", typ)
		}
		assert.Equal(t, 2, legacy.stores["*v1.Deployment"])
	})
}

func TestExtendedGeneratorsShareTheStandardReflector_ClusterUnassigned(t *testing.T) {
	reflectorBubble(t, func(t *testing.T) {
		run := startReflectorTestRun(t, &KSMConfig{PodCollectionMode: clusterUnassignedPodCollection}, []string{"pods"}, false)
		assert.Equal(t, map[string]int{"*v1.Pod": 1, "*v2.HorizontalPodAutoscaler": 1}, run.stores)
		synctest.Wait()
		assert.Equal(t, 1, run.listCount("pods"))
	})
}

// TestExtendedHPAStoreWithoutStandardCollector pins that the HPA ownerref
// family keeps its own store when the standard HPA collector is not enabled.
func TestExtendedHPAStoreWithoutStandardCollector(t *testing.T) {
	reflectorBubble(t, func(t *testing.T) {
		run := startReflectorTestRun(t, &KSMConfig{}, []string{"pods"}, false)
		waitForSentinels(t, run, []string{"kube_horizontalpodautoscaler_ownerref", "kube_pod_container_resource_with_owner_tag_requests"})

		assert.Equal(t, map[string]int{"*v1.Pod": 1, "*v2.HorizontalPodAutoscaler": 1}, run.stores)
		assert.Equal(t, 1, run.listCount("pods"))
		assert.Equal(t, 1, run.listCount("horizontalpodautoscalers"))
	})
}

// TestExtendedPodStoreInClusterAggregatesOnly pins that cluster_aggregates_only
// still builds only the extended pod store.
func TestExtendedPodStoreInClusterAggregatesOnly(t *testing.T) {
	reflectorBubble(t, func(t *testing.T) {
		run := startReflectorTestRun(t, &KSMConfig{PodCollectionMode: clusterAggregatesOnlyPodCollection}, []string{"pods"}, false)
		snap := waitForSentinels(t, run, []string{"kube_pod_container_resource_with_owner_tag_requests"})

		assert.Equal(t, map[string]int{"*v1.Pod": 1}, run.stores)
		assert.Equal(t, 1, run.listCount("pods"))
		assert.False(t, familyNames(snap)["kube_pod_info"], "the standard pod generators must not run")
	})
}

func TestDiscoverCustomResources_MergesExtendedCollectors(t *testing.T) {
	k := newKSMCheck(core.NewCheckBase(CheckName), &KSMConfig{}, taggerfxmock.SetupFakeTagger(t), nil)
	cr := k.discoverCustomResources(newDRATestClient(t), mergedResources, hpaV2APIResourceList())

	for _, c := range cr.collectors {
		assert.NotContains(t, c, "_extended")
	}
	var merged []string
	for typ, gens := range cr.extraGenerators {
		require.NotEmpty(t, gens)
		merged = append(merged, typ.String())
	}
	assert.ElementsMatch(t, []string{
		"*v1.Pod", "*v1.Node", "*v1.Job", "*v1.Deployment", "*v1.ReplicaSet",
		"*v1.StatefulSet", "*v1.DaemonSet", "*v2.HorizontalPodAutoscaler",
	}, merged)
}
