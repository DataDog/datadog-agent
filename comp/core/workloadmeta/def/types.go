// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package workloadmeta

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/mohae/deepcopy"
	v1 "github.com/opencontainers/image-spec/specs-go/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/version"

	"github.com/DataDog/agent-payload/v5/cyclonedx_v1_4"

	"github.com/DataDog/datadog-agent/comp/core/config"
	tracermetadata "github.com/DataDog/datadog-agent/pkg/discovery/tracermetadata/model"
	"github.com/DataDog/datadog-agent/pkg/languagedetection/languagemodels"
	"github.com/DataDog/datadog-agent/pkg/sbom/usage"
	pkgcontainersimage "github.com/DataDog/datadog-agent/pkg/util/containers/image"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes"
)

// TODO(component): it might make more sense to move the store into its own
//                  component and provide a bundle for workloadmeta - we can
//                  refine that later.
//
// former `type Store interface` is now the component's interface; current references
// to workloadmeta.Store have been changed to reference the component itself.
//
// Store is a central storage of metadata about workloads. A workload is any
// unit of work being done by a piece of software, like a process, a container,
// a kubernetes pod, or a task in any cloud provider.
//

// Kind is the kind of an entity.
type Kind string

// Defined Kinds
const (
	KindContainer                     Kind = "container"
	KindKubernetesPod                 Kind = "kubernetes_pod"
	KindKubernetesMetadata            Kind = "kubernetes_metadata"
	KindKubeletMetrics                Kind = "kubelet_metrics"
	KindKubeCapabilities              Kind = "kubernetes_capabilities"
	KindKubernetesDeployment          Kind = "kubernetes_deployment"
	KindKubernetesNode                Kind = "kubernetes_node"
	KindKubernetesKueueQueue          Kind = "kubernetes_kueue_queue"
	KindKubernetesKueueResourceFlavor Kind = "kubernetes_kueue_resource_flavor"
	KindKubernetesKueueWorkload       Kind = "kubernetes_kueue_workload"
	KindKubernetesKueueTopology       Kind = "kubernetes_kueue_topology"
	KindKubernetesKAIPodGroup         Kind = "kubernetes_kai_pod_group"
	KindKubernetesKAITopology         Kind = "kubernetes_kai_topology"
	KindKubernetesAutoscaler          Kind = "kubernetes_autoscaler"
	KindECSTask                       Kind = "ecs_task"
	KindContainerImageMetadata        Kind = "container_image_metadata"
	KindProcess                       Kind = "process"
	KindGPU                           Kind = "gpu"
	KindKubelet                       Kind = "kubelet"
	KindCRD                           Kind = "crd"
)

// Source is the source name of an entity.
type Source string

// Defined Sources
const (
	// SourceAll matches any source. Should not be returned by collectors,
	// as its only meant to be used in filters.
	SourceAll Source = ""

	// SourceRuntime represents entities detected by the container runtime
	// running on the node, collecting lower level information about
	// containers. `docker`, `containerd`, 'crio', `podman` and `ecs_fargate`
	// use this source.
	SourceRuntime Source = "runtime"

	// SourceTrivy represents entities detected by Trivy during the SBOM scan.
	// `crio` uses this source.
	SourceTrivy Source = "trivy"

	// SourceNodeOrchestrator represents entities detected by the node
	// agent from an orchestrator. `kubelet` and `ecs` use this.
	SourceNodeOrchestrator Source = "node_orchestrator"

	// SourceNVML represents entities detected by the NVML GPU collector.
	SourceNVML Source = "nvml"

	// SourceAMDGPU represents entities detected by the AMD GPU (amdgpu sysfs) collector.
	SourceAMDGPU Source = "amdgpu"

	// SourceClusterOrchestrator represents entities detected by calling
	// the central component of an orchestrator, or the Datadog Cluster
	// Agent.  `kube_metadata` and `cloudfoundry` use this.
	SourceClusterOrchestrator Source = "cluster_orchestrator"

	// SourceRemoteWorkloadmeta represents entities detected by the remote
	// workloadmeta.
	SourceRemoteWorkloadmeta Source = "remote_workloadmeta"

	// SourceRemoteProcessCollector represents processes entities detected
	// by the RemoteProcessCollector.
	SourceRemoteProcessCollector Source = "remote_process_collector"

	// SourceRemoteSBOMCollector represents SBOM entities computed
	// by the RemoteSBOMCollector.
	SourceRemoteSBOMCollector Source = "remote_sbom_collector"

	// SourceLanguageDetectionServer represents container languages
	// detected by node agents
	SourceLanguageDetectionServer Source = "language_detection_server"

	// SourceHost represents entities detected by the host such as host tags.
	SourceHost Source = "host"

	// SourceProcessLanguageCollector represents processes entities detected
	// by the ProcessLanguageCollector.
	SourceProcessLanguageCollector Source = "process_language_collector"
	SourceProcessCollector         Source = "process_collector"

	// SourceServiceDiscovery represents service discovery data for processes
	// detected by the process collector.
	SourceServiceDiscovery Source = "service_discovery"

	// SourceKubeAPIServer represents metadata collected from the Kubernetes API Server
	SourceKubeAPIServer Source = "kubeapiserver"
)

// ContainerRuntime is the container runtime used by a container.
type ContainerRuntime string

// Defined ContainerRuntimes
const (
	ContainerRuntimeDocker     ContainerRuntime = "docker"
	ContainerRuntimeContainerd ContainerRuntime = "containerd"
	ContainerRuntimePodman     ContainerRuntime = "podman"
	ContainerRuntimeCRIO       ContainerRuntime = "cri-o"
	ContainerRuntimeGarden     ContainerRuntime = "garden"
	// ECS Fargate can be considered as a runtime in the sense that we don't
	// know the actual runtime but we need to identify it's Fargate
	ContainerRuntimeECSFargate          ContainerRuntime = "ecsfargate"
	ContainerRuntimeECSManagedInstances ContainerRuntime = "ecsmanagedinstances"
)

// ContainerRuntimeFlavor is the container runtime with respect to the OCI spect
type ContainerRuntimeFlavor string

// Defined ContainerRuntimeFlavors
const (
	ContainerRuntimeFlavorDefault ContainerRuntimeFlavor = ""
	ContainerRuntimeFlavorKata    ContainerRuntimeFlavor = "kata"
	ContainerRuntimeFlavorGVisor  ContainerRuntimeFlavor = "gvisor"
)

// ContainerStatus is the status of the container
type ContainerStatus string

// Defined ContainerStatus
const (
	ContainerStatusUnknown    ContainerStatus = "unknown"
	ContainerStatusCreated    ContainerStatus = "created"
	ContainerStatusRunning    ContainerStatus = "running"
	ContainerStatusRestarting ContainerStatus = "restarting"
	ContainerStatusPaused     ContainerStatus = "paused"
	ContainerStatusStopped    ContainerStatus = "stopped"
)

// ContainerHealth is the health of the container
type ContainerHealth string

// Defined ContainerHealth
const (
	ContainerHealthUnknown   ContainerHealth = "unknown"
	ContainerHealthHealthy   ContainerHealth = "healthy"
	ContainerHealthUnhealthy ContainerHealth = "unhealthy"
)

// ECSLaunchType is the launch type of an ECS task.
type ECSLaunchType string

// Defined ECSLaunchTypes
const (
	ECSLaunchTypeEC2              ECSLaunchType = "ec2"
	ECSLaunchTypeFargate          ECSLaunchType = "fargate"
	ECSLaunchTypeManagedInstances ECSLaunchType = "managed_instances"
)

// AgentType defines the workloadmeta agent type
type AgentType uint8

// Define types of agent for catalog
const (
	NodeAgent AgentType = 1 << iota
	ClusterAgent
	Remote
)

// EventType is the type of an event (set or unset).
type EventType int

const (
	// EventTypeAll matches any event type. Should not be returned by
	// collectors, as it is only meant to be used in filters.
	EventTypeAll EventType = iota

	// EventTypeSet indicates that an entity has been added or updated.
	EventTypeSet

	// EventTypeUnset indicates that an entity has been removed.  If multiple
	// sources provide data for an entity, this message is only sent when the
	// last source stops providing that data.
	EventTypeUnset
)

// SBOMStatus is the status of a SBOM
type SBOMStatus string

const (
	// Pending is the status when the image was not scanned
	Pending SBOMStatus = "Pending"
	// Success is the status when the image was scanned
	Success SBOMStatus = "Success"
	// Failed is the status when the scan failed
	Failed SBOMStatus = "Failed"
)

const (
	// KubeletID is a constant ID used to build workloadmeta kubelet entitites
	// Because there can only be one kubelet per node, this does not need to be
	// unique
	KubeletID = "kubelet-id"
	// KubeletName is used to name the workloadmeta kubelet entity
	KubeletName = "kubelet"
	// KubeletMetricsID is the ID of the workloadmeta KindKubeletMetrics entity.
	// There can only be one per node.
	KubeletMetricsID = "kubelet-metrics"
)

const (
	// KubeCapabilitiesID is a constant ID used to build workloadmeta kubelet capabilities entities
	// This does not need to be unique because there can only be one per cluster.
	KubeCapabilitiesID = "kube-capability-id"
	// KubeCapabilitiesName is used to name the workloadmeta kubelet capabilities entity
	KubeCapabilitiesName = "kube-capability"
)

// Entity represents a single unit of work being done that is of interest to
// the agent.
//
// This interface is implemented by several concrete types, and is typically
// cast to that concrete type to get detailed information.  The concrete type
// corresponds to the entity's type (GetID().Kind), and it is safe to make an
// unchecked cast.
type Entity interface {
	// GetID gets the EntityID for this entity.
	GetID() EntityID

	// Merge merges this entity with another of the same kind.  This is used
	// to generate a composite entity representing data from several sources.
	Merge(Entity) error

	// DeepCopy copies an entity such that modifications of the copy will not
	// affect the original.
	DeepCopy() Entity

	// String provides a summary of the entity.  The string may span several lines,
	// especially if verbose.
	String(verbose bool) string
}

// EntityID represents the ID of an Entity.  Note that entities from different sources
// may have the same EntityID.
type EntityID struct {
	// Kind identifies the kind of entity.  This typically corresponds to the concrete
	// type of the Entity, but this is not always the case; see Entity for details.
	Kind Kind

	// ID is the ID for this entity, in a format specific to the entity Kind.
	ID string
}

// String implements Entity#String.
func (i EntityID) String(_ bool) string {
	return fmt.Sprintln("Kind:", i.Kind, "ID:", i.ID)
}

// EntityMeta represents generic metadata about an Entity.
type EntityMeta struct {
	Name        string
	Namespace   string
	Annotations map[string]string
	Labels      map[string]string
	UID         string `proto:"ignore"`
}

// String returns a string representation of EntityMeta.
func (e EntityMeta) String(verbose bool) string {
	var sb strings.Builder
	_, _ = fmt.Fprintln(&sb, "Name:", e.Name)
	_, _ = fmt.Fprintln(&sb, "Namespace:", e.Namespace)

	if verbose {
		_, _ = fmt.Fprintln(&sb, "Annotations:", mapToScrubbedJSONString(e.Annotations))
		_, _ = fmt.Fprintln(&sb, "Labels:", mapToScrubbedJSONString(e.Labels))
	}

	return sb.String()
}

// ContainerImage is the an image used by a container.
// For historical reason, The imageId from containerd runtime and kubernetes refer to different fields.
// For containerd, it is the digest of the image config.
// For kubernetes, it referres to repo digest of the image (at least before CRI-O v1.28)
// See https://github.com/kubernetes/kubernetes/issues/46255
// To avoid confusion, an extra field of repo digest is added to the struct, if it is available, it
// will also be added to the container tags in tagger.
type ContainerImage struct {
	ID         string
	RawName    string
	Name       string
	Registry   string `proto:"ignore"`
	ShortName  string
	Tag        string
	RepoDigest string
}

// NewContainerImage builds a ContainerImage from an image name and its id
func NewContainerImage(imageID string, imageName string) (ContainerImage, error) {
	image := ContainerImage{
		ID:      imageID,
		RawName: imageName,
		Name:    imageName,
	}

	name, registry, shortName, tag, err := pkgcontainersimage.SplitImageName(imageName)
	if err != nil {
		return image, err
	}

	if tag == "" {
		tag = "latest"
	}

	image.Name = name
	image.Registry = registry
	image.ShortName = shortName
	image.Tag = tag

	return image, nil
}

// String returns a string representation of ContainerImage.
func (c ContainerImage) String(verbose bool) string {
	var sb strings.Builder
	_, _ = fmt.Fprintln(&sb, "Name:", c.Name)
	_, _ = fmt.Fprintln(&sb, "Tag:", c.Tag)

	if verbose {
		_, _ = fmt.Fprintln(&sb, "ID:", c.ID)
		_, _ = fmt.Fprintln(&sb, "Raw Name:", c.RawName)
		_, _ = fmt.Fprintln(&sb, "Short Name:", c.ShortName)
		_, _ = fmt.Fprintln(&sb, "Repo Digest:", c.RepoDigest)
	}

	return sb.String()
}

// ContainerState is the state of a container.
type ContainerState struct {
	Running    bool
	Status     ContainerStatus
	Health     ContainerHealth
	CreatedAt  time.Time
	StartedAt  time.Time
	FinishedAt time.Time
	ExitCode   *int64
	SBOM       *SBOM `proto:"ignore"`
}

// StartedAtOrCreatedAt returns StartedAt, or CreatedAt when the runtime did
// not report a start time (containerd's native API).
func (s ContainerState) StartedAtOrCreatedAt() time.Time {
	if s.StartedAt.IsZero() {
		return s.CreatedAt
	}
	return s.StartedAt
}

// CreatedAtOrStartedAt returns CreatedAt, or StartedAt when the runtime did
// not report a creation time (the Kubernetes API).
func (s ContainerState) CreatedAtOrStartedAt() time.Time {
	if s.CreatedAt.IsZero() {
		return s.StartedAt
	}
	return s.CreatedAt
}

// String returns a string representation of ContainerState.
func (s ContainerState) String(verbose bool) string {
	var sb strings.Builder
	_, _ = fmt.Fprintln(&sb, "Running:", s.Running)

	if verbose {
		_, _ = fmt.Fprintln(&sb, "Status:", s.Status)
		_, _ = fmt.Fprintln(&sb, "Health:", s.Health)
		_, _ = fmt.Fprintln(&sb, "Created At:", s.CreatedAt)
		_, _ = fmt.Fprintln(&sb, "Started At:", s.StartedAt)
		_, _ = fmt.Fprintln(&sb, "Finished At:", s.FinishedAt)
		if s.ExitCode != nil {
			_, _ = fmt.Fprintln(&sb, "Exit Code:", *s.ExitCode)
		}
	}

	return sb.String()
}

// ContainerPort is a port open in the container.
type ContainerPort struct {
	Name     string
	Port     int
	Protocol string
	HostPort uint16 `proto:"ignore"`
}

// String returns a string representation of ContainerPort.
func (c ContainerPort) String(verbose bool) string {
	var sb strings.Builder
	_, _ = fmt.Fprintln(&sb, "Port:", c.Port)

	if verbose {
		_, _ = fmt.Fprintln(&sb, "Name:", c.Name)
		_, _ = fmt.Fprintln(&sb, "Protocol:", c.Protocol)
		_, _ = fmt.Fprintln(&sb, "Host Port:", c.HostPort)
	}

	return sb.String()
}

