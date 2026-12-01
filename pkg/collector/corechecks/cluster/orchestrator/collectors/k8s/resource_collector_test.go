// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver && test

package k8s

import (
	"testing"

	"github.com/google/go-cmp/cmp"
	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	batchv1 "k8s.io/api/batch/v1"
	batchv1beta1 "k8s.io/api/batch/v1beta1"
	corev1 "k8s.io/api/core/v1"
	netv1 "k8s.io/api/networking/v1"
	policyv1 "k8s.io/api/policy/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"

	model "github.com/DataDog/agent-payload/v5/process"

	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/collectors"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/processorstest"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/registry"
	utilTypes "github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/util"
	mockconfig "github.com/DataDog/datadog-agent/pkg/config/mock"
	"github.com/DataDog/datadog-agent/pkg/orchestrator"
	pkgorchestratormodel "github.com/DataDog/datadog-agent/pkg/orchestrator/model"
)

// TestResourceCollectorMetadata checks that the registry gives every built-in collector the metadata of the
// collector that it replaces.
func TestResourceCollectorMetadata(t *testing.T) {
	builtin := func(nodeType pkgorchestratormodel.NodeType, group, version, name string, change func(*collectors.CollectorMetadata)) collectors.CollectorMetadata {
		m := collectors.CollectorMetadata{
			IsDefaultVersion:                     true,
			IsStable:                             true,
			IsMetadataProducer:                   true,
			IsManifestProducer:                   true,
			SupportsManifestBuffering:            true,
			SupportsTerminatedResourceCollection: true,
			Name:                                 name,
			Kind:                                 nodeType.String(),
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
		builtin(orchestrator.K8sCRD, utilTypes.CrdGroup, utilTypes.CrdVersion, utilTypes.CrdName, func(m *collectors.CollectorMetadata) {
			m.IsMetadataProducer, m.SupportsManifestBuffering = false, false
		}),
		builtin(orchestrator.K8sClusterRoleBinding, utilTypes.ClusterRoleBindingGroup, utilTypes.ClusterRoleBindingVersion, utilTypes.ClusterRoleBindingName, nil),
		builtin(orchestrator.K8sClusterRole, utilTypes.ClusterRoleGroup, utilTypes.ClusterRoleVersion, utilTypes.ClusterRoleName, nil),
		builtin(orchestrator.K8sConfigMap, utilTypes.ConfigMapGroup, utilTypes.ConfigMapVersion, utilTypes.ConfigMapName, manifestOnlyUnstable),
		builtin(orchestrator.K8sCronJob, utilTypes.CronJobGroup, utilTypes.CronJobVersionV1, utilTypes.CronJobName, nil),
		builtin(orchestrator.K8sCronJob, utilTypes.CronJobGroup, utilTypes.CronJobVersionV1Beta1, utilTypes.CronJobName, func(m *collectors.CollectorMetadata) {
			m.IsDefaultVersion = false
		}),
		builtin(orchestrator.K8sDaemonSet, utilTypes.DaemonSetGroup, utilTypes.DaemonSetVersion, utilTypes.DaemonSetName, nil),
		builtin(orchestrator.K8sDeployment, utilTypes.DeploymentGroup, utilTypes.DeploymentVersion, utilTypes.DeploymentName, nil),
		// The Helm release setting is off by default.
		builtin(orchestrator.K8sConfigMap, utilTypes.ConfigMapGroup, utilTypes.ConfigMapVersion, utilTypes.HelmReleaseConfigMapName, manifestOnlyUnstable),
		builtin(orchestrator.K8sHorizontalPodAutoscaler, utilTypes.HpaGroup, utilTypes.HpaVersion, utilTypes.HpaName, nil),
		builtin(orchestrator.K8sIngress, utilTypes.IngressGroup, utilTypes.IngressVersion, utilTypes.IngressName, nil),
		builtin(orchestrator.K8sJob, utilTypes.JobGroup, utilTypes.JobVersion, utilTypes.JobName, nil),
		builtin(orchestrator.K8sLimitRange, utilTypes.LimitRangeGroup, utilTypes.LimitRangeVersion, utilTypes.LimitRangeName, nil),
		builtin(orchestrator.K8sNamespace, utilTypes.NamespaceGroup, utilTypes.NamespaceVersion, utilTypes.NamespaceName, nil),
		builtin(orchestrator.K8sNetworkPolicy, utilTypes.NetworkPolicyGroup, utilTypes.NetworkPolicyVersion, utilTypes.NetworkPolicyName, nil),
		builtin(orchestrator.K8sNode, utilTypes.NodeGroup, utilTypes.NodeVersion, utilTypes.NodeName, nil),
		builtin(orchestrator.K8sPersistentVolumeClaim, utilTypes.PersistentVolumeClaimGroup, utilTypes.PersistentVolumeClaimVersion, utilTypes.PersistentVolumeClaimName, nil),
		builtin(orchestrator.K8sPersistentVolume, utilTypes.PersistentVolumeGroup, utilTypes.PersistentVolumeVersion, utilTypes.PersistentVolumeName, nil),
		builtin(orchestrator.K8sPodDisruptionBudget, utilTypes.PodDisruptionBudgetGroup, utilTypes.PodDisruptionBudgetVersion, utilTypes.PodDisruptionBudgetName, nil),
		builtin(orchestrator.K8sReplicaSet, utilTypes.ReplicaSetGroup, utilTypes.ReplicaSetVersion, utilTypes.ReplicaSetName, nil),
		builtin(orchestrator.K8sRoleBinding, utilTypes.RoleBindingGroup, utilTypes.RoleBindingVersion, utilTypes.RoleBindingName, nil),
		builtin(orchestrator.K8sRole, utilTypes.RoleGroup, utilTypes.RoleVersion, utilTypes.RoleName, nil),
		builtin(orchestrator.K8sSecret, utilTypes.SecretGroup, utilTypes.SecretVersion, utilTypes.SecretName, manifestOnlyUnstable),
		builtin(orchestrator.K8sServiceAccount, utilTypes.ServiceAccountGroup, utilTypes.ServiceAccountVersion, utilTypes.ServiceAccountName, nil),
		builtin(orchestrator.K8sService, utilTypes.ServiceGroup, utilTypes.ServiceVersion, utilTypes.ServiceName, nil),
		builtin(orchestrator.K8sStatefulSet, utilTypes.StatefulSetGroup, utilTypes.StatefulSetVersion, utilTypes.StatefulSetName, nil),
		builtin(orchestrator.K8sStorageClass, utilTypes.StorageClassGroup, utilTypes.StorageClassVersion, utilTypes.StorageClassName, nil),
		builtin(orchestrator.K8sPod, utilTypes.PodGroup, utilTypes.PodVersion, utilTypes.PodName, func(m *collectors.CollectorMetadata) {
			m.SupportsTerminatedResourceCollection = false
		}),
		builtin(orchestrator.K8sVerticalPodAutoscaler, utilTypes.VpaGroup, utilTypes.VpaVersion, utilTypes.VpaName, nil),
		builtin(orchestrator.K8sEndpointSlice, "discovery.k8s.io", "v1", "endpointslices", func(m *collectors.CollectorMetadata) {
			manifestOnly(m)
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

// TestNewCRCollector checks the metadata and the resource limit of a custom resource collector.
func TestNewCRCollector(t *testing.T) {
	for _, tc := range []struct {
		name          string
		maxCount      int
		expectedLimit int
	}{
		{name: "configured limit", maxCount: 20, expectedLimit: 20},
		{name: "limit capped at the maximum", maxCount: 20000, expectedLimit: defaultMaximumCRDQuota},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := mockconfig.New(t)
			cfg.SetInTest("orchestrator_explorer.custom_resources.max_count", tc.maxCount)

			collector, err := NewCRCollector("datadogmetrics", "datadoghq.com/v1alpha1")
			if err != nil {
				t.Fatal(err)
			}

			expected := collectors.CollectorMetadata{
				IsDefaultVersion:                     true,
				IsManifestProducer:                   true,
				SupportsTerminatedResourceCollection: true,
				Name:                                 "datadogmetrics",
				Group:                                "datadoghq.com",
				Version:                              "v1alpha1",
				NodeType:                             orchestrator.K8sCR,
			}
			if diff := cmp.Diff(expected, *collector.Metadata()); diff != "" {
				t.Errorf("collector metadata mismatch (-want +got):\n%s", diff)
			}
			if !collector.limited || collector.maxCount != tc.expectedLimit {
				t.Errorf("unexpected resource limit: limited=%t, maxCount=%d, want %d", collector.limited, collector.maxCount, tc.expectedLimit)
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

	// The resources whose own tests set up a specific informer.
	testedSeparately := map[string]bool{
		utilTypes.CrdName:                  true,
		utilTypes.ConfigMapName:            true,
		utilTypes.HelmReleaseConfigMapName: true,
		utilTypes.PodName:                  true,
		utilTypes.SecretName:               true,
		utilTypes.VpaName:                  true,
		"endpointslices":                   true,
	}

	tests := map[string]struct {
		object       runtime.Object
		metadataType interface{}
	}{
		utilTypes.ClusterRoleBindingName + "/" + utilTypes.ClusterRoleBindingVersion:       {&rbacv1.ClusterRoleBinding{ObjectMeta: clusterMeta("crb")}, &model.CollectorClusterRoleBinding{}},
		utilTypes.ClusterRoleName + "/" + utilTypes.ClusterRoleVersion:                     {&rbacv1.ClusterRole{ObjectMeta: clusterMeta("cr")}, &model.CollectorClusterRole{}},
		utilTypes.CronJobName + "/" + utilTypes.CronJobVersionV1:                           {&batchv1.CronJob{ObjectMeta: meta("cronjob")}, &model.CollectorCronJob{}},
		utilTypes.CronJobName + "/" + utilTypes.CronJobVersionV1Beta1:                      {&batchv1beta1.CronJob{ObjectMeta: meta("cronjob-v1beta1")}, &model.CollectorCronJob{}},
		utilTypes.DaemonSetName + "/" + utilTypes.DaemonSetVersion:                         {&appsv1.DaemonSet{ObjectMeta: meta("ds")}, &model.CollectorDaemonSet{}},
		utilTypes.DeploymentName + "/" + utilTypes.DeploymentVersion:                       {&appsv1.Deployment{ObjectMeta: meta("deploy")}, &model.CollectorDeployment{}},
		utilTypes.HpaName + "/" + utilTypes.HpaVersion:                                     {&autoscalingv2.HorizontalPodAutoscaler{ObjectMeta: meta("hpa")}, &model.CollectorHorizontalPodAutoscaler{}},
		utilTypes.IngressName + "/" + utilTypes.IngressVersion:                             {&netv1.Ingress{ObjectMeta: meta("ingress")}, &model.CollectorIngress{}},
		utilTypes.JobName + "/" + utilTypes.JobVersion:                                     {&batchv1.Job{ObjectMeta: meta("job")}, &model.CollectorJob{}},
		utilTypes.LimitRangeName + "/" + utilTypes.LimitRangeVersion:                       {&corev1.LimitRange{ObjectMeta: meta("lr")}, &model.CollectorLimitRange{}},
		utilTypes.NamespaceName + "/" + utilTypes.NamespaceVersion:                         {&corev1.Namespace{ObjectMeta: clusterMeta("ns")}, &model.CollectorNamespace{}},
		utilTypes.NetworkPolicyName + "/" + utilTypes.NetworkPolicyVersion:                 {&netv1.NetworkPolicy{ObjectMeta: meta("np")}, &model.CollectorNetworkPolicy{}},
		utilTypes.NodeName + "/" + utilTypes.NodeVersion:                                   {&corev1.Node{ObjectMeta: clusterMeta("node")}, &model.CollectorNode{}},
		utilTypes.PersistentVolumeClaimName + "/" + utilTypes.PersistentVolumeClaimVersion: {&corev1.PersistentVolumeClaim{ObjectMeta: meta("pvc")}, &model.CollectorPersistentVolumeClaim{}},
		utilTypes.PersistentVolumeName + "/" + utilTypes.PersistentVolumeVersion:           {&corev1.PersistentVolume{ObjectMeta: clusterMeta("pv")}, &model.CollectorPersistentVolume{}},
		utilTypes.PodDisruptionBudgetName + "/" + utilTypes.PodDisruptionBudgetVersion:     {&policyv1.PodDisruptionBudget{ObjectMeta: meta("pdb")}, &model.CollectorPodDisruptionBudget{}},
		utilTypes.ReplicaSetName + "/" + utilTypes.ReplicaSetVersion:                       {&appsv1.ReplicaSet{ObjectMeta: meta("rs")}, &model.CollectorReplicaSet{}},
		utilTypes.RoleBindingName + "/" + utilTypes.RoleBindingVersion:                     {&rbacv1.RoleBinding{ObjectMeta: meta("rb")}, &model.CollectorRoleBinding{}},
		utilTypes.RoleName + "/" + utilTypes.RoleVersion:                                   {&rbacv1.Role{ObjectMeta: meta("role")}, &model.CollectorRole{}},
		utilTypes.ServiceAccountName + "/" + utilTypes.ServiceAccountVersion:               {&corev1.ServiceAccount{ObjectMeta: meta("sa")}, &model.CollectorServiceAccount{}},
		utilTypes.ServiceName + "/" + utilTypes.ServiceVersion:                             {&corev1.Service{ObjectMeta: meta("svc")}, &model.CollectorService{}},
		utilTypes.StatefulSetName + "/" + utilTypes.StatefulSetVersion:                     {&appsv1.StatefulSet{ObjectMeta: meta("sts")}, &model.CollectorStatefulSet{}},
		utilTypes.StorageClassName + "/" + utilTypes.StorageClassVersion:                   {&storagev1.StorageClass{ObjectMeta: clusterMeta("sc")}, &model.CollectorStorageClass{}},
	}

	covered := map[string]bool{}
	for _, resource := range registry.Resources() {
		if resource.IsCustomResource() || testedSeparately[resource.Resource] {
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
				collector := NewResourceCollector(resource, version, registry.Dependencies{Tagger: processorstest.NewEmptyFakeTagger()})
				RunCollectorTest(t, CollectorTestConfig{
					Resources:                  []runtime.Object{tc.object},
					ExpectedMetadataType:       tc.metadataType,
					ExpectedResourcesListed:    1,
					ExpectedResourcesProcessed: 1,
					ExpectedMetadataMessages:   1,
					ExpectedManifestMessages:   1,
				}, collector)
			})
		}
	}
	for key := range tests {
		if !covered[key] {
			t.Errorf("test object %s matches no registry resource", key)
		}
	}
}
