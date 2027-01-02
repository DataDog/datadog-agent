// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build kubeapiserver

package redact

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
)

func TestCustomSensitiveWordsAndAnnotationsLabelsRedactAllObjects(t *testing.T) {
	scrubber := NewDefaultDataScrubber()
	scrubber.AddCustomSensitiveWords([]string{"customer-managed-sensitive-value"})

	sensitiveAnnotationsAndLabelsMutex.Lock()
	original := append([]string(nil), sensitiveAnnotationsAndLabels...)
	sensitiveAnnotationsAndLabelsMutex.Unlock()
	t.Cleanup(func() {
		sensitiveAnnotationsAndLabelsMutex.Lock()
		defer sensitiveAnnotationsAndLabelsMutex.Unlock()
		sensitiveAnnotationsAndLabels = original
	})
	UpdateSensitiveAnnotationsAndLabels([]string{"example.com/internal-note", "example.com/internal-tag"})

	podTemplateMetadata := [][]string{{"spec", "template", "metadata"}}
	cronJobMetadata := [][]string{
		{"spec", "jobTemplate", "metadata"},
		{"spec", "jobTemplate", "spec", "template", "metadata"},
	}
	for _, tc := range []struct {
		apiVersion    string
		kind          string
		typedScrub    objectScrubber
		metadataPaths [][]string
	}{
		{"v1", "Pod", typedObjectScrubber(&corev1.Pod{}, ScrubPod), nil},
		{"v1", "PodTemplate", typedObjectScrubber(&corev1.PodTemplate{}, ScrubPodTemplate), [][]string{{"template", "metadata"}}},
		{"v1", "ReplicationController", typedObjectScrubber(&corev1.ReplicationController{}, ScrubReplicationController), podTemplateMetadata},
		{"v1", "ConfigMap", typedObjectScrubber(&corev1.ConfigMap{}, ScrubConfigMap), nil},
		{"v1", "Endpoints", typedObjectScrubber(&corev1.Endpoints{}, ScrubEndpoints), nil},
		{"v1", "Event", typedObjectScrubber(&corev1.Event{}, ScrubEvent), nil},
		{"v1", "LimitRange", typedObjectScrubber(&corev1.LimitRange{}, ScrubLimitRange), nil},
		{"v1", "Namespace", typedObjectScrubber(&corev1.Namespace{}, ScrubNamespace), nil},
		{"v1", "Node", typedObjectScrubber(&corev1.Node{}, ScrubNode), nil},
		{"v1", "PersistentVolume", typedObjectScrubber(&corev1.PersistentVolume{}, ScrubPersistentVolume), nil},
		{"v1", "PersistentVolumeClaim", typedObjectScrubber(&corev1.PersistentVolumeClaim{}, ScrubPersistentVolumeClaim), nil},
		{"v1", "ResourceQuota", typedObjectScrubber(&corev1.ResourceQuota{}, ScrubResourceQuota), nil},
		{"v1", "Service", typedObjectScrubber(&corev1.Service{}, ScrubService), nil},
		{"v1", "ServiceAccount", typedObjectScrubber(&corev1.ServiceAccount{}, ScrubServiceAccount), nil},
		{"apps/v1", "Deployment", typedObjectScrubber(&appsv1.Deployment{}, ScrubDeployment), podTemplateMetadata},
		{"apps/v1", "DaemonSet", typedObjectScrubber(&appsv1.DaemonSet{}, ScrubDaemonSet), podTemplateMetadata},
		{"apps/v1", "StatefulSet", typedObjectScrubber(&appsv1.StatefulSet{}, ScrubStatefulSet), podTemplateMetadata},
		{"apps/v1", "ReplicaSet", typedObjectScrubber(&appsv1.ReplicaSet{}, ScrubReplicaSet), podTemplateMetadata},
		{"apps/v1", "ControllerRevision", typedObjectScrubber(&appsv1.ControllerRevision{}, ScrubControllerRevision), nil},
		{"batch/v1", "Job", typedObjectScrubber(&batchv1.Job{}, ScrubJob), podTemplateMetadata},
		{"batch/v1", "CronJob", typedObjectScrubber(&batchv1.CronJob{}, ScrubCronJob), cronJobMetadata},
		{"admissionregistration.k8s.io/v1", "MutatingWebhookConfiguration", typedObjectScrubber(&admissionv1.MutatingWebhookConfiguration{}, ScrubMutatingWebhookConfiguration), nil},
		{"admissionregistration.k8s.io/v1", "ValidatingAdmissionPolicy", typedObjectScrubber(&admissionv1.ValidatingAdmissionPolicy{}, ScrubValidatingAdmissionPolicy), nil},
		{"admissionregistration.k8s.io/v1", "ValidatingAdmissionPolicyBinding", typedObjectScrubber(&admissionv1.ValidatingAdmissionPolicyBinding{}, ScrubValidatingAdmissionPolicyBinding), nil},
		{"admissionregistration.k8s.io/v1", "ValidatingWebhookConfiguration", typedObjectScrubber(&admissionv1.ValidatingWebhookConfiguration{}, ScrubValidatingWebhookConfiguration), nil},
		{"autoscaling/v2", "HorizontalPodAutoscaler", typedObjectScrubber(&autoscalingv2.HorizontalPodAutoscaler{}, ScrubHorizontalPodAutoscaler), nil},
		{"discovery.k8s.io/v1", "EndpointSlice", typedObjectScrubber(&discoveryv1.EndpointSlice{}, ScrubEndpointSlice), nil},
		{"networking.k8s.io/v1", "Ingress", typedObjectScrubber(&networkingv1.Ingress{}, ScrubIngress), nil},
		{"networking.k8s.io/v1", "IngressClass", typedObjectScrubber(&networkingv1.IngressClass{}, ScrubIngressClass), nil},
		{"networking.k8s.io/v1", "IPAddress", typedObjectScrubber(&networkingv1.IPAddress{}, ScrubIPAddress), nil},
		{"networking.k8s.io/v1", "NetworkPolicy", typedObjectScrubber(&networkingv1.NetworkPolicy{}, ScrubNetworkPolicy), nil},
		{"networking.k8s.io/v1", "ServiceCIDR", typedObjectScrubber(&networkingv1.ServiceCIDR{}, ScrubServiceCIDR), nil},
		{"rbac.authorization.k8s.io/v1", "ClusterRole", typedObjectScrubber(&rbacv1.ClusterRole{}, ScrubClusterRole), nil},
		{"rbac.authorization.k8s.io/v1", "ClusterRoleBinding", typedObjectScrubber(&rbacv1.ClusterRoleBinding{}, ScrubClusterRoleBinding), nil},
		{"rbac.authorization.k8s.io/v1", "Role", typedObjectScrubber(&rbacv1.Role{}, ScrubRole), nil},
		{"rbac.authorization.k8s.io/v1", "RoleBinding", typedObjectScrubber(&rbacv1.RoleBinding{}, ScrubRoleBinding), nil},
		{"example.com/v1", "Widget", nil, nil},
		{"apiextensions.k8s.io/v1", "CustomResourceDefinition", nil, nil},
		{"v1", "Secret", nil, nil},
		{"extensions/v1beta1", "Deployment", nil, podTemplateMetadata},
		{"extensions/v1beta1", "DaemonSet", nil, podTemplateMetadata},
		{"extensions/v1beta1", "ReplicaSet", nil, podTemplateMetadata},
		{"batch/v1beta1", "CronJob", nil, cronJobMetadata},
	} {
		t.Run(tc.apiVersion+"/"+tc.kind, func(t *testing.T) {
			if tc.typedScrub != nil {
				t.Run("typed", func(t *testing.T) {
					assertCustomMetadataRedacted(t, scrubber, tc.apiVersion, tc.kind, tc.typedScrub, tc.metadataPaths...)
				})
			}
			t.Run("unstructured", func(t *testing.T) {
				assertCustomMetadataRedacted(t, scrubber, tc.apiVersion, tc.kind,
					func(_ *testing.T, r *unstructured.Unstructured, scrubber *DataScrubber) {
						ScrubUnstructured(r, scrubber)
					}, tc.metadataPaths...)
			})
		})
	}

	t.Run("ControllerRevision/embedded-pod-template", func(t *testing.T) {
		assertCustomMetadataRedacted(t, scrubber, "apps/v1", "ControllerRevision",
			typedObjectScrubber(&appsv1.ControllerRevision{}, ScrubControllerRevision),
			[]string{"data", "spec", "template", "metadata"})
	})

	t.Run("UserInfo/extra", func(t *testing.T) {
		user := &authenticationv1.UserInfo{Extra: map[string]authenticationv1.ExtraValue{
			"customer-managed-sensitive-value": {"word-canary"},
			"team":                             {"platform"},
		}}
		ScrubUserInfo(user, scrubber)
		assert.Equal(t, map[string]authenticationv1.ExtraValue{
			"customer-managed-sensitive-value": {"********"},
			"team":                             {"platform"},
		}, user.Extra)
	})
}

