// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2024-present Datadog, Inc.

//go:build kubeapiserver

package workload

import (
	"context"
	"errors"
	"testing"

	"github.com/DataDog/datadog-agent/pkg/util/kubernetes"
	"github.com/DataDog/datadog-agent/pkg/util/pointer"

	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/tools/record"

	datadoghqcommon "github.com/DataDog/datadog-operator/api/datadoghq/common"
	datadoghq "github.com/DataDog/datadog-operator/api/datadoghq/v1alpha2"

	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	"github.com/DataDog/datadog-agent/pkg/clusteragent/autoscaling"
	autoscalingstore "github.com/DataDog/datadog-agent/pkg/clusteragent/autoscaling/store"
	"github.com/DataDog/datadog-agent/pkg/clusteragent/autoscaling/workload/model"
	workloadpatcher "github.com/DataDog/datadog-agent/pkg/clusteragent/patcher"
)

func patcherTestStoreWithData() *store {
	store := autoscalingstore.NewStore[model.PodAutoscalerInternal]()

	// ns1/autoscaler1 targets "test-deployment" and has vertical recommendations for 2 containers and from automatic source
	item, _ := store.Get("ns1/autoscaler1")
	item.Upsert(model.FakePodAutoscalerInternal{
		Namespace: "ns1",
		Name:      "autoscaler1",
		Spec: &datadoghq.DatadogPodAutoscalerSpec{
			TargetRef: autoscalingv2.CrossVersionObjectReference{
				Kind:       "Deployment",
				APIVersion: "apps/v1",
				Name:       "test-deployment",
			},
		},
		ScalingValues: model.ScalingValues{
			VerticalError: errors.New("error on dd side"),
			Vertical: &model.VerticalScalingValues{
				Source:        datadoghqcommon.DatadogPodAutoscalerAutoscalingValueSource,
				ResourcesHash: "version1",
				ContainerResources: []datadoghqcommon.DatadogPodAutoscalerContainerResources{
					{Name: "container1", Limits: corev1.ResourceList{"cpu": resource.MustParse("500m")}, Requests: corev1.ResourceList{"memory": resource.MustParse("256Mi")}},
					{Name: "container2", Limits: corev1.ResourceList{"cpu": resource.MustParse("600m")}, Requests: corev1.ResourceList{"memory": resource.MustParse("512Mi")}},
				},
			},
		},
	}.Build(), "")
	// ns1/autoscaler2 has a custom owner reference and no vertical recommendations
	item, _ = store.Get("ns1/autoscaler2")
	item.Upsert(model.FakePodAutoscalerInternal{
		Namespace: "ns1",
		Name:      "autoscaler1",
		Spec: &datadoghq.DatadogPodAutoscalerSpec{
			TargetRef: autoscalingv2.CrossVersionObjectReference{
				Kind:       "Custom",
				APIVersion: "foo.com/v1",
				Name:       "test",
			},
		},
	}.Build(), "")

	// ns1/autoscaler3 targets "test-sidecar-deployment" and has vertical recommendations for init sidecar container
	item, _ = store.Get("ns1/autoscaler3")
	item.Upsert(model.FakePodAutoscalerInternal{
		Namespace: "ns1",
		Name:      "autoscaler3",
		Spec: &datadoghq.DatadogPodAutoscalerSpec{
			TargetRef: autoscalingv2.CrossVersionObjectReference{
				Kind:       "Deployment",
				APIVersion: "apps/v1",
				Name:       "test-sidecar-deployment",
			},
		},
		ScalingValues: model.ScalingValues{
			Vertical: &model.VerticalScalingValues{
				Source:        datadoghqcommon.DatadogPodAutoscalerAutoscalingValueSource,
				ResourcesHash: "sidecar-version1",
				ContainerResources: []datadoghqcommon.DatadogPodAutoscalerContainerResources{
					{Name: "init-sidecar-container", Limits: corev1.ResourceList{"cpu": resource.MustParse("300m")}, Requests: corev1.ResourceList{"memory": resource.MustParse("128Mi")}},
				},
			},
		},
	}.Build(), "")

	// ns1/autoscaler4 targets "test-mixed-deployment" and has vertical recommendations for both sidecar and main containers
	item, _ = store.Get("ns1/autoscaler4")
	item.Upsert(model.FakePodAutoscalerInternal{
		Namespace: "ns1",
		Name:      "autoscaler4",
		Spec: &datadoghq.DatadogPodAutoscalerSpec{
			TargetRef: autoscalingv2.CrossVersionObjectReference{
				Kind:       "Deployment",
				APIVersion: "apps/v1",
				Name:       "test-mixed-deployment",
			},
		},
		ScalingValues: model.ScalingValues{
			Vertical: &model.VerticalScalingValues{
				Source:        datadoghqcommon.DatadogPodAutoscalerAutoscalingValueSource,
				ResourcesHash: "mixed-version1",
				ContainerResources: []datadoghqcommon.DatadogPodAutoscalerContainerResources{
					{Name: "init-sidecar-container", Limits: corev1.ResourceList{"cpu": resource.MustParse("400m")}, Requests: corev1.ResourceList{"memory": resource.MustParse("256Mi")}},
					{Name: "main-container", Limits: corev1.ResourceList{"cpu": resource.MustParse("800m")}, Requests: corev1.ResourceList{"memory": resource.MustParse("512Mi")}},
				},
			},
		},
	}.Build(), "")

	// In ns2, autoscaler1 and autoscaler2 target the same RS "duplicate-target"
	item, _ = store.Get("ns2/autoscaler1")
	item.Upsert(model.FakePodAutoscalerInternal{
		Namespace: "ns2",
		Name:      "autoscaler1",
		Spec: &datadoghq.DatadogPodAutoscalerSpec{
			TargetRef: autoscalingv2.CrossVersionObjectReference{
				Kind:       "ReplicaSet",
				APIVersion: "apps/v1",
				Name:       "duplicate-target",
			},
		},
	}.Build(), "")
	item, _ = store.Get("ns2/autoscaler2")
	item.Upsert(model.FakePodAutoscalerInternal{
		Namespace: "ns2",
		Name:      "autoscaler2",
		Spec: &datadoghq.DatadogPodAutoscalerSpec{
			TargetRef: autoscalingv2.CrossVersionObjectReference{
				Kind:       "ReplicaSet",
				APIVersion: "apps/v1",
				Name:       "duplicate-target",
			},
		},
	}.Build(), "")

	// In ns3, autoscaler1 targets the rollout "my-rollout"
	item, _ = store.Get("ns3/autoscaler1")
	item.Upsert(model.FakePodAutoscalerInternal{
		Namespace: "ns3",
		Name:      "autoscaler1",
		Spec: &datadoghq.DatadogPodAutoscalerSpec{
			TargetRef: autoscalingv2.CrossVersionObjectReference{
				Kind:       "Rollout",
				APIVersion: "argoproj.io/v1alpha1",
				Name:       "my-rollout",
			},
		},
	}.Build(), "")

	// In ns4, autoscaler1 targets the statefulset "my-statefulset"
	item, _ = store.Get("ns4/autoscaler1")
	item.Upsert(model.FakePodAutoscalerInternal{
		Namespace: "ns4",
		Name:      "autoscaler1",
		Spec: &datadoghq.DatadogPodAutoscalerSpec{
			TargetRef: autoscalingv2.CrossVersionObjectReference{
				Kind:       kubernetes.StatefulSetKind,
				APIVersion: "apps/v1",
				Name:       "my-statefulset",
			},
		},
	}.Build(), "")

	// In ns5, autoscaler-apply and autoscaler-preview both target "mixed-mode-target".
	item, _ = store.Get("ns5/autoscaler-apply")
	item.Upsert(model.FakePodAutoscalerInternal{
		Namespace: "ns5",
		Name:      "autoscaler-apply",
		Spec: &datadoghq.DatadogPodAutoscalerSpec{
			TargetRef: autoscalingv2.CrossVersionObjectReference{
				Kind:       "ReplicaSet",
				APIVersion: "apps/v1",
				Name:       "mixed-mode-target",
			},
			ApplyPolicy: &datadoghq.DatadogPodAutoscalerApplyPolicy{
				Mode: datadoghq.DatadogPodAutoscalerApplyModeApply,
			},
		},
	}.Build(), "")
	item, _ = store.Get("ns5/autoscaler-preview")
	item.Upsert(model.FakePodAutoscalerInternal{
		Namespace: "ns5",
		Name:      "autoscaler-preview",
		Spec: &datadoghq.DatadogPodAutoscalerSpec{
			TargetRef: autoscalingv2.CrossVersionObjectReference{
				Kind:       "ReplicaSet",
				APIVersion: "apps/v1",
				Name:       "mixed-mode-target",
			},
			ApplyPolicy: &datadoghq.DatadogPodAutoscalerApplyPolicy{
				Mode: datadoghq.DatadogPodAutoscalerApplyModePreview,
			},
		},
	}.Build(), "")

	// ns1/autoscaler-burstable targets "burstable-deployment" in burstable mode.
	// applyVerticalConstraints has already stamped removeLimitSentinel (-1) on CPU limit in the
	// stored ScalingValues (so patchContainerResources will remove the CPU limit).
	item, _ = store.Get("ns1/autoscaler-burstable")
	item.Upsert(model.FakePodAutoscalerInternal{
		Namespace: "ns1",
		Name:      "autoscaler-burstable",
		UpstreamCR: &datadoghq.DatadogPodAutoscaler{
			ObjectMeta: metav1.ObjectMeta{
				Namespace:   "ns1",
				Name:        "autoscaler-burstable",
				Annotations: map[string]string{model.PreviewAnnotationKey: `{"burstable":true}`},
			},
			Spec: datadoghq.DatadogPodAutoscalerSpec{
				TargetRef: autoscalingv2.CrossVersionObjectReference{
					Kind:       "Deployment",
					APIVersion: "apps/v1",
					Name:       "burstable-deployment",
				},
			},
		},
		ScalingValues: model.ScalingValues{
			Vertical: &model.VerticalScalingValues{
				Source:        datadoghqcommon.DatadogPodAutoscalerAutoscalingValueSource,
				ResourcesHash: "version1-burstable-sentinel",
				ContainerResources: []datadoghqcommon.DatadogPodAutoscalerContainerResources{
					// cpu limit is removeLimitSentinel (-1) set by applyVerticalConstraints in burstable mode
					{Name: "app", Limits: corev1.ResourceList{"cpu": resource.MustParse("-1"), "memory": resource.MustParse("512Mi")}, Requests: corev1.ResourceList{"cpu": resource.MustParse("250m")}},
				},
			},
		},
	}.Build(), "")

	// ns1/autoscaler-burstable-follower simulates a FOLLOWER replica: the stored recommendation has
	// NO removeLimitSentinel (it never ran the leader sync and the status strips negatives), yet
	// ApplyRecommendations must still remove the CPU limit by re-deriving burstable from the spec.
	item, _ = store.Get("ns1/autoscaler-burstable-follower")
	item.Upsert(model.FakePodAutoscalerInternal{
		Namespace:            "ns1",
		Name:                 "autoscaler-burstable-follower",
		PreviewAnnotationKey: `{"burstable":true}`,
		Spec: &datadoghq.DatadogPodAutoscalerSpec{
			TargetRef: autoscalingv2.CrossVersionObjectReference{
				Kind:       "Deployment",
				APIVersion: "apps/v1",
				Name:       "burstable-follower-deployment",
			},
			Constraints: &datadoghqcommon.DatadogPodAutoscalerConstraints{
				Containers: []datadoghqcommon.DatadogPodAutoscalerContainerConstraints{
					{Name: "*", Enabled: pointer.Ptr(true)},
				},
			},
		},
		ScalingValues: model.ScalingValues{
			Vertical: &model.VerticalScalingValues{
				Source:        datadoghqcommon.DatadogPodAutoscalerAutoscalingValueSource,
				ResourcesHash: "version1-burstable-follower",
				ContainerResources: []datadoghqcommon.DatadogPodAutoscalerContainerResources{
					// No CPU limit entry: the status strips the sentinel, so the follower never sees it.
					{Name: "app", Limits: corev1.ResourceList{"memory": resource.MustParse("512Mi")}, Requests: corev1.ResourceList{"cpu": resource.MustParse("250m")}},
				},
			},
		},
	}.Build(), "")

	return store
}

