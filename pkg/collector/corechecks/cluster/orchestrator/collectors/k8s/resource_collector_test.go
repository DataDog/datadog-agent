// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver && test

package k8s

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"
	"go.uber.org/atomic"
	"go.uber.org/fx"
	appsv1 "k8s.io/api/apps/v1"
	autoscalingv1 "k8s.io/api/autoscaling/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	batchv1 "k8s.io/api/batch/v1"
	batchv1beta1 "k8s.io/api/batch/v1beta1"
	corev1 "k8s.io/api/core/v1"
	netv1 "k8s.io/api/networking/v1"
	policyv1 "k8s.io/api/policy/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	storagev1 "k8s.io/api/storage/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	apiresource "k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/version"
	vpav1 "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/apis/autoscaling.k8s.io/v1"
	fakediscovery "k8s.io/client-go/discovery/fake"
	"k8s.io/client-go/dynamic/dynamicinformer"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	metafake "k8s.io/client-go/metadata/fake"
	"k8s.io/client-go/metadata/metadatainformer"
	"k8s.io/client-go/tools/cache"

	model "github.com/DataDog/agent-payload/v5/process"
	"github.com/DataDog/datadog-agent/comp/core"
	taggerfxmock "github.com/DataDog/datadog-agent/comp/core/tagger/fx-mock"
	taggertypes "github.com/DataDog/datadog-agent/comp/core/tagger/types"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	workloadmetafxmock "github.com/DataDog/datadog-agent/comp/core/workloadmeta/fx-mock"
	workloadmetamock "github.com/DataDog/datadog-agent/comp/core/workloadmeta/mock"
	"github.com/DataDog/datadog-agent/pkg/util/fxutil"

	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/collectors"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/collectors/sources"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/processors"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/registry"
	utilTypes "github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/util"
	mockconfig "github.com/DataDog/datadog-agent/pkg/config/mock"
	"github.com/DataDog/datadog-agent/pkg/orchestrator"
	orchestratorconfig "github.com/DataDog/datadog-agent/pkg/orchestrator/config"
	pkgorchestratormodel "github.com/DataDog/datadog-agent/pkg/orchestrator/model"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes/apiserver"
	"github.com/DataDog/datadog-agent/pkg/util/pointer"
)

const (
	lastAppliedConfigAnnotation = "kubectl.kubernetes.io/last-applied-configuration"
	secretValue                 = "c3VwZXItc2VjcmV0" // base64("super-secret")
)

// TestResourceCollectorMetadata checks that the registry gives every built-in collector the metadata of the
// collector that it replaces.
func TestResourceCollectorMetadata(t *testing.T) {
	builtin := func(nodeType pkgorchestratormodel.NodeType, kind, group, version, name string, change func(*collectors.CollectorMetadata)) collectors.CollectorMetadata {
		m := collectors.CollectorMetadata{
			IsDefaultVersion:                     true,
			IsStable:                             true,
			IsMetadataProducer:                   true,
			IsManifestProducer:                   true,
			SupportsManifestBuffering:            true,
			SupportsTerminatedResourceCollection: true,
			Name:                                 name,
			Kind:                                 kind,
			Group:                                group,
			Version:                              version,
			NodeType:                             nodeType,
		}
		if change != nil {
			change(&m)
		}
		return m
	}
	manifestOnly := func(m *collectors.CollectorMetadata) { m.IsMetadataProducer = false }
	manifestOnlyUnstable := func(m *collectors.CollectorMetadata) { m.IsMetadataProducer, m.IsStable = false, false }

	expected := []collectors.CollectorMetadata{
		builtin(orchestrator.K8sCluster, "Cluster", "", "", utilTypes.ClusterName, func(m *collectors.CollectorMetadata) {
			m.SupportsTerminatedResourceCollection = false
		}),
		builtin(orchestrator.K8sCRD, kubernetes.CustomResourceDefinitionKind, utilTypes.CrdGroup, utilTypes.CrdVersion, utilTypes.CrdName, func(m *collectors.CollectorMetadata) {
			m.IsMetadataProducer, m.SupportsManifestBuffering = false, false
		}),
		builtin(orchestrator.K8sClusterRoleBinding, kubernetes.ClusterRoleBindingKind, utilTypes.ClusterRoleBindingGroup, utilTypes.ClusterRoleBindingVersion, utilTypes.ClusterRoleBindingName, nil),
		builtin(orchestrator.K8sClusterRole, kubernetes.ClusterRoleKind, utilTypes.ClusterRoleGroup, utilTypes.ClusterRoleVersion, utilTypes.ClusterRoleName, nil),
		builtin(orchestrator.K8sConfigMap, kubernetes.ConfigMapKind, utilTypes.ConfigMapGroup, utilTypes.ConfigMapVersion, utilTypes.ConfigMapName, manifestOnlyUnstable),
		builtin(orchestrator.K8sCronJob, kubernetes.CronJobKind, utilTypes.CronJobGroup, utilTypes.CronJobVersionV1, utilTypes.CronJobName, nil),
		builtin(orchestrator.K8sCronJob, kubernetes.CronJobKind, utilTypes.CronJobGroup, utilTypes.CronJobVersionV1Beta1, utilTypes.CronJobName, func(m *collectors.CollectorMetadata) {
			m.IsDefaultVersion = false
		}),
		builtin(orchestrator.K8sDaemonSet, kubernetes.DaemonSetKind, utilTypes.DaemonSetGroup, utilTypes.DaemonSetVersion, utilTypes.DaemonSetName, nil),
		builtin(orchestrator.K8sDeployment, kubernetes.DeploymentKind, utilTypes.DeploymentGroup, utilTypes.DeploymentVersion, utilTypes.DeploymentName, nil),
		// The Helm release setting is off by default, and Helm releases have their own message size budget.
		builtin(orchestrator.K8sConfigMap, kubernetes.ConfigMapKind, utilTypes.ConfigMapGroup, utilTypes.ConfigMapVersion, utilTypes.HelmReleaseConfigMapName, func(m *collectors.CollectorMetadata) {
			manifestOnlyUnstable(m)
			helmMaxMessageBytes := 4500000
			m.SupportsManifestBuffering, m.MaxMessageBytes = false, &helmMaxMessageBytes
		}),
		builtin(orchestrator.K8sHorizontalPodAutoscaler, kubernetes.HorizontalPodAutoscalerKind, utilTypes.HpaGroup, utilTypes.HpaVersion, utilTypes.HpaName, nil),
		builtin(orchestrator.K8sIngress, kubernetes.IngressKind, utilTypes.IngressGroup, utilTypes.IngressVersion, utilTypes.IngressName, nil),
		builtin(orchestrator.K8sJob, kubernetes.JobKind, utilTypes.JobGroup, utilTypes.JobVersion, utilTypes.JobName, nil),
		builtin(orchestrator.K8sLimitRange, kubernetes.LimitRangeKind, utilTypes.LimitRangeGroup, utilTypes.LimitRangeVersion, utilTypes.LimitRangeName, nil),
		builtin(orchestrator.K8sNamespace, kubernetes.NamespaceKind, utilTypes.NamespaceGroup, utilTypes.NamespaceVersion, utilTypes.NamespaceName, nil),
		builtin(orchestrator.K8sNetworkPolicy, kubernetes.NetworkPolicyKind, utilTypes.NetworkPolicyGroup, utilTypes.NetworkPolicyVersion, utilTypes.NetworkPolicyName, nil),
		builtin(orchestrator.K8sNode, kubernetes.NodeKind, utilTypes.NodeGroup, utilTypes.NodeVersion, utilTypes.NodeName, nil),
		builtin(orchestrator.K8sPersistentVolumeClaim, kubernetes.PersistentVolumeClaimKind, utilTypes.PersistentVolumeClaimGroup, utilTypes.PersistentVolumeClaimVersion, utilTypes.PersistentVolumeClaimName, nil),
		builtin(orchestrator.K8sPersistentVolume, kubernetes.PersistentVolumeKind, utilTypes.PersistentVolumeGroup, utilTypes.PersistentVolumeVersion, utilTypes.PersistentVolumeName, nil),
		builtin(orchestrator.K8sPodDisruptionBudget, kubernetes.PodDisruptionBudgetKind, utilTypes.PodDisruptionBudgetGroup, utilTypes.PodDisruptionBudgetVersion, utilTypes.PodDisruptionBudgetName, nil),
		builtin(orchestrator.K8sReplicaSet, kubernetes.ReplicaSetKind, utilTypes.ReplicaSetGroup, utilTypes.ReplicaSetVersion, utilTypes.ReplicaSetName, nil),
		builtin(orchestrator.K8sRoleBinding, kubernetes.RoleBindingKind, utilTypes.RoleBindingGroup, utilTypes.RoleBindingVersion, utilTypes.RoleBindingName, nil),
		builtin(orchestrator.K8sRole, kubernetes.RoleKind, utilTypes.RoleGroup, utilTypes.RoleVersion, utilTypes.RoleName, nil),
		builtin(orchestrator.K8sSecret, kubernetes.SecretKind, utilTypes.SecretGroup, utilTypes.SecretVersion, utilTypes.SecretName, manifestOnlyUnstable),
		builtin(orchestrator.K8sServiceAccount, kubernetes.ServiceAccountKind, utilTypes.ServiceAccountGroup, utilTypes.ServiceAccountVersion, utilTypes.ServiceAccountName, nil),
		builtin(orchestrator.K8sService, kubernetes.ServiceKind, utilTypes.ServiceGroup, utilTypes.ServiceVersion, utilTypes.ServiceName, nil),
		builtin(orchestrator.K8sStatefulSet, kubernetes.StatefulSetKind, utilTypes.StatefulSetGroup, utilTypes.StatefulSetVersion, utilTypes.StatefulSetName, nil),
		builtin(orchestrator.K8sStorageClass, kubernetes.StorageClassKind, utilTypes.StorageClassGroup, utilTypes.StorageClassVersion, utilTypes.StorageClassName, nil),
		builtin(orchestrator.K8sPod, kubernetes.PodKind, utilTypes.PodGroup, utilTypes.PodVersion, utilTypes.PodName, func(m *collectors.CollectorMetadata) {
			m.SupportsTerminatedResourceCollection = false
		}),
		builtin(orchestrator.K8sPod, kubernetes.PodKind, utilTypes.PodGroup, utilTypes.PodVersion, utilTypes.TerminatedPodName, nil),
		builtin(orchestrator.K8sVerticalPodAutoscaler, kubernetes.VerticalPodAutoscalerKind, utilTypes.VpaGroup, utilTypes.VpaVersion, utilTypes.VpaName, nil),
		builtin(orchestrator.K8sEndpointSlice, "EndpointSlice", "discovery.k8s.io", "v1", "endpointslices", func(m *collectors.CollectorMetadata) {
			manifestOnly(m)
			m.IsGenericCollector = true
		}),
		builtin(orchestrator.K8sValidatingWebhookConfiguration, "ValidatingWebhookConfiguration", utilTypes.ValidatingWebhookConfigurationGroup, utilTypes.ValidatingWebhookConfigurationVersion, utilTypes.ValidatingWebhookConfigurationName, func(m *collectors.CollectorMetadata) {
			manifestOnlyUnstable(m)
			m.IsGenericCollector = true
		}),
		builtin(orchestrator.K8sMutatingWebhookConfiguration, "MutatingWebhookConfiguration", utilTypes.MutatingWebhookConfigurationGroup, utilTypes.MutatingWebhookConfigurationVersion, utilTypes.MutatingWebhookConfigurationName, func(m *collectors.CollectorMetadata) {
			manifestOnlyUnstable(m)
			m.IsGenericCollector = true
		}),
		builtin(orchestrator.K8sResourceQuota, "ResourceQuota", utilTypes.ResourceQuotaGroup, utilTypes.ResourceQuotaVersion, utilTypes.ResourceQuotaName, func(m *collectors.CollectorMetadata) {
			manifestOnlyUnstable(m)
			m.IsGenericCollector = true
		}),
	}

	var actual []collectors.CollectorMetadata
	for _, resource := range registry.Resources() {
		if resource.IsCustomResource() {
			continue
		}
		for _, version := range resource.Versions {
			actual = append(actual, *NewResourceCollector(resource, version, registry.Dependencies{}).Metadata())
		}
	}

	if diff := cmp.Diff(expected, actual); diff != "" {
		t.Errorf("collector metadata mismatch (-want +got):\n%s", diff)
	}
}