// ContainerNetwork is the network attached to the container.
type ContainerNetwork struct {
	NetworkMode   string
	IPv4Addresses []string
	IPv6Addresses []string
}

// String returns a string representation of ContainerPort.
func (c ContainerNetwork) String(_ bool) string {
	var sb strings.Builder
	_, _ = fmt.Fprintln(&sb, "Network Mode:", c.NetworkMode)
	_, _ = fmt.Fprintln(&sb, "IPv4 Addresses:", c.IPv4Addresses)
	_, _ = fmt.Fprintln(&sb, "IPv6 Addresses:", c.IPv6Addresses)

	return sb.String()
}

// ContainerVolume is a volume mounted in the container.
type ContainerVolume struct {
	Name        string
	Source      string
	Destination string
}

// String returns a string representation of ContainerVolume.
func (c ContainerVolume) String(_ bool) string {
	var sb strings.Builder
	_, _ = fmt.Fprintln(&sb, "Name:", c.Name)
	_, _ = fmt.Fprintln(&sb, "Source:", c.Source)
	_, _ = fmt.Fprintln(&sb, "Destination:", c.Destination)

	return sb.String()
}

// ContainerHealthStatus is the health status of a container
type ContainerHealthStatus struct {
	Status   string
	Since    *time.Time
	ExitCode *int64
	Output   string
}

// String returns a string representation of ContainerHealthStatus.
func (c ContainerHealthStatus) String(verbose bool) string {
	var sb strings.Builder
	_, _ = fmt.Fprintln(&sb, "Status:", c.Status)

	if verbose {
		_, _ = fmt.Fprintln(&sb, "Since:", c.Since)
		_, _ = fmt.Fprintln(&sb, "ExitCode:", c.ExitCode)
		_, _ = fmt.Fprintln(&sb, "Output:", c.Output)
	}

	return sb.String()
}

// RequestAllGPUs is a constant for requesting all GPUs in a host, used in Docker runtimes
const RequestAllGPUs = -1

// ContainerResources is resources requests or limitations for a container
type ContainerResources struct {
	GPURequest    *int64   `proto:"ignore"` // Number of GPUs requested (-1 for all GPUs, used in Docker runtimes)
	GPULimit      *int64   `proto:"ignore"` // Number of GPUs limit (-1 for no limit, used in Docker runtimes)
	GPUVendorList []string `proto:"ignore"` // The type of GPU requested (eg. nvidia, amd, intel)
	CPURequest    *float64 // Percentage 0-100*numCPU (aligned with CPU Limit from metrics provider)
	CPULimit      *float64
	MemoryRequest *uint64 // Bytes
	MemoryLimit   *uint64

	// The container is requesting to use entire core(s)
	// e.g. 1000m or 1 -- NOT 1500m or 1.5
	RequestedWholeCores *bool `proto:"ignore"`

	// Raw resources. This duplicates some of the information in other fields,
	// but it is needed by kubelet check because it needs to emit metrics for
	// all resources. This includes the typical ones defined above (cpu, memory,
	// gpu) but also custom resources.
	RawRequests map[string]string `proto:"ignore"`
	RawLimits   map[string]string `proto:"ignore"`

	// GPURequests is the request of each GPU device plugin resource (see
	// gpu.CountedGPUKubernetesResources), keyed by resource name, with the
	// limit used when the request is missing. Nil when the container requests
	// no GPU. Only set by the Cluster Agent when gpu_topology and
	// leader_election are enabled.
	GPURequests map[string]int64 `proto:"ignore"`
}

// String returns a string representation of ContainerPort.
func (cr ContainerResources) String(bool) string {
	var sb strings.Builder
	if cr.CPURequest != nil {
		_, _ = fmt.Fprintln(&sb, "TargetCPUUsage:", *cr.CPURequest)
	}
	if cr.CPULimit != nil {
		_, _ = fmt.Fprintln(&sb, "TargetCPULimit:", *cr.CPULimit)
	}
	if cr.MemoryRequest != nil {
		_, _ = fmt.Fprintln(&sb, "TargetMemoryUsage:", *cr.MemoryRequest)
	}
	if cr.MemoryLimit != nil {
		_, _ = fmt.Fprintln(&sb, "TargetMemoryLimit:", *cr.MemoryLimit)
	}
	if len(cr.GPURequests) > 0 {
		_, _ = fmt.Fprintln(&sb, "GPURequests:", cr.GPURequests)
	}
	if cr.GPUVendorList != nil {
		_, _ = fmt.Fprintln(&sb, "GPUVendor:", cr.GPUVendorList)
	}
	return sb.String()
}

// ContainerResizePolicy represents a resize policy for a container
type ContainerResizePolicy struct {
	CPURestartPolicy    string
	MemoryRestartPolicy string

	// Currently, the only supported resourceName values are "cpu" and "memory"
	// Additionally, these strings are always either "NotRequired" or "RestartContainer" (k8s docs)
}

func (crp ContainerResizePolicy) String() string {
	var sb strings.Builder
	if crp.CPURestartPolicy != "" {
		_, _ = fmt.Fprintln(&sb, "RestartPolicy (CPU):", crp.CPURestartPolicy)
	}
	if crp.MemoryRestartPolicy != "" {
		_, _ = fmt.Fprintln(&sb, "RestartPolicy (Memory):", crp.MemoryRestartPolicy)
	}
	return sb.String()
}

// ContainerAllocatedResource is a resource allocated to a container, consisting of a name and an ID.
type ContainerAllocatedResource struct {
	// Name is the name of the resource as defined in the pod spec (e.g. "nvidia.com/gpu").
	Name string

	// ID is the unique ID of the resource, the format depends on the provider
	ID string

	// PoolName is the DRA pool the device was allocated from (DRA only).
	PoolName string

	// CdiDevices are the fully-qualified CDI device names for the allocated
	// resource (DRA only), e.g. "k8s.gpu.nvidia.com/claim=<uid>-gpu-0".
	CdiDevices []string
}

func (c ContainerAllocatedResource) String() string {
	s := fmt.Sprintf("Name: %s, ID: %s", c.Name, c.ID)
	if c.PoolName != "" {
		s += ", Pool: " + c.PoolName
	}
	if len(c.CdiDevices) > 0 {
		s += ", CDI Devices: " + strings.Join(c.CdiDevices, " ")
	}
	return s
}

// OrchestratorContainer is a reference to a Container with
// orchestrator-specific data attached to it.
type OrchestratorContainer struct {
	ID            string
	Name          string
	Image         ContainerImage
	Resources     ContainerResources    `proto:"ignore"`
	ResizePolicy  ContainerResizePolicy `proto:"ignore"`
	RestartPolicy string                `proto:"ignore"`

	// LastTerminatedFinishedAt is when the previous instance of the container terminated. It is zero if the container never
	// terminated. The cluster agent sets it only for a container with the resize policy RestartContainer for CPU or memory.
	LastTerminatedFinishedAt time.Time `proto:"ignore"`
	// LastTerminatedReason is the reason why the previous instance of the container terminated, for example OOMKilled.
	// The cluster agent sets it only for a container with the resize policy RestartContainer for CPU or memory.
	LastTerminatedReason string `proto:"ignore"`
}

// String returns a string representation of OrchestratorContainer.
func (o OrchestratorContainer) String(verbose bool) string {
	var sb strings.Builder
	_, _ = fmt.Fprintln(&sb, "Name:", o.Name)
	_, _ = fmt.Fprintln(&sb, "ID:", o.ID)
	if verbose {
		_, _ = fmt.Fprintln(&sb, "Image:", o.Image.Name)
		if o.RestartPolicy != "" {
			_, _ = fmt.Fprintln(&sb, "RestartPolicy:", o.RestartPolicy)
		}
		if !o.LastTerminatedFinishedAt.IsZero() {
			_, _ = fmt.Fprintln(&sb, "LastTerminatedFinishedAt:", o.LastTerminatedFinishedAt)
		}
		if o.LastTerminatedReason != "" {
			_, _ = fmt.Fprintln(&sb, "LastTerminatedReason:", o.LastTerminatedReason)
		}
		_, _ = fmt.Fprintln(&sb, "----------- Resources -----------")
		_, _ = fmt.Fprint(&sb, o.Resources.String(true))
		_, _ = fmt.Fprint(&sb, o.ResizePolicy.String())
	}
	return sb.String()
}

// ECSContainer is a reference to a container running in ECS
type ECSContainer struct {
	DisplayName   string
	Networks      []ContainerNetwork
	Volumes       []ContainerVolume
	Health        *ContainerHealthStatus
	DesiredStatus string
	KnownStatus   string
	Type          string
	LogDriver     string
	LogOptions    map[string]string
	ContainerARN  string
	Snapshotter   string
}

// String returns a string representation of ECSContainer.
func (e ECSContainer) String(verbose bool) string {
	var sb strings.Builder

	if len(e.Volumes) > 0 {
		_, _ = fmt.Fprintln(&sb, "----------- Volumes -----------")
		for _, v := range e.Volumes {
			_, _ = fmt.Fprint(&sb, v.String(verbose))
		}
	}

	if len(e.Networks) > 0 {
		_, _ = fmt.Fprintln(&sb, "----------- Networks -----------")
		for _, n := range e.Networks {
			_, _ = fmt.Fprint(&sb, n.String(verbose))
		}
	}

	if e.Health != nil {
		_, _ = fmt.Fprintln(&sb, "----------- ECS Container Health -----------")
		_, _ = fmt.Fprint(&sb, e.Health.String(verbose))
	}
	_, _ = fmt.Fprintln(&sb, "----------- ECS Container Priorities -----------")
	_, _ = fmt.Fprintln(&sb, "DesiredStatus:", e.DesiredStatus)
	_, _ = fmt.Fprintln(&sb, "KnownStatus:", e.KnownStatus)
	_, _ = fmt.Fprintln(&sb, "Type:", e.Type)
	_, _ = fmt.Fprintln(&sb, "LogDriver:", e.LogDriver)
	_, _ = fmt.Fprintln(&sb, "LogOptions:", e.LogOptions)
	_, _ = fmt.Fprintln(&sb, "Snapshotter:", e.Snapshotter)

	return sb.String()
}

// ContainerProbe represents a health check probe for a Container
type ContainerProbe struct {
	InitialDelaySeconds int32
	FailureThreshold    int32
}

// Container is an Entity representing a containerized workload.
type Container struct {
	EntityID
	EntityMeta
	// ECSContainer contains properties specific to container running in ECS
	*ECSContainer `proto:"ignore"`
	// EnvVars are limited to variables included in pkg/util/containers/env_vars_filter.go
	EnvVars       map[string]string
	Hostname      string
	Image         ContainerImage
	NetworkIPs    map[string]string
	PID           int
	Ports         []ContainerPort
	Runtime       ContainerRuntime
	RuntimeFlavor ContainerRuntimeFlavor `proto:"ignore"`
	State         ContainerState
	// CollectorTags represent tags coming from the collector itself
	// and that it would be impossible to compute later on
	CollectorTags   []string
	Owner           *EntityID
	SecurityContext *ContainerSecurityContext
	ReadinessProbe  *ContainerProbe `proto:"ignore"`
	Resources       ContainerResources
	ResizePolicy    ContainerResizePolicy `proto:"ignore"`

	// ResolvedAllocatedResources is the list of resources allocated to this pod. Requires the
	// PodResources API to query that data.
	ResolvedAllocatedResources []ContainerAllocatedResource
	// GPUDeviceIDs contains the GPU device UUIDs assigned to this container.
	// Format: ["GPU-xxxxxxxx-xxxx-xxxx-xxxx-xxxxxxxxxxxx", "MIG-xxxxxxxx-..."]
	// On ECS it is extracted from the NVIDIA_VISIBLE_DEVICES environment
	// variable. On Kubernetes with DRA (Dynamic Resource Allocation), it is
	// populated node-locally by resolving the container's CDI device
	// allocations to NVML UUIDs (physical GPUs and MIG instances). With KAI
	// Scheduler (gpu.kai_scheduler.enabled), it also holds the GPUs of
	// fractional pods, read from their reservation pods. It is sent to remote
	// workloadmeta clients, as system-probe needs it to attribute GPU process
	// metrics to the right device.
	GPUDeviceIDs []string
	// GPUShares holds, keyed by GPU device UUID, the share of each GPU in
	// GPUDeviceIDs that the container is assigned when the GPU is shared with
	// other workloads by a mechanism that assigns each of them a share, such as
	// KAI Scheduler GPU fractions. A GPU without an entry is not shared that
	// way.
	GPUShares map[string]GPUShare `proto:"ignore"`
	// GPUDeviceReplicas holds, keyed by the base device UUID, the number
	// of shared NVIDIA device replicas (time-slicing or MPS) allocated to
	// this container. The kubelet PodResources API reports each replica
	// allocation as a device ID with a replica suffix,
	// "<base-device-id>::<replica>"; a container can hold several
	// replicas of the same base device.
	GPUDeviceReplicas map[string]int `proto:"ignore"`
	// CgroupPath is a path to the cgroup of the container.
	// It can be relative to the cgroup parent.
	// Linux only.
	CgroupPath string
	// SandboxID is the identifier of the sandbox this container belongs to.
	// Populated from containerd's container info SandboxID field.
	SandboxID    string `proto:"ignore"`
	RestartCount int    `proto:"ignore"`

	SBOM *SBOM `proto:"ignore"`
}

// GetID implements Entity#GetID.
func (c Container) GetID() EntityID {
	return c.EntityID
}

// Merge implements Entity#Merge.
func (c *Container) Merge(e Entity) error {
	cc, ok := e.(*Container)
	if !ok {
		return fmt.Errorf("cannot merge Container with different kind %T", e)
	}
	err := merge(c, cc)
	if cc.ECSContainer != nil {
		ec := deepcopy.Copy(*cc.ECSContainer).(ECSContainer)
		cc.ECSContainer = &ec
	}
	return err
}

// DeepCopy implements Entity#DeepCopy.
func (c Container) DeepCopy() Entity {
	cp := deepcopy.Copy(c).(Container)
	return &cp
}