func TestPatcherApplyRecommendations(t *testing.T) {
	tests := []struct {
		name         string
		pod          corev1.Pod
		wantInjected bool
		wantErr      bool
		wantPod      corev1.Pod
	}{
		{
			name: "update resources when recommendations differ",
			pod: corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "ns1",
					Name:      "pod1",
					OwnerReferences: []metav1.OwnerReference{{
						Kind:       "ReplicaSet",
						Name:       "test-deployment-968f49d86",
						APIVersion: "apps/v1",
					}},
					Annotations: map[string]string{
						model.RecommendationIDAnnotation: "version0",
						model.AutoscalerIDAnnotation:     "ns1/autoscaler1",
					},
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{
						Name: "container1",
						Resources: corev1.ResourceRequirements{
							Limits:   corev1.ResourceList{"cpu": resource.MustParse("200m")},
							Requests: corev1.ResourceList{"memory": resource.MustParse("128Mi")},
						},
					}},
				},
			},
			wantInjected: true,
			wantPod: corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "ns1",
					Name:      "pod1",
					OwnerReferences: []metav1.OwnerReference{{
						Kind:       "ReplicaSet",
						Name:       "test-deployment-968f49d86",
						APIVersion: "apps/v1",
					}},
					Annotations: map[string]string{
						model.RecommendationIDAnnotation: "version1",
						model.AutoscalerIDAnnotation:     "ns1/autoscaler1",
					},
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Name: "container1",
							Resources: corev1.ResourceRequirements{
								Limits:   corev1.ResourceList{"cpu": resource.MustParse("500m")},
								Requests: corev1.ResourceList{"memory": resource.MustParse("256Mi")},
							},
						},
					},
				},
			},
		},
		{
			name: "update resources when there are none",
			pod: corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "ns1",
					Name:      "pod1",
					OwnerReferences: []metav1.OwnerReference{{
						Kind:       "ReplicaSet",
						Name:       "test-deployment-968f49d86",
						APIVersion: "apps/v1",
					}},
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{
						Name: "container1",
					}},
				},
			},
			wantInjected: true,
			wantPod: corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "ns1",
					Name:      "pod1",
					OwnerReferences: []metav1.OwnerReference{{
						Kind:       "ReplicaSet",
						Name:       "test-deployment-968f49d86",
						APIVersion: "apps/v1",
					}},
					Annotations: map[string]string{
						model.RecommendationIDAnnotation: "version1",
						model.AutoscalerIDAnnotation:     "ns1/autoscaler1",
					},
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{
						Name: "container1",
						Resources: corev1.ResourceRequirements{
							Limits:   corev1.ResourceList{"cpu": resource.MustParse("500m")},
							Requests: corev1.ResourceList{"memory": resource.MustParse("256Mi")},
						},
					}},
				},
			},
		},
		{
			name: "no update when recommendations match",
			pod: corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "ns1",
					Name:      "pod1",
					OwnerReferences: []metav1.OwnerReference{{
						Kind:       "ReplicaSet",
						Name:       "test-deployment-968f49d86",
						APIVersion: "apps/v1",
					}},
					Annotations: map[string]string{
						model.RecommendationIDAnnotation: "version1",
						model.AutoscalerIDAnnotation:     "ns1/autoscaler1",
					},
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{
						Name: "container1",
						Resources: corev1.ResourceRequirements{
							Limits:   corev1.ResourceList{"cpu": resource.MustParse("500m")},
							Requests: corev1.ResourceList{"memory": resource.MustParse("256Mi")},
						},
					}},
				},
			},
			wantInjected: false,
			wantPod: corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "ns1",
					Name:      "pod1",
					OwnerReferences: []metav1.OwnerReference{{
						Kind:       "ReplicaSet",
						Name:       "test-deployment-968f49d86",
						APIVersion: "apps/v1",
					}},
					Annotations: map[string]string{
						model.RecommendationIDAnnotation: "version1",
						model.AutoscalerIDAnnotation:     "ns1/autoscaler1",
					},
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{
						Name: "container1",
						Resources: corev1.ResourceRequirements{
							Limits:   corev1.ResourceList{"cpu": resource.MustParse("500m")},
							Requests: corev1.ResourceList{"memory": resource.MustParse("256Mi")},
						},
					}},
				},
			},
		},
		{
			name: "only autoscaler id on empty recommendations",
			pod: corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "ns1",
					Name:      "pod1",
					OwnerReferences: []metav1.OwnerReference{{
						Kind:       "Custom",
						APIVersion: "foo.com/v1",
						Name:       "test",
					}},
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{
						Name: "container1",
						Resources: corev1.ResourceRequirements{
							Limits:   corev1.ResourceList{"cpu": resource.MustParse("200m")},
							Requests: corev1.ResourceList{"memory": resource.MustParse("128Mi")},
						},
					}},
				},
			},
			wantErr:      false,
			wantInjected: true,
			wantPod: corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "ns1",
					Name:      "pod1",
					OwnerReferences: []metav1.OwnerReference{{
						Kind:       "Custom",
						APIVersion: "foo.com/v1",
						Name:       "test",
					}},
					Annotations: map[string]string{
						model.AutoscalerIDAnnotation: "ns1/autoscaler1",
					},
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{
						Name: "container1",
						Resources: corev1.ResourceRequirements{
							Limits:   corev1.ResourceList{"cpu": resource.MustParse("200m")},
							Requests: corev1.ResourceList{"memory": resource.MustParse("128Mi")},
						},
					}},
				},
			},
		},
		{
			name: "update init sidecar resources when recommendations differ",
			pod: corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "ns1",
					Name:      "pod1",
					OwnerReferences: []metav1.OwnerReference{{
						Kind:       "ReplicaSet",
						Name:       "test-sidecar-deployment-968f49d86",
						APIVersion: "apps/v1",
					}},
					Annotations: map[string]string{
						model.RecommendationIDAnnotation: "sidecar-version0",
						model.AutoscalerIDAnnotation:     "ns1/autoscaler3",
					},
				},
				Spec: corev1.PodSpec{
					InitContainers: []corev1.Container{{
						Name:          "init-sidecar-container",
						RestartPolicy: pointer.Ptr(corev1.ContainerRestartPolicyAlways),
						Resources: corev1.ResourceRequirements{
							Limits:   corev1.ResourceList{"cpu": resource.MustParse("100m")},
							Requests: corev1.ResourceList{"memory": resource.MustParse("64Mi")},
						},
					}},
					Containers: []corev1.Container{{
						Name: "main-container",
						Resources: corev1.ResourceRequirements{
							Limits:   corev1.ResourceList{"cpu": resource.MustParse("200m")},
							Requests: corev1.ResourceList{"memory": resource.MustParse("128Mi")},
						},
					}},
				},
			},
			wantInjected: true,
			wantPod: corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "ns1",
					Name:      "pod1",
					OwnerReferences: []metav1.OwnerReference{{
						Kind:       "ReplicaSet",
						Name:       "test-sidecar-deployment-968f49d86",
						APIVersion: "apps/v1",
					}},
					Annotations: map[string]string{
						model.RecommendationIDAnnotation: "sidecar-version1",
						model.AutoscalerIDAnnotation:     "ns1/autoscaler3",
					},
				},
				Spec: corev1.PodSpec{
					InitContainers: []corev1.Container{
						{
							Name:          "init-sidecar-container",
							RestartPolicy: pointer.Ptr(corev1.ContainerRestartPolicyAlways),
							Resources: corev1.ResourceRequirements{
								Limits:   corev1.ResourceList{"cpu": resource.MustParse("300m")},
								Requests: corev1.ResourceList{"memory": resource.MustParse("128Mi")},
							},
						},
					},
					Containers: []corev1.Container{{
						Name: "main-container",
						Resources: corev1.ResourceRequirements{
							Limits:   corev1.ResourceList{"cpu": resource.MustParse("200m")},
							Requests: corev1.ResourceList{"memory": resource.MustParse("128Mi")},
						},
					}},
				},
			},
		},
		{
			name: "update init sidecar resources when there are none",
			pod: corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "ns1",
					Name:      "pod1",
					OwnerReferences: []metav1.OwnerReference{{
						Kind:       "ReplicaSet",
						Name:       "test-sidecar-deployment-968f49d86",
						APIVersion: "apps/v1",
					}},
				},
				Spec: corev1.PodSpec{
					InitContainers: []corev1.Container{{
						Name:          "init-sidecar-container",
						RestartPolicy: pointer.Ptr(corev1.ContainerRestartPolicyAlways),
					}},
					Containers: []corev1.Container{{
						Name: "main-container",
						Resources: corev1.ResourceRequirements{
							Limits:   corev1.ResourceList{"cpu": resource.MustParse("200m")},
							Requests: corev1.ResourceList{"memory": resource.MustParse("128Mi")},
						},
					}},
				},
			},
			wantInjected: true,
			wantPod: corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "ns1",
					Name:      "pod1",
					OwnerReferences: []metav1.OwnerReference{{
						Kind:       "ReplicaSet",
						Name:       "test-sidecar-deployment-968f49d86",
						APIVersion: "apps/v1",
					}},
					Annotations: map[string]string{
						model.RecommendationIDAnnotation: "sidecar-version1",
						model.AutoscalerIDAnnotation:     "ns1/autoscaler3",
					},
				},
				Spec: corev1.PodSpec{
					InitContainers: []corev1.Container{{
						Name:          "init-sidecar-container",
						RestartPolicy: pointer.Ptr(corev1.ContainerRestartPolicyAlways),
						Resources: corev1.ResourceRequirements{
							Limits:   corev1.ResourceList{"cpu": resource.MustParse("300m")},
							Requests: corev1.ResourceList{"memory": resource.MustParse("128Mi")},
						},
					}},
					Containers: []corev1.Container{{
						Name: "main-container",
						Resources: corev1.ResourceRequirements{
							Limits:   corev1.ResourceList{"cpu": resource.MustParse("200m")},
							Requests: corev1.ResourceList{"memory": resource.MustParse("128Mi")},
						},
					}},
				},
			},
		},
		{
			name: "no update when init sidecar recommendations match",
			pod: corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "ns1",
					Name:      "pod1",
					OwnerReferences: []metav1.OwnerReference{{
						Kind:       "ReplicaSet",
						Name:       "test-sidecar-deployment-968f49d86",
						APIVersion: "apps/v1",
					}},
					Annotations: map[string]string{
						model.RecommendationIDAnnotation: "sidecar-version1",
						model.AutoscalerIDAnnotation:     "ns1/autoscaler3",
					},
				},
				Spec: corev1.PodSpec{
					InitContainers: []corev1.Container{{
						Name:          "init-sidecar-container",
						RestartPolicy: pointer.Ptr(corev1.ContainerRestartPolicyAlways),
						Resources: corev1.ResourceRequirements{
							Limits:   corev1.ResourceList{"cpu": resource.MustParse("300m")},
							Requests: corev1.ResourceList{"memory": resource.MustParse("128Mi")},
						},
					}},
					Containers: []corev1.Container{{
						Name: "main-container",
						Resources: corev1.ResourceRequirements{
							Limits:   corev1.ResourceList{"cpu": resource.MustParse("200m")},
							Requests: corev1.ResourceList{"memory": resource.MustParse("128Mi")},
						},
					}},
				},
			},
			wantInjected: false,
			wantPod: corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "ns1",
					Name:      "pod1",
					OwnerReferences: []metav1.OwnerReference{{
						Kind:       "ReplicaSet",
						Name:       "test-sidecar-deployment-968f49d86",
						APIVersion: "apps/v1",
					}},
					Annotations: map[string]string{
						model.RecommendationIDAnnotation: "sidecar-version1",
						model.AutoscalerIDAnnotation:     "ns1/autoscaler3",
					},
				},
				Spec: corev1.PodSpec{
					InitContainers: []corev1.Container{{
						Name:          "init-sidecar-container",
						RestartPolicy: pointer.Ptr(corev1.ContainerRestartPolicyAlways),
						Resources: corev1.ResourceRequirements{
							Limits:   corev1.ResourceList{"cpu": resource.MustParse("300m")},
							Requests: corev1.ResourceList{"memory": resource.MustParse("128Mi")},
						},
					}},
					Containers: []corev1.Container{{
						Name: "main-container",
						Resources: corev1.ResourceRequirements{
							Limits:   corev1.ResourceList{"cpu": resource.MustParse("200m")},
							Requests: corev1.ResourceList{"memory": resource.MustParse("128Mi")},
						},
					}},
				},
			},
		},
		{
			name: "non-sidecar init containers are patched on new pods",
			pod: corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "ns1",
					Name:      "pod1",
					OwnerReferences: []metav1.OwnerReference{{
						Kind:       "ReplicaSet",
						Name:       "test-sidecar-deployment-968f49d86",
						APIVersion: "apps/v1",
					}},
				},
				Spec: corev1.PodSpec{
					InitContainers: []corev1.Container{{
						Name: "init-sidecar-container",
						Resources: corev1.ResourceRequirements{
							Limits:   corev1.ResourceList{"cpu": resource.MustParse("100m")},
							Requests: corev1.ResourceList{"memory": resource.MustParse("64Mi")},
						},
					}},
					Containers: []corev1.Container{{
						Name: "main-container",
						Resources: corev1.ResourceRequirements{
							Limits:   corev1.ResourceList{"cpu": resource.MustParse("200m")},
							Requests: corev1.ResourceList{"memory": resource.MustParse("128Mi")},
						},
					}},
				},
			},
			wantInjected: true,
			wantPod: corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "ns1",
					Name:      "pod1",
					OwnerReferences: []metav1.OwnerReference{{
						Kind:       "ReplicaSet",
						Name:       "test-sidecar-deployment-968f49d86",
						APIVersion: "apps/v1",
					}},
					Annotations: map[string]string{
						model.RecommendationIDAnnotation: "sidecar-version1",
						model.AutoscalerIDAnnotation:     "ns1/autoscaler3",
					},
				},
				Spec: corev1.PodSpec{
					InitContainers: []corev1.Container{{
						Name: "init-sidecar-container",
						Resources: corev1.ResourceRequirements{
							Limits:   corev1.ResourceList{"cpu": resource.MustParse("300m")},
							Requests: corev1.ResourceList{"memory": resource.MustParse("128Mi")},
						},
					}},
					Containers: []corev1.Container{{
						Name: "main-container",
						Resources: corev1.ResourceRequirements{
							Limits:   corev1.ResourceList{"cpu": resource.MustParse("200m")},
							Requests: corev1.ResourceList{"memory": resource.MustParse("128Mi")},
						},
					}},
				},
			},
		},
		{
			name: "update both init sidecar and main container resources when recommendations differ",
			pod: corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "ns1",
					Name:      "pod1",
					OwnerReferences: []metav1.OwnerReference{{
						Kind:       "ReplicaSet",
						Name:       "test-mixed-deployment-968f49d86",
						APIVersion: "apps/v1",
					}},
					Annotations: map[string]string{
						model.RecommendationIDAnnotation: "mixed-version0",
						model.AutoscalerIDAnnotation:     "ns1/autoscaler4",
					},
				},
				Spec: corev1.PodSpec{
					InitContainers: []corev1.Container{{
						Name:          "init-sidecar-container",
						RestartPolicy: pointer.Ptr(corev1.ContainerRestartPolicyAlways),
						Resources: corev1.ResourceRequirements{
							Limits:   corev1.ResourceList{"cpu": resource.MustParse("200m")},
							Requests: corev1.ResourceList{"memory": resource.MustParse("128Mi")},
						},
					}},
					Containers: []corev1.Container{{
						Name: "main-container",
						Resources: corev1.ResourceRequirements{
							Limits:   corev1.ResourceList{"cpu": resource.MustParse("500m")},
							Requests: corev1.ResourceList{"memory": resource.MustParse("256Mi")},
						},
					}},
				},
			},
			wantInjected: true,
			wantPod: corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "ns1",
					Name:      "pod1",
					OwnerReferences: []metav1.OwnerReference{{
						Kind:       "ReplicaSet",
						Name:       "test-mixed-deployment-968f49d86",
						APIVersion: "apps/v1",
					}},
					Annotations: map[string]string{
						model.RecommendationIDAnnotation: "mixed-version1",
						model.AutoscalerIDAnnotation:     "ns1/autoscaler4",
					},
				},
				Spec: corev1.PodSpec{
					InitContainers: []corev1.Container{{
						Name:          "init-sidecar-container",
						RestartPolicy: pointer.Ptr(corev1.ContainerRestartPolicyAlways),
						Resources: corev1.ResourceRequirements{
							Limits:   corev1.ResourceList{"cpu": resource.MustParse("400m")},
							Requests: corev1.ResourceList{"memory": resource.MustParse("256Mi")},
						},
					}},
					Containers: []corev1.Container{{
						Name: "main-container",
						Resources: corev1.ResourceRequirements{
							Limits:   corev1.ResourceList{"cpu": resource.MustParse("800m")},
							Requests: corev1.ResourceList{"memory": resource.MustParse("512Mi")},
						},
					}},
				},
			},
		},
		// burstable mode: CPU limit removed via removeLimitSentinel (-1), rec-id has no special suffix
		{
			name: "burstable: CPU limit removed via removeLimitSentinel (-1), rec-id is plain hash",
			pod: corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "ns1",
					Name:      "burstable-pod",
					OwnerReferences: []metav1.OwnerReference{{
						Kind:       "ReplicaSet",
						Name:       "burstable-deployment-968f49d86",
						APIVersion: "apps/v1",
					}},
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{
						Name: "app",
						Resources: corev1.ResourceRequirements{
							Limits:   corev1.ResourceList{"cpu": resource.MustParse("1"), "memory": resource.MustParse("1Gi")},
							Requests: corev1.ResourceList{"cpu": resource.MustParse("100m")},
						},
					}},
				},
			},
			wantInjected: true,
			wantPod: corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "ns1",
					Name:      "burstable-pod",
					OwnerReferences: []metav1.OwnerReference{{
						Kind:       "ReplicaSet",
						Name:       "burstable-deployment-968f49d86",
						APIVersion: "apps/v1",
					}},
					Annotations: map[string]string{
						// rec-id is just the ResourcesHash (no -burstable suffix)
						model.RecommendationIDAnnotation: "version1-burstable-sentinel",
						model.AutoscalerIDAnnotation:     "ns1/autoscaler-burstable",
					},
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{
						Name: "app",
						Resources: corev1.ResourceRequirements{
							// cpu limit removed (removeLimitSentinel -1); memory limit and cpu request applied
							Limits:   corev1.ResourceList{"memory": resource.MustParse("512Mi")},
							Requests: corev1.ResourceList{"cpu": resource.MustParse("250m")},
						},
					}},
				},
			},
		},
		{
			// When burstable mode is removed the recommendation hash changes (sentinel gone).
			// A pod on the old sentinel hash is stale → re-patched with the new hash and CPU limit restored.
			name: "burstable removed: stale pod gets new hash, CPU limit restored",
			pod: corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "ns1",
					Name:      "pod1",
					OwnerReferences: []metav1.OwnerReference{{
						Kind:       "ReplicaSet",
						Name:       "test-deployment-968f49d86",
						APIVersion: "apps/v1",
					}},
					// pod still carries the old sentinel-based rec-id from when burstable was active
					Annotations: map[string]string{
						model.RecommendationIDAnnotation: "old-sentinel-hash",
						model.AutoscalerIDAnnotation:     "ns1/autoscaler1",
					},
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{
						Name: "container1",
						// CPU limit was previously removed while burstable was active
						Resources: corev1.ResourceRequirements{
							Requests: corev1.ResourceList{"memory": resource.MustParse("256Mi")},
						},
					}},
				},
			},
			wantInjected: true,
			wantPod: corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "ns1",
					Name:      "pod1",
					OwnerReferences: []metav1.OwnerReference{{
						Kind:       "ReplicaSet",
						Name:       "test-deployment-968f49d86",
						APIVersion: "apps/v1",
					}},
					// rec-id updated to the current autoscaler1 recommendation hash
					Annotations: map[string]string{
						model.RecommendationIDAnnotation: "version1",
						model.AutoscalerIDAnnotation:     "ns1/autoscaler1",
					},
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{
						Name: "container1",
						Resources: corev1.ResourceRequirements{
							// CPU limit is restored from the recommendation
							Limits:   corev1.ResourceList{"cpu": resource.MustParse("500m")},
							Requests: corev1.ResourceList{"memory": resource.MustParse("256Mi")},
						},
					}},
				},
			},
		},
		// Follower replica: stored reco has no sentinel; the CPU limit must still be removed.
		{
			name: "burstable follower: CPU limit removed even though stored reco has no sentinel",
			pod: corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "ns1",
					Name:      "burstable-follower-pod",
					OwnerReferences: []metav1.OwnerReference{{
						Kind:       "ReplicaSet",
						Name:       "burstable-follower-deployment-968f49d86",
						APIVersion: "apps/v1",
					}},
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{
						Name: "app",
						Resources: corev1.ResourceRequirements{
							Limits:   corev1.ResourceList{"cpu": resource.MustParse("1"), "memory": resource.MustParse("1Gi")},
							Requests: corev1.ResourceList{"cpu": resource.MustParse("100m")},
						},
					}},
				},
			},
			wantInjected: true,
			wantPod: corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "ns1",
					Name:      "burstable-follower-pod",
					OwnerReferences: []metav1.OwnerReference{{
						Kind:       "ReplicaSet",
						Name:       "burstable-follower-deployment-968f49d86",
						APIVersion: "apps/v1",
					}},
					Annotations: map[string]string{
						model.RecommendationIDAnnotation: "version1-burstable-follower",
						model.AutoscalerIDAnnotation:     "ns1/autoscaler-burstable-follower",
					},
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{
						Name: "app",
						Resources: corev1.ResourceRequirements{
							// CPU limit removed; memory limit and CPU request still applied.
							Limits:   corev1.ResourceList{"memory": resource.MustParse("512Mi")},
							Requests: corev1.ResourceList{"cpu": resource.MustParse("250m")},
						},
					}},
				},
			},
		},
		{
			name: "burstable follower: idempotent when CPU limit already absent",
			pod: corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "ns1",
					Name:      "burstable-follower-pod",
					OwnerReferences: []metav1.OwnerReference{{
						Kind:       "ReplicaSet",
						Name:       "burstable-follower-deployment-968f49d86",
						APIVersion: "apps/v1",
					}},
					Annotations: map[string]string{
						model.RecommendationIDAnnotation: "version1-burstable-follower",
						model.AutoscalerIDAnnotation:     "ns1/autoscaler-burstable-follower",
					},
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{
						Name: "app",
						Resources: corev1.ResourceRequirements{
							Limits:   corev1.ResourceList{"memory": resource.MustParse("512Mi")},
							Requests: corev1.ResourceList{"cpu": resource.MustParse("250m")},
						},
					}},
				},
			},
			wantInjected: false,
			wantPod: corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "ns1",
					Name:      "burstable-follower-pod",
					OwnerReferences: []metav1.OwnerReference{{
						Kind:       "ReplicaSet",
						Name:       "burstable-follower-deployment-968f49d86",
						APIVersion: "apps/v1",
					}},
					Annotations: map[string]string{
						model.RecommendationIDAnnotation: "version1-burstable-follower",
						model.AutoscalerIDAnnotation:     "ns1/autoscaler-burstable-follower",
					},
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{
						Name: "app",
						Resources: corev1.ResourceRequirements{
							Limits:   corev1.ResourceList{"memory": resource.MustParse("512Mi")},
							Requests: corev1.ResourceList{"cpu": resource.MustParse("250m")},
						},
					}},
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := patcherTestStoreWithData()
			patcherAdapter := NewPodPatcher(store, nil, nil)

			injected, err := patcherAdapter.ApplyRecommendations(&tt.pod)
			if (err != nil) != tt.wantErr {
				t.Errorf("updateResources() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			assert.Equal(t, tt.wantInjected, injected)
			assert.Empty(t, cmp.Diff(tt.pod, tt.wantPod), "Difference between expected POD and actual POD")
		})
	}
}