// fakeCustomProcessor returns fixed counts and error.
type fakeCustomProcessor struct {
	listed, processed int
	err               error
}

func (p fakeCustomProcessor) Process(processors.ProcessorContext, interface{}) (processors.ProcessResult, int, int, error) {
	return processors.ProcessResult{}, p.listed, p.processed, p.err
}

// TestResourceCollectorCustomProcessor checks how the collector reports the counts and the failures of a custom
// processor.
func TestResourceCollectorCustomProcessor(t *testing.T) {
	type outcome struct {
		Result *collectors.CollectorRunResult
		Err    string
	}
	for _, tc := range []struct {
		name      string
		processor fakeCustomProcessor
		expected  outcome
	}{
		{
			name:      "success",
			processor: fakeCustomProcessor{listed: 1, processed: 1},
			expected:  outcome{Result: &collectors.CollectorRunResult{ResourcesListed: 1, ResourcesProcessed: 1}},
		},
		{
			name:      "error",
			processor: fakeCustomProcessor{listed: 1, err: errors.New("server version unavailable")},
			expected:  outcome{Err: "unable to process resources: server version unavailable"},
		},
		{
			name:      "panic",
			processor: fakeCustomProcessor{listed: 1, processed: -1},
			expected:  outcome{Err: collectors.ErrProcessingPanic.Error()},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resource := registry.Resource{
				Resource: "aggregates",
				NewProcessor: func(registry.Dependencies, string) processors.ListProcessor {
					return tc.processor
				},
			}
			rcfg := &collectors.CollectorRunConfig{Config: orchestratorconfig.NewDefaultOrchestratorConfig(nil), MsgGroupRef: atomic.NewInt32(0)}

			result, err := NewResourceCollector(resource, "", registry.Dependencies{}).Process(rcfg, []interface{}{})

			actual := outcome{Result: result}
			if err != nil {
				actual.Err = err.Error()
			}
			if diff := cmp.Diff(tc.expected, actual); diff != "" {
				t.Errorf("outcome mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

// TestCustomResourceCollector checks the metadata and the resource limit of a custom resource collector.
func TestCustomResourceCollector(t *testing.T) {
	for _, tc := range []struct {
		name            string
		maxCount        int
		bypassHardLimit bool
		expectedLimit   int
	}{
		{name: "configured limit", maxCount: 20, expectedLimit: 20},
		{name: "limit capped at the maximum", maxCount: 20000, expectedLimit: 10000},
		{name: "bypass ignores max count", maxCount: 20, bypassHardLimit: true, expectedLimit: math.MaxInt},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := mockconfig.New(t)
			cfg.SetInTest("orchestrator_explorer.custom_resources.max_count", tc.maxCount)
			cfg.SetInTest("orchestrator_explorer.custom_resources.bypass_hard_limit", tc.bypassHardLimit)

			entry, err := registry.CustomResource("datadogmetrics", "datadoghq.com/v1alpha1", "DatadogMetric")
			if err != nil {
				t.Fatal(err)
			}
			collector := NewResourceCollector(entry, entry.Versions[0], registry.Dependencies{})

			expected := collectors.CollectorMetadata{
				IsDefaultVersion:                     true,
				IsManifestProducer:                   true,
				SupportsTerminatedResourceCollection: true,
				Name:                                 "datadogmetrics",
				Kind:                                 "DatadogMetric",
				Group:                                "datadoghq.com",
				Version:                              "v1alpha1",
				NodeType:                             orchestrator.K8sCR,
			}
			if diff := cmp.Diff(expected, *collector.Metadata()); diff != "" {
				t.Errorf("collector metadata mismatch (-want +got):\n%s", diff)
			}
			if entry.MaxCount == nil || *entry.MaxCount != tc.expectedLimit {
				t.Errorf("unexpected resource limit %v, want %d", entry.MaxCount, tc.expectedLimit)
			}
		})
	}
}

// TestCustomResourceCollectorRunMaxCount checks that a run above max_count sends nothing, unless bypass_hard_limit
// is set.
func TestCustomResourceCollectorRunMaxCount(t *testing.T) {
	for _, tc := range []struct {
		name            string
		bypassHardLimit bool
		wantErr         bool
		wantListed      int
	}{
		{name: "above max count is skipped", wantErr: true},
		{name: "bypass collects every resource", bypassHardLimit: true, wantListed: 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := mockconfig.New(t)
			cfg.SetInTest("orchestrator_explorer.custom_resources.max_count", 2)
			cfg.SetInTest("orchestrator_explorer.custom_resources.bypass_hard_limit", tc.bypassHardLimit)

			var objects []runtime.Object
			for _, name := range []string{"cr-1", "cr-2", "cr-3"} {
				objects = append(objects, &unstructured.Unstructured{Object: map[string]interface{}{
					"apiVersion": "example.com/v1",
					"kind":       "MyCustomResource",
					"metadata":   map[string]interface{}{"name": name, "namespace": "default", "uid": "uid-" + name, "resourceVersion": "1"},
				}})
			}
			dynamicClient := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), objects...)
			dynamicInformerFactory := dynamicinformer.NewDynamicSharedInformerFactory(dynamicClient, 300*time.Second)
			rcfg := &collectors.CollectorRunConfig{
				K8sCollectorRunConfig: collectors.K8sCollectorRunConfig{
					APIClient:                   &apiserver.APIClient{DynamicCl: dynamicClient},
					OrchestratorInformerFactory: &collectors.OrchestratorInformerFactory{DynamicInformerFactory: dynamicInformerFactory},
				},
				ClusterID:   "test-cluster",
				Config:      orchestratorconfig.NewDefaultOrchestratorConfig(nil),
				MsgGroupRef: atomic.NewInt32(0),
			}

			collector, err := NewCRCollectorForTest("mycustomresources", "example.com/v1")
			require.NoError(t, err)
			collector.Init(rcfg)
			stopCh := make(chan struct{})
			defer close(stopCh)
			dynamicInformerFactory.Start(stopCh)
			require.True(t, cache.WaitForCacheSync(stopCh, collector.Source().(cache.SharedInformer).HasSynced))

			result, err := collector.Run(rcfg)
			if tc.wantErr {
				assert.Error(t, err)
				return
			}
			require.NoError(t, err)
			// TestResourceCollectors checks the payloads.
			expected := &collectors.CollectorRunResult{ResourcesListed: tc.wantListed, ResourcesProcessed: tc.wantListed}
			if diff := cmp.Diff(expected, result, cmpopts.IgnoreFields(collectors.CollectorRunResult{}, "Result")); diff != "" {
				t.Errorf("run result mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

// TestResourceCollectors runs the collector of each built-in resource of the registry on one object. The transformer
// tests check the content of the payloads.
func TestResourceCollectors(t *testing.T) {
	// Objects need distinct UIDs: the processors skip a UID and resource version that they have already sent.
	meta := func(name string) metav1.ObjectMeta {
		return metav1.ObjectMeta{Name: name, Namespace: "namespace", UID: types.UID(name + "-uid"), ResourceVersion: "1"}
	}
	clusterMeta := func(name string) metav1.ObjectMeta {
		return metav1.ObjectMeta{Name: name, UID: types.UID(name + "-uid"), ResourceVersion: "1"}
	}
	// sensitiveMeta adds the metadata that collectors must trim before storing objects.
	sensitiveMeta := func(name string, labels map[string]string) metav1.ObjectMeta {
		m := meta(name)
		m.Labels = labels
		m.Annotations = map[string]string{"annotation": "kept", lastAppliedConfigAnnotation: `{"data":{"password":"` + secretValue + `"}}`}
		m.ManagedFields = []metav1.ManagedFieldsEntry{{Manager: "kubectl", Operation: metav1.ManagedFieldsOperationApply}}
		return m
	}
	// trimmedMeta is the metadata of sensitiveMeta after trimming, with the last applied configuration redacted.
	trimmedMeta := func(name string, labels map[string]string) metav1.ObjectMeta {
		m := meta(name)
		m.Labels = labels
		m.Annotations = map[string]string{"annotation": "kept", lastAppliedConfigAnnotation: "-"}
		return m
	}
	partialMeta := func(kind string, m metav1.ObjectMeta) *metav1.PartialObjectMetadata {
		return &metav1.PartialObjectMetadata{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: kind}, ObjectMeta: m}
	}
	helmLabels := map[string]string{"owner": "helm"}
	helmMeta := meta("helm-in-configmaps")
	helmMeta.Labels = helmLabels
	helmData := map[string]string{"release": "H4sIAAAAAAAA/encoded-release"}
	trimmedSecretMeta := meta("secret")
	trimmedSecretMeta.Annotations = map[string]string{"annotation": "kept"}
	endpointSlice := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "discovery.k8s.io/v1",
		"kind":       "EndpointSlice",
		"metadata":   map[string]interface{}{"name": "slice", "namespace": "namespace", "uid": "slice-uid", "resourceVersion": "1"},
	}}
	validatingWebhook := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "admissionregistration.k8s.io/v1",
		"kind":       "ValidatingWebhookConfiguration",
		"metadata":   map[string]interface{}{"name": "validate-pods", "uid": "validate-pods-uid", "resourceVersion": "1"},
		"webhooks": []interface{}{
			map[string]interface{}{
				"name":                    "validate.example.com",
				"admissionReviewVersions": []interface{}{"v1"},
				"failurePolicy":           "Fail",
				"matchPolicy":             "Equivalent",
				"sideEffects":             "None",
				"timeoutSeconds":          int64(10),
				"namespaceSelector": map[string]interface{}{
					"matchLabels": map[string]interface{}{"env": "prod"},
				},
				"objectSelector": map[string]interface{}{
					"matchLabels": map[string]interface{}{"app": "web"},
				},
				"rules": []interface{}{
					map[string]interface{}{
						"apiGroups":   []interface{}{""},
						"apiVersions": []interface{}{"v1"},
						"operations":  []interface{}{"CREATE", "UPDATE"},
						"resources":   []interface{}{"pods"},
						"scope":       "Namespaced",
					},
				},
				"clientConfig": map[string]interface{}{
					"service": map[string]interface{}{
						"name":      "webhook-svc",
						"namespace": "webhook-ns",
						"path":      "/validate",
						"port":      int64(443),
					},
				},
			},
		},
	}}
	mutatingWebhook := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "admissionregistration.k8s.io/v1",
		"kind":       "MutatingWebhookConfiguration",
		"metadata":   map[string]interface{}{"name": "mutate-pods", "uid": "mutate-pods-uid", "resourceVersion": "1"},
		"webhooks": []interface{}{
			map[string]interface{}{
				"name":                    "mutate.example.com",
				"admissionReviewVersions": []interface{}{"v1"},
				"failurePolicy":           "Ignore",
				"matchPolicy":             "Exact",
				"reinvocationPolicy":      "IfNeeded",
				"sideEffects":             "NoneOnDryRun",
				"timeoutSeconds":          int64(5),
				"namespaceSelector": map[string]interface{}{
					"matchLabels": map[string]interface{}{"inject": "enabled"},
				},
				"objectSelector": map[string]interface{}{
					"matchLabels": map[string]interface{}{"sidecar": "true"},
				},
				"rules": []interface{}{
					map[string]interface{}{
						"apiGroups":   []interface{}{""},
						"apiVersions": []interface{}{"v1"},
						"operations":  []interface{}{"CREATE"},
						"resources":   []interface{}{"pods"},
						"scope":       "Namespaced",
					},
				},
				"clientConfig": map[string]interface{}{
					"url": "https://mutator.example.com/mutate",
				},
			},
		},
	}}
	resourceQuota := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "v1",
		"kind":       "ResourceQuota",
		"metadata":   map[string]interface{}{"name": "compute", "namespace": "namespace", "uid": "compute-uid", "resourceVersion": "1"},
		"spec": map[string]interface{}{
			"hard":   map[string]interface{}{"pods": "10", "requests.cpu": "4"},
			"scopes": []interface{}{"NotTerminating"},
		},
		"status": map[string]interface{}{
			"hard": map[string]interface{}{"pods": "10", "requests.cpu": "4"},
			"used": map[string]interface{}{"pods": "3", "requests.cpu": "1500m"},
		},
	}}

	type testCase struct {
		object runtime.Object
		// others are objects of the same API resource that the collector must not list.
		others []runtime.Object
		// metadataType is the metadata message type, or nil for a manifest-only resource.
		metadataType interface{}
		// manifestType is the manifest message type, or nil for a regular manifest message.
		manifestType interface{}
		// cached, when set, is the object that the informer stores, after its transform.
		cached runtime.Object
		// manifest, when set, is the content of the manifest that the collector sends.
		manifest map[string]interface{}
		// manifestTags are the tags that the handlers add to the manifest after the API version tag.
		manifestTags []string
		// nodeName is the node name of the manifest.
		nodeName string
		// kind, when set, is the manifest kind. Otherwise it is the kind of the collector, which
		// TestResourceCollectorMetadata checks.
		kind string
		// hashedVersion marks a resource whose manifest carries a hash of its model instead of its resource version.
		hashedVersion bool
	}
	tests := map[string]testCase{
		utilTypes.CrdName + "/" + utilTypes.CrdVersion:                               {object: &apiextensionsv1.CustomResourceDefinition{ObjectMeta: clusterMeta("crd")}, manifestType: &model.CollectorManifestCRD{}},
		utilTypes.ClusterRoleBindingName + "/" + utilTypes.ClusterRoleBindingVersion: {object: &rbacv1.ClusterRoleBinding{ObjectMeta: clusterMeta("crb")}, metadataType: &model.CollectorClusterRoleBinding{}},
		utilTypes.ClusterRoleName + "/" + utilTypes.ClusterRoleVersion:               {object: &rbacv1.ClusterRole{ObjectMeta: clusterMeta("cr")}, metadataType: &model.CollectorClusterRole{}},
		// ConfigMaps are watched as metadata only, so their data is never read. Helm releases have their own collector.
		utilTypes.ConfigMapName + "/" + utilTypes.ConfigMapVersion: {
			object: partialMeta("ConfigMap", sensitiveMeta("configmap", nil)),
			others: []runtime.Object{partialMeta("ConfigMap", helmMeta)},
			cached: partialMeta("ConfigMap", trimmedMeta("configmap", nil)),
			manifest: map[string]interface{}{"apiVersion": "v1", "kind": "ConfigMap", "metadata": map[string]interface{}{
				"name": "configmap", "namespace": "namespace", "uid": "configmap-uid", "resourceVersion": "1", "creationTimestamp": nil,
				"annotations": map[string]interface{}{"annotation": "kept", lastAppliedConfigAnnotation: "-"},
			}},
		},
		utilTypes.CronJobName + "/" + utilTypes.CronJobVersionV1:      {object: &batchv1.CronJob{ObjectMeta: meta("cronjob")}, metadataType: &model.CollectorCronJob{}},
		utilTypes.CronJobName + "/" + utilTypes.CronJobVersionV1Beta1: {object: &batchv1beta1.CronJob{ObjectMeta: meta("cronjob-v1beta1")}, metadataType: &model.CollectorCronJob{}},
		utilTypes.DaemonSetName + "/" + utilTypes.DaemonSetVersion:    {object: &appsv1.DaemonSet{ObjectMeta: meta("ds")}, metadataType: &model.CollectorDaemonSet{}},
		utilTypes.DeploymentName + "/" + utilTypes.DeploymentVersion:  {object: &appsv1.Deployment{ObjectMeta: meta("deploy")}, metadataType: &model.CollectorDeployment{}},
		// Helm releases keep their data, which holds the release, and are trimmed like other ConfigMaps.
		utilTypes.HelmReleaseConfigMapName + "/" + utilTypes.ConfigMapVersion: {
			object: &corev1.ConfigMap{ObjectMeta: sensitiveMeta("helm-release", helmLabels), Data: helmData},
			others: []runtime.Object{&corev1.ConfigMap{ObjectMeta: meta("not-helm"), Data: map[string]string{"key": "value"}}},
			cached: &corev1.ConfigMap{ObjectMeta: trimmedMeta("helm-release", helmLabels), Data: helmData},
			manifest: map[string]interface{}{"apiVersion": "v1", "kind": "ConfigMap", "data": map[string]interface{}{"release": helmData["release"]}, "metadata": map[string]interface{}{
				"name": "helm-release", "namespace": "namespace", "uid": "helm-release-uid", "resourceVersion": "1", "creationTimestamp": nil,
				"labels":      map[string]interface{}{"owner": "helm"},
				"annotations": map[string]interface{}{"annotation": "kept", lastAppliedConfigAnnotation: "-"},
			}},
		},
		utilTypes.HpaName + "/" + utilTypes.HpaVersion:                                     {object: &autoscalingv2.HorizontalPodAutoscaler{ObjectMeta: meta("hpa")}, metadataType: &model.CollectorHorizontalPodAutoscaler{}},
		utilTypes.IngressName + "/" + utilTypes.IngressVersion:                             {object: &netv1.Ingress{ObjectMeta: meta("ingress")}, metadataType: &model.CollectorIngress{}},
		utilTypes.JobName + "/" + utilTypes.JobVersion:                                     {object: &batchv1.Job{ObjectMeta: meta("job")}, metadataType: &model.CollectorJob{}},
		utilTypes.LimitRangeName + "/" + utilTypes.LimitRangeVersion:                       {object: &corev1.LimitRange{ObjectMeta: meta("lr")}, metadataType: &model.CollectorLimitRange{}},
		utilTypes.NamespaceName + "/" + utilTypes.NamespaceVersion:                         {object: &corev1.Namespace{ObjectMeta: clusterMeta("ns")}, metadataType: &model.CollectorNamespace{}},
		utilTypes.NetworkPolicyName + "/" + utilTypes.NetworkPolicyVersion:                 {object: &netv1.NetworkPolicy{ObjectMeta: meta("np")}, metadataType: &model.CollectorNetworkPolicy{}},
		utilTypes.NodeName + "/" + utilTypes.NodeVersion:                                   {object: &corev1.Node{ObjectMeta: clusterMeta("node")}, metadataType: &model.CollectorNode{}, manifestTags: []string{"node_status:unknown", "node_schedulable:true"}, nodeName: "node"},
		utilTypes.PersistentVolumeClaimName + "/" + utilTypes.PersistentVolumeClaimVersion: {object: &corev1.PersistentVolumeClaim{ObjectMeta: meta("pvc")}, metadataType: &model.CollectorPersistentVolumeClaim{}},
		utilTypes.PersistentVolumeName + "/" + utilTypes.PersistentVolumeVersion:           {object: &corev1.PersistentVolume{ObjectMeta: clusterMeta("pv")}, metadataType: &model.CollectorPersistentVolume{}, manifestTags: []string{"pv_phase:", "pv_type:<unknown>"}},
		utilTypes.PodDisruptionBudgetName + "/" + utilTypes.PodDisruptionBudgetVersion:     {object: &policyv1.PodDisruptionBudget{ObjectMeta: meta("pdb")}, metadataType: &model.CollectorPodDisruptionBudget{}},
		utilTypes.ReplicaSetName + "/" + utilTypes.ReplicaSetVersion:                       {object: &appsv1.ReplicaSet{ObjectMeta: meta("rs")}, metadataType: &model.CollectorReplicaSet{}},
		utilTypes.RoleBindingName + "/" + utilTypes.RoleBindingVersion:                     {object: &rbacv1.RoleBinding{ObjectMeta: meta("rb")}, metadataType: &model.CollectorRoleBinding{}},
		utilTypes.RoleName + "/" + utilTypes.RoleVersion:                                   {object: &rbacv1.Role{ObjectMeta: meta("role")}, metadataType: &model.CollectorRole{}},
		// Secrets are watched as metadata only, and the last applied configuration, which can hold their values, is
		// deleted.
		utilTypes.SecretName + "/" + utilTypes.SecretVersion: {
			object: partialMeta("Secret", sensitiveMeta("secret", nil)),
			cached: partialMeta("Secret", trimmedSecretMeta),
			manifest: map[string]interface{}{"apiVersion": "v1", "kind": "Secret", "metadata": map[string]interface{}{
				"name": "secret", "namespace": "namespace", "uid": "secret-uid", "resourceVersion": "1", "creationTimestamp": nil,
				"annotations": map[string]interface{}{"annotation": "kept"},
			}},
		},
		utilTypes.ServiceAccountName + "/" + utilTypes.ServiceAccountVersion: {object: &corev1.ServiceAccount{ObjectMeta: meta("sa")}, metadataType: &model.CollectorServiceAccount{}},
		utilTypes.ServiceName + "/" + utilTypes.ServiceVersion:               {object: &corev1.Service{ObjectMeta: meta("svc")}, metadataType: &model.CollectorService{}},
		utilTypes.StatefulSetName + "/" + utilTypes.StatefulSetVersion:       {object: &appsv1.StatefulSet{ObjectMeta: meta("sts")}, metadataType: &model.CollectorStatefulSet{}},
		utilTypes.StorageClassName + "/" + utilTypes.StorageClassVersion:     {object: &storagev1.StorageClass{ObjectMeta: clusterMeta("sc")}, metadataType: &model.CollectorStorageClass{}},
		// The pod has no node: the Cluster Agent only collects unassigned pods.
		utilTypes.PodName + "/" + utilTypes.PodVersion: {object: &corev1.Pod{ObjectMeta: meta("pod")}, metadataType: &model.CollectorPod{}, manifestTags: []string{"pod_status:"}, hashedVersion: true},
		// The VPA transformer requires a target.
		utilTypes.VpaName + "/" + utilTypes.VpaVersion: {object: &vpav1.VerticalPodAutoscaler{ObjectMeta: meta("vpa"), Spec: vpav1.VerticalPodAutoscalerSpec{TargetRef: &autoscalingv1.CrossVersionObjectReference{Kind: "Deployment", Name: "deploy"}}}, metadataType: &model.CollectorVerticalPodAutoscaler{}},
		"endpointslices/v1":                            {object: endpointSlice},
		utilTypes.ValidatingWebhookConfigurationName + "/" + utilTypes.ValidatingWebhookConfigurationVersion: {
			object: validatingWebhook,
			manifest: map[string]interface{}{
				"apiVersion": "admissionregistration.k8s.io/v1",
				"kind":       "ValidatingWebhookConfiguration",
				"metadata":   map[string]interface{}{"name": "validate-pods", "uid": "validate-pods-uid", "resourceVersion": "1"},
				"webhooks": []interface{}{
					map[string]interface{}{
						"name":                    "validate.example.com",
						"admissionReviewVersions": []interface{}{"v1"},
						"failurePolicy":           "Fail",
						"matchPolicy":             "Equivalent",
						"sideEffects":             "None",
						"timeoutSeconds":          float64(10),
						"namespaceSelector": map[string]interface{}{
							"matchLabels": map[string]interface{}{"env": "prod"},
						},
						"objectSelector": map[string]interface{}{
							"matchLabels": map[string]interface{}{"app": "web"},
						},
						"rules": []interface{}{
							map[string]interface{}{
								"apiGroups":   []interface{}{""},
								"apiVersions": []interface{}{"v1"},
								"operations":  []interface{}{"CREATE", "UPDATE"},
								"resources":   []interface{}{"pods"},
								"scope":       "Namespaced",
							},
						},
						"clientConfig": map[string]interface{}{
							"service": map[string]interface{}{
								"name":      "webhook-svc",
								"namespace": "webhook-ns",
								"path":      "/validate",
								"port":      float64(443),
							},
						},
					},
				},
			},
		},
		utilTypes.MutatingWebhookConfigurationName + "/" + utilTypes.MutatingWebhookConfigurationVersion: {
			object: mutatingWebhook,
			manifest: map[string]interface{}{
				"apiVersion": "admissionregistration.k8s.io/v1",
				"kind":       "MutatingWebhookConfiguration",
				"metadata":   map[string]interface{}{"name": "mutate-pods", "uid": "mutate-pods-uid", "resourceVersion": "1"},
				"webhooks": []interface{}{
					map[string]interface{}{
						"name":                    "mutate.example.com",
						"admissionReviewVersions": []interface{}{"v1"},
						"failurePolicy":           "Ignore",
						"matchPolicy":             "Exact",
						"reinvocationPolicy":      "IfNeeded",
						"sideEffects":             "NoneOnDryRun",
						"timeoutSeconds":          float64(5),
						"namespaceSelector": map[string]interface{}{
							"matchLabels": map[string]interface{}{"inject": "enabled"},
						},
						"objectSelector": map[string]interface{}{
							"matchLabels": map[string]interface{}{"sidecar": "true"},
						},
						"rules": []interface{}{
							map[string]interface{}{
								"apiGroups":   []interface{}{""},
								"apiVersions": []interface{}{"v1"},
								"operations":  []interface{}{"CREATE"},
								"resources":   []interface{}{"pods"},
								"scope":       "Namespaced",
							},
						},
						"clientConfig": map[string]interface{}{
							"url": "https://mutator.example.com/mutate",
						},
					},
				},
			},
		},
		utilTypes.ResourceQuotaName + "/" + utilTypes.ResourceQuotaVersion: {
			object: resourceQuota,
			manifest: map[string]interface{}{
				"apiVersion": "v1",
				"kind":       "ResourceQuota",
				"metadata":   map[string]interface{}{"name": "compute", "namespace": "namespace", "uid": "compute-uid", "resourceVersion": "1"},
				"spec": map[string]interface{}{
					"hard":   map[string]interface{}{"pods": "10", "requests.cpu": "4"},
					"scopes": []interface{}{"NotTerminating"},
				},
				"status": map[string]interface{}{
					"hard": map[string]interface{}{"pods": "10", "requests.cpu": "4"},
					"used": map[string]interface{}{"pods": "3", "requests.cpu": "1500m"},
				},
			},
		},
	}

	tagger := taggerfxmock.SetupFakeTagger(t)
	deps := registry.Dependencies{
		Config: mockconfig.New(t),
		Store: fxutil.Test[workloadmetamock.Mock](t, fx.Options(
			core.MockBundle(),
			workloadmetafxmock.MockModule(workloadmeta.NewParams()),
		)),
		Tagger: tagger,
	}

	run := func(t *testing.T, tc testCase, collector *ResourceCollector) {
		RunCollectorTest(t, CollectorTestConfig{
			Resources:                  append([]runtime.Object{tc.object}, tc.others...),
			ExpectedMetadataType:       tc.metadataType,
			ExpectedManifestType:       tc.manifestType,
			ExpectedResourcesListed:    1,
			ExpectedResourcesProcessed: 1,
			ExpectedMetadataMessages:   1,
			ExpectedManifestMessages:   1,
			SetupFn: func(rcfg *collectors.CollectorRunConfig) {
				rcfg.Tagger = tagger
			},
			AssertionsFn: func(t *testing.T, _ *collectors.CollectorRunConfig, result *collectors.CollectorRunResult) {
				if tc.cached != nil {
					cached := collector.Source().(cache.SharedInformer).GetStore().List()
					assert.Empty(t, cmp.Diff([]interface{}{tc.cached}, cached))
				}
				// Custom resources and their definitions wrap the same manifest message in their own envelope.
				var message *model.CollectorManifest
				switch m := result.Result.ManifestMessages[0].(type) {
				case *model.CollectorManifest:
					message = m
				case *model.CollectorManifestCR:
					message = m.Manifest
				case *model.CollectorManifestCRD:
					message = m.Manifest
				default:
					t.Fatalf("unexpected manifest message type %T", m)
				}
				require.Len(t, message.Manifests, 1)
				manifest := message.Manifests[0]

				object, err := apimeta.Accessor(tc.object)
				require.NoError(t, err)
				kind := tc.kind
				if kind == "" {
					kind = collector.Metadata().Kind
				}
				// Manifests carry the kind and version of their collector, also for generic resources.
				expected := &model.Manifest{
					Type:            int32(collector.Metadata().NodeType),
					ResourceVersion: object.GetResourceVersion(),
					Uid:             string(object.GetUID()),
					ContentType:     "json",
					Version:         "v1",
					Tags:            append([]string{"kube_api_version:" + collector.Metadata().GroupVersion()}, tc.manifestTags...),
					ApiVersion:      collector.Metadata().GroupVersion(),
					NodeName:        tc.nodeName,
					Kind:            kind,
				}
				// The content is compared below as JSON, when the test case sets it.
				ignored := []string{"Content"}
				if tc.hashedVersion {
					ignored = append(ignored, "ResourceVersion")
				}
				if diff := cmp.Diff(expected, manifest, cmpopts.IgnoreFields(model.Manifest{}, ignored...)); diff != "" {
					t.Errorf("manifest mismatch (-want +got):\n%s", diff)
				}
				if tc.manifest != nil {
					var content map[string]interface{}
					require.NoError(t, json.Unmarshal(manifest.Content, &content))
					assert.Empty(t, cmp.Diff(tc.manifest, content))
				}
			},
		}, collector)
	}

	covered := map[string]bool{}
	for _, resource := range registry.Resources() {
		// TestTerminatedPods tests the resources that have a source, which lists nothing, and TestClusterCollector the
		// cluster, which aggregates the nodes.
		if resource.IsCustomResource() || resource.Watch.EventSource != nil || resource.NodeType == orchestrator.K8sCluster {
			continue
		}
		for _, version := range resource.Versions {
			key := resource.Resource + "/" + version
			tc, ok := tests[key]
			if !ok {
				t.Errorf("registry resource %s has no test object", key)
				continue
			}
			covered[key] = true
			t.Run(key, func(t *testing.T) {
				run(t, tc, NewResourceCollector(resource, version, deps))
			})
		}
	}
	for key := range tests {
		if !covered[key] {
			t.Errorf("test object %s matches no registry resource", key)
		}
	}

	// Custom resources that API discovery selects have their own payload envelope.
	const (
		namespace     = "namespace"
		objectName    = "test-cr"
		autoscalerTag = "kube_autoscaler_kind:horizontalpodautoscaler"
	)
	tagger.SetTags(taggertypes.NewKubernetesAutoscaledWorkloadEntityID("argo_rollout", namespace, objectName), "test", []string{autoscalerTag}, nil, nil, nil)
	for _, test := range []struct {
		name       string
		apiVersion string
		kind       string
		resource   string
		wantTags   []string
	}{
		// Argo Rollouts are the only custom resources currently supported for autoscaler tags.
		{
			name:       "argo rollout",
			apiVersion: "argoproj.io/v1alpha1",
			kind:       "Rollout",
			resource:   "rollouts",
			wantTags:   []string{autoscalerTag},
		},
		{
			name:       "other custom resource",
			apiVersion: "example.com/v1",
			kind:       "Widget",
			resource:   "widgets",
			wantTags:   nil,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			uid := t.Name()
			t.Cleanup(func() { orchestrator.KubernetesResourceCache.Delete(uid) })
			// Discovery sets the kind, which the manifest must carry.
			entry, err := registry.CustomResource(test.resource, test.apiVersion, test.kind)
			require.NoError(t, err)
			collector := NewResourceCollector(entry, entry.Versions[0], deps)
			run(t, testCase{
				object: &unstructured.Unstructured{Object: map[string]interface{}{
					"apiVersion": test.apiVersion,
					"kind":       test.kind,
					"metadata":   map[string]interface{}{"name": objectName, "namespace": namespace, "uid": uid, "resourceVersion": "1"},
					"spec":       map[string]interface{}{"replicas": int64(3)},
				}},
				manifestType: &model.CollectorManifestCR{},
				kind:         test.kind,
				manifestTags: test.wantTags,
			}, collector)
		})
	}
}