// String implements Entity#String.
func (c Container) String(verbose bool) string {
	var sb strings.Builder

	_, _ = fmt.Fprintln(&sb, "----------- Entity ID -----------")
	_, _ = fmt.Fprint(&sb, c.EntityID.String(verbose))

	_, _ = fmt.Fprintln(&sb, "----------- Entity Meta -----------")
	_, _ = fmt.Fprint(&sb, c.EntityMeta.String(verbose))

	_, _ = fmt.Fprintln(&sb, "----------- Image -----------")
	_, _ = fmt.Fprint(&sb, c.Image.String(verbose))

	_, _ = fmt.Fprintln(&sb, "----------- Container Info -----------")
	_, _ = fmt.Fprintln(&sb, "Runtime:", c.Runtime)
	_, _ = fmt.Fprintln(&sb, "RuntimeFlavor:", c.RuntimeFlavor)
	_, _ = fmt.Fprint(&sb, c.State.String(verbose))

	_, _ = fmt.Fprintln(&sb, "----------- Resources -----------")
	_, _ = fmt.Fprint(&sb, c.Resources.String(verbose))

	if verbose {
		_, _ = fmt.Fprintln(&sb, "----------- Resize Policy -----------")
		_, _ = fmt.Fprint(&sb, c.ResizePolicy.String())
	}

	_, _ = fmt.Fprintln(&sb, "----------- Allocated Resources -----------")
	for _, r := range c.ResolvedAllocatedResources {
		_, _ = fmt.Fprintln(&sb, r.String())
	}

	if verbose {
		_, _ = fmt.Fprintln(&sb, "Hostname:", c.Hostname)
		_, _ = fmt.Fprintln(&sb, "Network IPs:", mapToString(c.NetworkIPs))
		_, _ = fmt.Fprintln(&sb, "PID:", c.PID)
		_, _ = fmt.Fprintln(&sb, "Cgroup path:", c.CgroupPath)
	}

	if len(c.Ports) > 0 && verbose {
		_, _ = fmt.Fprintln(&sb, "----------- Ports -----------")
		for _, p := range c.Ports {
			_, _ = fmt.Fprint(&sb, p.String(verbose))
		}
	}

	if c.SecurityContext != nil {
		_, _ = fmt.Fprintln(&sb, "----------- Security Context -----------")
		if c.SecurityContext.Capabilities != nil {
			_, _ = fmt.Fprintln(&sb, "----------- Capabilities -----------")
			_, _ = fmt.Fprintln(&sb, "Add:", c.SecurityContext.Capabilities.Add)
			_, _ = fmt.Fprintln(&sb, "Drop:", c.SecurityContext.Capabilities.Drop)
		}

		_, _ = fmt.Fprintln(&sb, "Privileged:", c.SecurityContext.Privileged)
		if c.SecurityContext.SeccompProfile != nil {
			_, _ = fmt.Fprintln(&sb, "----------- Seccomp Profile -----------")
			_, _ = fmt.Fprintln(&sb, "Type:", c.SecurityContext.SeccompProfile.Type)
			if c.SecurityContext.SeccompProfile.Type == SeccompProfileTypeLocalhost {
				_, _ = fmt.Fprintln(&sb, "Localhost Profile:", c.SecurityContext.SeccompProfile.LocalhostProfile)
			}
		}
	}

	if len(c.GPUDeviceIDs) > 0 || len(c.GPUShares) > 0 || len(c.GPUDeviceReplicas) > 0 {
		_, _ = fmt.Fprintln(&sb, "----------- GPU Info -----------")
		if len(c.GPUDeviceIDs) > 0 {
			_, _ = fmt.Fprintln(&sb, "GPU Device IDs:", c.GPUDeviceIDs)
		}
		if len(c.GPUShares) > 0 {
			_, _ = fmt.Fprintln(&sb, "GPU Shares:", c.GPUShares)
		}
		if len(c.GPUDeviceReplicas) > 0 {
			_, _ = fmt.Fprintln(&sb, "GPU Device Replicas:", c.GPUDeviceReplicas)
		}
	}

	if c.ECSContainer != nil {
		_, _ = fmt.Fprint(&sb, c.ECSContainer.String(verbose))
	}

	return sb.String()
}

// PodSecurityContext is the Security Context of a Kubernetes pod. Containers
// inherit RunAsNonRoot and SeccompProfile from here unless they set their own.
type PodSecurityContext struct {
	RunAsUser      int32
	RunAsGroup     int32
	FsGroup        int32
	RunAsNonRoot   *bool
	SeccompProfile *SeccompProfile
}

// ContainerSecurityContext is the Security Context of a Container.
type ContainerSecurityContext struct {
	*Capabilities
	Privileged               bool
	SeccompProfile           *SeccompProfile
	RunAsNonRoot             *bool
	AllowPrivilegeEscalation *bool
	ReadOnlyRootFilesystem   *bool
}

// Capabilities is the capabilities a certain Container security context is capable of
type Capabilities struct {
	Add  []string
	Drop []string
}

// SeccompProfileType is the type of seccomp profile used
type SeccompProfileType string

// Seccomp profile types
const (
	SeccompProfileTypeUnconfined     SeccompProfileType = "Unconfined"
	SeccompProfileTypeRuntimeDefault SeccompProfileType = "RuntimeDefault"
	SeccompProfileTypeLocalhost      SeccompProfileType = "Localhost"
)

// SeccompProfile contains fields for unmarshalling a Pod.Spec.Containers.SecurityContext.SeccompProfile
type SeccompProfile struct {
	Type             SeccompProfileType
	LocalhostProfile string
}

var _ Entity = &Container{}

// GetRunningContainers is a function that evaluates to true for running containers.
var GetRunningContainers EntityFilterFunc[*Container] = func(container *Container) bool { return container.State.Running }

// KubernetesPod is an Entity representing a Kubernetes Pod.
type KubernetesPod struct {
	EntityID
	EntityMeta
	Owners                     []KubernetesPodOwner
	PersistentVolumeClaimNames []string
	InitContainers             []OrchestratorContainer
	Containers                 []OrchestratorContainer // Pod spec order. Containers that have not started have an empty ID and no Container entity.
	EphemeralContainers        []OrchestratorContainer
	Ready                      bool
	Phase                      string
	IP                         string
	PriorityClass              string
	QOSClass                   string
	GPUVendorList              []string `proto:"ignore"`
	RuntimeClass               string
	KubeServices               []string
	NamespaceLabels            map[string]string
	NamespaceAnnotations       map[string]string `proto:"ignore"`
	FinishedAt                 time.Time         `proto:"ignore"`
	SecurityContext            *PodSecurityContext
	Resources                  ContainerResources `proto:"ignore"`
	DeletionTimestamp          *time.Time         `proto:"ignore"`
	ReadyTimestamp             *time.Time         `proto:"ignore"`

	// The host namespace fields are only set by the kubelet and node
	// orchestrator collectors. Pods from the kube-apiserver collector leave
	// them at their zero value, whatever the pod spec says.
	HostNetwork bool
	HostPID     bool
	HostIPC     bool
	// HostUsers is nil when spec.hostUsers is unset, which Kubernetes reads
	// as true: the pod shares the host user namespace.
	HostUsers *bool

	// The following fields are only needed for the kubelet check or KSM check
	// when configured to emit pod metrics from the node agent. That means only
	// the node agent needs them, so for now they're not added to the protobufs.
	CreationTimestamp          time.Time                   `proto:"ignore"`
	StartTime                  *time.Time                  `proto:"ignore"`
	NodeName                   string                      `proto:"ignore"`
	HostIP                     string                      `proto:"ignore"`
	InitContainerStatuses      []KubernetesContainerStatus `proto:"ignore"`
	ContainerStatuses          []KubernetesContainerStatus `proto:"ignore"`
	EphemeralContainerStatuses []KubernetesContainerStatus `proto:"ignore"`
	Conditions                 []KubernetesPodCondition    `proto:"ignore"`
	Volumes                    []KubernetesPodVolume       `proto:"ignore"`
	Tolerations                []KubernetesPodToleration   `proto:"ignore"`
	Reason                     string                      `proto:"ignore"`

	// AutoscalerKinds are the kinds of the autoscalers that target the pod's
	// workload. Only set on node agents, by the kubemetadata collector.
	AutoscalerKinds []AutoscalerKind `proto:"ignore"`
}

// GetID implements Entity#GetID.
func (p KubernetesPod) GetID() EntityID {
	return p.EntityID
}

// Merge implements Entity#Merge.
func (p *KubernetesPod) Merge(e Entity) error {
	pp, ok := e.(*KubernetesPod)
	if !ok {
		return fmt.Errorf("cannot merge KubernetesPod with different kind %T", e)
	}

	return merge(p, pp)
}

// DeepCopy implements Entity#DeepCopy.
func (p KubernetesPod) DeepCopy() Entity {
	cp := deepcopy.Copy(p).(KubernetesPod)
	return &cp
}

// String implements Entity#String.
func (p KubernetesPod) String(verbose bool) string {
	var sb strings.Builder
	_, _ = fmt.Fprintln(&sb, "----------- Entity ID -----------")
	_, _ = fmt.Fprintln(&sb, p.EntityID.String(verbose))

	_, _ = fmt.Fprintln(&sb, "----------- Entity Meta -----------")
	_, _ = fmt.Fprint(&sb, p.EntityMeta.String(verbose))

	if len(p.Owners) > 0 {
		_, _ = fmt.Fprintln(&sb, "----------- Owners -----------")
		for _, o := range p.Owners {
			_, _ = fmt.Fprint(&sb, o.String(verbose))
		}
	}

	if len(p.InitContainers) > 0 {
		_, _ = fmt.Fprintln(&sb, "----------- Init Containers -----------")
		for _, c := range p.InitContainers {
			_, _ = fmt.Fprint(&sb, c.String(verbose))
		}
	}

	if len(p.Containers) > 0 {
		_, _ = fmt.Fprintln(&sb, "----------- Containers -----------")
		for _, c := range p.Containers {
			_, _ = fmt.Fprint(&sb, c.String(verbose))
		}
	}

	if len(p.EphemeralContainers) > 0 {
		_, _ = fmt.Fprintln(&sb, "----------- Ephemeral Containers -----------")
		for _, c := range p.EphemeralContainers {
			_, _ = fmt.Fprint(&sb, c.String(verbose))
		}
	}

	_, _ = fmt.Fprintln(&sb, "----------- Pod Info -----------")
	_, _ = fmt.Fprintln(&sb, "Ready:", p.Ready)
	_, _ = fmt.Fprintln(&sb, "Phase:", p.Phase)
	_, _ = fmt.Fprintln(&sb, "IP:", p.IP)

	if verbose {
		_, _ = fmt.Fprintln(&sb, "Priority Class:", p.PriorityClass)
		_, _ = fmt.Fprintln(&sb, "QOS Class:", p.QOSClass)
		_, _ = fmt.Fprintln(&sb, "GPU Vendor:", p.GPUVendorList)
		_, _ = fmt.Fprintln(&sb, "Runtime Class:", p.RuntimeClass)
		_, _ = fmt.Fprintln(&sb, "PVCs:", sliceToString(p.PersistentVolumeClaimNames))
		_, _ = fmt.Fprintln(&sb, "Kube Services:", sliceToString(p.KubeServices))
		_, _ = fmt.Fprintln(&sb, "Autoscaler Kinds:", p.AutoscalerKinds)
		_, _ = fmt.Fprintln(&sb, "Namespace Labels:", mapToString(p.NamespaceLabels))
		_, _ = fmt.Fprintln(&sb, "Namespace Annotations:", mapToString(p.NamespaceAnnotations))

		if !p.FinishedAt.IsZero() {
			_, _ = fmt.Fprintln(&sb, "Finished At:", p.FinishedAt)
		}

		if !p.CreationTimestamp.IsZero() {
			_, _ = fmt.Fprintln(&sb, "Creation Timestamp:", p.CreationTimestamp)
		}

		if p.StartTime != nil {
			_, _ = fmt.Fprintln(&sb, "Start Time:", *p.StartTime)
		}

		if p.NodeName != "" {
			_, _ = fmt.Fprintln(&sb, "Node Name:", p.NodeName)
		}

		if p.HostIP != "" {
			_, _ = fmt.Fprintln(&sb, "Host IP:", p.HostIP)
		}

		_, _ = fmt.Fprintln(&sb, "Host Network:", p.HostNetwork)
		_, _ = fmt.Fprintln(&sb, "Host PID:", p.HostPID)
		_, _ = fmt.Fprintln(&sb, "Host IPC:", p.HostIPC)
		if p.HostUsers != nil {
			_, _ = fmt.Fprintln(&sb, "Host Users:", *p.HostUsers)
		}

		if len(p.InitContainerStatuses) > 0 {
			_, _ = fmt.Fprintln(&sb, "----------- Init Container Statuses -----------")
			for _, cs := range p.InitContainerStatuses {
				_, _ = fmt.Fprint(&sb, cs.String(verbose))
			}
		}

		if len(p.ContainerStatuses) > 0 {
			_, _ = fmt.Fprintln(&sb, "----------- Container Statuses -----------")
			for _, cs := range p.ContainerStatuses {
				_, _ = fmt.Fprint(&sb, cs.String(verbose))
			}
		}

		if len(p.Conditions) > 0 {
			_, _ = fmt.Fprintln(&sb, "----------- Conditions -----------")
			for _, c := range p.Conditions {
				_, _ = fmt.Fprintln(&sb, c.String(verbose))
			}
		}

		if len(p.Volumes) > 0 {
			_, _ = fmt.Fprintln(&sb, "----------- Volumes -----------")
			for _, v := range p.Volumes {
				_, _ = fmt.Fprint(&sb, v.String(verbose))
			}
		}

		if len(p.Tolerations) > 0 {
			_, _ = fmt.Fprintln(&sb, "----------- Tolerations -----------")
			for _, t := range p.Tolerations {
				_, _ = fmt.Fprint(&sb, t.String(verbose))
			}
		}

		if p.Reason != "" {
			_, _ = fmt.Fprintln(&sb, "Reason:", p.Reason)
		}
	}

	if p.SecurityContext != nil {
		_, _ = fmt.Fprintln(&sb, "----------- Pod Security Context -----------")
		_, _ = fmt.Fprintln(&sb, "RunAsUser:", p.SecurityContext.RunAsUser)
		_, _ = fmt.Fprintln(&sb, "RunAsGroup:", p.SecurityContext.RunAsGroup)
		_, _ = fmt.Fprintln(&sb, "FsGroup:", p.SecurityContext.FsGroup)
	}

	return sb.String()
}

// GetAllContainers returns all containers, including init containers and ephemeral containers.
func (p KubernetesPod) GetAllContainers() []OrchestratorContainer {
	return append(append(p.InitContainers, p.Containers...), p.EphemeralContainers...)
}

// AutoscalerTarget is a workload that autoscalers can target.
type AutoscalerTarget struct {
	Kind      AutoscalerTargetKind
	Namespace string
	Name      string
}

// AutoscalerTarget returns the workload of the pod that an autoscaler can
// target (Deployment, StatefulSet or Argo Rollout), found from the pod owners.
// It returns false if the pod doesn't belong to such a workload.
func (p *KubernetesPod) AutoscalerTarget() (AutoscalerTarget, bool) {
	for _, owner := range p.Owners {
		kind, name := kubernetes.ResolvePodRootOwner(owner.Kind, owner.Name, p.Labels)
		switch kind {
		case kubernetes.DeploymentKind:
			return AutoscalerTarget{Namespace: p.Namespace, Kind: AutoscalerTargetDeployment, Name: name}, true
		case kubernetes.StatefulSetKind:
			return AutoscalerTarget{Namespace: p.Namespace, Kind: AutoscalerTargetStatefulSet, Name: name}, true
		case kubernetes.RolloutKind:
			return AutoscalerTarget{Namespace: p.Namespace, Kind: AutoscalerTargetArgoRollout, Name: name}, true
		}
	}
	return AutoscalerTarget{}, false
}

var _ Entity = &KubernetesPod{}

// KubernetesPodOwner is extracted from a pod's owner references.
type KubernetesPodOwner struct {
	Kind       string
	Name       string
	ID         string
	Group      string
	Controller *bool `proto:"ignore"`
}