func TestFindAutoscaler(t *testing.T) {
	tests := []struct {
		name                 string
		pod                  *corev1.Pod
		expectedAutoscalerID string
		expectedError        error
	}{
		{
			name:                 "Pod without owner should return nil",
			pod:                  &corev1.Pod{},
			expectedAutoscalerID: "",
			expectedError:        nil,
		},
		{
			name: "Pod with directly deployment owner should return nil",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "ns",
					Name:      "pod1",
					OwnerReferences: []metav1.OwnerReference{
						{
							Kind:       "Deployment",
							Name:       "deployment",
							APIVersion: "apps/v1",
						},
					},
				},
			},
			expectedAutoscalerID: "",
			expectedError:        errDeploymentNotValidOwner,
		},
		{
			name: "Pod with owner but no matching autoscaler should return nil",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "ns",
					Name:      "pod1",
					OwnerReferences: []metav1.OwnerReference{
						{
							Kind:       "ReplicaSet",
							Name:       "rs1",
							APIVersion: "apps/v1",
						},
					},
				},
			},
			expectedAutoscalerID: "",
			expectedError:        nil,
		},
		{
			name: "Pod with owner and matching autoscaler should return the autoscaler",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "ns1",
					Name:      "pod1",
					OwnerReferences: []metav1.OwnerReference{
						{
							Kind:       "ReplicaSet",
							Name:       "test-deployment-968f49d86",
							APIVersion: "apps/v1",
						},
					},
				},
			},
			expectedAutoscalerID: "ns1/autoscaler1",
			expectedError:        nil,
		},
		{
			name: "Pod with owner and multiple matching autoscalers should return an error",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "ns2",
					Name:      "pod2",
					OwnerReferences: []metav1.OwnerReference{
						{
							Kind:       "ReplicaSet",
							Name:       "duplicate-target",
							APIVersion: "apps/v1",
						},
					},
				},
			},
			expectedAutoscalerID: "",
			expectedError:        errors.New("Multiple autoscaler found for POD ns2/pod2, ownerRef: ReplicaSet/duplicate-target, cannot update POD"),
		},
		{
			name: "Pod with owner and multiple matching autoscalers with different apply policies should return the Apply autoscaler",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "ns5",
					Name:      "pod5",
					OwnerReferences: []metav1.OwnerReference{
						{
							Kind:       "ReplicaSet",
							Name:       "mixed-mode-target",
							APIVersion: "apps/v1",
						},
					},
				},
			},
			expectedAutoscalerID: "ns5/autoscaler-apply",
			expectedError:        nil,
		},
		{
			name: "Pod without owner",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "ns2",
					Name:      "pod2",
				},
			},
			expectedAutoscalerID: "",
			expectedError:        nil,
		},
		{
			name: "Pod owned by replicaset managed by rollout",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "ns3",
					Name:      "pod3",
					OwnerReferences: []metav1.OwnerReference{
						{
							Kind:       "ReplicaSet",
							Name:       "my-rollout-9b8dc4bd6",
							APIVersion: "apps/v1",
						},
					},
					Labels: map[string]string{
						kubernetes.ArgoRolloutLabelKey: "9b8dc4bd6",
					},
				},
			},
			expectedAutoscalerID: "ns3/autoscaler1",
			expectedError:        nil,
		},
		{
			name: "Pod owned by statefulset",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "ns4",
					Name:      "my-statefulset-0",
					OwnerReferences: []metav1.OwnerReference{
						{
							Kind:       kubernetes.StatefulSetKind,
							Name:       "my-statefulset",
							APIVersion: "apps/v1",
						},
					},
				},
			},
			expectedAutoscalerID: "ns4/autoscaler1",
			expectedError:        nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := patcherTestStoreWithData()
			patcherAdapter := podPatcher{store: store}

			result, err := patcherAdapter.findAutoscaler(tt.pod)
			if tt.expectedAutoscalerID == "" {
				if result != nil {
					t.Errorf("Expected no Autoscaler to be found, but found one with ID: %s", result.ID())
				}
			} else {
				require.NotNil(t, result, "Expected Autoscaler with id: %s to be found, but found none", tt.expectedAutoscalerID)
				assert.Equal(t, tt.expectedAutoscalerID, result.ID())
			}
			assert.Equal(t, tt.expectedError, err)
		})
	}
}