// TestSecretCollectorFailsClosed checks that the Secret collector refuses to run when it cannot set the transform that
// trims Secrets, which happens when the shared informer was already started.
func TestSecretCollectorFailsClosed(t *testing.T) {
	secret := &metav1.PartialObjectMetadata{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"},
		ObjectMeta: metav1.ObjectMeta{Name: "secret", Namespace: "namespace", UID: "secret-uid", ResourceVersion: "1"},
	}
	metadataScheme := runtime.NewScheme()
	require.NoError(t, metav1.AddMetaToScheme(metadataScheme))
	metadataInformerFactory := metadatainformer.NewSharedInformerFactory(metafake.NewSimpleMetadataClient(metadataScheme, secret), 300*time.Second)

	// Start the informer before the collector gets to set its transform.
	stopCh := make(chan struct{})
	defer close(stopCh)
	informer := metadataInformerFactory.ForResource(corev1.SchemeGroupVersion.WithResource(utilTypes.SecretName)).Informer()
	metadataInformerFactory.Start(stopCh)
	require.True(t, cache.WaitForCacheSync(stopCh, informer.HasSynced))

	rcfg := &collectors.CollectorRunConfig{
		K8sCollectorRunConfig: collectors.K8sCollectorRunConfig{
			OrchestratorInformerFactory: &collectors.OrchestratorInformerFactory{SecretMetadataInformerFactory: metadataInformerFactory},
		},
	}
	collector := MustBuiltinCollector(utilTypes.SecretName, utilTypes.SecretVersion, registry.Dependencies{})
	collector.Init(rcfg)
	// Without a source, the collector bundle neither starts nor syncs anything for the collector.
	assert.Nil(t, collector.Source())

	result, err := collector.Run(rcfg)
	assert.Error(t, err)
	assert.Nil(t, result)

	result, err = collector.Process(rcfg, []*metav1.PartialObjectMetadata{secret})
	assert.Error(t, err)
	assert.Nil(t, result)
}

