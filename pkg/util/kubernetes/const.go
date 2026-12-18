// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package kubernetes

const (
	// EnvTagLabelKey is the label key of the env standard tag
	EnvTagLabelKey = "tags.datadoghq.com/env"
	// ServiceTagLabelKey is the label key of the service standard tag
	ServiceTagLabelKey = "tags.datadoghq.com/service"
	// VersionTagLabelKey is the label key of the version standard tag
	VersionTagLabelKey = "tags.datadoghq.com/version"

	// ADAnnotationPrefix is the prefix for Autodiscovery annotations on Kubernetes resources
	ADAnnotationPrefix = "ad.datadoghq.com/"
	// ADTagsAnnotation is the annotation key used to attach arbitrary tags to all metrics of a resource
	ADTagsAnnotation = ADAnnotationPrefix + "tags"
	// ADContainerTagsAnnotationFormat is the format string for per-container tag annotations; use fmt.Sprintf with the container name
	ADContainerTagsAnnotationFormat = ADAnnotationPrefix + "%s.tags"

	// KubeAppNameLabelKey is the label key of the name of the application
	KubeAppNameLabelKey = "app.kubernetes.io/name"
	// KubeAppInstanceLabelKey is the label key of unique name identifying the instance of an application
	KubeAppInstanceLabelKey = "app.kubernetes.io/instance"
	// KubeAppVersionLabelKey is the label key of the current version of the application
	KubeAppVersionLabelKey = "app.kubernetes.io/version"
	// KubeAppComponentLabelKey is the label key of the component within the architecture
	KubeAppComponentLabelKey = "app.kubernetes.io/component"
	// KubeAppPartOfLabelKey is the label key of the name of a higher level application one's part of
	KubeAppPartOfLabelKey = "app.kubernetes.io/part-of"
	// KubeAppManagedByLabelKey is the label key of the tool being used to manage the operation of an application
	KubeAppManagedByLabelKey = "app.kubernetes.io/managed-by"
	// DynamoGraphDeploymentNameLabelKey is the Dynamo operator's label for the owning graph deployment
	DynamoGraphDeploymentNameLabelKey = "nvidia.com/dynamo-graph-deployment-name"
	// DynamoComponentTypeLabelKey is the Dynamo operator's label for the component role
	DynamoComponentTypeLabelKey = "nvidia.com/dynamo-component-type"
	// DynamoSubComponentTypeLabelKey is the Dynamo operator's label for the specific worker role
	DynamoSubComponentTypeLabelKey = "nvidia.com/dynamo-sub-component-type"
	// KubeAIGroupName is the API group used by KubeAI resources.
	KubeAIGroupName = "kubeai.org"
	// KubeAIModelKind is the kind of the KubeAI resource that owns model pods.
	KubeAIModelKind = "Model"
	// RayClusterLabelKey is the KubeRay label for the owning RayCluster.
	RayClusterLabelKey = "ray.io/cluster"
	// RayServeLabelKey marks RayService pods; its value controls serving traffic.
	RayServeLabelKey = "ray.io/serve"
	// RayNodeTypeLabelKey is the KubeRay label for the head or worker node type.
	RayNodeTypeLabelKey = "ray.io/node-type"
	// RayNodeGroupLabelKey is the KubeRay label for the worker group.
	RayNodeGroupLabelKey = "ray.io/group"
	// KueueQueueNameLabelKey is the queue selection label key used by Kueue-managed workloads
	KueueQueueNameLabelKey = "kueue.x-k8s.io/queue-name"
	// KueueLocalQueueNameLabelKey is the pod label key set by Kueue with the admitted local queue name
	KueueLocalQueueNameLabelKey = "kueue.x-k8s.io/local-queue-name"
	// KueueClusterQueueNameLabelKey is the pod label key set by Kueue with the admitted cluster queue name
	KueueClusterQueueNameLabelKey = "kueue.x-k8s.io/cluster-queue-name"
	// KueueGroupName is the API group used by Kueue resources
	KueueGroupName = "kueue.x-k8s.io"
	// KueueLocalQueueResourceName is the plural resource name for Kueue LocalQueue objects
	KueueLocalQueueResourceName = "localqueues"
	// KueueClusterQueueResourceName is the plural resource name for Kueue ClusterQueue objects
	KueueClusterQueueResourceName = "clusterqueues"
	// KueueResourceFlavorResourceName is the plural resource name for Kueue ResourceFlavor objects
	KueueResourceFlavorResourceName = "resourceflavors"
	// KueueTopologyResourceName is the plural resource name for Kueue Topology objects
	KueueTopologyResourceName = "topologies"
	// KueueWorkloadResourceName is the plural resource name for Kueue Workload objects
	KueueWorkloadResourceName = "workloads"
	// KueueJobUIDLabelKey identifies the job (a Pod for standalone pod integration) owning a Workload.
	KueueJobUIDLabelKey = "kueue.x-k8s.io/job-uid"
	// KueueWorkloadAnnotationKey is the pod annotation key set by Kueue with the admitted Workload name
	KueueWorkloadAnnotationKey = "kueue.x-k8s.io/workload"
	// KueuePodGroupNameLabelKey is the pod label key used by Kueue to group plain Pods into one Workload
	KueuePodGroupNameLabelKey = "kueue.x-k8s.io/pod-group-name"
	// KueueManagedLabelKey marks pods managed directly by Kueue's plain Pod integration.
	KueueManagedLabelKey = "kueue.x-k8s.io/managed"
	// KueuePrebuiltWorkloadNameKey references a Workload created before its job or pod,
	// rather than one created by Kueue for that job or pod. It is a label or annotation.
	KueuePrebuiltWorkloadNameKey = "kueue.x-k8s.io/prebuilt-workload-name"
	// KueuePodSetRequiredTopologyAnnotationKey holds the node label key of the topology level that a Kueue pod set must fit in
	KueuePodSetRequiredTopologyAnnotationKey = "kueue.x-k8s.io/podset-required-topology"
	// KueuePodSetPreferredTopologyAnnotationKey holds the node label key of the topology level that a Kueue pod set should fit in
	KueuePodSetPreferredTopologyAnnotationKey = "kueue.x-k8s.io/podset-preferred-topology"
	// KueuePodSetUnconstrainedTopologyAnnotationKey is "true" when a Kueue pod set uses topology-aware scheduling without a level
	KueuePodSetUnconstrainedTopologyAnnotationKey = "kueue.x-k8s.io/podset-unconstrained-topology"
	// KueuePodSetLabelKey is the pod label key set by Kueue with the Workload pod set name
	KueuePodSetLabelKey = "kueue.x-k8s.io/podset"
	// KAIGroupName is the API group used by KAI Scheduler resources
	KAIGroupName = "scheduling.run.ai"
	// KAIPodGroupResourceName is the plural resource name for KAI PodGroup objects
	KAIPodGroupResourceName = "podgroups"
	// KAIPodGroupAnnotationKey is the pod annotation key set by KAI Scheduler with the PodGroup name
	KAIPodGroupAnnotationKey = "pod-group-name"
	// KAITopologyGroupName is the API group of the KAI Scheduler Topology
	// resource. It differs from KAIGroupName.
	KAITopologyGroupName = "kai.scheduler"
	// KAITopologyResourceName is the plural resource name for KAI Scheduler Topology objects
	KAITopologyResourceName = "topologies"
	// KAIQueueLabelKey is the label key used to assign a workload to a KAI Scheduler queue
	KAIQueueLabelKey = "kai.scheduler/queue"
	// ArgoRolloutLabelKey is the label key that is present when the resource is managed by Argo Rollouts
	ArgoRolloutLabelKey = "rollouts-pod-template-hash"

	// AutoscalingLabelKey is the label key that is present when the resource is managed by Datadog Autoscaling
	AutoscalingLabelKey = "autoscaling.datadoghq.com/managed"
	// KarpenterNodePoolLabelKey is the label key that is present when the node is managed by a Karpenter NodePool
	KarpenterNodePoolLabelKey = "karpenter.sh/nodepool"
	// ClusterAutoscalerTagName is the autoscaling label tag name
	ClusterAutoscalerTagName = "kube_cluster_autoscaler"
	// KarpenterNodePoolTagName is the Karpenter NodePool tag name
	KarpenterNodePoolTagName = "karpenter_nodepool"

	// RcIDAnnotKey is the key of the RC ID annotation
	RcIDAnnotKey = "admission.datadoghq.com/rc.id"

	// RcRevisionAnnotKey is the key of the RC revision annotation
	RcRevisionAnnotKey = "admission.datadoghq.com/rc.rev"

	// EnvTagEnvVar is the environment variable of the env standard tag
	EnvTagEnvVar = "DD_ENV"
	// ServiceTagEnvVar is the environment variable of the service standard tag
	ServiceTagEnvVar = "DD_SERVICE"
	// VersionTagEnvVar is the environment variable of the version standard tag
	VersionTagEnvVar = "DD_VERSION"

	// KubeNodeRoleTagName is the role label tag name
	KubeNodeRoleTagName = "kube_node_role"

	// PodKind represents the Pod object kind
	PodKind = "Pod"
	// DeploymentKind represents the Deployment object kind
	DeploymentKind = "Deployment"
	// ReplicaSetKind represents the ReplicaSet object kind
	ReplicaSetKind = "ReplicaSet"
	// ReplicationControllerKind represents the ReplicaSetController object kind
	ReplicationControllerKind = "ReplicationController"
	// StatefulSetKind represents the StatefulSet object kind
	StatefulSetKind = "StatefulSet"
	// DaemonSetKind represents the DaemonSet object kind
	DaemonSetKind = "DaemonSet"
	// JobKind represents the Job object kind
	JobKind = "Job"
	// CronJobKind represents the CronJob object kind
	CronJobKind = "CronJob"
	// ServiceKind represents the ServiceKind object kind
	ServiceKind = "Service"
	// ConfigMapKind represents the ConfigMap object kind
	ConfigMapKind = "ConfigMap"
	// SecretKind represents the Secret object kind
	SecretKind = "Secret"
	// NamespaceKind represents the NamespaceKind object kind
	NamespaceKind = "Namespace"
	// ClusterRoleKind represents the ClusterRole object kind
	ClusterRoleKind = "ClusterRole"
	// ClusterRoleBindingKind represents the ClusterRoleBinding object kind
	ClusterRoleBindingKind = "ClusterRoleBinding"
	// CustomResourceDefinitionKind represents the CustomResourceDefinition object kind
	CustomResourceDefinitionKind = "CustomResourceDefinition"
	// KueueLocalQueueKind represents the Kueue LocalQueue object kind
	KueueLocalQueueKind = "LocalQueue"
	// KueueClusterQueueKind represents the Kueue ClusterQueue object kind
	KueueClusterQueueKind = "ClusterQueue"
	// KueueResourceFlavorKind represents the Kueue ResourceFlavor object kind
	KueueResourceFlavorKind = "ResourceFlavor"
	// KueueWorkloadKind represents the Kueue Workload object kind
	KueueWorkloadKind = "Workload"
	// HorizontalPodAutoscalerKind represents the HorizontalPodAutoscaler object kind
	HorizontalPodAutoscalerKind = "HorizontalPodAutoscaler"
	// IngressKind represents the Ingress object kind
	IngressKind = "Ingress"
	// LimitRangeKind represents the LimitRange object kind
	LimitRangeKind = "LimitRange"
	// NetworkPolicyKind represents the NetworkPolicy object kind
	NetworkPolicyKind = "NetworkPolicy"
	// NodeKind represents the Node object kind
	NodeKind = "Node"
	// PersistentVolumeKind represents the PersistentVolume object kind
	PersistentVolumeKind = "PersistentVolume"
	// PersistentVolumeClaimKind represents the PersistentVolumeClaim object kind
	PersistentVolumeClaimKind = "PersistentVolumeClaim"
	// PodDisruptionBudgetKind represents the PodDisruptionBudget object kind
	PodDisruptionBudgetKind = "PodDisruptionBudget"
	// RoleKind represents the Role object kind
	RoleKind = "Role"
	// RoleBindingKind represents the RoleBinding object kind
	RoleBindingKind = "RoleBinding"
	// ServiceAccountKind represents the ServiceAccount object kind
	ServiceAccountKind = "ServiceAccount"
	// StorageClassKind represents the StorageClass object kind
	StorageClassKind = "StorageClass"
	// VerticalPodAutoscalerKind represents the VerticalPodAutoscaler object kind
	VerticalPodAutoscalerKind = "VerticalPodAutoscaler"
	// RolloutAPIVersion represents the Argo Rollout API version
	RolloutAPIVersion = "argoproj.io/v1alpha1"
	// RolloutKind represents the Argo Rollout object kind
	RolloutKind = "Rollout"
	// StrimziPodSetKind represents the Strimzi PodSet object kind
	StrimziPodSetKind = "StrimziPodSet"
	// WorkflowKind represents the Argo Workflows Workflow object kind
	WorkflowKind = "Workflow"
	// CronWorkflowKind represents the Argo Workflows CronWorkflow object kind
	CronWorkflowKind = "CronWorkflow"

	// CriContainerNamespaceLabel is the label set on containers by runtimes with Pod Namespace
	CriContainerNamespaceLabel = "io.kubernetes.pod.namespace"
)