// String returns a string representation of KubernetesPodOwner.
func (o KubernetesPodOwner) String(verbose bool) string {
	var sb strings.Builder
	_, _ = fmt.Fprintln(&sb, "Kind:", o.Kind, "Name:", o.Name)

	if verbose {
		_, _ = fmt.Fprintln(&sb, "ID:", o.ID)
	}

	return sb.String()
}

// KubernetesPodVolume represents a volume in a Kubernetes pod.
type KubernetesPodVolume struct {
	Name                  string
	PersistentVolumeClaim *KubernetesPersistentVolumeClaim
	Ephemeral             *KubernetesEphemeralVolume
}

// String returns a string representation of KubernetesPodVolume.
func (v KubernetesPodVolume) String(_ bool) string {
	var sb strings.Builder
	_, _ = fmt.Fprintln(&sb, "Name:", v.Name)

	if v.PersistentVolumeClaim != nil {
		_, _ = fmt.Fprintln(&sb, "PVC ClaimName:", v.PersistentVolumeClaim.ClaimName)
		_, _ = fmt.Fprintln(&sb, "PVC ReadOnly:", v.PersistentVolumeClaim.ReadOnly)
	}

	if v.Ephemeral != nil {
		_, _ = fmt.Fprintln(&sb, "Ephemeral Volume UID:", v.Ephemeral.UID)
		_, _ = fmt.Fprintln(&sb, "Ephemeral Volume Name:", v.Ephemeral.Name)
		_, _ = fmt.Fprintln(&sb, "Ephemeral Volume Annotations:", v.Ephemeral.Annotations)
		_, _ = fmt.Fprintln(&sb, "Ephemeral Volume Labels:", v.Ephemeral.Labels)
	}

	return sb.String()
}

// KubernetesPersistentVolumeClaim represents a PVC volume source.
type KubernetesPersistentVolumeClaim struct {
	ClaimName string
	ReadOnly  bool
}

// KubernetesEphemeralVolume represents an ephemeral volume source.
type KubernetesEphemeralVolume struct {
	Name        string
	UID         string
	Annotations map[string]string
	Labels      map[string]string
}

// KubernetesPodToleration represents a toleration in a Kubernetes pod.
type KubernetesPodToleration struct {
	Key               string
	Operator          string
	Value             string
	Effect            string
	TolerationSeconds *int64
}

// String returns a string representation of KubernetesPodToleration.
func (t KubernetesPodToleration) String(_ bool) string {
	var sb strings.Builder
	_, _ = fmt.Fprintln(&sb, "Key:", t.Key)
	_, _ = fmt.Fprintln(&sb, "Operator:", t.Operator)
	_, _ = fmt.Fprintln(&sb, "Value:", t.Value)
	_, _ = fmt.Fprintln(&sb, "Effect:", t.Effect)

	if t.TolerationSeconds != nil {
		_, _ = fmt.Fprintln(&sb, "TolerationSeconds:", *t.TolerationSeconds)
	}

	return sb.String()
}

// KubernetesPodCondition represents a condition in a Kubernetes pod status.
type KubernetesPodCondition struct {
	Type               string
	Status             string
	Reason             string
	LastTransitionTime time.Time
}

// String returns a string representation of KubernetesPodCondition.
func (c KubernetesPodCondition) String(_ bool) string {
	return fmt.Sprintf("Type: %s, Status: %s", c.Type, c.Status)
}

// KubernetesContainerStatus represents the status of a container in a Kubernetes pod.
type KubernetesContainerStatus struct {
	ContainerID          string
	Name                 string
	Image                string
	ImageID              string
	Ready                bool
	RestartCount         int32
	State                KubernetesContainerState
	LastTerminationState KubernetesContainerState
}

// String returns a string representation of KubernetesContainerStatus.
func (cs KubernetesContainerStatus) String(_ bool) string {
	var sb strings.Builder
	_, _ = fmt.Fprintln(&sb, "ContainerID:", cs.ContainerID)
	_, _ = fmt.Fprintln(&sb, "Name:", cs.Name)
	_, _ = fmt.Fprintln(&sb, "Image:", cs.Image)
	_, _ = fmt.Fprintln(&sb, "ImageID:", cs.ImageID)
	_, _ = fmt.Fprintln(&sb, "Ready:", cs.Ready)
	_, _ = fmt.Fprintln(&sb, "RestartCount:", cs.RestartCount)
	_, _ = fmt.Fprint(&sb, cs.State.String(false))
	_, _ = fmt.Fprint(&sb, cs.LastTerminationState.String(false))
	return sb.String()
}

// KubernetesContainerState represents the state of a container.
type KubernetesContainerState struct {
	Waiting    *KubernetesContainerStateWaiting
	Running    *KubernetesContainerStateRunning
	Terminated *KubernetesContainerStateTerminated
}

// String returns a string representation of KubernetesContainerState.
func (cs KubernetesContainerState) String(_ bool) string {
	var sb strings.Builder

	if cs.Running != nil {
		_, _ = fmt.Fprintln(&sb, "State: Running")
		_, _ = fmt.Fprintln(&sb, "StartedAt:", cs.Running.StartedAt)
	} else if cs.Waiting != nil {
		_, _ = fmt.Fprintln(&sb, "State: Waiting")
		_, _ = fmt.Fprintln(&sb, "Reason:", cs.Waiting.Reason)
	} else if cs.Terminated != nil {
		_, _ = fmt.Fprintln(&sb, "State: Terminated")
		_, _ = fmt.Fprintln(&sb, "ExitCode:", cs.Terminated.ExitCode)
		_, _ = fmt.Fprintln(&sb, "Reason:", cs.Terminated.Reason)
		_, _ = fmt.Fprintln(&sb, "StartedAt:", cs.Terminated.StartedAt)
		_, _ = fmt.Fprintln(&sb, "FinishedAt:", cs.Terminated.FinishedAt)
	}

	return sb.String()
}

// KubernetesContainerStateWaiting represents a waiting container state.
type KubernetesContainerStateWaiting struct {
	Reason string
}

// KubernetesContainerStateRunning represents a running container state.
type KubernetesContainerStateRunning struct {
	StartedAt time.Time
}

// KubernetesContainerStateTerminated represents a terminated container state.
type KubernetesContainerStateTerminated struct {
	ExitCode   int32
	StartedAt  time.Time
	FinishedAt time.Time
	Reason     string
}

// KubeMetadataEntityID is a unique ID for Kube Metadata Entity
type KubeMetadataEntityID string

// KubernetesMetadata is an Entity representing kubernetes resource metadata
type KubernetesMetadata struct {
	EntityID
	EntityMeta
	GVR *schema.GroupVersionResource
}

// GetID implements Entity#GetID.
func (m *KubernetesMetadata) GetID() EntityID {
	return m.EntityID
}

// Merge implements Entity#Merge.
func (m *KubernetesMetadata) Merge(e Entity) error {
	mm, ok := e.(*KubernetesMetadata)
	if !ok {
		return fmt.Errorf("cannot merge KubernetesMetadata with different kind %T", e)
	}

	return merge(m, mm)
}

// KubernetesNodeStatus contains status information for a Kubernetes node.
// Field names mirror the json tags of corev1.NodeSystemInfo for wire compatibility.
type KubernetesNodeStatus struct {
	KubeletVersion          string `json:"kubeletVersion"`
	KernelVersion           string `json:"kernelVersion"`
	OSImage                 string `json:"osImage"`
	ContainerRuntimeVersion string `json:"containerRuntimeVersion"`
	Architecture            string `json:"architecture"`
	OperatingSystem         string `json:"operatingSystem"`
}

// KubernetesNodeCondition is a node condition without timestamps, which change on
// every kubelet heartbeat.
type KubernetesNodeCondition struct {
	Type   string
	Status string
}

// KubernetesNode is an Entity representing a Kubernetes Node.
type KubernetesNode struct {
	EntityID
	EntityMeta
	// Status is served as is by the cluster agent /api/v1/info/node endpoint, so it
	// only holds the kubelet info. The fields below are not part of that wire format.
	Status KubernetesNodeStatus
	// Conditions are the node conditions, reduced to type and status.
	Conditions []KubernetesNodeCondition
	// Unschedulable mirrors node.Spec.Unschedulable (set by `kubectl cordon`).
	Unschedulable bool
	// Taints are the node's spec.taints.
	Taints []KubernetesNodeTaint
	// GPUCapacity and GPUAllocatable are the node's status.capacity and
	// status.allocatable of each GPU device plugin resource (see
	// gpu.CountedGPUKubernetesResources: nvidia.com/gpu, nvidia.com/gpu.shared,
	// amd.com/gpu, gpu.intel.com/i915, gpu.intel.com/xe), keyed by resource
	// name. A resource present in the node's capacity or allocatable is in both
	// maps, even with a count of 0, so a node whose
	// device plugin reports no healthy GPU stays visible. MIG resources are in
	// MIGCapacity instead.
	GPUCapacity    map[string]int64
	GPUAllocatable map[string]int64
	// MIGCapacity is the capacity of each NVIDIA MIG resource
	// (nvidia.com/mig-*), keyed by resource name, even with a count of 0. MIG
	// is active when any value is positive: the keys can stay at 0 after MIG is
	// disabled.
	MIGCapacity map[string]int64
}

// KubernetesNodeTaint is a taint of a Kubernetes node.
type KubernetesNodeTaint struct {
	Key    string
	Value  string
	Effect string
}

// GetID implements Entity#GetID.
func (n *KubernetesNode) GetID() EntityID {
	return n.EntityID
}

// Merge implements Entity#Merge.
func (n *KubernetesNode) Merge(e Entity) error {
	nn, ok := e.(*KubernetesNode)
	if !ok {
		return fmt.Errorf("cannot merge KubernetesNode with different kind %T", e)
	}

	return merge(n, nn)
}

// DeepCopy implements Entity#DeepCopy.
func (n KubernetesNode) DeepCopy() Entity {
	cn := deepcopy.Copy(n).(KubernetesNode)
	return &cn
}

// String implements Entity#String.
func (n KubernetesNode) String(verbose bool) string {
	var sb strings.Builder
	_, _ = fmt.Fprintln(&sb, "----------- Entity ID -----------")
	_, _ = fmt.Fprint(&sb, n.EntityID.String(verbose))
	_, _ = fmt.Fprintln(&sb, "----------- Entity Meta -----------")
	_, _ = fmt.Fprint(&sb, n.EntityMeta.String(verbose))
	if verbose {
		_, _ = fmt.Fprintln(&sb, "----------- Node Status -----------")
		_, _ = fmt.Fprintln(&sb, "KubeletVersion:", n.Status.KubeletVersion)
		_, _ = fmt.Fprintln(&sb, "KernelVersion:", n.Status.KernelVersion)
		_, _ = fmt.Fprintln(&sb, "OSImage:", n.Status.OSImage)
		_, _ = fmt.Fprintln(&sb, "ContainerRuntimeVersion:", n.Status.ContainerRuntimeVersion)
		_, _ = fmt.Fprintln(&sb, "Architecture:", n.Status.Architecture)
		_, _ = fmt.Fprintln(&sb, "OperatingSystem:", n.Status.OperatingSystem)
		_, _ = fmt.Fprintln(&sb, "Unschedulable:", n.Unschedulable)
		for _, taint := range n.Taints {
			_, _ = fmt.Fprintf(&sb, "Taint: %s=%s:%s\n", taint.Key, taint.Value, taint.Effect)
		}
		if len(n.GPUCapacity) > 0 {
			_, _ = fmt.Fprintln(&sb, "GPU Capacity:", n.GPUCapacity)
			_, _ = fmt.Fprintln(&sb, "GPU Allocatable:", n.GPUAllocatable)
		}
		if len(n.MIGCapacity) > 0 {
			_, _ = fmt.Fprintln(&sb, "MIG Capacity:", n.MIGCapacity)
		}
		for _, c := range n.Conditions {
			_, _ = fmt.Fprintf(&sb, "Condition: %s=%s\n", c.Type, c.Status)
		}
	}
	return sb.String()
}

var _ Entity = &KubernetesNode{}

// KubeletMetrics contains collection-level metrics from the kubelet
type KubeletMetrics struct {
	EntityID
	ExpiredPodCount int
}

// GetID implements Entity#GetID.
func (km *KubeletMetrics) GetID() EntityID {
	return km.EntityID
}

// Merge implements Entity#Merge.
func (km *KubeletMetrics) Merge(e Entity) error {
	other, ok := e.(*KubeletMetrics)
	if !ok {
		return fmt.Errorf("cannot merge KubeletMetrics with different kind %T", e)
	}

	return merge(km, other)
}

// DeepCopy implements Entity#DeepCopy.
func (km KubeletMetrics) DeepCopy() Entity {
	ckm := deepcopy.Copy(km).(KubeletMetrics)
	return &ckm
}

// String implements Entity#String
func (km *KubeletMetrics) String(verbose bool) string {
	var sb strings.Builder
	_, _ = fmt.Fprintln(&sb, "----------- Entity ID -----------")
	_, _ = fmt.Fprint(&sb, km.EntityID.String(verbose))
	_, _ = fmt.Fprintln(&sb, "Expired pods count:", km.ExpiredPodCount)
	return sb.String()
}

// DeepCopy implements Entity#DeepCopy.
func (m KubernetesMetadata) DeepCopy() Entity {
	cm := deepcopy.Copy(m).(KubernetesMetadata)
	return &cm
}

// String implements Entity#String
func (m *KubernetesMetadata) String(verbose bool) string {
	var sb strings.Builder
	_, _ = fmt.Fprintln(&sb, "----------- Entity ID -----------")
	_, _ = fmt.Fprintln(&sb, m.EntityID.String(verbose))

	_, _ = fmt.Fprintln(&sb, "----------- Entity Meta -----------")
	_, _ = fmt.Fprint(&sb, m.EntityMeta.String(verbose))

	if verbose {
		_, _ = fmt.Fprintln(&sb, "----------- Resource -----------")
		_, _ = fmt.Fprintln(&sb, m.GVR.String())
	}

	return sb.String()
}

var _ Entity = &KubernetesMetadata{}

// KubeletConfigSpec is the kubelet configuration, only the
// necessary fields are stored
type KubeletConfigSpec struct {
	APIVersion       string `json:"apiVersion,omitempty"`
	Kind             string `json:"kind,omitempty"`
	CPUManagerPolicy string `json:"cpuManagerPolicy"`
}

// KubeletConfigDocument is the wrapper struct that holds
// the kubelet config
type KubeletConfigDocument struct {
	KubeletConfig KubeletConfigSpec `json:"kubeletconfig"`
}

// String implements KubeletConfig#String
func (kc KubeletConfigDocument) String() string {
	out, err := json.MarshalIndent(kc, "", "  ")
	if err != nil {
		return fmt.Sprintf("error: %v", err)
	}
	return string(out)
}

// Kubelet is an Entity representing the kubelet, right now it only holds
// the kubelet configuration
type Kubelet struct {
	EntityID
	EntityMeta
	ConfigDocument KubeletConfigDocument
	RawConfig      []byte
	NodeName       string
}

// GetID implements Entity#GetID
func (ku *Kubelet) GetID() EntityID {
	return ku.EntityID
}

// Merge implements Entity#Merge
func (ku *Kubelet) Merge(e Entity) error {
	k, ok := e.(*Kubelet)
	if !ok {
		return fmt.Errorf("cannot merge Kubelet with different kind %T", e)
	}

	return merge(k, ku)
}