// TestResourceCollectorRunWithoutInit checks that a collector without a source fails instead of sending nothing.
func TestResourceCollectorRunWithoutInit(t *testing.T) {
	collector := MustBuiltinCollector(utilTypes.DeploymentName, utilTypes.DeploymentVersion, registry.Dependencies{})
	rcfg := &collectors.CollectorRunConfig{Config: orchestratorconfig.NewDefaultOrchestratorConfig(nil), MsgGroupRef: atomic.NewInt32(0)}

	result, err := collector.Run(rcfg)

	assert.Nil(t, result)
	assert.EqualError(t, err, "collector apps/v1/deployments has no source: it was not initialized")
}

// TestClusterCollector checks that the cluster collector aggregates the nodes into one cluster.
func TestClusterCollector(t *testing.T) {
	creationTime := CreateTestTime()
	resourceMemory := apiresource.MustParse("8Gi")
	resourceCPU := apiresource.MustParse("2000m")

	// Prepare two fake nodes
	node1 := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "node-1",
			UID:             types.UID("node-1"),
			ResourceVersion: "1",
		},
		Status: corev1.NodeStatus{
			NodeInfo: corev1.NodeSystemInfo{KubeletVersion: "v1.20.0"},
			Allocatable: corev1.ResourceList{
				corev1.ResourceCPU:    resourceCPU,
				corev1.ResourceMemory: resourceMemory,
				corev1.ResourcePods:   apiresource.MustParse("110"),
			},
			Capacity: corev1.ResourceList{
				corev1.ResourceCPU:    resourceCPU,
				corev1.ResourceMemory: resourceMemory,
				corev1.ResourcePods:   apiresource.MustParse("110"),
			},
		},
	}

	node2 := node1.DeepCopy()
	node2.ObjectMeta.Name = "node-2"
	node2.ObjectMeta.UID = types.UID("node-2")
	node2.ObjectMeta.ResourceVersion = "2"

	// kube-system namespace is required by the ClusterProcessor in order to compute creation timestamp
	kubeSystemNS := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "kube-system",
			CreationTimestamp: creationTime,
		},
	}

	collector := MustBuiltinCollector(utilTypes.ClusterName, "", registry.Dependencies{})

	config := CollectorTestConfig{
		Resources:                  []runtime.Object{node1, node2, kubeSystemNS},
		ExpectedMetadataType:       &model.CollectorCluster{},
		ExpectedResourcesListed:    1,
		ExpectedResourcesProcessed: 1,
		ExpectedMetadataMessages:   1,
		ExpectedManifestMessages:   1,
		SetupFn: func(runCfg *collectors.CollectorRunConfig) {
			// Configure the fake discovery client to return the expected API server version
			fakeDiscoveryClient := runCfg.APIClient.Cl.Discovery().(*fakediscovery.FakeDiscovery)
			fakeDiscoveryClient.FakedServerVersion = &version.Info{
				Major:      "1",
				Minor:      "20",
				GitVersion: "v1.20.0",
			}
		},
		AssertionsFn: func(t *testing.T, _ *collectors.CollectorRunConfig, result *collectors.CollectorRunResult) {
			// The cluster aggregates the nodes that the collector watches.
			type aggregate struct {
				NodeCount         int32
				Nodes             []string
				KubeletVersions   map[string]int32
				PodCapacity       uint32
				MemoryCapacity    uint64
				CPUCapacity       uint64
				CreationTimestamp int64
			}
			cluster := result.Result.MetadataMessages[0].(*model.CollectorCluster).Cluster
			actual := aggregate{
				NodeCount:         cluster.NodeCount,
				KubeletVersions:   cluster.KubeletVersions,
				PodCapacity:       cluster.PodCapacity,
				MemoryCapacity:    cluster.MemoryCapacity,
				CPUCapacity:       cluster.CpuCapacity,
				CreationTimestamp: cluster.CreationTimestamp,
			}
			for _, node := range cluster.NodesInfo {
				actual.Nodes = append(actual.Nodes, node.Name)
			}
			expected := aggregate{
				NodeCount:         2,
				Nodes:             []string{"node-1", "node-2"},
				KubeletVersions:   map[string]int32{"v1.20.0": 2},
				PodCapacity:       220,
				MemoryCapacity:    uint64(2 * resourceMemory.Value()),
				CPUCapacity:       uint64(2 * resourceCPU.MilliValue()),
				CreationTimestamp: creationTime.Unix(),
			}
			if diff := cmp.Diff(expected, actual, cmpopts.SortSlices(func(a, b string) bool { return a < b })); diff != "" {
				t.Errorf("cluster mismatch (-want +got):\n%s", diff)
			}
		},
	}

	RunCollectorTest(t, config, collector)
}