type objectScrubber func(*testing.T, *unstructured.Unstructured, *DataScrubber)

// Use the same manifest fixture to exercise each typed scrubber and its unstructured counterpart.
func typedObjectScrubber[T runtime.Object](object T, scrub func(T, *DataScrubber)) objectScrubber {
	return func(t *testing.T, r *unstructured.Unstructured, scrubber *DataScrubber) {
		t.Helper()
		require.NoError(t, runtime.DefaultUnstructuredConverter.FromUnstructured(r.Object, object))
		scrub(object, scrubber)
		var err error
		r.Object, err = runtime.DefaultUnstructuredConverter.ToUnstructured(object)
		require.NoError(t, err)
	}
}

func assertCustomMetadataRedacted(t *testing.T, scrubber *DataScrubber, apiVersion, kind string, scrub objectScrubber, metadataPaths ...[]string) {
	t.Helper()
	metadata := map[string]interface{}{
		"name": "resource",
		"annotations": map[string]interface{}{
			"example.com/internal-note": "annotation-canary",
			"settings":                  `{"customer-managed-sensitive-value":"word-canary","team":"platform"}`,
			"team":                      "platform",
		},
		"labels": map[string]interface{}{
			"example.com/internal-tag": "label-canary",
			"app":                      "web",
		},
	}
	r := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": apiVersion,
		"kind":       kind,
	}}
	metadataPaths = append([][]string{{"metadata"}}, metadataPaths...)
	for _, path := range metadataPaths {
		require.NoError(t, unstructured.SetNestedMap(r.Object, metadata, path...))
	}

	scrub(t, r, scrubber)

	for _, path := range metadataPaths {
		actual, found, err := unstructured.NestedMap(r.Object, path...)
		require.NoError(t, err)
		require.True(t, found, "missing metadata at %s", strings.Join(path, "."))
		assert.Equal(t, "resource", actual["name"], strings.Join(path, "."))
		assert.Equal(t, map[string]interface{}{
			"example.com/internal-note": "-",
			"settings":                  `{"customer-managed-sensitive-value":"********","team":"platform"}`,
			"team":                      "platform",
		}, actual["annotations"], strings.Join(path, "."))
		assert.Equal(t, map[string]interface{}{
			"example.com/internal-tag": "-",
			"app":                      "web",
		}, actual["labels"], strings.Join(path, "."))
	}
}
