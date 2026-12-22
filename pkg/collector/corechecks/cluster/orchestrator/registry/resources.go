// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

package registry

import (
	k8sProcessors "github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/processors/k8s"
	utilTypes "github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/util"
	"github.com/DataDog/datadog-agent/pkg/orchestrator"
)

// resourceRegistry lists the resources in the order of the collector inventory. A kind that only sends its manifest
// needs one entry with its payload type, group, resource and version; TestResourceCollectors requires a test object.
func resourceRegistry() []Resource {
	return []Resource{
		// Built-in resources
		resource(orchestrator.K8sCluster, "", utilTypes.ClusterName, "", watching(utilTypes.NodeGroup, utilTypes.NodeVersion, utilTypes.NodeName), withCustomProcessor(k8sProcessors.NewClusterProcessor), derivedFrom(ClusterKind, utilTypes.NodeGroup, utilTypes.NodeVersion, utilTypes.NodeName), withoutDeletions()),
		resource(orchestrator.K8sCRD, utilTypes.CrdGroup, utilTypes.CrdName, utilTypes.CrdVersion, withPlainHandlers(k8sProcessors.NewCRDHandlers), withInformer(crdInformer), manifestOnly(), withoutManifestBuffer()),
		resource(orchestrator.K8sClusterRoleBinding, utilTypes.ClusterRoleBindingGroup, utilTypes.ClusterRoleBindingName, utilTypes.ClusterRoleBindingVersion, withHandlers(k8sProcessors.NewClusterRoleBindingHandlers)),
		resource(orchestrator.K8sClusterRole, utilTypes.ClusterRoleGroup, utilTypes.ClusterRoleName, utilTypes.ClusterRoleVersion, withHandlers(k8sProcessors.NewClusterRoleHandlers)),
		resource(orchestrator.K8sConfigMap, utilTypes.ConfigMapGroup, utilTypes.ConfigMapName, utilTypes.ConfigMapVersion, withPlainHandlers(k8sProcessors.NewConfigMapHandlers), withInformer(configMapMetadataInformer), manifestOnly(), enabledBy(never)),
		resource(orchestrator.K8sCronJob, utilTypes.CronJobGroup, utilTypes.CronJobName, utilTypes.CronJobVersionV1, withHandlerFunc(cronJobHandlers), withExtraVersions(utilTypes.CronJobVersionV1Beta1)),
		resource(orchestrator.K8sDaemonSet, utilTypes.DaemonSetGroup, utilTypes.DaemonSetName, utilTypes.DaemonSetVersion, withHandlers(k8sProcessors.NewDaemonSetHandlers)),
		resource(orchestrator.K8sDeployment, utilTypes.DeploymentGroup, utilTypes.DeploymentName, utilTypes.DeploymentVersion, withHandlers(k8sProcessors.NewDeploymentHandlers)),
		// Helm stores its releases in ConfigMaps, which this entry watches with its own label selector.
		resource(orchestrator.K8sConfigMap, utilTypes.ConfigMapGroup, utilTypes.HelmReleaseConfigMapName, utilTypes.ConfigMapVersion, watching(utilTypes.ConfigMapGroup, utilTypes.ConfigMapVersion, utilTypes.ConfigMapName), withPlainHandlers(k8sProcessors.NewHelmReleaseConfigMapHandlers), withInformer(helmReleaseConfigMapInformer), manifestOnly(), enabledBy(setting("orchestrator_explorer.helm_releases.configmaps.enabled")), addedWith(utilTypes.ConfigMapName), withoutManifestBuffer(), withMaxMessageBytes("orchestrator_explorer.helm_releases.configmaps.max_message_bytes")),
		resource(orchestrator.K8sHorizontalPodAutoscaler, utilTypes.HpaGroup, utilTypes.HpaName, utilTypes.HpaVersion, withHandlers(k8sProcessors.NewHorizontalPodAutoscalerHandlers)),
		resource(orchestrator.K8sIngress, utilTypes.IngressGroup, utilTypes.IngressName, utilTypes.IngressVersion, withHandlers(k8sProcessors.NewIngressHandlers)),
		resource(orchestrator.K8sJob, utilTypes.JobGroup, utilTypes.JobName, utilTypes.JobVersion, withHandlers(k8sProcessors.NewJobHandlers)),
		resource(orchestrator.K8sLimitRange, utilTypes.LimitRangeGroup, utilTypes.LimitRangeName, utilTypes.LimitRangeVersion, withHandlers(k8sProcessors.NewLimitRangeHandlers)),
		resource(orchestrator.K8sNamespace, utilTypes.NamespaceGroup, utilTypes.NamespaceName, utilTypes.NamespaceVersion, withHandlers(k8sProcessors.NewNamespaceHandlers)),
		resource(orchestrator.K8sNetworkPolicy, utilTypes.NetworkPolicyGroup, utilTypes.NetworkPolicyName, utilTypes.NetworkPolicyVersion, withHandlers(k8sProcessors.NewNetworkPolicyHandlers)),
		resource(orchestrator.K8sNode, utilTypes.NodeGroup, utilTypes.NodeName, utilTypes.NodeVersion, withHandlers(k8sProcessors.NewNodeHandlers)),
		resource(orchestrator.K8sPersistentVolumeClaim, utilTypes.PersistentVolumeClaimGroup, utilTypes.PersistentVolumeClaimName, utilTypes.PersistentVolumeClaimVersion, withHandlers(k8sProcessors.NewPersistentVolumeClaimHandlers)),
		resource(orchestrator.K8sPersistentVolume, utilTypes.PersistentVolumeGroup, utilTypes.PersistentVolumeName, utilTypes.PersistentVolumeVersion, withHandlers(k8sProcessors.NewPersistentVolumeHandlers)),
		resource(orchestrator.K8sPodDisruptionBudget, utilTypes.PodDisruptionBudgetGroup, utilTypes.PodDisruptionBudgetName, utilTypes.PodDisruptionBudgetVersion, withHandlers(k8sProcessors.NewPodDisruptionBudgetHandlers)),
		resource(orchestrator.K8sReplicaSet, utilTypes.ReplicaSetGroup, utilTypes.ReplicaSetName, utilTypes.ReplicaSetVersion, withHandlers(k8sProcessors.NewReplicaSetHandlers)),
		resource(orchestrator.K8sRoleBinding, utilTypes.RoleBindingGroup, utilTypes.RoleBindingName, utilTypes.RoleBindingVersion, withHandlers(k8sProcessors.NewRoleBindingHandlers)),
		resource(orchestrator.K8sRole, utilTypes.RoleGroup, utilTypes.RoleName, utilTypes.RoleVersion, withHandlers(k8sProcessors.NewRoleHandlers)),
		resource(orchestrator.K8sSecret, utilTypes.SecretGroup, utilTypes.SecretName, utilTypes.SecretVersion, withPlainHandlers(k8sProcessors.NewSecretHandlers), withInformer(secretMetadataInformer), manifestOnly(), enabledBy(never)),
		resource(orchestrator.K8sServiceAccount, utilTypes.ServiceAccountGroup, utilTypes.ServiceAccountName, utilTypes.ServiceAccountVersion, withHandlers(k8sProcessors.NewServiceAccountHandlers)),
		resource(orchestrator.K8sService, utilTypes.ServiceGroup, utilTypes.ServiceName, utilTypes.ServiceVersion, withHandlers(k8sProcessors.NewServiceHandlers)),
		resource(orchestrator.K8sStatefulSet, utilTypes.StatefulSetGroup, utilTypes.StatefulSetName, utilTypes.StatefulSetVersion, withHandlers(k8sProcessors.NewStatefulSetHandlers)),
		resource(orchestrator.K8sStorageClass, utilTypes.StorageClassGroup, utilTypes.StorageClassName, utilTypes.StorageClassVersion, withHandlers(k8sProcessors.NewStorageClassHandlers)),
		// The Cluster Agent only collects unassigned pods. The node Agents collect the others.
		resource(orchestrator.K8sPod, utilTypes.PodGroup, utilTypes.PodName, utilTypes.PodVersion, withHandlerFunc(podHandlers), withInformer(unassignedPodInformer), withDeletions(podDeletionSource)),
		resource(orchestrator.K8sPod, utilTypes.PodGroup, utilTypes.TerminatedPodName, utilTypes.PodVersion, watching(utilTypes.PodGroup, utilTypes.PodVersion, utilTypes.PodName), withEventSource(podDeletionSource), withHandlerFunc(podHandlers), enabledBy(setting("orchestrator_explorer.terminated_pods.enabled")), addedWith(utilTypes.PodName)),
		resource(orchestrator.K8sVerticalPodAutoscaler, utilTypes.VpaGroup, utilTypes.VpaName, utilTypes.VpaVersion, withHandlers(k8sProcessors.NewVerticalPodAutoscalerHandlers), withInformer(vpaInformer)),
		resource(orchestrator.K8sEndpointSlice, "discovery.k8s.io", "endpointslices", "v1"),
		resource(orchestrator.K8sValidatingWebhookConfiguration, utilTypes.ValidatingWebhookConfigurationGroup, utilTypes.ValidatingWebhookConfigurationName, utilTypes.ValidatingWebhookConfigurationVersion, enabledBy(never)),
		resource(orchestrator.K8sMutatingWebhookConfiguration, utilTypes.MutatingWebhookConfigurationGroup, utilTypes.MutatingWebhookConfigurationName, utilTypes.MutatingWebhookConfigurationVersion, enabledBy(never)),

		// Datadog resources
		resource(orchestrator.K8sCR, DatadogAPIGroup, "datadogslos", "v1alpha1", enabledBy(ootbEnabled)),
		resource(orchestrator.K8sCR, DatadogAPIGroup, "datadogdashboards", "v1alpha1", enabledBy(ootbEnabled)),
		resource(orchestrator.K8sCR, DatadogAPIGroup, "datadogagentprofiles", "v1alpha1", enabledBy(ootbEnabled)),
		resource(orchestrator.K8sCR, DatadogAPIGroup, "datadogmonitors", "v1alpha1", enabledBy(ootbEnabled)),
		resource(orchestrator.K8sCR, DatadogAPIGroup, "datadogmetrics", "v1alpha1", enabledBy(ootbEnabled)),
		resource(orchestrator.K8sCR, DatadogAPIGroup, "datadogpodautoscalers", "v1alpha2", enabledBy(ootbEnabled)),
		resource(orchestrator.K8sCR, DatadogAPIGroup, "datadogpodautoscalerclusterprofiles", "v1alpha2", enabledBy(ootbEnabled)),
		resource(orchestrator.K8sCR, DatadogAPIGroup, "datadogagents", "v2alpha1", enabledBy(ootbEnabled)),
		resource(orchestrator.K8sCR, DatadogAPIGroup, "datadoginstrumentations", "v1alpha1", enabledBy(ootbEnabled)),
		resource(orchestrator.K8sCR, DatadogAPIGroup, "datadoggenericresources", "v1alpha1", enabledBy(ootbEnabled)),

		// Argo resources
		resource(orchestrator.K8sCR, ArgoAPIGroup, "rollouts", "v1alpha1", enabledBy(ootbEnabled)),
		resource(orchestrator.K8sCR, ArgoAPIGroup, "applications", "v1alpha1", enabledBy(ootbEnabled)),
		resource(orchestrator.K8sCR, ArgoAPIGroup, "applicationsets", "v1alpha1", enabledBy(ootbEnabled)),
		// appprojects also exists, but unclear if they are need for resource location identification.

		// Flux resources
		resource(orchestrator.K8sCR, FluxAPIGroup, "buckets", "v1", enabledBy(ootbEnabled)),
		resource(orchestrator.K8sCR, FluxAPIGroup, "helmcharts", "v1", enabledBy(ootbEnabled)),
		resource(orchestrator.K8sCR, FluxAPIGroup, "externalartifacts", "v1", enabledBy(ootbEnabled)),
		resource(orchestrator.K8sCR, FluxAPIGroup, "gitrepositories", "v1", enabledBy(ootbEnabled)),
		resource(orchestrator.K8sCR, FluxAPIGroup, "helmrepositories", "v1", enabledBy(ootbEnabled)),
		resource(orchestrator.K8sCR, FluxAPIGroup, "ocirepositories", "v1", enabledBy(ootbEnabled)),
		resource(orchestrator.K8sCR, FluxKustomizeAPIGroup, "kustomizations", "v1", enabledBy(ootbEnabled)),

		// Karpenter resources (empty resource = all resources in group)
		resource(orchestrator.K8sCR, KarpenterAPIGroup, "", "v1", enabledBy(ootbEnabled)),
		resource(orchestrator.K8sCR, KarpenterAWSAPIGroup, "", "v1", enabledBy(ootbEnabled)),
		resource(orchestrator.K8sCR, KarpenterAzureAPIGroup, "", "v1beta1", enabledBy(ootbEnabled)),

		// EKS Auto Mode resources (for now only nodeclasses, but we can easily add more in the future if needed)
		resource(orchestrator.K8sCR, EKSAPIGroup, "nodeclasses", "v1", enabledBy(ootbEnabled), withExtraVersions("v1beta1")),

		// Dynamo resources
		resource(orchestrator.K8sCR, DynamoAPIGroup, "dynamocheckpoints", "v1alpha1", enabledBy(ootbEnabled)),
		resource(orchestrator.K8sCR, DynamoAPIGroup, "dynamocomponentdeployments", "v1beta1", enabledBy(ootbEnabled), withExtraVersions("v1alpha1")),
		resource(orchestrator.K8sCR, DynamoAPIGroup, "dynamographdeploymentrequests", "v1beta1", enabledBy(ootbEnabled), withExtraVersions("v1alpha1")),
		resource(orchestrator.K8sCR, DynamoAPIGroup, "dynamographdeployments", "v1beta1", enabledBy(ootbEnabled), withExtraVersions("v1alpha1")),
		resource(orchestrator.K8sCR, DynamoAPIGroup, "dynamographdeploymentscalingadapters", "v1beta1", enabledBy(ootbEnabled), withExtraVersions("v1alpha1")),
		resource(orchestrator.K8sCR, DynamoAPIGroup, "dynamomodels", "v1alpha1", enabledBy(ootbEnabled)),
		resource(orchestrator.K8sCR, DynamoAPIGroup, "dynamoworkermetadatas", "v1alpha1", enabledBy(ootbEnabled)),

		// KubeRay resources
		resource(orchestrator.K8sCR, KubeRayAPIGroup, "rayclusters", "v1", enabledBy(ootbEnabled), withExtraVersions("v1alpha1")),
		resource(orchestrator.K8sCR, KubeRayAPIGroup, "raycronjobs", "v1", enabledBy(ootbEnabled)),
		resource(orchestrator.K8sCR, KubeRayAPIGroup, "rayjobs", "v1", enabledBy(ootbEnabled), withExtraVersions("v1alpha1")),
		resource(orchestrator.K8sCR, KubeRayAPIGroup, "rayservices", "v1", enabledBy(ootbEnabled), withExtraVersions("v1alpha1")),

		// KubeAI resources
		resource(orchestrator.K8sCR, KubeAIAPIGroup, "models", "v1", enabledBy(ootbEnabled)),

		// Dynamic Resource Allocation resources link a pod to the devices that it uses, like the UUID and model of a GPU.
		// Only v1 is collected: earlier versions describe the devices differently. There is a ResourceSlice for each
		// node and driver: a run that lists more than the custom resource quota sends none of them.
		resource(orchestrator.K8sCR, DRAAPIGroup, "resourceclaims", "v1", enabledBy(ootbEnabled)),
		resource(orchestrator.K8sCR, DRAAPIGroup, "resourceslices", "v1", enabledBy(ootbEnabled)),
		resource(orchestrator.K8sCR, DRAAPIGroup, "deviceclasses", "v1", enabledBy(ootbEnabled)),

		// KServe resources
		resource(orchestrator.K8sCR, KServeAPIGroup, "clusterstoragecontainers", "v1alpha1", enabledBy(ootbEnabled)),
		resource(orchestrator.K8sCR, KServeAPIGroup, "llminferenceserviceconfigs", "v1alpha2", enabledBy(ootbEnabled), withExtraVersions("v1alpha1")),
		resource(orchestrator.K8sCR, KServeAPIGroup, "llminferenceservices", "v1alpha2", enabledBy(ootbEnabled), withExtraVersions("v1alpha1")),
		resource(orchestrator.K8sCR, KServeAPIGroup, "localmodelcaches", "v1alpha1", enabledBy(ootbEnabled)),
		resource(orchestrator.K8sCR, KServeAPIGroup, "localmodelnamespacecaches", "v1alpha1", enabledBy(ootbEnabled)),
		resource(orchestrator.K8sCR, KServeAPIGroup, "localmodelnodegroups", "v1alpha1", enabledBy(ootbEnabled)),
		resource(orchestrator.K8sCR, KServeAPIGroup, "localmodelnodes", "v1alpha1", enabledBy(ootbEnabled)),
		resource(orchestrator.K8sCR, KServeAPIGroup, "clusterservingruntimes", "v1alpha1", enabledBy(ootbEnabled)),
		resource(orchestrator.K8sCR, KServeAPIGroup, "inferencegraphs", "v1alpha1", enabledBy(ootbEnabled)),
		resource(orchestrator.K8sCR, KServeAPIGroup, "inferenceservices", "v1beta1", enabledBy(ootbEnabled)),
		resource(orchestrator.K8sCR, KServeAPIGroup, "servingruntimes", "v1alpha1", enabledBy(ootbEnabled)),
		resource(orchestrator.K8sCR, KServeAPIGroup, "trainedmodels", "v1alpha1", enabledBy(ootbEnabled)),

		// Gateway API Inference Extension resources
		resource(orchestrator.K8sCR, GAIEAPIGroup, "inferencepools", "v1", enabledBy(ootbEnabled)),

		// Gateway API resources
		resource(orchestrator.K8sCR, GatewayAPIGroup, "gateways", "v1", enabledBy(gatewayAPIEnabled), withExtraVersions("v1beta1")),
		resource(orchestrator.K8sCR, GatewayAPIGroup, "httproutes", "v1", enabledBy(gatewayAPIEnabled), withExtraVersions("v1beta1")),
		resource(orchestrator.K8sCR, GatewayAPIGroup, "grpcroutes", "v1", enabledBy(gatewayAPIEnabled), withExtraVersions("v1alpha2")),
		resource(orchestrator.K8sCR, GatewayAPIGroup, "tlsroutes", "v1alpha2", enabledBy(gatewayAPIEnabled)),
		resource(orchestrator.K8sCR, GatewayAPIGroup, "listenersets", "v1alpha1", enabledBy(gatewayAPIEnabled)),

		// Service mesh — Istio (resource-specific to avoid over-collection)
		resource(orchestrator.K8sCR, IstioNetworkingAPIGroup, "virtualservices", "v1", enabledBy(serviceMeshEnabled), withExtraVersions("v1beta1", "v1alpha3")),
		resource(orchestrator.K8sCR, IstioNetworkingAPIGroup, "gateways", "v1", enabledBy(serviceMeshEnabled), withExtraVersions("v1beta1", "v1alpha3")),
		resource(orchestrator.K8sCR, IstioNetworkingAPIGroup, "destinationrules", "v1", enabledBy(serviceMeshEnabled), withExtraVersions("v1beta1", "v1alpha3")),
		resource(orchestrator.K8sCR, IstioNetworkingAPIGroup, "serviceentries", "v1", enabledBy(serviceMeshEnabled), withExtraVersions("v1beta1", "v1alpha3")),
		resource(orchestrator.K8sCR, IstioNetworkingAPIGroup, "sidecars", "v1", enabledBy(serviceMeshEnabled), withExtraVersions("v1beta1", "v1alpha3")),

		// Service mesh — other vendors (group-level, empty resource = all resources in group)
		resource(orchestrator.K8sCR, EnvoyGatewayAPIGroup, "", "v1alpha1", enabledBy(serviceMeshEnabled)),
		resource(orchestrator.K8sCR, TraefikLegacyAPIGroup, "", "v1alpha1", enabledBy(serviceMeshEnabled)),
		resource(orchestrator.K8sCR, LinkerdPolicyAPIGroup, "", "v1beta3", enabledBy(serviceMeshEnabled), withExtraVersions("v1beta2", "v1beta1")),
		resource(orchestrator.K8sCR, ConsulAPIGroup, "", "v1alpha1", enabledBy(serviceMeshEnabled)),
		resource(orchestrator.K8sCR, ConsulMeshAPIGroup, "", "v2beta1", enabledBy(serviceMeshEnabled)),
		resource(orchestrator.K8sCR, KumaAPIGroup, "", "v1alpha1", enabledBy(serviceMeshEnabled)),

		// Ingress controllers — NGINX (resource-specific)
		resource(orchestrator.K8sCR, NginxAPIGroup, "virtualservers", "v1", enabledBy(ingressControllersEnabled)),
		resource(orchestrator.K8sCR, NginxAPIGroup, "virtualserverroutes", "v1", enabledBy(ingressControllersEnabled)),

		// Ingress controllers — Traefik (resource-specific)
		resource(orchestrator.K8sCR, TraefikAPIGroup, "ingressroutes", "v1alpha1", enabledBy(ingressControllersEnabled)),

		// Ingress controllers — other vendors (group-level, empty resource = all resources in group)
		resource(orchestrator.K8sCR, KongAPIGroup, "", "v1", enabledBy(ingressControllersEnabled), withExtraVersions("v1beta1")),
		resource(orchestrator.K8sCR, HAProxyCoreAPIGroup, "", "v1alpha2", enabledBy(ingressControllersEnabled)),
		resource(orchestrator.K8sCR, HAProxyIngressV1APIGroup, "", "v1", enabledBy(ingressControllersEnabled)),
	}
}
