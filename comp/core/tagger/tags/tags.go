// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package tags contains the list of tags that are added by the tagger
package tags

// *************************************************************************************
// *                               ⚠️ IMPORTANT WARNING ⚠️
// *
// *  When adding, modifying, or removing ANY tag constant in this file, you MUST
// *  also update the corresponding public documentation at the following locations:
// *
// *  # Kubernetes: https://docs.datadoghq.com/containers/kubernetes/tag
// *  # ECS:        https://docs.datadoghq.com/containers/amazon_ecs/tags/
// *  # Docker:     https://docs.datadoghq.com/containers/docker/tags/
// *************************************************************************************

const (
	// STANDARD TAGS

	// Env is the standard tag for the environment
	Env = "env"
	// Version is the standard tag for the version
	Version = "version"
	// Service is the standard tag for the service
	Service = "service"

	// LOW CARDINALITY

	// ClusterName is the tag for the cluster name
	ClusterName = "cluster_name"
	// KubeClusterName is the tag for the Kubernetes cluster name
	KubeClusterName = "kube_cluster_name"
	// OrchClusterID is the tag for the orchestrator cluster ID
	OrchClusterID = "orch_cluster_id"
	// KubeDistribution is the tag for the managed Kubernetes cloud provider: eks, gke, aks
	KubeDistribution = "kube_distribution"
	// EksClusterARN is the tag for the EKS cluster ARN (Amazon Resource Name)
	EksClusterARN = "eks_cluster_arn"
	// EksClusterAccount is the tag for the AWS account that owns the EKS cluster. It is
	// distinct from aws_account (which, on a Kubernetes host, is the node's account) so a
	// cross-account node group does not produce two values under one key.
	EksClusterAccount = "eks_cluster_account"
	// EksClusterRegion is the tag for the AWS Region of the EKS cluster. It is distinct from
	// region (the node's Region on a Kubernetes host) for the same reason.
	EksClusterRegion = "eks_cluster_region"

	// ImageName is the tag for the image name
	ImageName = "image_name"
	// ShortImage is the tag for the short image name
	ShortImage = "short_image"
	// ImageTag is the tag for the image tag
	ImageTag = "image_tag"
	// ImageID is the tag for the image ID
	ImageID = "image_id"
	// DockerImage is the tag for the docker image
	DockerImage = "docker_image"
	// OSName is the tag for the OS name of the container image
	OSName = "os_name"
	// OSVersion is the tag for the OS version of the container image
	OSVersion = "os_version"
	// Architecture is the tag for the architecture of the container image
	Architecture = "architecture"

	// PodPhase is the tag for the pod phase
	PodPhase = "pod_phase"
	// DisplayContainerName is the tag for the display container name
	DisplayContainerName = "display_container_name"
	// KubePriorityClass is the tag for the Kubernetes priority class
	KubePriorityClass = "kube_priority_class"
	// KubeQOS is the tag for the Kubernetes QoS (Quality of Service)
	KubeQOS = "kube_qos"
	// KubeRuntimeClass is the tag for the Kubernetes runtime class
	KubeRuntimeClass = "kube_runtime_class"
	// KubeContainerName is the tag for the Kubernetes container name
	KubeContainerName = "kube_container_name"
	// KubeOwnerRefKind is the tag for the Kubernetes owner reference kind
	KubeOwnerRefKind = "kube_ownerref_kind"

	// KubePod is the tag for the pod name
	KubePod = "pod_name"
	// KubeDeployment is the tag for the deployment name
	KubeDeployment = "kube_deployment"
	// KubeReplicaSet is the tag for the replica set name
	KubeReplicaSet = "kube_replica_set"
	// KubeReplicationController is the tag for the replication controller name
	KubeReplicationController = "kube_replication_controller"
	// KubeStatefulSet is the tag for the stateful set name
	KubeStatefulSet = "kube_stateful_set"
	// KubeDaemonSet is the tag for the daemon set name
	KubeDaemonSet = "kube_daemon_set"
	// KubeJob is the tag for the job name
	KubeJob = "kube_job"
	// KubeCronjob is the tag for the cronjob name
	KubeCronjob = "kube_cronjob"
	// KubeService is the tag for the service name
	KubeService = "kube_service"
	// KubeNamespace is the tag for the namespace name
	KubeNamespace = "kube_namespace"
	// KubePersistentVolumeClaim is the tag for the persistent volume name
	KubePersistentVolumeClaim = "persistentvolumeclaim"

	// KubeAppName is the tag for the "app.kubernetes.io/name" Kubernetes label
	KubeAppName = "kube_app_name"
	// KubeAppInstance is the tag for the "app.kubernetes.io/instance" Kubernetes label
	KubeAppInstance = "kube_app_instance"
	// KubeAppVersion is the tag for the "app.kubernetes.io/version" Kubernetes label
	KubeAppVersion = "kube_app_version"
	// KubeAppComponent is the tag for the "app.kubernetes.io/component" Kubernetes label
	KubeAppComponent = "kube_app_component"
	// KubeAppPartOf is the tag for the "app.kubernetes.io/part-of" Kubernetes label
	KubeAppPartOf = "kube_app_part_of"
	// KubeAppManagedBy is the tag for the "app.kubernetes.io/managed-by" Kubernetes label
	KubeAppManagedBy = "kube_app_managed_by"
	// DynamoGraphDeployment is the name of the DynamoGraphDeployment that owns a Kubernetes pod
	DynamoGraphDeployment = "dynamo_graph_deployment"
	// InferenceWorkload is the name of the inference workload that owns a Kubernetes pod
	InferenceWorkload = "inference_workload"
	// InferenceWorkloadComponent is the role of a pod in an inference workload
	InferenceWorkloadComponent = "inference_workload_component"
	// KueueLocalQueue is the tag for the admitted Kueue local queue name from pod labels
	KueueLocalQueue = "kueue_local_queue"
	// KueueClusterQueue is the tag for the admitted Kueue cluster queue name from pod labels
	KueueClusterQueue = "kueue_cluster_queue"
	// KueueResourceFlavor is the tag for the Kueue ResourceFlavor name
	KueueResourceFlavor = "kueue_resource_flavor"
	// KueueWorkload is the tag for the Kueue Workload name
	KueueWorkload = "kueue_workload"
	// KueueWorkloadUID is the tag for the Kueue Workload UID
	KueueWorkloadUID = "kueue_workload_uid"
	// Scheduler is the tag for the batch scheduler that manages a pod, e.g. kai or kueue
	Scheduler = "job_scheduler"
	// SchedulerWorkload is the tag for the scheduling unit of a pod, e.g. the KAI PodGroup or Kueue Workload name
	SchedulerWorkload = "job_scheduler_workload"
	// SchedulerQueue is the tag for the queue that manages the quota of a pod's scheduling unit
	SchedulerQueue = "job_scheduler_queue"
	// KAIPodGroup is the tag for the KAI PodGroup name
	KAIPodGroup = "kai_pod_group"
	// KAIQueue is the tag for the KAI queue name
	KAIQueue = "kai_queue"
	// KubeAutoscalerKind is the tag reflecting if a pod is managed by an Autoscaler
	KubeAutoscalerKind = "kube_autoscaler_kind"
	// KubeStaticCPUsTag is the tag that describes a container's cpu management
	// which is either true (dedicated CPUs) or false
	KubeStaticCPUsTag = "kube_static_cpus"

	// KubeServerVersion is the tag for the Kubernetes server version
	KubeServerVersion = "kube_server_version"

	// CPURestartPolicy is the tag for the container's CPU restart policy
	CPURestartPolicy = "cpu_restart_policy"
	// MemoryRestartPolicy is the tag for the container's memory restart policy
	MemoryRestartPolicy = "memory_restart_policy"

	// GPU related tags

	// KubeGPUVendor the tag for the Kubernetes Resource GPU vendor (e.g., NVIDIA).
	KubeGPUVendor = "gpu_vendor"

	// KubeGPUDevice is the tag for the Kubernetes Resource GPU device. This is
	// the commercial name of the device (e.g., Tesla T4). See
	// comp/core/workloadmeta/def/types.go:GPU.Device for more detail on this
	// field.
	KubeGPUDevice = "gpu_device"
	// KubeGPUUUID is the tag for the Kubernetes Resource GPU UUID
	KubeGPUUUID = "gpu_uuid"
	// GPUDriverVersion is the tag for the GPU driver version
	GPUDriverVersion = "gpu_driver_version"
	// GPUVirtualizationMode is the tag for the GPU virtualization mode
	GPUVirtualizationMode = "gpu_virtualization_mode"
	// GPUArchitecture is the tag for the GPU model architecture (e.g. Blackwell, Hopper, ...)
	GPUArchitecture = "gpu_architecture"
	// GPUType is the tag for the normalized GPU model type (e.g., a100, t4)
	GPUType = "gpu_type"
	// GPUSlicingMode is the tag for the GPU slicing mode (mig, mig-parent, none)
	GPUSlicingMode = "gpu_slicing_mode"
	// GPUSharingMode is the tag for the mechanism through which the GPU is
	// shared between workloads (none, kai-fraction, time-slicing, mps,
	// unknown)
	GPUSharingMode = "gpu_sharing_mode"
	// GPUMIGProfile is the tag for the MIG profile of the GPU (e.g. 1g.35gb, 1g.24gb_me).
	// Only set on MIG devices.
	GPUMIGProfile = "gpu_mig_profile"
	// GPUParentGPUUUID is the tag for the parent GPU UUID
	GPUParentGPUUUID = "gpu_parent_uuid"
	// GPUPCIBusID is the tag for the PCI bus ID of the GPU
	GPUPCIBusID = "gpu_pci_bus_id"
	// GPUIndex is the tag for the host index of an AMD GPU, as amd-smi numbers it
	GPUIndex = "gpu_index"
	// GPUFabricClusterUUID is the tag for the NVLink fabric cluster UUID of the GPU
	GPUFabricClusterUUID = "gpu_fabric_cluster_uuid"
	// GPUFabricCliqueID is the tag for the NVLink fabric clique ID of the GPU
	GPUFabricCliqueID = "gpu_fabric_clique_id"
	// GPUChassisSerial is the tag for the serial number of the chassis (rack) containing the GPU
	GPUChassisSerial = "gpu_chassis_serial"
	// GPUSlotNumber is the tag for the chassis slot containing the GPU
	GPUSlotNumber = "gpu_slot_number"
	// GPUTrayIndex is the tag for the compute tray containing the GPU
	GPUTrayIndex = "gpu_tray_index"
	// GPUModuleID is the tag for the module ID of the GPU within its node
	GPUModuleID = "gpu_module_id"
	// GPUBoardSerial is the tag for the board serial number of the GPU
	GPUBoardSerial = "gpu_board_serial"
	// GPUNUMANode is the tag for the NUMA node closest to the GPU
	GPUNUMANode = "gpu_numa_node"
	// GPUFabricGUID is the tag for the NVLink fabric GUID of the GPU
	GPUFabricGUID = "gpu_fabric_guid"
	// GPUNVLinkVersion is the tag for the GPU's NVLink version.
	GPUNVLinkVersion = "gpu_nvlink_version"
	// GPUNVLinkCapable is the tag indicating whether the GPU has one or more NVLink links.
	GPUNVLinkCapable = "gpu_nvlink_capable"

	// KubeArgoRollout is the tag for the Argo Rollout name
	KubeArgoRollout = "kube_argo_rollout"

	// OpenshiftDeploymentConfig is the tag for the OpenShift deployment config name
	OpenshiftDeploymentConfig = "oshift_deployment_config"

	// TaskName is the tag for the ECS task name
	TaskName = "task_name"
	// TaskFamily is the tag for the ECS task family
	TaskFamily = "task_family"
	// TaskVersion is the tag for the ECS task version
	TaskVersion = "task_version"
	// Region is the tag for the ECS region
	Region = "region"
	// AvailabilityZone is the tag for the ECS availability zone
	AvailabilityZone = "availability-zone"
	// AvailabilityZoneDeprecated is the tag for the ECS availability zone (deprecated)
	AvailabilityZoneDeprecated = "availability_zone"
	// EcsContainerName is the tag for the ECS container name
	EcsContainerName = "ecs_container_name"
	// EcsClusterName is the tag for the ECS cluster name
	EcsClusterName = "ecs_cluster_name"
	// EcsClusterARN is the tag for the ECS cluster ARN (Amazon Resource Name)
	EcsClusterARN = "cluster_arn"
	// EcsServiceName is the tag for the ECS service name
	EcsServiceName = "ecs_service"
	// EcsServiceARN is the tag for the ECS service ARN (Amazon Resource Name)
	EcsServiceARN = "service_arn"
	// EcsDaemonName is the tag for the ECS daemon name
	EcsDaemonName = "ecs_daemon"
	// EcsDaemonARN is the tag for the ECS daemon ARN (Amazon Resource Name)
	EcsDaemonARN = "daemon_arn"
	// AwsAccount is the tag for ECS account id
	AwsAccount = "aws_account"

	// Language is the tag for the process language
	Language = "language"

	// MarathonApp is the tag for the Marathon app ID
	MarathonApp = "marathon_app"

	// ChronosJob is the tag for the Chronos job
	ChronosJob = "chronos_job"
	// ChronosJobOwner is the tag for the Chronos job owner
	ChronosJobOwner = "chronos_job_owner"

	// NomadTask is the tag for the Nomad task
	NomadTask = "nomad_task"
	// NomadJob is the tag for the Nomad job
	NomadJob = "nomad_job"
	// NomadGroup is the tag for the Nomad group
	NomadGroup = "nomad_group"
	// NomadNamespace is the tag for the Nomad namespace
	NomadNamespace = "nomad_namespace"
	// NomadDC is the tag for the Nomad datacenter
	NomadDC = "nomad_dc"

	// SwarmService is the tag for the Docker Swarm service
	SwarmService = "swarm_service"
	// SwarmNamespace is the tag for the Docker Swarm namespace
	SwarmNamespace = "swarm_namespace"

	// RancherStack is the tag for the Rancher stack
	RancherStack = "rancher_stack"
	// RancherService is the tag for the Rancher service
	RancherService = "rancher_service"

	// GitCommitSha is the tag for the Git commit SHA
	GitCommitSha = "git.commit.sha"
	// GitRepository is the tag for the Git repository URL
	GitRepository = "git.repository_url"

	// RemoteConfigID is the tag for the remote config ID
	RemoteConfigID = "dd_remote_config_id"
	// RemoteConfigRevision is the tag for the remote config revision
	RemoteConfigRevision = "dd_remote_config_rev"

	// ORCHESTRATOR CARDINALITY

	// KubeOwnerRefName is the tag for the Kubernetes owner reference name
	KubeOwnerRefName = "kube_ownerref_name"
	// OpenshiftDeployment is the tag for the OpenShift deployment name
	OpenshiftDeployment = "oshift_deployment"
	// TaskARN is the tag for the task ARN (Amazon Resource Name)
	TaskARN = "task_arn"
	// MesosTask is the tag for the Mesos task
	MesosTask = "mesos_task"
	// TaskDefinitionARN is the tag for the task definition ARN (Amazon Resource Name)
	TaskDefinitionARN = "task_definition_arn"
	// DaemonTaskDefinitionARN is the tag for the daemon task definition ARN (Amazon Resource Name)
	DaemonTaskDefinitionARN = "daemon_task_definition_arn"

	// HIGH CARDINALITY

	// ContainerName is the tag for the container name
	ContainerName = "container_name"
	// ContainerID is the tag for the container ID
	ContainerID = "container_id"
	// RancherContainer is the tag for the Rancher container name
	RancherContainer = "rancher_container"
)