// DeepCopy implements Entity#DeepCopy.
func (ku Kubelet) DeepCopy() Entity {
	cd := deepcopy.Copy(ku).(Kubelet)
	return &cd
}

// String implements Entity#String.
func (ku *Kubelet) String(verbose bool) string {
	var sb strings.Builder
	_, _ = fmt.Fprintln(&sb, "----------- Entity ID -----------")
	_, _ = fmt.Fprintln(&sb, ku.EntityID.String(verbose))

	_, _ = fmt.Fprintln(&sb, "----------- Entity Meta -----------")
	_, _ = fmt.Fprint(&sb, ku.EntityMeta.String(verbose))

	if verbose {
		_, _ = fmt.Fprintln(&sb, "----------- Configuration -----------")
		_, _ = fmt.Fprintln(&sb, ku.ConfigDocument.String())
	}

	return sb.String()
}

var _ Entity = &Kubelet{}

// KubernetesDeployment is an Entity representing a Kubernetes Deployment.
type KubernetesDeployment struct {
	EntityID
	EntityMeta
	Env     string
	Service string
	Version string

	// InjectableLanguages indicate containers languages that can be injected by the admission controller
	// These languages are determined by parsing the deployment annotations
	InjectableLanguages languagemodels.ContainersLanguages

	// DetectedLanguages languages indicate containers languages detected and reported by the language
	// detection server.
	DetectedLanguages languagemodels.ContainersLanguages
}

// GetID implements Entity#GetID.
func (d *KubernetesDeployment) GetID() EntityID {
	return d.EntityID
}

// Merge implements Entity#Merge.
func (d *KubernetesDeployment) Merge(e Entity) error {
	dd, ok := e.(*KubernetesDeployment)
	if !ok {
		return fmt.Errorf("cannot merge KubernetesDeployment with different kind %T", e)
	}

	return merge(d, dd)
}

// DeepCopy implements Entity#DeepCopy.
func (d KubernetesDeployment) DeepCopy() Entity {
	cd := deepcopy.Copy(d).(KubernetesDeployment)
	return &cd
}

// String implements Entity#String
func (d KubernetesDeployment) String(verbose bool) string {
	var sb strings.Builder
	_, _ = fmt.Fprintln(&sb, "----------- Entity ID -----------")
	_, _ = fmt.Fprintln(&sb, d.EntityID.String(verbose))
	_, _ = fmt.Fprintln(&sb, "----------- Entity Meta -----------")
	_, _ = fmt.Fprint(&sb, d.EntityMeta.String(verbose))
	_, _ = fmt.Fprintln(&sb, "----------- Unified Service Tagging -----------")
	_, _ = fmt.Fprintln(&sb, "Env :", d.Env)
	_, _ = fmt.Fprintln(&sb, "Service :", d.Service)
	_, _ = fmt.Fprintln(&sb, "Version :", d.Version)

	langPrinter := func(containersLanguages languagemodels.ContainersLanguages) {
		initContainersInfo := make([]string, 0, len(containersLanguages))
		containersInfo := make([]string, 0, len(containersLanguages))

		for container, languages := range containersLanguages {
			var langSb strings.Builder

			for lang := range languages {

				if langSb.Len() != 0 {
					_, _ = langSb.WriteString(",")
				}
				_, _ = langSb.WriteString(string(lang))
			}

			if container.Init {
				initContainersInfo = append(initContainersInfo, fmt.Sprintf("InitContainer %s=>[%s]\n", container.Name, langSb.String()))
			} else {
				containersInfo = append(initContainersInfo, fmt.Sprintf("Container %s=>[%s]\n", container.Name, langSb.String()))
			}

			for _, info := range initContainersInfo {
				_, _ = fmt.Fprint(&sb, info)
			}

			for _, info := range containersInfo {
				_, _ = fmt.Fprint(&sb, info)
			}
		}
	}
	_, _ = fmt.Fprintln(&sb, "----------- Injectable Languages -----------")
	langPrinter(d.InjectableLanguages)

	_, _ = fmt.Fprintln(&sb, "----------- Detected Languages -----------")
	langPrinter(d.DetectedLanguages)
	return sb.String()
}

var _ Entity = &KubernetesDeployment{}

// KueueQueueType identifies the Kueue queue resource type.
type KueueQueueType string

const (
	// KueueLocalQueue is a namespaced Kueue LocalQueue.
	KueueLocalQueue KueueQueueType = "localqueue"
	// KueueClusterQueue is a cluster-scoped Kueue ClusterQueue.
	KueueClusterQueue KueueQueueType = "clusterqueue"
)

// GenerateKueueQueueEntityID returns the workloadmeta entity ID for a Kueue queue.
func GenerateKueueQueueEntityID(queueType KueueQueueType, namespace, name string) (string, error) {
	switch queueType {
	case KueueLocalQueue:
		return string(queueType) + "/" + namespace + "/" + name, nil
	case KueueClusterQueue:
		return string(queueType) + "//" + name, nil
	default:
		return "", fmt.Errorf("unsupported Kueue queue type %q", queueType)
	}
}

// KubernetesKueueQueue is an Entity representing a Kueue LocalQueue or ClusterQueue.
type KubernetesKueueQueue struct {
	EntityID
	EntityMeta
	QueueType        KueueQueueType
	ClusterQueueName string
}

// GetID implements Entity#GetID.
func (q *KubernetesKueueQueue) GetID() EntityID {
	return q.EntityID
}

// Merge implements Entity#Merge.
func (q *KubernetesKueueQueue) Merge(e Entity) error {
	qq, ok := e.(*KubernetesKueueQueue)
	if !ok {
		return fmt.Errorf("cannot merge KubernetesKueueQueue with different kind %T", e)
	}

	return merge(q, qq)
}

// DeepCopy implements Entity#DeepCopy.
func (q KubernetesKueueQueue) DeepCopy() Entity {
	cq := deepcopy.Copy(q).(KubernetesKueueQueue)
	return &cq
}

// String implements Entity#String.
func (q KubernetesKueueQueue) String(verbose bool) string {
	var sb strings.Builder
	_, _ = fmt.Fprintln(&sb, "----------- Entity ID -----------")
	_, _ = fmt.Fprintln(&sb, q.EntityID.String(verbose))
	_, _ = fmt.Fprintln(&sb, "----------- Entity Meta -----------")
	_, _ = fmt.Fprint(&sb, q.EntityMeta.String(verbose))
	_, _ = fmt.Fprintln(&sb, "----------- Kueue Queue -----------")
	_, _ = fmt.Fprintln(&sb, "Queue Type:", q.QueueType)
	_, _ = fmt.Fprintln(&sb, "Cluster Queue:", q.ClusterQueueName)
	return sb.String()
}

var _ Entity = &KubernetesKueueQueue{}

// GenerateKueueResourceFlavorEntityID returns the workloadmeta entity ID for a Kueue ResourceFlavor.
func GenerateKueueResourceFlavorEntityID(name string) string {
	return name
}

// KubernetesKueueResourceFlavor is an Entity representing a Kueue ResourceFlavor.
type KubernetesKueueResourceFlavor struct {
	EntityID
	EntityMeta
	NodeAffinityLabels map[string]string
	// TopologyName is spec.topologyName: the Kueue Topology used for
	// topology-aware scheduling on this flavor's nodes. Empty when unset. Only
	// set in the Cluster Agent: the kube metadata stream doesn't send it to node
	// agents.
	TopologyName string
	// Tolerations are spec.tolerations: the taints of this flavor's nodes that
	// workloads admitted on it tolerate. Only set in the Cluster Agent, like
	// TopologyName.
	Tolerations []KubernetesPodToleration
}

// GetID implements Entity#GetID.
func (rf *KubernetesKueueResourceFlavor) GetID() EntityID {
	return rf.EntityID
}

// Merge implements Entity#Merge.
func (rf *KubernetesKueueResourceFlavor) Merge(e Entity) error {
	rrf, ok := e.(*KubernetesKueueResourceFlavor)
	if !ok {
		return fmt.Errorf("cannot merge KubernetesKueueResourceFlavor with different kind %T", e)
	}

	return merge(rf, rrf)
}

// DeepCopy implements Entity#DeepCopy.
func (rf KubernetesKueueResourceFlavor) DeepCopy() Entity {
	crf := deepcopy.Copy(rf).(KubernetesKueueResourceFlavor)
	return &crf
}

// String implements Entity#String.
func (rf KubernetesKueueResourceFlavor) String(verbose bool) string {
	var sb strings.Builder
	_, _ = fmt.Fprintln(&sb, "----------- Entity ID -----------")
	_, _ = fmt.Fprintln(&sb, rf.EntityID.String(verbose))
	_, _ = fmt.Fprintln(&sb, "----------- Entity Meta -----------")
	_, _ = fmt.Fprint(&sb, rf.EntityMeta.String(verbose))
	_, _ = fmt.Fprintln(&sb, "----------- Kueue Resource Flavor -----------")
	_, _ = fmt.Fprintln(&sb, "Node Affinity Labels:", rf.NodeAffinityLabels)
	if rf.TopologyName != "" {
		_, _ = fmt.Fprintln(&sb, "Topology:", rf.TopologyName)
	}
	for _, toleration := range rf.Tolerations {
		_, _ = fmt.Fprint(&sb, toleration.String(verbose))
	}
	return sb.String()
}

var _ Entity = &KubernetesKueueResourceFlavor{}

// GenerateKueueTopologyEntityID returns the workloadmeta entity ID for a Kueue Topology.
func GenerateKueueTopologyEntityID(name string) string {
	return name
}

// KubernetesKueueTopology is an Entity representing a cluster-scoped Kueue
// Topology, used by topology-aware scheduling. Only the Cluster Agent collects
// it.
type KubernetesKueueTopology struct {
	EntityID
	EntityMeta
	// Levels are the node label keys of spec.levels, from the coarsest level
	// (e.g. block) to the finest (e.g. host).
	Levels []string
}

// GetID implements Entity#GetID.
func (t *KubernetesKueueTopology) GetID() EntityID {
	return t.EntityID
}

// Merge implements Entity#Merge.
func (t *KubernetesKueueTopology) Merge(e Entity) error {
	tt, ok := e.(*KubernetesKueueTopology)
	if !ok {
		return fmt.Errorf("cannot merge KubernetesKueueTopology with different kind %T", e)
	}

	return merge(t, tt)
}

// DeepCopy implements Entity#DeepCopy.
func (t KubernetesKueueTopology) DeepCopy() Entity {
	ct := deepcopy.Copy(t).(KubernetesKueueTopology)
	return &ct
}

// String implements Entity#String.
func (t KubernetesKueueTopology) String(verbose bool) string {
	var sb strings.Builder
	_, _ = fmt.Fprintln(&sb, "----------- Entity ID -----------")
	_, _ = fmt.Fprintln(&sb, t.EntityID.String(verbose))
	_, _ = fmt.Fprintln(&sb, "----------- Entity Meta -----------")
	_, _ = fmt.Fprint(&sb, t.EntityMeta.String(verbose))
	_, _ = fmt.Fprintln(&sb, "----------- Kueue Topology -----------")
	_, _ = fmt.Fprintln(&sb, "Levels:", t.Levels)
	return sb.String()
}

var _ Entity = &KubernetesKueueTopology{}

// GenerateKAITopologyEntityID returns the workloadmeta entity ID for a KAI
// Scheduler Topology.
func GenerateKAITopologyEntityID(name string) string {
	return name
}

// KubernetesKAITopology is an Entity representing a cluster-scoped KAI
// Scheduler Topology (kai.scheduler/v1alpha1), used by topology-aware
// scheduling. Only the Cluster Agent collects it.
type KubernetesKAITopology struct {
	EntityID
	EntityMeta
	// Levels are the node label keys of spec.levels, from the coarsest level
	// (e.g. block) to the finest (e.g. host).
	Levels []string
}

// GetID implements Entity#GetID.
func (t *KubernetesKAITopology) GetID() EntityID {
	return t.EntityID
}

// Merge implements Entity#Merge.
func (t *KubernetesKAITopology) Merge(e Entity) error {
	tt, ok := e.(*KubernetesKAITopology)
	if !ok {
		return fmt.Errorf("cannot merge KubernetesKAITopology with different kind %T", e)
	}

	return merge(t, tt)
}

// DeepCopy implements Entity#DeepCopy.
func (t KubernetesKAITopology) DeepCopy() Entity {
	ct := deepcopy.Copy(t).(KubernetesKAITopology)
	return &ct
}

// String implements Entity#String.
func (t KubernetesKAITopology) String(verbose bool) string {
	var sb strings.Builder
	_, _ = fmt.Fprintln(&sb, "----------- Entity ID -----------")
	_, _ = fmt.Fprintln(&sb, t.EntityID.String(verbose))
	_, _ = fmt.Fprintln(&sb, "----------- Entity Meta -----------")
	_, _ = fmt.Fprint(&sb, t.EntityMeta.String(verbose))
	_, _ = fmt.Fprintln(&sb, "----------- KAI Topology -----------")
	_, _ = fmt.Fprintln(&sb, "Levels:", t.Levels)
	return sb.String()
}

var _ Entity = &KubernetesKAITopology{}

// GenerateKueueWorkloadEntityID returns the workloadmeta entity ID for a Kueue Workload.
func GenerateKueueWorkloadEntityID(namespace, name string) string {
	return namespace + "/" + name
}

// KueuePodSetAssignment is a Kueue Workload pod set assignment.
type KueuePodSetAssignment struct {
	Name    string
	Flavors map[string]string
}

// KubernetesKueueWorkload is an Entity representing a Kueue Workload.
type KubernetesKueueWorkload struct {
	EntityID
	EntityMeta
	QueueName              string
	ClusterQueueName       string
	PodSetAssignments      []KueuePodSetAssignment
	PodTemplateLabels      map[string]string
	PodTemplateAnnotations map[string]string

	// SchedulerEvents holds what the Cluster Agent needs to emit Workload
	// events and compute their scheduling goodput, and is nil for any other
	// consumer. It is an interface so that the type that carries the data stays
	// out of the Agents that never use it.
	SchedulerEvents any
}

// GetID implements Entity#GetID.
func (w *KubernetesKueueWorkload) GetID() EntityID {
	return w.EntityID
}

// Merge implements Entity#Merge.
func (w *KubernetesKueueWorkload) Merge(e Entity) error {
	ww, ok := e.(*KubernetesKueueWorkload)
	if !ok {
		return fmt.Errorf("cannot merge KubernetesKueueWorkload with different kind %T", e)
	}

	return merge(w, ww)
}

// DeepCopy implements Entity#DeepCopy.
func (w KubernetesKueueWorkload) DeepCopy() Entity {
	cw := deepcopy.Copy(w).(KubernetesKueueWorkload)
	return &cw
}

