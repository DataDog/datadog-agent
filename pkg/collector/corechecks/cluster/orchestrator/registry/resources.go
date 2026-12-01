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

// resourceRegistry lists the resources in the order of the collector inventory.
var resourceRegistry = []Resource{
	// Built-in resources
	builtin(orchestrator.K8sCRD, utilTypes.CrdGroup, utilTypes.CrdVersion, utilTypes.CrdName, withHandlerFunc(crdHandlers), withInformer(crdInformer), manifestOnly()),
	builtin(orchestrator.K8sClusterRoleBinding, utilTypes.ClusterRoleBindingGroup, utilTypes.ClusterRoleBindingVersion, utilTypes.ClusterRoleBindingName, withHandlers(k8sProcessors.NewClusterRoleBindingHandlers)),
	builtin(orchestrator.K8sClusterRole, utilTypes.ClusterRoleGroup, utilTypes.ClusterRoleVersion, utilTypes.ClusterRoleName, withHandlers(k8sProcessors.NewClusterRoleHandlers)),
	builtin(orchestrator.K8sConfigMap, utilTypes.ConfigMapGroup, utilTypes.ConfigMapVersion, utilTypes.ConfigMapName, withHandlerFunc(configMapHandlers), withInformer(configMapMetadataInformer), manifestOnly(), withEnabled(Never)),
	builtin(orchestrator.K8sCronJob, utilTypes.CronJobGroup, utilTypes.CronJobVersionV1, utilTypes.CronJobName, withHandlerFunc(cronJobHandlers), withExtraVersions(utilTypes.CronJobVersionV1Beta1)),
	builtin(orchestrator.K8sDaemonSet, utilTypes.DaemonSetGroup, utilTypes.DaemonSetVersion, utilTypes.DaemonSetName, withHandlers(k8sProcessors.NewDaemonSetHandlers)),
	builtin(orchestrator.K8sDeployment, utilTypes.DeploymentGroup, utilTypes.DeploymentVersion, utilTypes.DeploymentName, withHandlers(k8sProcessors.NewDeploymentHandlers)),
	// Helm stores its releases in ConfigMaps, which this entry watches with its own label selector.
	builtin(orchestrator.K8sConfigMap, utilTypes.ConfigMapGroup, utilTypes.ConfigMapVersion, utilTypes.HelmReleaseConfigMapName, withHandlerFunc(helmReleaseConfigMapHandlers), withInformer(helmReleaseConfigMapInformer), manifestOnly(), withEnabled(setting("orchestrator_explorer.helm_releases.configmaps.enabled"))),
	builtin(orchestrator.K8sHorizontalPodAutoscaler, utilTypes.HpaGroup, utilTypes.HpaVersion, utilTypes.HpaName, withHandlers(k8sProcessors.NewHorizontalPodAutoscalerHandlers)),
	builtin(orchestrator.K8sIngress, utilTypes.IngressGroup, utilTypes.IngressVersion, utilTypes.IngressName, withHandlers(k8sProcessors.NewIngressHandlers)),
	builtin(orchestrator.K8sJob, utilTypes.JobGroup, utilTypes.JobVersion, utilTypes.JobName, withHandlers(k8sProcessors.NewJobHandlers)),
	builtin(orchestrator.K8sLimitRange, utilTypes.LimitRangeGroup, utilTypes.LimitRangeVersion, utilTypes.LimitRangeName, withHandlers(k8sProcessors.NewLimitRangeHandlers)),
	builtin(orchestrator.K8sNamespace, utilTypes.NamespaceGroup, utilTypes.NamespaceVersion, utilTypes.NamespaceName, withHandlers(k8sProcessors.NewNamespaceHandlers)),
	builtin(orchestrator.K8sNetworkPolicy, utilTypes.NetworkPolicyGroup, utilTypes.NetworkPolicyVersion, utilTypes.NetworkPolicyName, withHandlers(k8sProcessors.NewNetworkPolicyHandlers)),
	builtin(orchestrator.K8sNode, utilTypes.NodeGroup, utilTypes.NodeVersion, utilTypes.NodeName, withHandlers(k8sProcessors.NewNodeHandlers)),
	builtin(orchestrator.K8sPersistentVolumeClaim, utilTypes.PersistentVolumeClaimGroup, utilTypes.PersistentVolumeClaimVersion, utilTypes.PersistentVolumeClaimName, withHandlers(k8sProcessors.NewPersistentVolumeClaimHandlers)),
	builtin(orchestrator.K8sPersistentVolume, utilTypes.PersistentVolumeGroup, utilTypes.PersistentVolumeVersion, utilTypes.PersistentVolumeName, withHandlers(k8sProcessors.NewPersistentVolumeHandlers)),
	builtin(orchestrator.K8sPodDisruptionBudget, utilTypes.PodDisruptionBudgetGroup, utilTypes.PodDisruptionBudgetVersion, utilTypes.PodDisruptionBudgetName, withHandlers(k8sProcessors.NewPodDisruptionBudgetHandlers)),
	builtin(orchestrator.K8sReplicaSet, utilTypes.ReplicaSetGroup, utilTypes.ReplicaSetVersion, utilTypes.ReplicaSetName, withHandlers(k8sProcessors.NewReplicaSetHandlers)),
	builtin(orchestrator.K8sRoleBinding, utilTypes.RoleBindingGroup, utilTypes.RoleBindingVersion, utilTypes.RoleBindingName, withHandlers(k8sProcessors.NewRoleBindingHandlers)),
	builtin(orchestrator.K8sRole, utilTypes.RoleGroup, utilTypes.RoleVersion, utilTypes.RoleName, withHandlers(k8sProcessors.NewRoleHandlers)),
	builtin(orchestrator.K8sSecret, utilTypes.SecretGroup, utilTypes.SecretVersion, utilTypes.SecretName, withHandlerFunc(secretHandlers), withInformer(secretMetadataInformer), manifestOnly(), withEnabled(Never)),
	builtin(orchestrator.K8sServiceAccount, utilTypes.ServiceAccountGroup, utilTypes.ServiceAccountVersion, utilTypes.ServiceAccountName, withHandlers(k8sProcessors.NewServiceAccountHandlers)),
	builtin(orchestrator.K8sService, utilTypes.ServiceGroup, utilTypes.ServiceVersion, utilTypes.ServiceName, withHandlers(k8sProcessors.NewServiceHandlers)),
	builtin(orchestrator.K8sStatefulSet, utilTypes.StatefulSetGroup, utilTypes.StatefulSetVersion, utilTypes.StatefulSetName, withHandlers(k8sProcessors.NewStatefulSetHandlers)),
	builtin(orchestrator.K8sStorageClass, utilTypes.StorageClassGroup, utilTypes.StorageClassVersion, utilTypes.StorageClassName, withHandlers(k8sProcessors.NewStorageClassHandlers)),
	// The Cluster Agent only collects unassigned pods. The node Agents collect the others.
	builtin(orchestrator.K8sPod, utilTypes.PodGroup, utilTypes.PodVersion, utilTypes.PodName, withHandlerFunc(podHandlers), withInformer(unassignedPodInformer), withoutDeletions()),
	builtin(orchestrator.K8sVerticalPodAutoscaler, utilTypes.VpaGroup, utilTypes.VpaVersion, utilTypes.VpaName, withHandlers(k8sProcessors.NewVerticalPodAutoscalerHandlers), withInformer(vpaInformer)),
	builtin(orchestrator.K8sEndpointSlice, "discovery.k8s.io", "v1", "endpointslices", withInformer(DynamicInformer)),

	// Datadog resources
	customResource(DatadogAPIGroup, "datadogslos", ootbEnabled, "v1alpha1"),
	customResource(DatadogAPIGroup, "datadogdashboards", ootbEnabled, "v1alpha1"),
	customResource(DatadogAPIGroup, "datadogagentprofiles", ootbEnabled, "v1alpha1"),
	customResource(DatadogAPIGroup, "datadogmonitors", ootbEnabled, "v1alpha1"),
	customResource(DatadogAPIGroup, "datadogmetrics", ootbEnabled, "v1alpha1"),
	customResource(DatadogAPIGroup, "datadogpodautoscalers", ootbEnabled, "v1alpha2"),
	customResource(DatadogAPIGroup, "datadogpodautoscalerclusterprofiles", ootbEnabled, "v1alpha2"),
	customResource(DatadogAPIGroup, "datadogagents", ootbEnabled, "v2alpha1"),
	customResource(DatadogAPIGroup, "datadoginstrumentations", ootbEnabled, "v1alpha1"),

	// Argo resources
	customResource(ArgoAPIGroup, "rollouts", ootbEnabled, "v1alpha1"),
	customResource(ArgoAPIGroup, "applications", ootbEnabled, "v1alpha1"),
	customResource(ArgoAPIGroup, "applicationsets", ootbEnabled, "v1alpha1"),
	// appprojects also exists, but unclear if they are need for resource location identification.

	// Flux resources
	customResource(FluxAPIGroup, "buckets", ootbEnabled, "v1"),
	customResource(FluxAPIGroup, "helmcharts", ootbEnabled, "v1"),
	customResource(FluxAPIGroup, "externalartifacts", ootbEnabled, "v1"),
	customResource(FluxAPIGroup, "gitrepositories", ootbEnabled, "v1"),
	customResource(FluxAPIGroup, "helmrepositories", ootbEnabled, "v1"),
	customResource(FluxAPIGroup, "ocirepositories", ootbEnabled, "v1"),
	customResource(FluxKustomizeAPIGroup, "kustomizations", ootbEnabled, "v1"),

	// Karpenter resources (empty resource = all resources in group)
	customResource(KarpenterAPIGroup, "", ootbEnabled, "v1"),
	customResource(KarpenterAWSAPIGroup, "", ootbEnabled, "v1"),
	customResource(KarpenterAzureAPIGroup, "", ootbEnabled, "v1beta1"),

	// EKS Auto Mode resources (for now only nodeclasses, but we can easily add more in the future if needed)
	customResource(EKSAPIGroup, "nodeclasses", ootbEnabled, "v1", "v1beta1"),

	// Dynamo resources
	customResource(DynamoAPIGroup, "dynamocheckpoints", ootbEnabled, "v1alpha1"),
	customResource(DynamoAPIGroup, "dynamocomponentdeployments", ootbEnabled, "v1beta1", "v1alpha1"),
	customResource(DynamoAPIGroup, "dynamographdeploymentrequests", ootbEnabled, "v1beta1", "v1alpha1"),
	customResource(DynamoAPIGroup, "dynamographdeployments", ootbEnabled, "v1beta1", "v1alpha1"),
	customResource(DynamoAPIGroup, "dynamographdeploymentscalingadapters", ootbEnabled, "v1beta1", "v1alpha1"),
	customResource(DynamoAPIGroup, "dynamomodels", ootbEnabled, "v1alpha1"),
	customResource(DynamoAPIGroup, "dynamoworkermetadatas", ootbEnabled, "v1alpha1"),

	// KubeRay resources
	customResource(KubeRayAPIGroup, "rayclusters", ootbEnabled, "v1", "v1alpha1"),
	customResource(KubeRayAPIGroup, "raycronjobs", ootbEnabled, "v1"),
	customResource(KubeRayAPIGroup, "rayjobs", ootbEnabled, "v1", "v1alpha1"),
	customResource(KubeRayAPIGroup, "rayservices", ootbEnabled, "v1", "v1alpha1"),

	// KubeAI resources
	customResource(KubeAIAPIGroup, "models", ootbEnabled, "v1"),

	// KServe resources
	customResource(KServeAPIGroup, "clusterstoragecontainers", ootbEnabled, "v1alpha1"),
	customResource(KServeAPIGroup, "llminferenceserviceconfigs", ootbEnabled, "v1alpha2", "v1alpha1"),
	customResource(KServeAPIGroup, "llminferenceservices", ootbEnabled, "v1alpha2", "v1alpha1"),
	customResource(KServeAPIGroup, "localmodelcaches", ootbEnabled, "v1alpha1"),
	customResource(KServeAPIGroup, "localmodelnamespacecaches", ootbEnabled, "v1alpha1"),
	customResource(KServeAPIGroup, "localmodelnodegroups", ootbEnabled, "v1alpha1"),
	customResource(KServeAPIGroup, "localmodelnodes", ootbEnabled, "v1alpha1"),
	customResource(KServeAPIGroup, "clusterservingruntimes", ootbEnabled, "v1alpha1"),
	customResource(KServeAPIGroup, "inferencegraphs", ootbEnabled, "v1alpha1"),
	customResource(KServeAPIGroup, "inferenceservices", ootbEnabled, "v1beta1"),
	customResource(KServeAPIGroup, "servingruntimes", ootbEnabled, "v1alpha1"),
	customResource(KServeAPIGroup, "trainedmodels", ootbEnabled, "v1alpha1"),

	// Gateway API Inference Extension resources
	customResource(GAIEAPIGroup, "inferencepools", ootbEnabled, "v1"),

	// Gateway API resources
	customResource(GatewayAPIGroup, "gateways", gatewayAPIEnabled, "v1", "v1beta1"),
	customResource(GatewayAPIGroup, "httproutes", gatewayAPIEnabled, "v1", "v1beta1"),
	customResource(GatewayAPIGroup, "grpcroutes", gatewayAPIEnabled, "v1", "v1alpha2"),
	customResource(GatewayAPIGroup, "tlsroutes", gatewayAPIEnabled, "v1alpha2"),
	customResource(GatewayAPIGroup, "listenersets", gatewayAPIEnabled, "v1alpha1"),

	// Service mesh — Istio (resource-specific to avoid over-collection)
	customResource(IstioNetworkingAPIGroup, "virtualservices", serviceMeshEnabled, "v1", "v1beta1", "v1alpha3"),
	customResource(IstioNetworkingAPIGroup, "gateways", serviceMeshEnabled, "v1", "v1beta1", "v1alpha3"),
	customResource(IstioNetworkingAPIGroup, "destinationrules", serviceMeshEnabled, "v1", "v1beta1", "v1alpha3"),
	customResource(IstioNetworkingAPIGroup, "serviceentries", serviceMeshEnabled, "v1", "v1beta1", "v1alpha3"),
	customResource(IstioNetworkingAPIGroup, "sidecars", serviceMeshEnabled, "v1", "v1beta1", "v1alpha3"),

	// Service mesh — other vendors (group-level, empty resource = all resources in group)
	customResource(EnvoyGatewayAPIGroup, "", serviceMeshEnabled, "v1alpha1"),
	customResource(TraefikLegacyAPIGroup, "", serviceMeshEnabled, "v1alpha1"),
	customResource(LinkerdPolicyAPIGroup, "", serviceMeshEnabled, "v1beta3", "v1beta2", "v1beta1"),
	customResource(ConsulAPIGroup, "", serviceMeshEnabled, "v1alpha1"),
	customResource(ConsulMeshAPIGroup, "", serviceMeshEnabled, "v2beta1"),
	customResource(KumaAPIGroup, "", serviceMeshEnabled, "v1alpha1"),

	// Ingress controllers — NGINX (resource-specific)
	customResource(NginxAPIGroup, "virtualservers", ingressControllersEnabled, "v1"),
	customResource(NginxAPIGroup, "virtualserverroutes", ingressControllersEnabled, "v1"),

	// Ingress controllers — Traefik (resource-specific)
	customResource(TraefikAPIGroup, "ingressroutes", ingressControllersEnabled, "v1alpha1"),

	// Ingress controllers — other vendors (group-level, empty resource = all resources in group)
	customResource(KongAPIGroup, "", ingressControllersEnabled, "v1", "v1beta1"),
	customResource(HAProxyCoreAPIGroup, "", ingressControllersEnabled, "v1alpha2"),
	customResource(HAProxyIngressV1APIGroup, "", ingressControllersEnabled, "v1"),
}