// TestHelmReleaseConfigMapMessageBudget checks that Helm releases are chunked with their own message size budget.
func TestHelmReleaseConfigMapMessageBudget(t *testing.T) {
	cfg := mockconfig.New(t)
	cfg.SetInTest("orchestrator_explorer.helm_releases.configmaps.max_message_bytes", 2000)

	release := func(version, dataSize int) *corev1.ConfigMap {
		return &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name:            fmt.Sprintf("sh.helm.release.v1.my-app.v%d", version),
				Namespace:       "namespace",
				UID:             types.UID(fmt.Sprintf("uid-%d", version)),
				ResourceVersion: "1",
				Labels:          map[string]string{"owner": "helm", "name": "my-app", "version": strconv.Itoa(version)},
			},
			Data: map[string]string{"release": strings.Repeat("x", dataSize)},
		}
	}

	orchestrator.KubernetesResourceCache.Flush()
	t.Cleanup(orchestrator.KubernetesResourceCache.Flush)

	collector := MustBuiltinCollector(utilTypes.HelmReleaseConfigMapName, utilTypes.ConfigMapVersion, registry.Dependencies{})
	RunCollectorTest(t, CollectorTestConfig{
		// Each release fits the budget alone but not with another one.
		Resources:                  []runtime.Object{release(1, 1200), release(2, 1200), release(3, 1200)},
		ExpectedResourcesListed:    3,
		ExpectedResourcesProcessed: 3,
		ExpectedMetadataMessages:   3,
		ExpectedManifestMessages:   3,
		AssertionsFn: func(t *testing.T, _ *collectors.CollectorRunConfig, result *collectors.CollectorRunResult) {
			var uids [][]string
			for _, message := range result.Result.ManifestMessages {
				collectorManifest, ok := message.(*model.CollectorManifest)
				require.True(t, ok)
				var chunk []string
				for _, manifest := range collectorManifest.Manifests {
					chunk = append(chunk, manifest.Uid)
				}
				uids = append(uids, chunk)
			}
			assert.ElementsMatch(t, [][]string{{"uid-1"}, {"uid-2"}, {"uid-3"}}, uids)
		},
	}, collector)
}