func TestPatchContainerResources(t *testing.T) {
	tests := []struct {
		name             string
		recommendation   datadoghqcommon.DatadogPodAutoscalerContainerResources
		container        *corev1.Container
		expectedPatched  bool
		expectedLimits   corev1.ResourceList
		expectedRequests corev1.ResourceList
	}{
		{
			name: "container with no existing resources gets recommendations applied",
			recommendation: datadoghqcommon.DatadogPodAutoscalerContainerResources{
				Name:     "test-container",
				Limits:   corev1.ResourceList{"cpu": resource.MustParse("500m"), "memory": resource.MustParse("512Mi")},
				Requests: corev1.ResourceList{"cpu": resource.MustParse("250m"), "memory": resource.MustParse("256Mi")},
			},
			container: &corev1.Container{
				Name:      "test-container",
				Resources: corev1.ResourceRequirements{},
			},
			expectedPatched:  true,
			expectedLimits:   corev1.ResourceList{"cpu": resource.MustParse("500m"), "memory": resource.MustParse("512Mi")},
			expectedRequests: corev1.ResourceList{"cpu": resource.MustParse("250m"), "memory": resource.MustParse("256Mi")},
		},
		{
			name: "container with different resources gets updated",
			recommendation: datadoghqcommon.DatadogPodAutoscalerContainerResources{
				Name:     "test-container",
				Limits:   corev1.ResourceList{"cpu": resource.MustParse("800m")},
				Requests: corev1.ResourceList{"memory": resource.MustParse("512Mi")},
			},
			container: &corev1.Container{
				Name: "test-container",
				Resources: corev1.ResourceRequirements{
					Limits:   corev1.ResourceList{"cpu": resource.MustParse("500m")},
					Requests: corev1.ResourceList{"memory": resource.MustParse("256Mi")},
				},
			},
			expectedPatched:  true,
			expectedLimits:   corev1.ResourceList{"cpu": resource.MustParse("800m")},
			expectedRequests: corev1.ResourceList{"memory": resource.MustParse("512Mi")},
		},
		{
			name: "container with same resources as recommendation returns no patch",
			recommendation: datadoghqcommon.DatadogPodAutoscalerContainerResources{
				Name:     "test-container",
				Limits:   corev1.ResourceList{"cpu": resource.MustParse("500m")},
				Requests: corev1.ResourceList{"memory": resource.MustParse("256Mi")},
			},
			container: &corev1.Container{
				Name: "test-container",
				Resources: corev1.ResourceRequirements{
					Limits:   corev1.ResourceList{"cpu": resource.MustParse("500m")},
					Requests: corev1.ResourceList{"memory": resource.MustParse("256Mi")},
				},
			},
			expectedPatched:  false,
			expectedLimits:   corev1.ResourceList{"cpu": resource.MustParse("500m")},
			expectedRequests: corev1.ResourceList{"memory": resource.MustParse("256Mi")},
		},
		// burstable mode: applyVerticalConstraints stamps removeLimitSentinel (-1) on CPU limit
		{
			name: "burstable sentinel: existing cpu limit is removed, memory limit kept",
			recommendation: datadoghqcommon.DatadogPodAutoscalerContainerResources{
				Name: "test-container",
				// removeLimitSentinel (-1) for cpu (from applyVerticalConstraints in burstable mode)
				Limits:   corev1.ResourceList{"cpu": resource.MustParse("-1"), "memory": resource.MustParse("512Mi")},
				Requests: corev1.ResourceList{"cpu": resource.MustParse("250m")},
			},
			container: &corev1.Container{
				Name: "test-container",
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{"cpu": resource.MustParse("1"), "memory": resource.MustParse("1Gi")},
				},
			},
			expectedPatched:  true,
			expectedLimits:   corev1.ResourceList{"memory": resource.MustParse("512Mi")},
			expectedRequests: corev1.ResourceList{"cpu": resource.MustParse("250m")},
		},
		{
			name: "burstable sentinel: container with no cpu limit is unchanged for limits, requests still applied",
			recommendation: datadoghqcommon.DatadogPodAutoscalerContainerResources{
				Name:     "test-container",
				Limits:   corev1.ResourceList{"memory": resource.MustParse("512Mi")},
				Requests: corev1.ResourceList{"cpu": resource.MustParse("250m")},
			},
			container: &corev1.Container{
				Name: "test-container",
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{"memory": resource.MustParse("1Gi")},
				},
			},
			expectedPatched:  true,
			expectedLimits:   corev1.ResourceList{"memory": resource.MustParse("512Mi")},
			expectedRequests: corev1.ResourceList{"cpu": resource.MustParse("250m")},
		},
		{
			name: "non-burstable: cpu limit from recommendation is applied normally",
			recommendation: datadoghqcommon.DatadogPodAutoscalerContainerResources{
				Name:     "test-container",
				Limits:   corev1.ResourceList{"cpu": resource.MustParse("500m"), "memory": resource.MustParse("512Mi")},
				Requests: corev1.ResourceList{"cpu": resource.MustParse("250m")},
			},
			container: &corev1.Container{
				Name:      "test-container",
				Resources: corev1.ResourceRequirements{},
			},
			expectedPatched:  true,
			expectedLimits:   corev1.ResourceList{"cpu": resource.MustParse("500m"), "memory": resource.MustParse("512Mi")},
			expectedRequests: corev1.ResourceList{"cpu": resource.MustParse("250m")},
		},
		{
			name: "CPURequestsRemoveLimitsMemoryRequestsAndLimits removes existing CPU limit",
			recommendation: datadoghqcommon.DatadogPodAutoscalerContainerResources{
				Name:     "test-container",
				Requests: corev1.ResourceList{"cpu": resource.MustParse("250m"), "memory": resource.MustParse("256Mi")},
				Limits:   corev1.ResourceList{"cpu": removeLimitSentinel, "memory": resource.MustParse("512Mi")},
			},
			container: &corev1.Container{
				Name: "test-container",
				Resources: corev1.ResourceRequirements{
					Limits:   corev1.ResourceList{"cpu": resource.MustParse("500m"), "memory": resource.MustParse("256Mi")},
					Requests: corev1.ResourceList{"cpu": resource.MustParse("100m"), "memory": resource.MustParse("128Mi")},
				},
			},
			expectedPatched:  true,
			expectedLimits:   corev1.ResourceList{"memory": resource.MustParse("512Mi")},
			expectedRequests: corev1.ResourceList{"cpu": resource.MustParse("250m"), "memory": resource.MustParse("256Mi")},
		},
		{
			name: "CPURequestsRemoveLimitsMemoryRequestsAndLimits is idempotent when CPU limit already absent",
			recommendation: datadoghqcommon.DatadogPodAutoscalerContainerResources{
				Name:     "test-container",
				Requests: corev1.ResourceList{"cpu": resource.MustParse("250m"), "memory": resource.MustParse("256Mi")},
				Limits:   corev1.ResourceList{"cpu": removeLimitSentinel, "memory": resource.MustParse("512Mi")},
			},
			container: &corev1.Container{
				Name: "test-container",
				Resources: corev1.ResourceRequirements{
					Limits:   corev1.ResourceList{"memory": resource.MustParse("512Mi")},
					Requests: corev1.ResourceList{"cpu": resource.MustParse("250m"), "memory": resource.MustParse("256Mi")},
				},
			},
			expectedPatched:  false,
			expectedLimits:   corev1.ResourceList{"memory": resource.MustParse("512Mi")},
			expectedRequests: corev1.ResourceList{"cpu": resource.MustParse("250m"), "memory": resource.MustParse("256Mi")},
		},
		{
			name: "requests above the container limits are capped when the recommendation has no limits",
			recommendation: datadoghqcommon.DatadogPodAutoscalerContainerResources{
				Name:     "test-container",
				Requests: corev1.ResourceList{"cpu": resource.MustParse("2"), "memory": resource.MustParse("2Gi")},
			},
			container: &corev1.Container{
				Name: "test-container",
				Resources: corev1.ResourceRequirements{
					Limits:   corev1.ResourceList{"cpu": resource.MustParse("1"), "memory": resource.MustParse("1Gi")},
					Requests: corev1.ResourceList{"cpu": resource.MustParse("500m"), "memory": resource.MustParse("512Mi")},
				},
			},
			expectedPatched:  true,
			expectedLimits:   corev1.ResourceList{"cpu": resource.MustParse("1"), "memory": resource.MustParse("1Gi")},
			expectedRequests: corev1.ResourceList{"cpu": resource.MustParse("1"), "memory": resource.MustParse("1Gi")},
		},
		{
			name: "removed CPU limit does not cap the CPU request, memory is still capped",
			recommendation: datadoghqcommon.DatadogPodAutoscalerContainerResources{
				Name:     "test-container",
				Limits:   corev1.ResourceList{"cpu": removeLimitSentinel},
				Requests: corev1.ResourceList{"cpu": resource.MustParse("2"), "memory": resource.MustParse("2Gi")},
			},
			container: &corev1.Container{
				Name: "test-container",
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{"cpu": resource.MustParse("1"), "memory": resource.MustParse("1Gi")},
				},
			},
			expectedPatched:  true,
			expectedLimits:   corev1.ResourceList{"memory": resource.MustParse("1Gi")},
			expectedRequests: corev1.ResourceList{"cpu": resource.MustParse("2"), "memory": resource.MustParse("1Gi")},
		},
		{
			name: "existing request is lowered to a recommended limit below it",
			recommendation: datadoghqcommon.DatadogPodAutoscalerContainerResources{
				Name:   "test-container",
				Limits: corev1.ResourceList{"memory": resource.MustParse("512Mi")},
			},
			container: &corev1.Container{
				Name: "test-container",
				Resources: corev1.ResourceRequirements{
					Limits:   corev1.ResourceList{"memory": resource.MustParse("1Gi")},
					Requests: corev1.ResourceList{"memory": resource.MustParse("1Gi")},
				},
			},
			expectedPatched:  true,
			expectedLimits:   corev1.ResourceList{"memory": resource.MustParse("512Mi")},
			expectedRequests: corev1.ResourceList{"memory": resource.MustParse("512Mi")},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			containerCopy := tt.container.DeepCopy()

			patched := patchContainerResources(tt.recommendation, containerCopy)

			assert.Equal(t, tt.expectedPatched, patched, "patchContainerResources should return expected patch status")
			assert.Equal(t, tt.expectedLimits, containerCopy.Resources.Limits, "Container limits should match expected values")
			assert.Equal(t, tt.expectedRequests, containerCopy.Resources.Requests, "Container requests should match expected values")
		})
	}
}

