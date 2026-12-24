// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

package registry

// resourceRegistry lists the resources that the check can collect.
func resourceRegistry() []Resource {
	return []Resource{
		// Built-in resources
		resource(VirtualAPIGroup, "clusters", "v1", derivedFrom(ClusterKind, "", "v1", "nodes")),
		resource("apiextensions.k8s.io", CRDCollector, "v1"),
		resource("rbac.authorization.k8s.io", "clusterrolebindings", "v1"),
		resource("rbac.authorization.k8s.io", "clusterroles", "v1"),
		resource("", "configmaps", "v1", metadataOnly(), withoutHelmReleases(), enabledBy(never)),
		resource("", "configmaps", "v1", named("helm-releases-configmaps"), withLabelSelector(HelmReleaseLabelSelector), enabledBy(helmReleasesEnabled), addedWith("configmaps"), withMaxMessageBytes("orchestrator_explorer.helm_releases.configmaps.max_message_bytes")),
		resource("batch", "cronjobs", "v1", withVersions("v1beta1")),
		resource("apps", "daemonsets", "v1"),
		resource("apps", "deployments", "v1"),
		resource("discovery.k8s.io", "endpointslices", "v1"),
		resource("autoscaling", "horizontalpodautoscalers", "v2"),
		resource("networking.k8s.io", "ingresses", "v1"),
		resource("batch", "jobs", "v1"),
		resource("", "limitranges", "v1"),
		resource("admissionregistration.k8s.io", "mutatingwebhookconfigurations", "v1", enabledBy(never)),
		resource("", "namespaces", "v1"),
		resource("networking.k8s.io", "networkpolicies", "v1"),
		resource("", "nodes", "v1", withNodeName(objectName)),
		resource("", "persistentvolumeclaims", "v1"),
		resource("", "persistentvolumes", "v1"),
		resource("policy", "poddisruptionbudgets", "v1"),
		// The Cluster Agent only collects the pods that no node runs. The node Agents collect the others.
		resource("", "pods", "v1", withFieldSelector("spec.nodeName="), withDeletionWatch(), withNodeName(podNodeName), withVersionedTags()),
		resource("apps", "replicasets", "v1"),
		resource("rbac.authorization.k8s.io", "rolebindings", "v1"),
		resource("rbac.authorization.k8s.io", "roles", "v1"),
		resource("", "secrets", "v1", metadataOnly(), enabledBy(never)),
		resource("", "serviceaccounts", "v1"),
		resource("", "services", "v1"),
		resource("apps", "statefulsets", "v1"),
		resource("storage.k8s.io", "storageclasses", "v1"),
		resource("admissionregistration.k8s.io", "validatingwebhookconfigurations", "v1", enabledBy(never)),
		resource("autoscaling.k8s.io", "verticalpodautoscalers", "v1"),

		// Datadog resources
		resource(DatadogAPIGroup, "datadogslos", "v1alpha1", withCRDs(ootbEnabled)),
		resource(DatadogAPIGroup, "datadogdashboards", "v1alpha1", withCRDs(ootbEnabled)),
		resource(DatadogAPIGroup, "datadogagentprofiles", "v1alpha1", withCRDs(ootbEnabled)),
		resource(DatadogAPIGroup, "datadogmonitors", "v1alpha1", withCRDs(ootbEnabled)),
		resource(DatadogAPIGroup, "datadogmetrics", "v1alpha1", withCRDs(ootbEnabled)),
		resource(DatadogAPIGroup, "datadogpodautoscalers", "v1alpha2", withCRDs(ootbEnabled)),
		resource(DatadogAPIGroup, "datadogpodautoscalerclusterprofiles", "v1alpha2", withCRDs(ootbEnabled)),
		resource(DatadogAPIGroup, "datadogagents", "v2alpha1", withCRDs(ootbEnabled)),
		resource(DatadogAPIGroup, "datadoginstrumentations", "v1alpha1", withCRDs(ootbEnabled)),
		resource(DatadogAPIGroup, "datadoggenericresources", "v1alpha1", withCRDs(ootbEnabled)),

		// Argo resources
		resource(ArgoAPIGroup, "rollouts", "v1alpha1", withCRDs(ootbEnabled)),
		resource(ArgoAPIGroup, "applications", "v1alpha1", withCRDs(ootbEnabled)),
		resource(ArgoAPIGroup, "applicationsets", "v1alpha1", withCRDs(ootbEnabled)),
		// appprojects also exists, but unclear if they are need for resource location identification.

		// Flux resources
		resource(FluxAPIGroup, "buckets", "v1", withCRDs(ootbEnabled)),
		resource(FluxAPIGroup, "helmcharts", "v1", withCRDs(ootbEnabled)),
		resource(FluxAPIGroup, "externalartifacts", "v1", withCRDs(ootbEnabled)),
		resource(FluxAPIGroup, "gitrepositories", "v1", withCRDs(ootbEnabled)),
		resource(FluxAPIGroup, "helmrepositories", "v1", withCRDs(ootbEnabled)),
		resource(FluxAPIGroup, "ocirepositories", "v1", withCRDs(ootbEnabled)),
		resource(FluxKustomizeAPIGroup, "kustomizations", "v1", withCRDs(ootbEnabled)),

		// Karpenter resources (empty resource = all resources in group)
		resource(KarpenterAPIGroup, "", "v1", withCRDs(ootbEnabled)),
		resource(KarpenterAWSAPIGroup, "", "v1", withCRDs(ootbEnabled)),
		resource(KarpenterAzureAPIGroup, "", "v1beta1", withCRDs(ootbEnabled)),

		// EKS Auto Mode resources (for now only nodeclasses, but we can easily add more in the future if needed)
		resource(EKSAPIGroup, "nodeclasses", "v1", withCRDs(ootbEnabled), withVersions("v1beta1")),

		// Dynamo resources
		resource(DynamoAPIGroup, "dynamocheckpoints", "v1alpha1", withCRDs(ootbEnabled)),
		resource(DynamoAPIGroup, "dynamocomponentdeployments", "v1beta1", withCRDs(ootbEnabled), withVersions("v1alpha1")),
		resource(DynamoAPIGroup, "dynamographdeploymentrequests", "v1beta1", withCRDs(ootbEnabled), withVersions("v1alpha1")),
		resource(DynamoAPIGroup, "dynamographdeployments", "v1beta1", withCRDs(ootbEnabled), withVersions("v1alpha1")),
		resource(DynamoAPIGroup, "dynamographdeploymentscalingadapters", "v1beta1", withCRDs(ootbEnabled), withVersions("v1alpha1")),
		resource(DynamoAPIGroup, "dynamomodels", "v1alpha1", withCRDs(ootbEnabled)),
		resource(DynamoAPIGroup, "dynamoworkermetadatas", "v1alpha1", withCRDs(ootbEnabled)),

		// KubeRay resources
		resource(KubeRayAPIGroup, "rayclusters", "v1", withCRDs(ootbEnabled), withVersions("v1alpha1")),
		resource(KubeRayAPIGroup, "raycronjobs", "v1", withCRDs(ootbEnabled)),
		resource(KubeRayAPIGroup, "rayjobs", "v1", withCRDs(ootbEnabled), withVersions("v1alpha1")),
		resource(KubeRayAPIGroup, "rayservices", "v1", withCRDs(ootbEnabled), withVersions("v1alpha1")),

		// KubeAI resources
		resource(KubeAIAPIGroup, "models", "v1", withCRDs(ootbEnabled)),

		// Dynamic Resource Allocation resources
		resource(DRAAPIGroup, "resourceclaims", "v1", withCRDs(ootbEnabled)),
		resource(DRAAPIGroup, "resourceslices", "v1", withCRDs(ootbEnabled)),
		resource(DRAAPIGroup, "deviceclasses", "v1", withCRDs(ootbEnabled)),

		// KServe resources
		resource(KServeAPIGroup, "clusterstoragecontainers", "v1alpha1", withCRDs(ootbEnabled)),
		resource(KServeAPIGroup, "llminferenceserviceconfigs", "v1alpha2", withCRDs(ootbEnabled), withVersions("v1alpha1")),
		resource(KServeAPIGroup, "llminferenceservices", "v1alpha2", withCRDs(ootbEnabled), withVersions("v1alpha1")),
		resource(KServeAPIGroup, "localmodelcaches", "v1alpha1", withCRDs(ootbEnabled)),
		resource(KServeAPIGroup, "localmodelnamespacecaches", "v1alpha1", withCRDs(ootbEnabled)),
		resource(KServeAPIGroup, "localmodelnodegroups", "v1alpha1", withCRDs(ootbEnabled)),
		resource(KServeAPIGroup, "localmodelnodes", "v1alpha1", withCRDs(ootbEnabled)),
		resource(KServeAPIGroup, "clusterservingruntimes", "v1alpha1", withCRDs(ootbEnabled)),
		resource(KServeAPIGroup, "inferencegraphs", "v1alpha1", withCRDs(ootbEnabled)),
		resource(KServeAPIGroup, "inferenceservices", "v1beta1", withCRDs(ootbEnabled)),
		resource(KServeAPIGroup, "servingruntimes", "v1alpha1", withCRDs(ootbEnabled)),
		resource(KServeAPIGroup, "trainedmodels", "v1alpha1", withCRDs(ootbEnabled)),

		// Gateway API Inference Extension resources
		resource(GAIEAPIGroup, "inferencepools", "v1", withCRDs(ootbEnabled)),

		// Gateway API resources
		resource(GatewayAPIGroup, "gateways", "v1", withCRDs(gatewayAPIEnabled), withVersions("v1beta1")),
		resource(GatewayAPIGroup, "httproutes", "v1", withCRDs(gatewayAPIEnabled), withVersions("v1beta1")),
		resource(GatewayAPIGroup, "grpcroutes", "v1", withCRDs(gatewayAPIEnabled), withVersions("v1alpha2")),
		resource(GatewayAPIGroup, "tlsroutes", "v1alpha2", withCRDs(gatewayAPIEnabled)),
		resource(GatewayAPIGroup, "listenersets", "v1alpha1", withCRDs(gatewayAPIEnabled)),

		// Service mesh — Istio (resource-specific to avoid over-collection)
		resource(IstioNetworkingAPIGroup, "virtualservices", "v1", withCRDs(serviceMeshEnabled), withVersions("v1beta1", "v1alpha3")),
		resource(IstioNetworkingAPIGroup, "gateways", "v1", withCRDs(serviceMeshEnabled), withVersions("v1beta1", "v1alpha3")),
		resource(IstioNetworkingAPIGroup, "destinationrules", "v1", withCRDs(serviceMeshEnabled), withVersions("v1beta1", "v1alpha3")),
		resource(IstioNetworkingAPIGroup, "serviceentries", "v1", withCRDs(serviceMeshEnabled), withVersions("v1beta1", "v1alpha3")),
		resource(IstioNetworkingAPIGroup, "sidecars", "v1", withCRDs(serviceMeshEnabled), withVersions("v1beta1", "v1alpha3")),

		// Service mesh — other vendors (group-level, empty resource = all resources in group)
		resource(EnvoyGatewayAPIGroup, "", "v1alpha1", withCRDs(serviceMeshEnabled)),
		resource(TraefikLegacyAPIGroup, "", "v1alpha1", withCRDs(serviceMeshEnabled)),
		resource(LinkerdPolicyAPIGroup, "", "v1beta3", withCRDs(serviceMeshEnabled), withVersions("v1beta2", "v1beta1")),
		resource(ConsulAPIGroup, "", "v1alpha1", withCRDs(serviceMeshEnabled)),
		resource(ConsulMeshAPIGroup, "", "v2beta1", withCRDs(serviceMeshEnabled)),
		resource(KumaAPIGroup, "", "v1alpha1", withCRDs(serviceMeshEnabled)),

		// Ingress controllers — NGINX (resource-specific)
		resource(NginxAPIGroup, "virtualservers", "v1", withCRDs(ingressControllersEnabled)),
		resource(NginxAPIGroup, "virtualserverroutes", "v1", withCRDs(ingressControllersEnabled)),

		// Ingress controllers — Traefik (resource-specific)
		resource(TraefikAPIGroup, "ingressroutes", "v1alpha1", withCRDs(ingressControllersEnabled)),

		// Ingress controllers — other vendors (group-level, empty resource = all resources in group)
		resource(KongAPIGroup, "", "v1", withCRDs(ingressControllersEnabled), withVersions("v1beta1")),
		resource(HAProxyCoreAPIGroup, "", "v1alpha2", withCRDs(ingressControllersEnabled)),
		resource(HAProxyIngressV1APIGroup, "", "v1", withCRDs(ingressControllersEnabled)),
	}
}
