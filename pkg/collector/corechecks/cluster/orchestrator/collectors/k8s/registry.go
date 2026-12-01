// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

package k8s

import (
	"fmt"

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
	"k8s.io/apimachinery/pkg/runtime/schema"
	vpav1 "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/apis/autoscaling.k8s.io/v1"
	"k8s.io/client-go/tools/cache"

	tagger "github.com/DataDog/datadog-agent/comp/core/tagger/def"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/collectors"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/processors"
	k8sProcessors "github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/processors/k8s"
	utilTypes "github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/util"
	pkgconfigsetup "github.com/DataDog/datadog-agent/pkg/config/setup"
	"github.com/DataDog/datadog-agent/pkg/orchestrator"
	"github.com/DataDog/datadog-agent/pkg/redact"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes"
)

const (
	// HelmReleaseLabelSelector selects the ConfigMaps Helm uses to store releases.
	HelmReleaseLabelSelector = "owner=helm"
	// NonHelmReleaseLabelSelector excludes the ConfigMaps Helm uses to store releases.
	NonHelmReleaseLabelSelector = "owner!=helm"

	defaultMaximumCRDQuota = 10000
)

// Registry lists the resources of the collector inventory, in inventory order. Consecutive entries with the same
// name are versions of one collector.
var Registry = []Resource{
	newResource[runtime.Object](utilTypes.CrdName, kubernetes.CustomResourceDefinitionKind, utilTypes.CrdGroup, utilTypes.CrdVersion, orchestrator.K8sCRD,
		handlers(newCRDHandlers), manifestOnly(), unbuffered(), from(fromCRDFactory)),
	custom(utilTypes.ClusterName, func(Dependencies) collectors.K8sCollector { return NewClusterCollector() }),
	newResource[*rbacv1.ClusterRoleBinding](utilTypes.ClusterRoleBindingName, kubernetes.ClusterRoleBindingKind, utilTypes.ClusterRoleBindingGroup, utilTypes.ClusterRoleBindingVersion, orchestrator.K8sClusterRoleBinding,
		tagged(k8sProcessors.NewClusterRoleBindingHandlers)),
	newResource[*rbacv1.ClusterRole](utilTypes.ClusterRoleName, kubernetes.ClusterRoleKind, utilTypes.ClusterRoleGroup, utilTypes.ClusterRoleVersion, orchestrator.K8sClusterRole,
		tagged(k8sProcessors.NewClusterRoleHandlers)),
	newResource[*metav1.PartialObjectMetadata](utilTypes.ConfigMapName, kubernetes.ConfigMapKind, utilTypes.ConfigMapGroup, utilTypes.ConfigMapVersion, orchestrator.K8sConfigMap,
		handlers(k8sProcessors.NewConfigMapHandlers), manifestOnly(), unstable(), from(fromConfigMapMetadataFactory), withTransform(trimConfigMapMetadata, false)),
	newResource[*batchv1.CronJob](utilTypes.CronJobName, kubernetes.CronJobKind, utilTypes.CronJobGroup, utilTypes.CronJobVersionV1, orchestrator.K8sCronJob,
		tagged(k8sProcessors.NewCronJobV1Handlers)),
	newResource[*batchv1beta1.CronJob](utilTypes.CronJobName, kubernetes.CronJobKind, utilTypes.CronJobGroup, utilTypes.CronJobVersionV1Beta1, orchestrator.K8sCronJob,
		tagged(k8sProcessors.NewCronJobV1Beta1Handlers), notDefaultVersion()),
	newResource[*appsv1.DaemonSet](utilTypes.DaemonSetName, kubernetes.DaemonSetKind, utilTypes.DaemonSetGroup, utilTypes.DaemonSetVersion, orchestrator.K8sDaemonSet,
		tagged(k8sProcessors.NewDaemonSetHandlers)),
	newResource[*appsv1.Deployment](utilTypes.DeploymentName, kubernetes.DeploymentKind, utilTypes.DeploymentGroup, utilTypes.DeploymentVersion, orchestrator.K8sDeployment,
		tagged(k8sProcessors.NewDeploymentHandlers)),
	newResource[*corev1.ConfigMap](utilTypes.HelmReleaseConfigMapName, kubernetes.ConfigMapKind, utilTypes.ConfigMapGroup, utilTypes.ConfigMapVersion, orchestrator.K8sConfigMap,
		handlers(k8sProcessors.NewHelmReleaseConfigMapHandlers), manifestOnly(), stableWhen("orchestrator_explorer.helm_releases.configmaps.enabled"),
		watchedAs(utilTypes.ConfigMapName), from(fromHelmReleaseConfigMapFactory), withTransform(trimHelmReleaseConfigMap, false)),
	newResource[*autoscalingv2.HorizontalPodAutoscaler](utilTypes.HpaName, kubernetes.HorizontalPodAutoscalerKind, utilTypes.HpaGroup, utilTypes.HpaVersion, orchestrator.K8sHorizontalPodAutoscaler,
		tagged(k8sProcessors.NewHorizontalPodAutoscalerHandlers)),
	newResource[*netv1.Ingress](utilTypes.IngressName, kubernetes.IngressKind, utilTypes.IngressGroup, utilTypes.IngressVersion, orchestrator.K8sIngress,
		tagged(k8sProcessors.NewIngressHandlers)),
	newResource[*batchv1.Job](utilTypes.JobName, kubernetes.JobKind, utilTypes.JobGroup, utilTypes.JobVersion, orchestrator.K8sJob,
		tagged(k8sProcessors.NewJobHandlers)),
	newResource[*corev1.LimitRange](utilTypes.LimitRangeName, kubernetes.LimitRangeKind, utilTypes.LimitRangeGroup, utilTypes.LimitRangeVersion, orchestrator.K8sLimitRange,
		tagged(k8sProcessors.NewLimitRangeHandlers)),
	newResource[*corev1.Namespace](utilTypes.NamespaceName, kubernetes.NamespaceKind, utilTypes.NamespaceGroup, utilTypes.NamespaceVersion, orchestrator.K8sNamespace,
		tagged(k8sProcessors.NewNamespaceHandlers)),
	newResource[*netv1.NetworkPolicy](utilTypes.NetworkPolicyName, kubernetes.NetworkPolicyKind, utilTypes.NetworkPolicyGroup, utilTypes.NetworkPolicyVersion, orchestrator.K8sNetworkPolicy,
		tagged(k8sProcessors.NewNetworkPolicyHandlers)),
	newResource[*corev1.Node](utilTypes.NodeName, kubernetes.NodeKind, utilTypes.NodeGroup, utilTypes.NodeVersion, orchestrator.K8sNode,
		tagged(k8sProcessors.NewNodeHandlers)),
	newResource[*corev1.PersistentVolumeClaim](utilTypes.PersistentVolumeClaimName, kubernetes.PersistentVolumeClaimKind, utilTypes.PersistentVolumeClaimGroup, utilTypes.PersistentVolumeClaimVersion, orchestrator.K8sPersistentVolumeClaim,
		tagged(k8sProcessors.NewPersistentVolumeClaimHandlers)),
	newResource[*corev1.PersistentVolume](utilTypes.PersistentVolumeName, kubernetes.PersistentVolumeKind, utilTypes.PersistentVolumeGroup, utilTypes.PersistentVolumeVersion, orchestrator.K8sPersistentVolume,
		tagged(k8sProcessors.NewPersistentVolumeHandlers)),
	newResource[*policyv1.PodDisruptionBudget](utilTypes.PodDisruptionBudgetName, kubernetes.PodDisruptionBudgetKind, utilTypes.PodDisruptionBudgetGroup, utilTypes.PodDisruptionBudgetVersion, orchestrator.K8sPodDisruptionBudget,
		tagged(k8sProcessors.NewPodDisruptionBudgetHandlers)),
	newResource[*appsv1.ReplicaSet](utilTypes.ReplicaSetName, kubernetes.ReplicaSetKind, utilTypes.ReplicaSetGroup, utilTypes.ReplicaSetVersion, orchestrator.K8sReplicaSet,
		tagged(k8sProcessors.NewReplicaSetHandlers)),
	newResource[*rbacv1.RoleBinding](utilTypes.RoleBindingName, kubernetes.RoleBindingKind, utilTypes.RoleBindingGroup, utilTypes.RoleBindingVersion, orchestrator.K8sRoleBinding,
		tagged(k8sProcessors.NewRoleBindingHandlers)),
	newResource[*rbacv1.Role](utilTypes.RoleName, kubernetes.RoleKind, utilTypes.RoleGroup, utilTypes.RoleVersion, orchestrator.K8sRole,
		tagged(k8sProcessors.NewRoleHandlers)),
	newResource[*metav1.PartialObjectMetadata](utilTypes.SecretName, kubernetes.SecretKind, utilTypes.SecretGroup, utilTypes.SecretVersion, orchestrator.K8sSecret,
		handlers(k8sProcessors.NewSecretHandlers), manifestOnly(), unstable(), from(fromSecretMetadataFactory), withTransform(trimSecretMetadata, true)),
	newResource[*corev1.ServiceAccount](utilTypes.ServiceAccountName, kubernetes.ServiceAccountKind, utilTypes.ServiceAccountGroup, utilTypes.ServiceAccountVersion, orchestrator.K8sServiceAccount,
		tagged(k8sProcessors.NewServiceAccountHandlers)),
	newResource[*corev1.Service](utilTypes.ServiceName, kubernetes.ServiceKind, utilTypes.ServiceGroup, utilTypes.ServiceVersion, orchestrator.K8sService,
		tagged(k8sProcessors.NewServiceHandlers)),
	newResource[*appsv1.StatefulSet](utilTypes.StatefulSetName, kubernetes.StatefulSetKind, utilTypes.StatefulSetGroup, utilTypes.StatefulSetVersion, orchestrator.K8sStatefulSet,
		tagged(k8sProcessors.NewStatefulSetHandlers)),
	newResource[*storagev1.StorageClass](utilTypes.StorageClassName, kubernetes.StorageClassKind, utilTypes.StorageClassGroup, utilTypes.StorageClassVersion, orchestrator.K8sStorageClass,
		tagged(k8sProcessors.NewStorageClassHandlers)),
	newResource[*corev1.Pod](utilTypes.PodName, kubernetes.PodKind, utilTypes.PodGroup, utilTypes.PodVersion, orchestrator.K8sPod,
		podHandlers, noTerminatedResources(), from(fromUnassignedPodFactory)),
	custom(utilTypes.TerminatedPodName, func(deps Dependencies) collectors.K8sCollector {
		return NewTerminatedPodCollector(deps.Config, deps.Store, deps.Tagger)
	}),
	newResource[*vpav1.VerticalPodAutoscaler](utilTypes.VpaName, kubernetes.VerticalPodAutoscalerKind, utilTypes.VpaGroup, utilTypes.VpaVersion, orchestrator.K8sVerticalPodAutoscaler,
		tagged(k8sProcessors.NewVerticalPodAutoscalerHandlers), from(fromVPAFactory)),
	newResource[runtime.Object]("endpointslices", "EndpointSlice", "discovery.k8s.io", "v1", orchestrator.K8sEndpointSlice,
		handlers(newGenericResourceHandlers), manifestOnly(), generic(), from(fromDynamicFactory)),
}