// String implements Entity#String.
func (w KubernetesKueueWorkload) String(verbose bool) string {
	var sb strings.Builder
	_, _ = fmt.Fprintln(&sb, "----------- Entity ID -----------")
	_, _ = fmt.Fprintln(&sb, w.EntityID.String(verbose))
	_, _ = fmt.Fprintln(&sb, "----------- Entity Meta -----------")
	_, _ = fmt.Fprint(&sb, w.EntityMeta.String(verbose))
	_, _ = fmt.Fprintln(&sb, "----------- Kueue Workload -----------")
	_, _ = fmt.Fprintln(&sb, "Queue:", w.QueueName)
	_, _ = fmt.Fprintln(&sb, "Cluster Queue:", w.ClusterQueueName)
	_, _ = fmt.Fprintln(&sb, "Pod Set Assignments:", w.PodSetAssignments)
	_, _ = fmt.Fprintln(&sb, "Pod Template Labels:", mapToScrubbedJSONString(w.PodTemplateLabels))
	_, _ = fmt.Fprintln(&sb, "Pod Template Annotations:", mapToScrubbedJSONString(w.PodTemplateAnnotations))
	return sb.String()
}

var _ Entity = &KubernetesKueueWorkload{}

// GenerateKAIPodGroupEntityID returns the workloadmeta entity ID for a KAI PodGroup.
func GenerateKAIPodGroupEntityID(namespace, name string) string {
	return namespace + "/" + name
}

// KubernetesKAIPodGroup is an Entity representing a KAI Scheduler PodGroup.
type KubernetesKAIPodGroup struct {
	EntityID
	EntityMeta
	QueueName string

	// SchedulerEvents holds what the Cluster Agent needs to emit PodGroup
	// events and compute their scheduling goodput, and is nil for any other
	// consumer. It is an interface so that the type that carries the data stays
	// out of the Agents that never use it.
	SchedulerEvents any
}

// GetID implements Entity#GetID.
func (pg *KubernetesKAIPodGroup) GetID() EntityID {
	return pg.EntityID
}

// Merge implements Entity#Merge.
func (pg *KubernetesKAIPodGroup) Merge(e Entity) error {
	ppg, ok := e.(*KubernetesKAIPodGroup)
	if !ok {
		return fmt.Errorf("cannot merge KubernetesKAIPodGroup with different kind %T", e)
	}

	return merge(pg, ppg)
}

// DeepCopy implements Entity#DeepCopy.
func (pg KubernetesKAIPodGroup) DeepCopy() Entity {
	cpg := deepcopy.Copy(pg).(KubernetesKAIPodGroup)
	return &cpg
}

// String implements Entity#String.
func (pg KubernetesKAIPodGroup) String(verbose bool) string {
	var sb strings.Builder
	_, _ = fmt.Fprintln(&sb, "----------- Entity ID -----------")
	_, _ = fmt.Fprintln(&sb, pg.EntityID.String(verbose))
	_, _ = fmt.Fprintln(&sb, "----------- Entity Meta -----------")
	_, _ = fmt.Fprint(&sb, pg.EntityMeta.String(verbose))
	_, _ = fmt.Fprintln(&sb, "----------- KAI PodGroup -----------")
	_, _ = fmt.Fprintln(&sb, "Queue:", pg.QueueName)
	return sb.String()
}

var _ Entity = &KubernetesKAIPodGroup{}

// AutoscalerKind is the kind of autoscaler that targets a workload.
type AutoscalerKind string

const (
	// AutoscalerKindHPA is a HorizontalPodAutoscaler.
	AutoscalerKindHPA AutoscalerKind = "horizontalpodautoscaler"
	// AutoscalerKindVPA is a VerticalPodAutoscaler.
	AutoscalerKindVPA AutoscalerKind = "verticalpodautoscaler"
	// AutoscalerKindWPA is a WatermarkPodAutoscaler.
	AutoscalerKindWPA AutoscalerKind = "watermarkpodautoscaler"
	// AutoscalerKindDPA is a DatadogPodAutoscaler.
	AutoscalerKindDPA AutoscalerKind = "datadogpodautoscaler"
	// AutoscalerKindKEDA is a HorizontalPodAutoscaler managed by a KEDA
	// ScaledObject.
	AutoscalerKindKEDA AutoscalerKind = "keda"
)

// AutoscalerTargetKind is the kind of workload targeted by an autoscaler.
type AutoscalerTargetKind string

const (
	// AutoscalerTargetDeployment is a Deployment.
	AutoscalerTargetDeployment AutoscalerTargetKind = "deployment"
	// AutoscalerTargetStatefulSet is a StatefulSet.
	AutoscalerTargetStatefulSet AutoscalerTargetKind = "statefulset"
	// AutoscalerTargetArgoRollout is an Argo Rollout.
	AutoscalerTargetArgoRollout AutoscalerTargetKind = "argo_rollout"
)

// GenerateKubernetesAutoscalerEntityID returns the workloadmeta entity ID for
// an autoscaler. KEDA autoscalers are HPAs owned by a ScaledObject, so their
// resource is horizontalpodautoscaler.
func GenerateKubernetesAutoscalerEntityID(kind AutoscalerKind, namespace, name string) EntityID {
	resource := string(kind)
	if kind == AutoscalerKindKEDA {
		resource = string(AutoscalerKindHPA)
	}
	return EntityID{
		Kind: KindKubernetesAutoscaler,
		ID:   resource + "/" + namespace + "/" + name,
	}
}

// KubernetesAutoscaler is an Entity representing an autoscaler and the workload
// it targets.
type KubernetesAutoscaler struct {
	EntityID
	EntityMeta
	AutoscalerKind AutoscalerKind
	TargetKind     AutoscalerTargetKind
	TargetName     string
}

// GetID implements Entity#GetID.
func (a *KubernetesAutoscaler) GetID() EntityID {
	return a.EntityID
}

// Merge implements Entity#Merge.
func (a *KubernetesAutoscaler) Merge(e Entity) error {
	aa, ok := e.(*KubernetesAutoscaler)
	if !ok {
		return fmt.Errorf("cannot merge KubernetesAutoscaler with different kind %T", e)
	}

	return merge(a, aa)
}

// DeepCopy implements Entity#DeepCopy.
func (a KubernetesAutoscaler) DeepCopy() Entity {
	ca := deepcopy.Copy(a).(KubernetesAutoscaler)
	return &ca
}

// String implements Entity#String.
func (a KubernetesAutoscaler) String(verbose bool) string {
	var sb strings.Builder
	_, _ = fmt.Fprintln(&sb, "----------- Entity ID -----------")
	_, _ = fmt.Fprint(&sb, a.EntityID.String(verbose))
	_, _ = fmt.Fprintln(&sb, "----------- Entity Meta -----------")
	_, _ = fmt.Fprint(&sb, a.EntityMeta.String(verbose))
	_, _ = fmt.Fprintln(&sb, "----------- Autoscaler -----------")
	_, _ = fmt.Fprintln(&sb, "Autoscaler Kind:", a.AutoscalerKind)
	_, _ = fmt.Fprintln(&sb, "Target Kind:", a.TargetKind)
	_, _ = fmt.Fprintln(&sb, "Target Name:", a.TargetName)
	return sb.String()
}

// Target returns the workload targeted by the autoscaler. Autoscalers can only
// target workloads in their namespace.
func (a *KubernetesAutoscaler) Target() AutoscalerTarget {
	return AutoscalerTarget{
		Kind:      a.TargetKind,
		Namespace: a.Namespace,
		Name:      a.TargetName,
	}
}

var _ Entity = &KubernetesAutoscaler{}

// ECSTaskKnownStatusStopped is the known status of an ECS task that has stopped.
const ECSTaskKnownStatusStopped = "STOPPED"

// MapTags is a map of tags
type MapTags map[string]string

// ECSTask is an Entity representing an ECS Task.
type ECSTask struct {
	EntityID
	EntityMeta
	Tags                    MapTags
	ContainerInstanceTags   MapTags
	ClusterName             string
	ContainerInstanceARN    string `proto:"ignore"`
	ClusterARN              string `proto:"ignore"`
	ServiceARN              string `proto:"ignore"`
	DaemonARN               string `proto:"ignore"`
	TaskDefinitionARN       string `proto:"ignore"`
	AWSAccountID            string
	Region                  string
	AvailabilityZone        string
	Family                  string
	Version                 string
	DesiredStatus           string             `proto:"ignore"`
	KnownStatus             string             `proto:"ignore"`
	PullStartedAt           *time.Time         `proto:"ignore"`
	PullStoppedAt           *time.Time         `proto:"ignore"`
	ExecutionStoppedAt      *time.Time         `proto:"ignore"`
	VPCID                   string             `proto:"ignore"`
	ServiceName             string             `proto:"ignore"`
	DaemonName              string             `proto:"ignore"`
	EphemeralStorageMetrics map[string]int64   `proto:"ignore"`
	Limits                  map[string]float64 `proto:"ignore"`
	LaunchType              ECSLaunchType
	Containers              []OrchestratorContainer
}

// GetID implements Entity#GetID.
func (t ECSTask) GetID() EntityID {
	return t.EntityID
}

// Merge implements Entity#Merge.
func (t *ECSTask) Merge(e Entity) error {
	tt, ok := e.(*ECSTask)
	if !ok {
		return fmt.Errorf("cannot merge ECSTask with different kind %T", e)
	}

	return merge(t, tt)
}

// DeepCopy implements Entity#DeepCopy.
func (t ECSTask) DeepCopy() Entity {
	cp := deepcopy.Copy(t).(ECSTask)
	return &cp
}

// String implements Entity#String.
func (t ECSTask) String(verbose bool) string {
	var sb strings.Builder
	_, _ = fmt.Fprintln(&sb, "----------- Entity ID -----------")
	_, _ = fmt.Fprint(&sb, t.EntityID.String(verbose))

	_, _ = fmt.Fprintln(&sb, "----------- Entity Meta -----------")
	_, _ = fmt.Fprint(&sb, t.EntityMeta.String(verbose))

	_, _ = fmt.Fprintln(&sb, "----------- Containers -----------")
	for _, c := range t.Containers {
		_, _ = fmt.Fprint(&sb, c.String(verbose))
	}

	if verbose {
		_, _ = fmt.Fprintln(&sb, "----------- Task Info -----------")
		_, _ = fmt.Fprintln(&sb, "Tags:", mapToString(t.Tags))
		_, _ = fmt.Fprintln(&sb, "Container Instance Tags:", mapToString(t.ContainerInstanceTags))
		_, _ = fmt.Fprintln(&sb, "Cluster Name:", t.ClusterName)
		_, _ = fmt.Fprintln(&sb, "Region:", t.Region)
		_, _ = fmt.Fprintln(&sb, "Availability Zone:", t.AvailabilityZone)
		_, _ = fmt.Fprintln(&sb, "Family:", t.Family)
		_, _ = fmt.Fprintln(&sb, "Version:", t.Version)
		_, _ = fmt.Fprintln(&sb, "Launch Type:", t.LaunchType)
		_, _ = fmt.Fprintln(&sb, "AWS Account ID:", t.AWSAccountID)
		_, _ = fmt.Fprintln(&sb, "Desired Status:", t.DesiredStatus)
		_, _ = fmt.Fprintln(&sb, "Known Status:", t.KnownStatus)
		_, _ = fmt.Fprintln(&sb, "VPC ID:", t.VPCID)
		_, _ = fmt.Fprintln(&sb, "Ephemeral Storage Metrics:", t.EphemeralStorageMetrics)
		_, _ = fmt.Fprintln(&sb, "Limits:", t.Limits)
		if t.PullStartedAt != nil {
			_, _ = fmt.Fprintln(&sb, "Pull Started At:", *t.PullStartedAt)
		}
		if t.PullStoppedAt != nil {
			_, _ = fmt.Fprintln(&sb, "Pull Stopped At:", *t.PullStoppedAt)
		}
		if t.ExecutionStoppedAt != nil {
			_, _ = fmt.Fprintln(&sb, "Execution Stopped At:", *t.ExecutionStoppedAt)
		}
	}

	return sb.String()
}

var _ Entity = &ECSTask{}

// ContainerImageMetadata is an Entity that represents container image metadata
type ContainerImageMetadata struct {
	EntityID
	EntityMeta
	RepoTags     []string
	RepoDigests  []string
	MediaType    string
	SizeBytes    int64
	OS           string
	OSVersion    string
	Architecture string
	Variant      string
	Created      time.Time
	Layers       []ContainerImageLayer
	SBOM         *CompressedSBOM
}

// ContainerImageLayer represents a layer of a container image
type ContainerImageLayer struct {
	MediaType string
	DiffID    string
	SizeBytes int64
	URLs      []string
	History   *v1.History `proto:"ignore"`
}

// SBOM represents the Software Bill Of Materials (SBOM) of a container
type SBOM struct {
	CycloneDXBOM       *cyclonedx_v1_4.Bom
	GenerationTime     time.Time
	GenerationDuration time.Duration
	GenerationMethod   string // method used to generate the SBOM, converted to the `scan_method` tag: tarball or overlayfs for an image, as reported by the collector of its container runtime (docker, containerd or cri-o), and filesystem for a container scanned through procfs.
	Status             SBOMStatus
	Error              string // needs to be stored as a string otherwise the merge() will favor the nil value
	OSFallback         bool   // the SBOM lists the OS packages alone because its scan with application analyzers failed or ran out of time, until a later scan replaces it

	// UsageIndex maps the files of CycloneDXBOM to its components, for the
	// runtime usage enrichment of the core agent. It is immutable.
	UsageIndex *usage.Index `json:"-"`
}

// CompressedSBOM represents a compressed version of the Software Bill Of Materials (SBOM) of a container
type CompressedSBOM struct {
	Bom                []byte
	GenerationTime     time.Time
	GenerationDuration time.Duration
	GenerationMethod   string
	Status             SBOMStatus
	Error              string
	OSFallback         bool `proto:"ignore"` // read in the core Agent alone

	// UsageIndex maps the files of the BOM to its components, for the
	// runtime usage enrichment of the core agent. It is immutable.
	UsageIndex *usage.Index `proto:"ignore" json:"-"`
}

// GetID implements Entity#GetID.
func (i ContainerImageMetadata) GetID() EntityID {
	return i.EntityID
}

// Merge implements Entity#Merge.
func (i *ContainerImageMetadata) Merge(e Entity) error {
	otherImage, ok := e.(*ContainerImageMetadata)
	if !ok {
		return fmt.Errorf("cannot merge ContainerImageMetadata with different kind %T", e)
	}

	// Save SBOM pointers before the generic merge to prevent mergo from
	// concatenating the compressed Bom []byte fields across sources. Two
	// gzip-encoded protobufs appended byte-for-byte form a valid multistream
	// gzip that decodes to a concatenated protobuf, which duplicates all
	// repeated Components.  We apply our own "prefer dst if non-nil" rule
	// instead: the remote SBOM collector (alphabetically first) always
	// produces an already-enriched SBOM that supersedes the raw Trivy SBOM.
	dstSBOM := i.SBOM
	srcSBOM := otherImage.SBOM

	// Shallow-copy src with SBOM cleared so the generic merge skips it.
	otherImageCopy := *otherImage
	otherImageCopy.SBOM = nil
	i.SBOM = nil

	err := merge(i, &otherImageCopy)

	// Restore SBOM: keep dst's enriched SBOM when available, else fall back to src.
	if dstSBOM != nil {
		i.SBOM = dstSBOM
	} else {
		i.SBOM = srcSBOM
	}

	return err
}

// DeepCopy implements Entity#DeepCopy.
func (i ContainerImageMetadata) DeepCopy() Entity {
	cp := deepcopy.Copy(i).(ContainerImageMetadata)
	return &cp
}

