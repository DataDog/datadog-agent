// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

package registry

import (
	"fmt"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	vpai "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/client/informers/externalversions"
	"k8s.io/client-go/dynamic/dynamicinformer"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/tools/cache"

	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/collectors"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/collectors/sources"
	utilTypes "github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/util"
	"github.com/DataDog/datadog-agent/pkg/redact"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes/sharedinformers"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

const (
	// HelmReleaseLabelSelector selects the ConfigMaps Helm uses to store releases.
	HelmReleaseLabelSelector = "owner=helm"
	// NonHelmReleaseLabelSelector excludes the ConfigMaps Helm uses to store releases.
	NonHelmReleaseLabelSelector = "owner!=helm"
	// UnassignedPodsFieldSelector selects the pods that are not scheduled yet.
	UnassignedPodsFieldSelector = "spec.nodeName="
)

// typedInformer returns the informer of a resource from the typed informer factory. It is the default informer.
func typedInformer(f *collectors.OrchestratorInformerFactory, gvr schema.GroupVersionResource) (cache.SharedIndexInformer, error) {
	if informer, ok, err := sharedInformer(f, sharedinformers.Key{GVR: gvr}); ok || err != nil {
		return informer, err
	}
	return informerIn(typedInformers(f.InformerFactory), gvr)
}

// sharedInformer returns the process-wide informer of a key, when the check shares its informers and the key can be
// shared.
func sharedInformer(f *collectors.OrchestratorInformerFactory, key sharedinformers.Key) (cache.SharedIndexInformer, bool, error) {
	if f.Shared == nil {
		return nil, false, nil
	}
	return f.Shared.Informer(key)
}

// dynamicInformer returns the informer of a resource from the dynamic informer factory, which stores unstructured
// objects.
func dynamicInformer(f *collectors.OrchestratorInformerFactory, gvr schema.GroupVersionResource, clusterScoped bool) (cache.SharedIndexInformer, error) {
	return dynamicFactory(f, clusterScoped).ForResource(gvr).Informer(), nil
}

// dynamicFactory returns the dynamic informer factory of a resource: a cluster-scoped resource ignores the namespace
// of the check.
func dynamicFactory(f *collectors.OrchestratorInformerFactory, clusterScoped bool) dynamicinformer.DynamicSharedInformerFactory {
	if clusterScoped && f.ClusterDynamicInformerFactory != nil {
		return f.ClusterDynamicInformerFactory
	}
	return f.DynamicInformerFactory
}

// crdInformer uses ForResource because the CRD factory only has the informers of one group.
func crdInformer(f *collectors.OrchestratorInformerFactory, gvr schema.GroupVersionResource) (cache.SharedIndexInformer, error) {
	return informerOf(f.CRDInformerFactory.ForResource(gvr))
}

func vpaInformer(f *collectors.OrchestratorInformerFactory, gvr schema.GroupVersionResource) (cache.SharedIndexInformer, error) {
	return informerIn(vpaInformers(f.VPAInformerFactory), gvr)
}

// unassignedPodInformer watches the pods that are not scheduled yet.
func unassignedPodInformer(f *collectors.OrchestratorInformerFactory, gvr schema.GroupVersionResource) (cache.SharedIndexInformer, error) {
	if informer, ok, err := sharedInformer(f, sharedinformers.Key{GVR: gvr, FieldSelector: UnassignedPodsFieldSelector}); ok || err != nil {
		return informer, err
	}
	return informerIn(typedInformers(f.UnassignedPodInformerFactory), gvr)
}

// podDeletionSource reports the deleted pods without storing the pods, because an informer would store every pod of
// the cluster.
func podDeletionSource(rcfg *collectors.CollectorRunConfig) sources.EventSource {
	return sources.NewPodDeletionSource(rcfg.APIClient.Cl, rcfg.Namespace)
}

// genericInformer is the informer of a resource that a typed informer factory returns.
type genericInformer interface {
	Informer() cache.SharedIndexInformer
}

// informerOf returns the shared informer of a generic informer.
func informerOf(informer genericInformer, err error) (cache.SharedIndexInformer, error) {
	if err != nil {
		return nil, err
	}
	return informer.Informer(), nil
}

// helmReleaseConfigMapInformer watches the ConfigMaps that Helm uses to store releases.
func helmReleaseConfigMapInformer(f *collectors.OrchestratorInformerFactory, gvr schema.GroupVersionResource) (cache.SharedIndexInformer, error) {
	informer, err := informerIn(typedInformers(f.HelmReleaseConfigMapInformerFactory), gvr)
	if err != nil {
		return nil, err
	}
	return withTransform(informer, trimMetadata, false)
}

func configMapMetadataInformer(f *collectors.OrchestratorInformerFactory, gvr schema.GroupVersionResource) (cache.SharedIndexInformer, error) {
	return withTransform(f.ConfigMapMetadataInformerFactory.ForResource(gvr).Informer(), trimMetadata, false)
}

// secretMetadataInformer fails when it cannot trim objects, so that the collector never sends sensitive metadata.
func secretMetadataInformer(f *collectors.OrchestratorInformerFactory, gvr schema.GroupVersionResource) (cache.SharedIndexInformer, error) {
	return withTransform(f.SecretMetadataInformerFactory.ForResource(gvr).Informer(), trimSecretMetadata, true)
}

// withTransform trims objects before the informer stores them. A transform can only be set before the informer starts,
// so a shared informer may already have one.
func withTransform(informer cache.SharedIndexInformer, transform cache.TransformFunc, required bool) (cache.SharedIndexInformer, error) {
	if err := informer.SetTransform(transform); err != nil {
		if required {
			return nil, fmt.Errorf("unable to set the transform, the collection is disabled: %w", err)
		}
		log.Debugf("Unable to set the informer transform: %v", err)
	}
	return informer, nil
}

// trimMetadata removes managed fields and sensitive annotations and labels before they are stored.
func trimMetadata(obj interface{}) (interface{}, error) {
	if m, err := meta.Accessor(obj); err == nil {
		m.SetManagedFields(nil)
		redact.RemoveSensitiveAnnotationsAndLabels(m.GetAnnotations(), m.GetLabels())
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

// typedInformers returns the informer of each built-in resource that a typed informer factory watches. It names each
// informer instead of calling ForResource, which would link every informer of client-go into the binaries that link
// the check.
func typedInformers(f informers.SharedInformerFactory) map[schema.GroupVersionResource]func() cache.SharedIndexInformer {
	return map[schema.GroupVersionResource]func() cache.SharedIndexInformer{
		gvr(utilTypes.ClusterRoleBindingGroup, utilTypes.ClusterRoleBindingVersion, utilTypes.ClusterRoleBindingName):          f.Rbac().V1().ClusterRoleBindings().Informer,
		gvr(utilTypes.ClusterRoleGroup, utilTypes.ClusterRoleVersion, utilTypes.ClusterRoleName):                               f.Rbac().V1().ClusterRoles().Informer,
		gvr(utilTypes.ConfigMapGroup, utilTypes.ConfigMapVersion, utilTypes.ConfigMapName):                                     f.Core().V1().ConfigMaps().Informer,
		gvr(utilTypes.CronJobGroup, utilTypes.CronJobVersionV1, utilTypes.CronJobName):                                         f.Batch().V1().CronJobs().Informer,
		gvr(utilTypes.CronJobGroup, utilTypes.CronJobVersionV1Beta1, utilTypes.CronJobName):                                    f.Batch().V1beta1().CronJobs().Informer,
		gvr(utilTypes.DaemonSetGroup, utilTypes.DaemonSetVersion, utilTypes.DaemonSetName):                                     f.Apps().V1().DaemonSets().Informer,
		gvr(utilTypes.DeploymentGroup, utilTypes.DeploymentVersion, utilTypes.DeploymentName):                                  f.Apps().V1().Deployments().Informer,
		gvr(utilTypes.HpaGroup, utilTypes.HpaVersion, utilTypes.HpaName):                                                       f.Autoscaling().V2().HorizontalPodAutoscalers().Informer,
		gvr(utilTypes.IngressGroup, utilTypes.IngressVersion, utilTypes.IngressName):                                           f.Networking().V1().Ingresses().Informer,
		gvr(utilTypes.JobGroup, utilTypes.JobVersion, utilTypes.JobName):                                                       f.Batch().V1().Jobs().Informer,
		gvr(utilTypes.LimitRangeGroup, utilTypes.LimitRangeVersion, utilTypes.LimitRangeName):                                  f.Core().V1().LimitRanges().Informer,
		gvr(utilTypes.NamespaceGroup, utilTypes.NamespaceVersion, utilTypes.NamespaceName):                                     f.Core().V1().Namespaces().Informer,
		gvr(utilTypes.NetworkPolicyGroup, utilTypes.NetworkPolicyVersion, utilTypes.NetworkPolicyName):                         f.Networking().V1().NetworkPolicies().Informer,
		gvr(utilTypes.NodeGroup, utilTypes.NodeVersion, utilTypes.NodeName):                                                    f.Core().V1().Nodes().Informer,
		gvr(utilTypes.PersistentVolumeClaimGroup, utilTypes.PersistentVolumeClaimVersion, utilTypes.PersistentVolumeClaimName): f.Core().V1().PersistentVolumeClaims().Informer,
		gvr(utilTypes.PersistentVolumeGroup, utilTypes.PersistentVolumeVersion, utilTypes.PersistentVolumeName):                f.Core().V1().PersistentVolumes().Informer,
		gvr(utilTypes.PodDisruptionBudgetGroup, utilTypes.PodDisruptionBudgetVersion, utilTypes.PodDisruptionBudgetName):       f.Policy().V1().PodDisruptionBudgets().Informer,
		gvr(utilTypes.PodGroup, utilTypes.PodVersion, utilTypes.PodName):                                                       f.Core().V1().Pods().Informer,
		gvr(utilTypes.ReplicaSetGroup, utilTypes.ReplicaSetVersion, utilTypes.ReplicaSetName):                                  f.Apps().V1().ReplicaSets().Informer,
		gvr(utilTypes.RoleBindingGroup, utilTypes.RoleBindingVersion, utilTypes.RoleBindingName):                               f.Rbac().V1().RoleBindings().Informer,
		gvr(utilTypes.RoleGroup, utilTypes.RoleVersion, utilTypes.RoleName):                                                    f.Rbac().V1().Roles().Informer,
		gvr(utilTypes.ServiceAccountGroup, utilTypes.ServiceAccountVersion, utilTypes.ServiceAccountName):                      f.Core().V1().ServiceAccounts().Informer,
		gvr(utilTypes.ServiceGroup, utilTypes.ServiceVersion, utilTypes.ServiceName):                                           f.Core().V1().Services().Informer,
		gvr(utilTypes.StatefulSetGroup, utilTypes.StatefulSetVersion, utilTypes.StatefulSetName):                               f.Apps().V1().StatefulSets().Informer,
		gvr(utilTypes.StorageClassGroup, utilTypes.StorageClassVersion, utilTypes.StorageClassName):                            f.Storage().V1().StorageClasses().Informer,
	}
}

// vpaInformers returns the informer of each version of the VerticalPodAutoscaler that the check collects.
func vpaInformers(f vpai.SharedInformerFactory) map[schema.GroupVersionResource]func() cache.SharedIndexInformer {
	return map[schema.GroupVersionResource]func() cache.SharedIndexInformer{
		gvr(utilTypes.VpaGroup, utilTypes.VpaVersion, utilTypes.VpaName): f.Autoscaling().V1().VerticalPodAutoscalers().Informer,
	}
}

// informerIn returns the informer of a resource from a table, with the error ForResource returns for a resource the
// factory does not watch.
func informerIn(table map[schema.GroupVersionResource]func() cache.SharedIndexInformer, resource schema.GroupVersionResource) (cache.SharedIndexInformer, error) {
	informer, ok := table[resource]
	if !ok {
		return nil, fmt.Errorf("no informer found for %v", resource)
	}
	return informer(), nil
}

func gvr(group, version, resource string) schema.GroupVersionResource {
	return schema.GroupVersionResource{Group: group, Version: version, Resource: resource}
}