// NewCRCollector creates a new collector for a Kubernetes custom resource.
func NewCRCollector(name string, groupVersion string) (*Collector, error) {
	gv, err := schema.ParseGroupVersion(groupVersion)
	if err != nil {
		return nil, err
	}
	// Users can lower the number of custom resources to collect, but not above our maximum.
	limit := min(pkgconfigsetup.Datadog().GetInt("orchestrator_explorer.custom_resources.max_count"), defaultMaximumCRDQuota)
	r := newResource[runtime.Object](name, "", gv.Group, gv.Version, orchestrator.K8sCR,
		handlers(newCRHandlers), manifestOnly(), unstable(), unbuffered(), from(fromDynamicFactory), withLimit(limit))
	return r.NewCollector(Dependencies{}).(*Collector), nil
}

// handlers returns handlers that need no dependency.
func handlers[H processors.Handlers](newHandlers func() H) func(Dependencies) processors.Handlers {
	return func(Dependencies) processors.Handlers { return newHandlers() }
}

// tagged returns handlers that need the tagger.
func tagged[H processors.Handlers](newHandlers func(tagger.Component) H) func(Dependencies) processors.Handlers {
	return func(deps Dependencies) processors.Handlers { return newHandlers(deps.Tagger) }
}

func newCRDHandlers() *k8sProcessors.CRDHandlers { return new(k8sProcessors.CRDHandlers) }