// String implements Entity#String.
func (i ContainerImageMetadata) String(verbose bool) string {
	var sb strings.Builder

	_, _ = fmt.Fprintln(&sb, "----------- Entity ID -----------")
	_, _ = fmt.Fprint(&sb, i.EntityID.String(verbose))

	_, _ = fmt.Fprintln(&sb, "----------- Entity Meta -----------")
	_, _ = fmt.Fprint(&sb, i.EntityMeta.String(verbose))

	_, _ = fmt.Fprintln(&sb, "Repo tags:", i.RepoTags)
	_, _ = fmt.Fprintln(&sb, "Repo digests:", i.RepoDigests)

	if verbose {
		_, _ = fmt.Fprintln(&sb, "Media Type:", i.MediaType)
		_, _ = fmt.Fprintln(&sb, "Size in bytes:", i.SizeBytes)
		_, _ = fmt.Fprintln(&sb, "OS:", i.OS)
		_, _ = fmt.Fprintln(&sb, "OS Version:", i.OSVersion)
		_, _ = fmt.Fprintln(&sb, "Architecture:", i.Architecture)
		_, _ = fmt.Fprintln(&sb, "Variant:", i.Variant)
		_, _ = fmt.Fprintln(&sb, "Created:", i.Created)

		_, _ = fmt.Fprintln(&sb, "----------- SBOM -----------")
		if i.SBOM != nil {
			_, _ = fmt.Fprintln(&sb, "Status:", i.SBOM.Status)
			switch i.SBOM.Status {
			case Success:
				_, _ = fmt.Fprintf(&sb, "Generated in: %.2f seconds\n", i.SBOM.GenerationDuration.Seconds())
				if i.SBOM.OSFallback {
					_, _ = fmt.Fprintln(&sb, "OS packages alone: the scan with application analyzers failed or ran out of time")
				}
			case Failed:
				_, _ = fmt.Fprintf(&sb, "Error: %s\n", i.SBOM.Error)
			default:
			}
			_, _ = fmt.Fprintln(&sb, "Method:", i.SBOM.GenerationMethod)
		} else {
			fmt.Fprintln(&sb, "SBOM is nil")
		}

		_, _ = fmt.Fprintln(&sb, "----------- Layers -----------")
		for _, layer := range i.Layers {
			_, _ = fmt.Fprintln(&sb, layer)
		}
	}

	return sb.String()
}

// String returns a string representation of ContainerImageLayer
func (layer ContainerImageLayer) String() string {
	var sb strings.Builder

	_, _ = fmt.Fprintln(&sb, "Media Type:", layer.MediaType)
	_, _ = fmt.Fprintln(&sb, "Diff ID:", layer.DiffID)
	_, _ = fmt.Fprintln(&sb, "Size in bytes:", layer.SizeBytes)
	_, _ = fmt.Fprintln(&sb, "URLs:", layer.URLs)

	printHistory(&sb, layer.History)

	return sb.String()
}

func printHistory(out io.Writer, history *v1.History) {
	if history == nil {
		_, _ = fmt.Fprintln(out, "History is nil")
		return
	}

	_, _ = fmt.Fprintln(out, "History:")
	_, _ = fmt.Fprintln(out, "- createdAt:", history.Created)
	_, _ = fmt.Fprintln(out, "- createdBy:", history.CreatedBy)
	_, _ = fmt.Fprintln(out, "- comment:", history.Comment)
	_, _ = fmt.Fprintln(out, "- emptyLayer:", history.EmptyLayer)
}

var _ Entity = &ContainerImageMetadata{}

// Service contains service discovery information for a process
type Service struct {
	// GeneratedName is the name generated from the process info
	GeneratedName string

	// LogFiles are the log files associated with this service
	LogFiles []string `proto:"ignore"`

	// GeneratedNameSource indicates the source of the generated name
	GeneratedNameSource string

	// AdditionalGeneratedNames contains other potential names for the service
	AdditionalGeneratedNames []string

	// TracerMetadata contains APM tracer metadata
	TracerMetadata []tracermetadata.TracerMetadata

	// UST contains Unified Service Tagging environment variables
	UST UST

	// TCPPorts is the list of TCP ports the service is listening on
	TCPPorts []uint16

	// UDPPorts is the list of UDP ports the service is listening on
	UDPPorts []uint16

	// APMInstrumentation indicates if the service is instrumented for APM
	APMInstrumentation bool
}

// UST contains Unified Service Tagging environment variables
type UST struct {
	Service string
	Env     string
	Version string
}

// String returns a string representation of UST
func (u UST) String() string {
	var sb strings.Builder

	_, _ = fmt.Fprintln(&sb, "Service:", u.Service)
	_, _ = fmt.Fprintln(&sb, "Env:", u.Env)
	_, _ = fmt.Fprintln(&sb, "Version:", u.Version)

	return sb.String()
}

// InjectionState represents the APM injection state of a process
type InjectionState int

const (
	// InjectionUnknown means we haven't determined the injection status yet
	InjectionUnknown InjectionState = 0
	// InjectionInjected means the process has APM auto-injection enabled
	InjectionInjected InjectionState = 1
	// InjectionNotInjected means the process does not have APM auto-injection
	InjectionNotInjected InjectionState = 2
)

// String returns a string representation of InjectionState
func (i InjectionState) String() string {
	switch i {
	case InjectionInjected:
		return "injected"
	case InjectionNotInjected:
		return "not_injected"
	default:
		return "unknown"
	}
}

// Process is an Entity that represents a process
type Process struct {
	EntityID // EntityID.ID is the PID

	Pid            int32    // Process ID -- /proc/[pid]
	NsPid          int32    // Namespace PID -- /proc/[pid]/status
	Ppid           int32    // Parent Process ID -- /proc/[pid]/stat
	Name           string   // Name -- /proc/[pid]/status
	Cwd            string   // Current Working Directory -- /proc/[pid]/cwd
	Exe            string   // Exceutable Path -- /proc[pid]/exe
	Comm           string   // Short Command Name -- /proc/[pid]/comm
	Cmdline        []string // Command Line -- /proc/[pid]/cmdline
	Uids           []int32  // User IDs -- /proc/[pid]/status
	Gids           []int32  // Group IDs -- /proc/[pid]/status
	ContainerID    string
	CreationTime   time.Time // Process Start Time -- /proc/[pid]/stat
	Language       *languagemodels.Language
	InjectionState InjectionState // APM auto-injector detection status
	UsesGPU        bool           `proto:"ignore"` // detected via /proc device files or library maps

	// Owner will temporarily duplicate the ContainerID field until the new collector is enabled so we can then remove the ContainerID field
	Owner *EntityID // Owner is a reference to a container in WLM

	// GPUs is a reference to a list of GPU entities in WLM that this process is using
	GPUs []EntityID `proto:"ignore"`

	// Service contains service discovery information for this process
	Service *Service
}

var _ Entity = &Process{}

// GetID implements Entity#GetID.
func (p Process) GetID() EntityID {
	return p.EntityID
}

// DeepCopy implements Entity#DeepCopy.
func (p Process) DeepCopy() Entity {
	cp := deepcopy.Copy(p).(Process)
	return &cp
}

// Merge implements Entity#Merge.
func (p *Process) Merge(e Entity) error {
	otherProcess, ok := e.(*Process)
	if !ok {
		return fmt.Errorf("cannot merge ProcessMetadata with different kind %T", e)
	}

	// If the source has service data, remove the one from destination so merge() takes service data from the source
	if otherProcess.Service != nil {
		p.Service = nil
	}

	// Handle InjectionState merge: only update if going from Unknown to a known state
	if otherProcess.InjectionState == InjectionUnknown && p.InjectionState != InjectionUnknown {
		otherProcess.InjectionState = p.InjectionState
	}

	return merge(p, otherProcess)
}

// String implements Entity#String.
func (p Process) String(verbose bool) string {
	var sb strings.Builder

	_, _ = fmt.Fprintln(&sb, "----------- Entity ID -----------")
	_, _ = fmt.Fprintln(&sb, "PID:", p.EntityID.ID)
	_, _ = fmt.Fprintln(&sb, "Name:", p.Name)
	_, _ = fmt.Fprintln(&sb, "Exe:", p.Exe)
	_, _ = fmt.Fprintln(&sb, "Cmdline:", sliceToString(p.Cmdline))
	_, _ = fmt.Fprintln(&sb, "Namespace PID:", p.NsPid)
	_, _ = fmt.Fprintln(&sb, "Container ID:", p.ContainerID)
	_, _ = fmt.Fprintln(&sb, "Creation time:", p.CreationTime)
	if p.Language != nil {
		_, _ = fmt.Fprintln(&sb, "Language:", p.Language.Name)
	}
	_, _ = fmt.Fprintln(&sb, "APM Injection Status:", p.InjectionState.String())

	if verbose {
		_, _ = fmt.Fprintln(&sb, "Comm:", p.Comm)
		_, _ = fmt.Fprintln(&sb, "Cwd:", p.Cwd)
		_, _ = fmt.Fprintln(&sb, "Uids:", p.Uids)
		_, _ = fmt.Fprintln(&sb, "Gids:", p.Gids)
	}

	if p.Service != nil {
		_, _ = fmt.Fprintln(&sb, "----------- Service Discovery -----------")
		_, _ = fmt.Fprintln(&sb, "Service Generated Name:", p.Service.GeneratedName)
		if verbose {
			_, _ = fmt.Fprintln(&sb, "Service Generated Name Source:", p.Service.GeneratedNameSource)
			_, _ = fmt.Fprintln(&sb, "Service Additional Generated Names:", p.Service.AdditionalGeneratedNames)
			_, _ = fmt.Fprintln(&sb, "Service Tracer Metadata:", p.Service.TracerMetadata)
			_, _ = fmt.Fprintln(&sb, "Service TCP Ports:", p.Service.TCPPorts)
			_, _ = fmt.Fprintln(&sb, "Service UDP Ports:", p.Service.UDPPorts)
			_, _ = fmt.Fprintln(&sb, "Service APM Instrumentation:", p.Service.APMInstrumentation)

			if p.Service.UST != (UST{}) {
				_, _ = fmt.Fprintln(&sb, "---- Unified Service Tagging ----")
				_, _ = fmt.Fprint(&sb, p.Service.UST)
			}

			if len(p.Service.LogFiles) > 0 {
				_, _ = fmt.Fprintln(&sb, "----------- Log Files -----------")
				for _, logFile := range p.Service.LogFiles {
					_, _ = fmt.Fprintln(&sb, logFile)
				}
			}
		}
	}
	// TODO: add new fields once the new wlm process collector can be enabled

	return sb.String()
}

// GetContainerID returns the container ID for the process, either from the Owner field or the ContainerID field.
func (p *Process) GetContainerID() string {
	if p.Owner != nil && p.Owner.Kind == KindContainer {
		return p.Owner.ID
	}
	return p.ContainerID
}

// HostTags is an Entity that represents host tags
type HostTags struct {
	EntityID

	HostTags []string
}

var _ Entity = &HostTags{}

// GetID implements Entity#GetID.
func (p HostTags) GetID() EntityID {
	return p.EntityID
}

// DeepCopy implements Entity#DeepCopy.
func (p HostTags) DeepCopy() Entity {
	cp := deepcopy.Copy(p).(HostTags)
	return &cp
}

// Merge implements Entity#Merge.
func (p *HostTags) Merge(e Entity) error {
	otherHost, ok := e.(*HostTags)
	if !ok {
		return fmt.Errorf("cannot merge Host metadata with different kind %T", e)
	}

	return merge(p, otherHost)
}

// String implements Entity#String.
func (p HostTags) String(verbose bool) string {
	var sb strings.Builder

	_, _ = fmt.Fprintln(&sb, "----------- Entity ID -----------")
	_, _ = fmt.Fprint(&sb, p.EntityID.String(verbose))
	_, _ = fmt.Fprintln(&sb, "Host Tags:", sliceToString(p.HostTags))

	return sb.String()
}

// CollectorEvent is an event generated by a metadata collector, to be handled
// by the metadata store.
type CollectorEvent struct {
	Type   EventType
	Source Source
	Entity Entity
}

// Event represents a change to an entity.
type Event struct {
	// Type gives the type of this event.
	//
	// When Type is EventTypeSet, this represents an added or updated entity.
	// Multiple set events may be sent for a single entity.
	//
	// When Type is EventTypeUnset, this represents a removed entity.
	Type EventType

	// Entity is the entity involved in this event.  For an EventTypeSet event,
	// this may contain information "merged" from multiple sources.  For an
	// unset event it contains only an EntityID.
	//
	// For Type == EventTypeSet, this field can be cast unconditionally to the
	// concrete type corresponding to its kind (Entity.GetID().Kind).  For Type
	// == EventTypeUnset, only the Entity ID is available and such a cast will
	// fail.
	Entity Entity

	// IsComplete indicates whether all expected collectors have reported data
	// for this entity. For example, in Kubernetes, a pod is complete when both
	// the kubelet and kubemetadata collectors have reported.
	IsComplete bool
}

// SubscriberPriority is a priority for subscribers to the store.  Subscribers
// are notified in order by their priority, with each notification blocking the
// next, so this allows control of which compoents are informed of changes in
// the store first.
type SubscriberPriority int

const (
	// TaggerPriority is the priority for the Tagger.  The Tagger must always
	// come first.
	TaggerPriority SubscriberPriority = iota

	// ConfigProviderPriority is the priority for the AD Config Provider.
	// This should come before other subscribers so that config provided by
	// entities is available to those other subscribers.
	ConfigProviderPriority SubscriberPriority = iota

	// NormalPriority should be used by subscribers on which other components
	// do not depend.
	NormalPriority SubscriberPriority = iota
)

// EventBundle is a collection of events sent to Store subscribers.
//
// Subscribers are expected to respond to EventBundles quickly.  The Store will
// not move on to notify the next subscriber until the included channel Ch is
// closed.  Subscribers which need to update their state before other
// subscribers are notified should close this channel once those updates are
// complete.  Other subscribers should close the channel immediately.
// See the example for Store#Subscribe for details.
type EventBundle struct {
	// Events gives the events in this bundle.
	Events []Event

	// Ch should be closed once the subscriber has handled the event.
	Ch chan struct{}

	// EnqueuedAt is the time at which the Store sent the bundle to the
	// subscriber's channel. Subscribers can use it to measure how long the
	// bundle waited in the channel.
	EnqueuedAt time.Time
}

// Acknowledge acknowledges that the subscriber has handled the event.
func (e EventBundle) Acknowledge() {
	if e.Ch != nil {
		close(e.Ch)
	}
}

// InitHelper this should be provided as a helper to allow passing the component into
// the inithook for additional start-time configutation.
type InitHelper func(context.Context, Component, config.Component) error

// GPUClockType is an enum to access different clock rates of the GPU Device through the MaxClockRates array field of the GPU.
type GPUClockType int

const (
	// GPUSM represents SM Clock, use nvml.CLOCK_SM to get the value
	GPUSM GPUClockType = iota
	// GPUMemory represents Memory Clock, use nvml.CLOCK_MEM to get the value
	GPUMemory
	// GPUCOUNT is the total number of clock types in this enum
	GPUCOUNT
)

// GPUSharingMode is the mechanism through which a GPU is shared between
// workloads.
type GPUSharingMode string