func TestPatchPod(t *testing.T) {
	tests := []struct {
		name             string
		recommendation   datadoghqcommon.DatadogPodAutoscalerContainerResources
		pod              *corev1.Pod
		expectedPatched  bool
		expectedLimits   corev1.ResourceList
		expectedRequests corev1.ResourceList
	}{
		{
			name: "patch regular container with matching name",
			recommendation: datadoghqcommon.DatadogPodAutoscalerContainerResources{
				Name:     "app-container",
				Limits:   corev1.ResourceList{"cpu": resource.MustParse("500m")},
				Requests: corev1.ResourceList{"memory": resource.MustParse("256Mi")},
			},
			pod: &corev1.Pod{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Name: "app-container",
							Resources: corev1.ResourceRequirements{
								Limits:   corev1.ResourceList{"cpu": resource.MustParse("200m")},
								Requests: corev1.ResourceList{"memory": resource.MustParse("128Mi")},
							},
						},
						{
							Name: "sidecar-container",
							Resources: corev1.ResourceRequirements{
								Limits:   corev1.ResourceList{"cpu": resource.MustParse("100m")},
								Requests: corev1.ResourceList{"memory": resource.MustParse("64Mi")},
							},
						},
					},
				},
			},
			expectedPatched:  true,
			expectedLimits:   corev1.ResourceList{"cpu": resource.MustParse("500m")},
			expectedRequests: corev1.ResourceList{"memory": resource.MustParse("256Mi")},
		},
		{
			name: "patch init sidecar container with restartPolicy Always",
			recommendation: datadoghqcommon.DatadogPodAutoscalerContainerResources{
				Name:     "init-sidecar",
				Limits:   corev1.ResourceList{"cpu": resource.MustParse("300m")},
				Requests: corev1.ResourceList{"memory": resource.MustParse("128Mi")},
			},
			pod: &corev1.Pod{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Name: "app-container",
							Resources: corev1.ResourceRequirements{
								Limits:   corev1.ResourceList{"cpu": resource.MustParse("200m")},
								Requests: corev1.ResourceList{"memory": resource.MustParse("64Mi")},
							},
						},
					},
					InitContainers: []corev1.Container{
						{
							Name:          "init-sidecar",
							RestartPolicy: pointer.Ptr(corev1.ContainerRestartPolicyAlways),
							Resources: corev1.ResourceRequirements{
								Limits:   corev1.ResourceList{"cpu": resource.MustParse("100m")},
								Requests: corev1.ResourceList{"memory": resource.MustParse("64Mi")},
							},
						},
					},
				},
			},
			expectedPatched:  true,
			expectedLimits:   corev1.ResourceList{"cpu": resource.MustParse("300m")},
			expectedRequests: corev1.ResourceList{"memory": resource.MustParse("128Mi")},
		},
		{
			name: "patch non-sidecar init container",
			recommendation: datadoghqcommon.DatadogPodAutoscalerContainerResources{
				Name:     "init-container",
				Limits:   corev1.ResourceList{"cpu": resource.MustParse("300m")},
				Requests: corev1.ResourceList{"memory": resource.MustParse("128Mi")},
			},
			pod: &corev1.Pod{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Name: "app-container",
							Resources: corev1.ResourceRequirements{
								Limits:   corev1.ResourceList{"cpu": resource.MustParse("200m")},
								Requests: corev1.ResourceList{"memory": resource.MustParse("64Mi")},
							},
						},
					},
					InitContainers: []corev1.Container{
						{
							Name: "init-container",
							Resources: corev1.ResourceRequirements{
								Limits:   corev1.ResourceList{"cpu": resource.MustParse("100m")},
								Requests: corev1.ResourceList{"memory": resource.MustParse("64Mi")},
							},
						},
					},
				},
			},
			expectedPatched:  true,
			expectedLimits:   corev1.ResourceList{"cpu": resource.MustParse("300m")},
			expectedRequests: corev1.ResourceList{"memory": resource.MustParse("128Mi")},
		},
		{
			name: "no matching container name returns false",
			recommendation: datadoghqcommon.DatadogPodAutoscalerContainerResources{
				Name:     "non-existent-container",
				Limits:   corev1.ResourceList{"cpu": resource.MustParse("500m")},
				Requests: corev1.ResourceList{"memory": resource.MustParse("256Mi")},
			},
			pod: &corev1.Pod{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Name: "app-container",
							Resources: corev1.ResourceRequirements{
								Limits:   corev1.ResourceList{"cpu": resource.MustParse("200m")},
								Requests: corev1.ResourceList{"memory": resource.MustParse("128Mi")},
							},
						},
					},
				},
			},
			expectedPatched: false,
		},
		{
			name: "CPURequestsRemoveLimitsMemoryRequestsAndLimits removes CPU limit from pod container",
			recommendation: datadoghqcommon.DatadogPodAutoscalerContainerResources{
				Name:     "app-container",
				Requests: corev1.ResourceList{"cpu": resource.MustParse("300m"), "memory": resource.MustParse("256Mi")},
				Limits:   corev1.ResourceList{"cpu": removeLimitSentinel, "memory": resource.MustParse("512Mi")},
			},
			pod: &corev1.Pod{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Name: "app-container",
							Resources: corev1.ResourceRequirements{
								Limits:   corev1.ResourceList{"cpu": resource.MustParse("500m"), "memory": resource.MustParse("256Mi")},
								Requests: corev1.ResourceList{"cpu": resource.MustParse("100m"), "memory": resource.MustParse("128Mi")},
							},
						},
					},
				},
			},
			expectedPatched:  true,
			expectedLimits:   corev1.ResourceList{"memory": resource.MustParse("512Mi")},
			expectedRequests: corev1.ResourceList{"cpu": resource.MustParse("300m"), "memory": resource.MustParse("256Mi")},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			podCopy := tt.pod.DeepCopy()

			patched := patchPod(tt.recommendation, podCopy)

			assert.Equal(t, tt.expectedPatched, patched, "patchPod should return expected patch status")

			if tt.expectedPatched {
				var foundContainer *corev1.Container
				for i := range podCopy.Spec.Containers {
					if podCopy.Spec.Containers[i].Name == tt.recommendation.Name {
						foundContainer = &podCopy.Spec.Containers[i]
						break
					}
				}

				if foundContainer == nil {
					for i := range podCopy.Spec.InitContainers {
						cont := &podCopy.Spec.InitContainers[i]
						if cont.Name == tt.recommendation.Name {
							foundContainer = cont
							break
						}
					}
				}

				require.NotNil(t, foundContainer, "Should have found the patched container")
				assert.Equal(t, tt.expectedLimits, foundContainer.Resources.Limits, "Container limits should match expected values")
				assert.Equal(t, tt.expectedRequests, foundContainer.Resources.Requests, "Container requests should match expected values")
			}
		})
	}
}