func newCRHandlers() *k8sProcessors.CRHandlers { return new(k8sProcessors.CRHandlers) }

func newGenericResourceHandlers() *k8sProcessors.CRHandlers {
	return &k8sProcessors.CRHandlers{IsGenericResource: true}
}

func podHandlers(deps Dependencies) processors.Handlers {
	return k8sProcessors.NewPodHandlers(deps.Config, deps.Store, deps.Tagger)
}

// fromTyped watches typed objects of a built-in resource.
func fromTyped(f *collectors.OrchestratorInformerFactory, gvr schema.GroupVersionResource) (cache.SharedIndexInformer, error) {
	informer, err := f.InformerFactory.ForResource(gvr)
	if err != nil {
		return nil, err
	}
	return informer.Informer(), nil
}

// fromUnassignedPodFactory watches the pods that are not scheduled yet; the node Agents collect the others.
func fromUnassignedPodFactory(f *collectors.OrchestratorInformerFactory, gvr schema.GroupVersionResource) (cache.SharedIndexInformer, error) {
	informer, err := f.UnassignedPodInformerFactory.ForResource(gvr)
	if err != nil {
		return nil, err
	}
	return informer.Informer(), nil
}

func fromHelmReleaseConfigMapFactory(f *collectors.OrchestratorInformerFactory, gvr schema.GroupVersionResource) (cache.SharedIndexInformer, error) {
	informer, err := f.HelmReleaseConfigMapInformerFactory.ForResource(gvr)
	if err != nil {
		return nil, err
	}
	return informer.Informer(), nil
}

