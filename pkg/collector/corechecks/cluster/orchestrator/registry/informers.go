// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

package registry

import (
	"fmt"
	"sync"
	"time"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	vpav1 "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/apis/autoscaling.k8s.io/v1"
	vpai "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/client/informers/externalversions"
	"k8s.io/client-go/dynamic/dynamicinformer"
	"k8s.io/client-go/informers"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/metadata/metadatainformer"
	"k8s.io/client-go/tools/cache"

	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/collectors"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/collectors/sources"
	utilTypes "github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/util"
	"github.com/DataDog/datadog-agent/pkg/redact"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

const (
	// HelmReleaseLabelSelector selects the ConfigMaps Helm uses to store releases.
	HelmReleaseLabelSelector = "owner=helm"
	// NonHelmReleaseLabelSelector excludes the ConfigMaps Helm uses to store releases.
	NonHelmReleaseLabelSelector = "owner!=helm"
)

// typedInformer returns the informer of a resource from the typed informer factory. It is the default informer.
func typedInformer(f *collectors.OrchestratorInformerFactory, gvr schema.GroupVersionResource) (cache.SharedIndexInformer, error) {
	return informerIn(typedInformers(f.InformerFactory), gvr)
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

// newDynamicInformer returns a new informer of a version of the resource, on the dynamic client, or on the metadata
// client for a metadata-only resource, with the selectors of the resource.
func (r Resource) newDynamicInformer(clients collectors.InformerClients, gvr schema.GroupVersionResource, namespace string, resync time.Duration) cache.SharedIndexInformer {
	watch := r.Watch
	tweak := func(options *metav1.ListOptions) {
		options.LabelSelector = watch.LabelSelector
		options.FieldSelector = watch.FieldSelector
	}
	var informer cache.SharedIndexInformer
	if watch.MetadataOnly {
		informer = metadatainformer.NewFilteredMetadataInformer(clients.Metadata, gvr, namespace, resync, cache.Indexers{}, tweak).Informer()
	} else {
		informer = dynamicinformer.NewFilteredDynamicInformer(clients.Dynamic, gvr, namespace, resync, cache.Indexers{}, tweak).Informer()
	}
	if err := informer.SetTransform(r.legacyTransform()); err != nil {
		log.Warnf("Failed to set the transform of the informer of %s: %s", gvr, err)
	}
	return informer
}

// sharedInformer returns the informer of the shared set that watches a version of the resource. A cluster-scoped
// resource ignores the namespace of the check.
func (r Resource) sharedInformer(s *collectors.SharedInformers, gvr schema.GroupVersionResource) cache.SharedIndexInformer {
	namespace := s.Namespace
	if r.ClusterScoped {
		namespace = metav1.NamespaceAll
	}
	key := collectors.SharedInformerKey{GVR: gvr, Namespace: namespace, LabelSelector: r.Watch.LabelSelector, FieldSelector: r.Watch.FieldSelector, MetadataOnly: r.Watch.MetadataOnly}
	return s.Informer(key, func() cache.SharedIndexInformer { return r.newDynamicInformer(s.Clients, gvr, namespace, s.Resync) })
}

// legacyTransform returns the transform of a dynamic or metadata informer, so that it stores the objects like the
// typed informer of the existing pipeline: as their Go type when the resource has a processor, and trimmed the same
// way. Remove it with the existing pipeline.
func (r Resource) legacyTransform() cache.TransformFunc {
	typed := r.NewProcessor != nil && !r.Watch.MetadataOnly
	trim := r.legacyTrim()
	return func(obj interface{}) (interface{}, error) {
		if typed {
			converted, err := toTyped(obj)
			if err != nil {
				// An error would stop the informer, so the object stays unstructured, which the processors of the
				// existing pipeline fail on.
				log.Warnf("Unable to convert an object of %s to its Go type: %v", r.Resource, err)
			} else {
				obj = converted
			}
		}
		if trim == nil {
			return obj, nil
		}
		return trim(obj)
	}
}

// legacyTrim returns the transform that the informer of the existing pipeline sets for the resource, if any.
func (r Resource) legacyTrim() cache.TransformFunc {
	switch {
	case r.Group == utilTypes.SecretGroup && r.Resource == utilTypes.SecretName:
		return trimSecretMetadata
	case r.Watch.MetadataOnly, r.Watch.LabelSelector == HelmReleaseLabelSelector:
		return trimMetadata
	}
	return nil
}

// typedScheme has the Go types of the built-in resources that the check collects. It is built on first use, so that a
// check with the existing pipeline does not hold it.
var typedScheme = sync.OnceValue(newTypedScheme)

func newTypedScheme() *runtime.Scheme {
	scheme := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(apiextensionsv1.AddToScheme(scheme))
	utilruntime.Must(vpav1.AddToScheme(scheme))
	return scheme
}

// toTyped converts an unstructured object to its Go type, without type metadata like the objects of a typed informer.
// An object without a Go type, like a custom resource, stays unstructured.
func toTyped(obj interface{}) (interface{}, error) {
	u, ok := obj.(*unstructured.Unstructured)
	if !ok || !typedScheme().Recognizes(u.GroupVersionKind()) {
		return obj, nil
	}
	typed, err := typedScheme().New(u.GroupVersionKind())
	if err != nil {
		return nil, err
	}
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, typed); err != nil {
		return nil, err
	}
	typed.GetObjectKind().SetGroupVersionKind(schema.GroupVersionKind{})
	return typed, nil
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