// newFakePodPatcherClient creates a fake dynamic client with a Pod pre-populated.
func newFakePodPatcherClient(namespace, name string) *dynamicfake.FakeDynamicClient {
	podGVR := schema.GroupVersionResource{Group: "", Version: "v1", Resource: "pods"}
	scheme := runtime.NewScheme()
	fakeCl := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(scheme,
		map[schema.GroupVersionResource]string{podGVR: "PodList"},
	)
	pod := &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "v1",
			"kind":       "Pod",
			"metadata": map[string]interface{}{
				"name":      name,
				"namespace": namespace,
			},
		},
	}
	_ = fakeCl.Tracker().Add(pod)
	return fakeCl
}

func TestObservedPodCallback(t *testing.T) {
	const (
		namespace    = "ns1"
		podName      = "pod1"
		autoscalerID = "ns1/autoscaler1"
		recoID       = "version1"
	)

	pod := &workloadmeta.KubernetesPod{
		EntityID: workloadmeta.EntityID{ID: "uid-123"},
		EntityMeta: workloadmeta.EntityMeta{
			Name:      podName,
			Namespace: namespace,
			Annotations: map[string]string{
				model.AutoscalerIDAnnotation:     autoscalerID,
				model.RecommendationIDAnnotation: recoID,
			},
		},
	}

	t.Run("patches pod and records event when leader", func(t *testing.T) {
		fakeCl := newFakePodPatcherClient(namespace, podName)
		isLeader := func() bool { return true }
		patcher := workloadpatcher.NewPatcher(fakeCl, isLeader)
		fakeRecorder := record.NewFakeRecorder(10)

		pa := podPatcher{
			store:         patcherTestStoreWithData(),
			patcher:       patcher,
			eventRecorder: fakeRecorder,
		}

		pa.observedPodCallback(context.Background(), pod)

		// Verify the patch was applied via the fake client actions
		actions := fakeCl.Actions()
		require.Len(t, actions, 1, "expected one patch action")
		assert.Equal(t, "patch", actions[0].GetVerb())
		assert.Equal(t, podName, actions[0].(interface{ GetName() string }).GetName())

		// Verify the event was recorded
		select {
		case event := <-fakeRecorder.Events:
			assert.Contains(t, event, model.RecommendationAppliedEventReason)
		default:
			t.Error("expected an event to be recorded")
		}
	})

	t.Run("skips patch and event when not leader", func(t *testing.T) {
		fakeCl := newFakePodPatcherClient(namespace, podName)
		isLeader := func() bool { return false }
		patcher := workloadpatcher.NewPatcher(fakeCl, isLeader)
		fakeRecorder := record.NewFakeRecorder(10)

		pa := podPatcher{
			store:         patcherTestStoreWithData(),
			patcher:       patcher,
			eventRecorder: fakeRecorder,
		}

		pa.observedPodCallback(context.Background(), pod)

		assert.Empty(t, fakeCl.Actions(), "expected no API calls when not leader")
		assert.Empty(t, fakeRecorder.Events, "expected no events when not leader")
	})
}