func fromVPAFactory(f *collectors.OrchestratorInformerFactory, gvr schema.GroupVersionResource) (cache.SharedIndexInformer, error) {
	informer, err := f.VPAInformerFactory.ForResource(gvr)
	if err != nil {
		return nil, err
	}
	return informer.Informer(), nil
}

func fromCRDFactory(f *collectors.OrchestratorInformerFactory, gvr schema.GroupVersionResource) (cache.SharedIndexInformer, error) {
	informer, err := f.CRDInformerFactory.ForResource(gvr)
	if err != nil {
		return nil, err
	}
	return informer.Informer(), nil
}

func fromConfigMapMetadataFactory(f *collectors.OrchestratorInformerFactory, gvr schema.GroupVersionResource) (cache.SharedIndexInformer, error) {
	return f.ConfigMapMetadataInformerFactory.ForResource(gvr).Informer(), nil
}

func fromSecretMetadataFactory(f *collectors.OrchestratorInformerFactory, gvr schema.GroupVersionResource) (cache.SharedIndexInformer, error) {
	return f.SecretMetadataInformerFactory.ForResource(gvr).Informer(), nil
}

// fromDynamicFactory watches unstructured objects, for custom and generic resources.
func fromDynamicFactory(f *collectors.OrchestratorInformerFactory, gvr schema.GroupVersionResource) (cache.SharedIndexInformer, error) {
	return f.DynamicInformerFactory.ForResource(gvr).Informer(), nil
}

// trimConfigMapMetadata removes managed fields and sensitive annotations and labels before they are stored.
func trimConfigMapMetadata(obj interface{}) (interface{}, error) {
	if m, ok := obj.(*metav1.PartialObjectMetadata); ok {
		m.ManagedFields = nil
		redact.RemoveSensitiveAnnotationsAndLabels(m.Annotations, m.Labels)
	}
	return obj, nil
}

// trimHelmReleaseConfigMap removes managed fields and sensitive annotations and labels before they are stored.
func trimHelmReleaseConfigMap(obj interface{}) (interface{}, error) {
	if cm, ok := obj.(*corev1.ConfigMap); ok {
		cm.ManagedFields = nil
		redact.RemoveSensitiveAnnotationsAndLabels(cm.Annotations, cm.Labels)
	}
	return obj, nil
}

// trimSecretMetadata removes managed fields and sensitive annotations and labels before they are stored.
func trimSecretMetadata(obj interface{}) (interface{}, error) {
	if m, ok := obj.(*metav1.PartialObjectMetadata); ok {
		m.ManagedFields = nil
		for _, key := range redact.GetSensitiveAnnotationsAndLabels() {
			delete(m.Annotations, key)
			delete(m.Labels, key)
		}
	}
	return obj, nil
}

// NewCollectorVersions builds the collectors of the registry, grouped by collector name.
func NewCollectorVersions(deps Dependencies) []collectors.CollectorVersions {
	var cvs []collectors.CollectorVersions
	for i, r := range Registry {
		c := r.NewCollector(deps)
		if i > 0 && Registry[i-1].metadata.Name == r.metadata.Name {
			last := &cvs[len(cvs)-1]
			last.Collectors = append(last.Collectors, c)
			continue
		}
		cvs = append(cvs, collectors.NewCollectorVersions(c))
	}
	return cvs
}

// NewBuiltinCollector builds the registry collector with the given name and version.
func NewBuiltinCollector(name, version string, deps Dependencies) (collectors.K8sCollector, error) {
	for _, r := range Registry {
		if r.metadata.Name == name && (r.newCollector != nil || r.metadata.Version == version) {
			return r.NewCollector(deps), nil
		}
	}
	return nil, fmt.Errorf("no registry collector for %s version %s", name, version)
}