// fakeEventSource is an event source that reports nothing.
type fakeEventSource struct{}

func (fakeEventSource) AddEventHandler(cache.ResourceEventHandler) (cache.ResourceEventHandlerRegistration, error) {
	return nil, nil
}

func (fakeEventSource) Run(<-chan struct{}) {}

func (fakeEventSource) GetStore() cache.Store { return nil }

type terminatedPodsTestSuite struct {
	suite.Suite
	collector *ResourceCollector
	source    *fakeEventSource
	runCfg    *collectors.CollectorRunConfig
}

func (s *terminatedPodsTestSuite) SetupTest() {
	// The processor skips resources already seen in this global cache.
	orchestrator.KubernetesResourceCache.Flush()

	mockStore := fxutil.Test[workloadmetamock.Mock](s.T(), fx.Options(
		core.MockBundle(),
		workloadmetafxmock.MockModule(workloadmeta.NewParams()),
	))
	deps := registry.Dependencies{Config: mockconfig.New(s.T()), Store: mockStore, Tagger: taggerfxmock.SetupFakeTagger(s.T())}
	// TestPodDeletionSource tests the pod deletion source, so the collector gets a fake event source.
	s.source = &fakeEventSource{}
	resource := terminatedPodsResource(s.T())
	resource.Watch.EventSource = func(*collectors.CollectorRunConfig) sources.EventSource { return s.source }
	s.collector = NewResourceCollector(resource, utilTypes.PodVersion, deps)

	orchestratorCfg := orchestratorconfig.NewDefaultOrchestratorConfig(nil)
	orchestratorCfg.KubeClusterName = "test-cluster"

	s.runCfg = &collectors.CollectorRunConfig{
		ClusterID:   "test-cluster",
		Config:      orchestratorCfg,
		MsgGroupRef: atomic.NewInt32(0),
	}

	s.collector.Init(s.runCfg)
}