func TestPatchContainerResourcesGOMEMLIMIT(t *testing.T) {
	reco := func(goMemLimit string) datadoghqcommon.DatadogPodAutoscalerContainerResources {
		return datadoghqcommon.DatadogPodAutoscalerContainerResources{
			Name:    "app",
			Runtime: &datadoghqcommon.DatadogPodAutoscalerContainerRuntimeValues{Gomemlimit: goMemLimit},
		}
	}

	// GOMEMLIMIT absent: appended, other vars preserved, no ValueFrom on new entry.
	t.Run("GOMEMLIMIT absent", func(t *testing.T) {
		cont := &corev1.Container{
			Name: "app",
			Env:  []corev1.EnvVar{{Name: "MY_VAR", Value: "hello"}},
		}
		patched := patchContainerResources(reco("256MiB"), cont)
		assert.True(t, patched)
		require.Len(t, cont.Env, 2)
		assert.Equal(t, "MY_VAR", cont.Env[0].Name)
		assert.Equal(t, "GOMEMLIMIT", cont.Env[1].Name)
		assert.Equal(t, "256MiB", cont.Env[1].Value)
		assert.Nil(t, cont.Env[1].ValueFrom)
	})

	// GOMEMLIMIT present: value updated, ValueFrom cleared (Kubernetes rejects both set),
	// other vars preserved. No patch when value already matches.
	t.Run("GOMEMLIMIT present", func(t *testing.T) {
		cont := &corev1.Container{
			Name: "app",
			Env: []corev1.EnvVar{
				{Name: "MY_VAR", Value: "hello"},
				{
					Name:      "GOMEMLIMIT",
					Value:     "128MiB",
					ValueFrom: &corev1.EnvVarSource{ConfigMapKeyRef: &corev1.ConfigMapKeySelector{Key: "limit"}},
				},
			},
		}
		patched := patchContainerResources(reco("256MiB"), cont)
		assert.True(t, patched)
		require.Len(t, cont.Env, 2)
		assert.Equal(t, "MY_VAR", cont.Env[0].Name)
		assert.Equal(t, "256MiB", cont.Env[1].Value)
		assert.Nil(t, cont.Env[1].ValueFrom, "ValueFrom must be cleared to avoid Kubernetes rejection")

		// Already up to date: no second patch.
		patched = patchContainerResources(reco("256MiB"), cont)
		assert.False(t, patched)
	})
}