const (
	// GPUSharingModeNone means that no sharing mechanism was detected for the
	// GPU.
	GPUSharingModeNone GPUSharingMode = "none"
	// GPUSharingModeKAIFraction means that KAI Scheduler shares the GPU
	// between workloads that each request a fraction of it.
	GPUSharingModeKAIFraction GPUSharingMode = "kai-fraction"
	// GPUSharingModeTimeSlicing means that the NVIDIA device plugin shares the
	// GPU between workloads as time-sliced replicas of it.
	GPUSharingModeTimeSlicing GPUSharingMode = "time-slicing"
	// GPUSharingModeMPS means that the NVIDIA device plugin shares the GPU
	// between workloads as replicas served by Multi-Process Service.
	GPUSharingModeMPS GPUSharingMode = "mps"
	// GPUSharingModeUnknown means that the GPU is shared between workloads by
	// a replication mechanism the node does not describe: a shared-replica
	// allocation was detected, but the node carries no sharing-strategy label.
	GPUSharingModeUnknown GPUSharingMode = "unknown"
)

// GPUShare is the share of a GPU assigned to a container that shares the GPU
// with other workloads.
type GPUShare struct {
	// Fraction is the fraction of the GPU assigned to the container, in (0, 1],
	// or 0 when the container shares the GPU but its share is unknown.
	Fraction float64
	// Memory is the GPU memory, in bytes, that the container is allowed to
	// use, or 0 when the container shares the GPU but its memory is unknown.
	Memory uint64
}

// GPUDeviceType is an enum to identify the type of the GPU device.
type GPUDeviceType int

const (
	// GPUDeviceTypePhysical represents a physical GPU device.
	GPUDeviceTypePhysical GPUDeviceType = iota
	// GPUDeviceTypeMIG represents a MIG device.
	GPUDeviceTypeMIG
	// GPUDeviceTypeUnknown represents an unknown device type.
	GPUDeviceTypeUnknown
)

// GPU represents a GPU resource.
type GPU struct {
	EntityID
	EntityMeta
	// Vendor is the name of the manufacturer of the device (e.g., NVIDIA)
	Vendor string

	// Device is the commercial name of the device (e.g., Tesla V100) as returned
	// by the device driver (NVML for NVIDIA GPUs). Note that some models might
	// have some additional information like the memory size (e.g., Tesla
	// A100-SXM2-80GB), the exact format of this field is vendor and device
	// specific.
	Device string

	// GPUType is the normalized model type of the GPU (e.g., "a100", "t4", "h100").
	// This is extracted from the Device name and normalized to lowercase.
	// For RTX cards, includes the rtx prefix (e.g., "rtx_a6000").
	// Empty string if the type cannot be determined.
	GPUType string

	// DriverVersion is the version of the driver used for the gpu device
	DriverVersion string

	// ActivePIDs is the list of process IDs that are using the GPU.
	ActivePIDs []int

	// Index is the index of the GPU in the host system. This is useful as sometimes
	// GPUs will be identified by their index instead of their UUID. Note that the index
	// is not guaranteed to be stable across reboots, nor is necessarily the same inside
	// of containers. It is the index nvidia-smi or amd-smi reports, -1 when unknown.
	Index int

	// Architecture contains the architecture of the GPU (e.g., Pascal, Volta, etc.). Optional, can be empty.
	Architecture string

	// ComputeCapability contains the compute capability version of the GPU. Optional, can be 0/0
	ComputeCapability GPUComputeCapability

	// Total number of cores available for the device,
	// this is a number that represents number of SMs * number of cores per SM (depends on the model)
	TotalCores int

	// TotalMemory is the total available memory for the device in bytes
	TotalMemory uint64

	// MaxClockRates contains the maximum clock rates for SM and Memory
	MaxClockRates [GPUCOUNT]uint32

	// MemoryBusWidth is the width of the memory bus in bits.
	MemoryBusWidth uint32

	// PCIBusID is the PCI bus ID of the GPU in domain:bus:device.function format.
	PCIBusID string

	// FabricClusterUUID identifies the NVLink fabric cluster that contains the GPU.
	// Empty when the GPU is not registered with a fabric cluster.
	FabricClusterUUID string

	// FabricCliqueID identifies the P2P clique within the NVLink fabric cluster.
	// It is meaningful only when FabricClusterUUID is set.
	FabricCliqueID uint32

	// ChassisSerial is the serial number of the chassis (rack) containing the GPU,
	// reported on rack-scale systems such as GB200 NVL72. Empty otherwise.
	ChassisSerial string

	// SlotNumber, TrayIndex and ModuleID locate the GPU inside the chassis.
	// They are meaningful only when ChassisSerial is set.
	SlotNumber uint8
	TrayIndex  uint8
	ModuleID   uint8

	// BoardSerial is the board serial number, shared by the GPUs of one
	// superchip on GB200. It is set only when ChassisSerial is set.
	BoardSerial string

	// FabricGUID is the GPU's NVLink fabric GUID from NVML platform info (not an
	// InfiniBand HCA GUID). Empty when not reported.
	FabricGUID string

	// NUMANode is the NUMA node closest to the GPU. Nil when not reported.
	NUMANode *int

	// NVLinkVersion is the version reported by the GPU's NVLink links.
	NVLinkVersion string

	// DeviceType identifies if this is a physical or virtual device (e.g. MIG)
	DeviceType GPUDeviceType

	// VirtualizationMode contains the virtualization mode of the device
	VirtualizationMode string

	// Healthy indicates whether or not the GPU device is healthy
	Healthy bool

	// Lost indicates that the driver reports the GPU as lost (e.g., it fell off
	// the bus). Attributes that require querying the device keep the values
	// reported before the GPU was lost.
	Lost bool

	// ParentGPUUUID is the UUID of the parent GPU device. Empty string if the device does not have a parent.
	ParentGPUUUID string

	// ChildrenGPUUUIDs is the UUIDs of the child GPU devices. Empty slice if the device does not have children.
	ChildrenGPUUUIDs []string

	// MIGModeEnabled is true when MIG mode is enabled on a physical GPU, even
	// if no MIG devices have been created on it yet.
	MIGModeEnabled bool

	// MIGProfile is the canonical MIG profile name of the device (e.g. "1g.35gb"),
	// as reported by the driver for the device's GPU instance. Empty for physical
	// devices and for MIG devices on drivers that do not expose the profile name.
	MIGProfile string

	// SharingMode is the mechanism through which the device is shared between
	// workloads. Empty when the collector does not detect sharing mechanisms,
	// which means the same as GPUSharingModeNone.
	SharingMode GPUSharingMode
	// SharingReplicas is the number of device replicas the device plugin
	// registered of this device when it is shared by replication (time-slicing
	// or MPS), 0 when the device is not shared that way or the count is
	// unknown.
	SharingReplicas int
}

var _ Entity = &GPU{}

// GetID implements Entity#GetID.
func (g GPU) GetID() EntityID {
	return g.EntityID
}

// Merge implements Entity#Merge.
func (g *GPU) Merge(e Entity) error {
	gg, ok := e.(*GPU)
	if !ok {
		return fmt.Errorf("cannot merge GPU with different kind %T", e)
	}

	// If the source has active PIDs, remove the ones from the destination so merge() takes latest active PIDs from the source
	if gg.ActivePIDs != nil {
		g.ActivePIDs = nil
	}

	// If the source has children GPU UUIDs, remove the ones from the destination so merge() takes latest children GPU UUIDs from the source
	if gg.ChildrenGPUUUIDs != nil {
		g.ChildrenGPUUUIDs = nil
	}

	return merge(g, gg)
}

// DeepCopy implements Entity#DeepCopy.
func (g GPU) DeepCopy() Entity {
	cp := deepcopy.Copy(g).(GPU)
	return &cp
}

// String implements Entity#String.
func (g GPU) String(verbose bool) string {
	var sb strings.Builder

	_, _ = fmt.Fprintln(&sb, "----------- Entity ID -----------")
	_, _ = fmt.Fprintln(&sb, g.EntityID.String(verbose))

	_, _ = fmt.Fprintln(&sb, "----------- Entity Meta -----------")
	_, _ = fmt.Fprintln(&sb, g.EntityMeta.String(verbose))

	_, _ = fmt.Fprintln(&sb, "Vendor:", g.Vendor)
	_, _ = fmt.Fprintln(&sb, "Driver Version:", g.DriverVersion)
	_, _ = fmt.Fprintln(&sb, "Device:", g.Device)
	_, _ = fmt.Fprintln(&sb, "GPU Type:", g.GPUType)
	_, _ = fmt.Fprintln(&sb, "Active PIDs:", g.ActivePIDs)
	_, _ = fmt.Fprintln(&sb, "Index:", g.Index)
	_, _ = fmt.Fprintln(&sb, "Architecture:", g.Architecture)
	_, _ = fmt.Fprintln(&sb, "Compute Capability:", g.ComputeCapability)
	_, _ = fmt.Fprintln(&sb, "Total Number of Cores:", g.TotalCores)
	_, _ = fmt.Fprintln(&sb, "Device Total Memory (in bytes):", g.TotalMemory)
	_, _ = fmt.Fprintln(&sb, "Memory Bus Width:", g.MemoryBusWidth)
	_, _ = fmt.Fprintln(&sb, "Max SM Clock Rate:", g.MaxClockRates[GPUSM])
	_, _ = fmt.Fprintln(&sb, "Max Memory Clock Rate:", g.MaxClockRates[GPUMemory])
	if g.Lost {
		_, _ = fmt.Fprintln(&sb, "Lost: true")
	}
	if g.SharingMode != "" && g.SharingMode != GPUSharingModeNone {
		_, _ = fmt.Fprintln(&sb, "Sharing Mode:", g.SharingMode)
	}

	if g.MIGModeEnabled {
		_, _ = fmt.Fprintln(&sb, "MIG Mode Enabled: true")
	}

	// Do not show "physical" device type as it's the default and redundant information
	if g.DeviceType == GPUDeviceTypeMIG {
		_, _ = fmt.Fprintln(&sb, "Device Type: MIG")
	}

	return sb.String()
}

// SlicingMode returns the value of the gpu_slicing_mode tag: "mig" for a MIG
// device, "mig-parent" for a physical GPU with MIG mode enabled (whether or not
// it has MIG devices yet) and "none" otherwise.
func (g GPU) SlicingMode() string {
	if g.DeviceType == GPUDeviceTypeMIG {
		return "mig"
	} else if g.MIGModeEnabled || len(g.ChildrenGPUUUIDs) > 0 {
		return "mig-parent"
	}
	return "none"
}

// GPUComputeCapability represents the compute capability version of a GPU.
type GPUComputeCapability struct {
	// Major represents the major version of the compute capability.
	Major int

	// Minor represents the minor version of the compute capability.
	Minor int
}

func (gcc GPUComputeCapability) String() string {
	return fmt.Sprintf("%d.%d", gcc.Major, gcc.Minor)
}

// CollectorStatus is the status of collector which is used to determine if the collectors
// are not started, starting, started (pulled once)
type CollectorStatus uint8

const (
	// CollectorsNotStarted means workloadmeta collectors are not started
	CollectorsNotStarted CollectorStatus = iota
	// CollectorsStarting means workloadmeta collectors are starting
	CollectorsStarting
	// CollectorsInitialized means workloadmeta collectors have been at least pulled once
	CollectorsInitialized
)

// CRD struct exposes known CRD group/kind/versions
type CRD struct {
	EntityID
	EntityMeta
	Group   string
	Kind    string
	Version string
}

var _ Entity = &CRD{}

// GetID returns the CRD entity ID
func (crd CRD) GetID() EntityID {
	return crd.EntityID
}

// Merge allows the merge of 2 CRD entities
func (crd *CRD) Merge(e Entity) error {
	otherCrd, ok := e.(*CRD)
	if !ok {
		return fmt.Errorf("cannot merge CRD type with other type: %T", e)
	}

	return merge(crd, otherCrd)
}

// DeepCopy returns a deep copy of the given CRD entity
func (crd CRD) DeepCopy() Entity {
	copyCrd := deepcopy.Copy(crd).(CRD)
	return &copyCrd
}

// String return the string representation of the given CRD entity.
// set verbose to true to increase verbosity.
func (crd CRD) String(verbose bool) string {
	var sb strings.Builder

	_, _ = fmt.Fprintln(&sb, "----------- Entity ID -----------")
	_, _ = fmt.Fprintln(&sb, crd.EntityID.String(verbose))

	_, _ = fmt.Fprintln(&sb, "----------- Entity Meta -----------")
	_, _ = fmt.Fprintln(&sb, crd.EntityMeta.String(verbose))

	_, _ = fmt.Fprintln(&sb, "Group:", crd.Group)
	_, _ = fmt.Fprintln(&sb, "Kind:", crd.Kind)
	_, _ = fmt.Fprintln(&sb, "Version:", crd.Version)

	return sb.String()
}

func (crd CRD) BuildGVK() string {
	return crd.Group + "/" + crd.Version + "/" + crd.Kind
}

// FeatureGateStage represents the maturity level of a Kubernetes feature gate
type FeatureGateStage string

// FeatureGateStage constants represent the maturity level of a Kubernetes feature gate
const (
	StageAlpha      FeatureGateStage = "ALPHA"
	StageBeta       FeatureGateStage = "BETA"
	StageGA         FeatureGateStage = "" // StageGA is represented as an empty string
	StageDeprecated FeatureGateStage = "DEPRECATED"
)

// FeatureGate represents a single Kubernetes feature gate
type FeatureGate struct {
	Name    string
	Stage   FeatureGateStage
	Enabled bool
}

// KubeCapabilities represents the capabilities of a Kubernetes cluster.
type KubeCapabilities struct {
	EntityID
	EntityMeta
	FeatureGates map[string]FeatureGate
	Version      *version.Info
}

var _ Entity = &KubeCapabilities{}

// GetID returns the KubeCapabilities entity ID
func (kc KubeCapabilities) GetID() EntityID {
	return kc.EntityID
}

// Merge allows the merge of 2 KubeCapabilities entities
func (kc *KubeCapabilities) Merge(e Entity) error {
	otherKc, ok := e.(*KubeCapabilities)
	if !ok {
		return fmt.Errorf("cannot merge KubeCapabilities type with other type: %T", e)
	}

	return merge(kc, otherKc)
}

// DeepCopy returns a deep copy of the given KubeCapabilities entity
func (kc KubeCapabilities) DeepCopy() Entity {
	cp := deepcopy.Copy(kc).(KubeCapabilities)
	return &cp
}

func (kc KubeCapabilities) String(verbose bool) string {
	var sb strings.Builder

	_, _ = fmt.Fprintln(&sb, "----------- Entity ID -----------")
	_, _ = fmt.Fprintln(&sb, kc.EntityID.String(verbose))

	_, _ = fmt.Fprintln(&sb, "----------- Entity Meta -----------")
	_, _ = fmt.Fprintln(&sb, kc.EntityMeta.String(verbose))

	_, _ = fmt.Fprintln(&sb, "Version:", kc.Version)
	if verbose {
		_, _ = fmt.Fprintln(&sb, "Feature Gates:")
		for _, featureGate := range kc.FeatureGates {
			_, _ = fmt.Fprintln(&sb, "\t", featureGate.Name, ":", featureGate.Enabled)
		}
	}

	return sb.String()
}