func (s *terminatedPodsTestSuite) TestInit_EventSourceReplacesInformer() {
	s.Same(s.source, s.collector.Source())
}

func (s *terminatedPodsTestSuite) TestRun_NoPodListed() {
	result, err := s.collector.Run(s.runCfg)
	s.Require().NoError(err)

	s.Equal(newEmptyTerminatedPodTestResult(), result)
}

func (s *terminatedPodsTestSuite) TestCollect_Success_PodForceDeletionIsProcessed() {
	pod := newTerminatedPodTestPod("force-deleted-pod", "uid-3", "3")
	pod.DeletionTimestamp = pointer.Ptr(metav1.NewTime(time.Date(2021, time.April, 16, 15, 30, 0, 0, time.UTC)))
	pod.DeletionGracePeriodSeconds = pointer.Ptr(int64(0))

	result := s.processDeleted(pod)

	expected := newTerminatedPodTestResult(s.T(), pod, "Terminating", "3236024791948317692")
	s.Equal(expected, result)
}

func (s *terminatedPodsTestSuite) TestCollect_Success_PodRegularDeletionIsProcessed() {
	pod := newTerminatedPodTestPod("deleted-pod", "uid-4", "4")
	pod.DeletionTimestamp = pointer.Ptr(metav1.NewTime(time.Date(2021, time.April, 16, 15, 30, 0, 0, time.UTC)))
	pod.DeletionGracePeriodSeconds = pointer.Ptr(int64(0))
	pod.Status.Phase = corev1.PodSucceeded

	result := s.processDeleted(pod)

	expected := newTerminatedPodTestResult(s.T(), pod, "Succeeded", "9484515160463151052")
	s.Equal(expected, result)
}