func TestApplyRecommendations_NonSidecarInitContainers(t *testing.T) {
	appReco := datadoghqcommon.DatadogPodAutoscalerContainerResources{
		Name:     "app",
		Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("500m")},
		Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("512Mi")},
	}
	initReco := datadoghqcommon.DatadogPodAutoscalerContainerResources{
		Name:     "setup-init",
		Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("200m")},
		Runtime:  &datadoghqcommon.DatadogPodAutoscalerContainerRuntimeValues{Gomemlimit: "128MiB"},
	}

	allResources := []datadoghqcommon.DatadogPodAutoscalerContainerResources{appReco, initReco}
	fullHash, err := autoscaling.ObjectHash(allResources)
	require.NoError(t, err)
	expectedRuntimeID, hasRuntime := computeRuntimeRecommendationID(allResources)
	require.True(t, hasRuntime)

	st := autoscalingstore.NewStore[model.PodAutoscalerInternal]()
	pai := (&model.FakePodAutoscalerInternal{
		Namespace: "ns1",
		Name:      "autoscaler-init",
		Spec: &datadoghq.DatadogPodAutoscalerSpec{
			TargetRef: autoscalingv2.CrossVersionObjectReference{
				Name:       "init-deploy",
				Kind:       "Deployment",
				APIVersion: "apps/v1",
			},
		},
		ScalingValues: model.ScalingValues{
			Vertical: &model.VerticalScalingValues{
				Source:             datadoghqcommon.DatadogPodAutoscalerAutoscalingValueSource,
				ResourcesHash:      fullHash,
				ContainerResources: allResources,
			},
		},
	}).Build()
	item, _ := st.Get(pai.ID())
	item.Upsert(pai, "test")

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "ns1",
			Name:      "pod1",
			OwnerReferences: []metav1.OwnerReference{{
				Kind:       "ReplicaSet",
				Name:       "init-deploy-968f49d86",
				APIVersion: "apps/v1",
			}},
		},
		Spec: corev1.PodSpec{
			InitContainers: []corev1.Container{{
				Name: "setup-init",
			}},
			Containers: []corev1.Container{{
				Name: "app",
			}},
		},
	}

	patcherAdapter := NewPodPatcher(st, nil, nil)
	patched, err := patcherAdapter.ApplyRecommendations(pod)
	require.NoError(t, err)
	assert.True(t, patched)

	// Both regular and non-sidecar init containers are patched on new pods.
	assert.Equal(t, resource.MustParse("500m"), pod.Spec.Containers[0].Resources.Requests[corev1.ResourceCPU])
	assert.Equal(t, resource.MustParse("200m"), pod.Spec.InitContainers[0].Resources.Requests[corev1.ResourceCPU])
	require.Len(t, pod.Spec.InitContainers[0].Env, 1)
	assert.Equal(t, "GOMEMLIMIT", pod.Spec.InitContainers[0].Env[0].Name)
	assert.Equal(t, "128MiB", pod.Spec.InitContainers[0].Env[0].Value)

	// The IDs cover the whole recommendation, whatever the admitted pod runs.
	assert.Equal(t, fullHash, pod.Annotations[model.RecommendationIDAnnotation])
	assert.Equal(t, expectedRuntimeID, pod.Annotations[model.RuntimeRecommendationIDAnnotation])

	// A pod of another revision, where the container is a sidecar or is gone, gets the same IDs.
	alwaysRestart := corev1.ContainerRestartPolicyAlways
	for name, initContainers := range map[string][]corev1.Container{
		"sidecar": {{Name: "setup-init", RestartPolicy: &alwaysRestart}},
		"removed": nil,
	} {
		t.Run(name, func(t *testing.T) {
			other := pod.DeepCopy()
			other.Annotations = nil
			other.Spec.InitContainers = initContainers
			_, err := patcherAdapter.ApplyRecommendations(other)
			require.NoError(t, err)
			assert.Equal(t, fullHash, other.Annotations[model.RecommendationIDAnnotation])
			assert.Equal(t, expectedRuntimeID, other.Annotations[model.RuntimeRecommendationIDAnnotation])
		})
	}
}