// processDeleted processes deleted pods in a single batch, like the terminated resource bundle does.
func (s *terminatedPodsTestSuite) processDeleted(pods ...*corev1.Pod) *collectors.CollectorRunResult {
	result, err := s.collector.Process(s.runCfg, pods)
	s.Require().NoError(err)
	return result
}

// TestTerminatedPods tests the collector of terminated pods, which has an event source instead of an informer.
func TestTerminatedPods(t *testing.T) {
	suite.Run(t, new(terminatedPodsTestSuite))
}

func terminatedPodsResource(t *testing.T) registry.Resource {
	for _, resource := range registry.Resources() {
		if resource.Resource == utilTypes.TerminatedPodName {
			return resource
		}
	}
	t.Fatal("the registry has no terminated pods")
	return registry.Resource{}
}

func newTerminatedPodTestPod(name string, uid types.UID, resourceVersion string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Annotations: map[string]string{
				"annotation": "my-annotation",
			},
			CreationTimestamp: CreateTestTime(),
			Labels: map[string]string{
				"app": "my-app",
			},
			Name:            name,
			Namespace:       "default",
			ResourceVersion: resourceVersion,
			UID:             uid,
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{
					Name:  "nginx",
					Image: "nginx:latest",
				},
			},
			NodeName: "test-node",
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
		},
	}
}

func newEmptyTerminatedPodTestResult() *collectors.CollectorRunResult {
	return &collectors.CollectorRunResult{
		Result: processors.ProcessResult{
			MetadataMessages: []model.MessageBody{},
			ManifestMessages: []model.MessageBody{},
		},
	}
}

// newTerminatedPodTestResult returns the result of processing a single pod built by [newTerminatedPodTestPod].
// The version hash is the custom resource version that the pod transformer computes from the pod model.
func newTerminatedPodTestResult(t *testing.T, pod *corev1.Pod, status, versionHash string) *collectors.CollectorRunResult {
	manifestPod := pod.DeepCopy()
	manifestPod.TypeMeta = metav1.TypeMeta{APIVersion: "v1", Kind: "Pod"}
	content, err := json.Marshal(manifestPod)
	require.NoError(t, err)

	podTags := []string{"pod_status:" + strings.ToLower(status)}

	metadata := &model.CollectorPod{
		ClusterName: "test-cluster",
		ClusterId:   "test-cluster",
		GroupId:     1,
		GroupSize:   1,
		Pods: []*model.Pod{
			{
				Metadata: &model.Metadata{
					Name:              pod.Name,
					Namespace:         pod.Namespace,
					Uid:               string(pod.UID),
					CreationTimestamp: pod.CreationTimestamp.Unix(),
					DeletionTimestamp: pod.DeletionTimestamp.Unix(),
					Labels:            []string{"app:my-app"},
					Annotations:       []string{"annotation:my-annotation"},
					ResourceVersion:   versionHash,
				},
				NodeName: pod.Spec.NodeName,
				Phase:    string(pod.Status.Phase),
				Status:   status,
				Yaml:     content,
				Tags:     podTags,
				ResourceRequirements: []*model.ResourceRequirements{
					{
						Limits:   map[string]int64{},
						Name:     "nginx",
						Requests: map[string]int64{},
						Type:     model.ResourceRequirementsType_container,
					},
				},
			},
		},
		Tags: []string{"kube_api_version:v1"},
	}

	manifest := &model.CollectorManifest{
		ClusterName: "test-cluster",
		ClusterId:   "test-cluster",
		GroupId:     1,
		GroupSize:   1,
		Manifests: []*model.Manifest{
			{
				Type:            int32(orchestrator.K8sPod),
				ResourceVersion: versionHash,
				Uid:             string(pod.UID),
				Content:         content,
				ContentType:     "json",
				Version:         "v1",
				Tags:            append([]string{"kube_api_version:v1"}, podTags...),
				ApiVersion:      "v1",
				NodeName:        pod.Spec.NodeName,
				Kind:            "Pod",
			},
		},
		OriginCollector: model.OriginCollector_datadogAgent,
	}

	return &collectors.CollectorRunResult{
		Result: processors.ProcessResult{
			MetadataMessages: []model.MessageBody{metadata},
			ManifestMessages: []model.MessageBody{manifest},
		},
		ResourcesListed:    1,
		ResourcesProcessed: 1,
	}
}
