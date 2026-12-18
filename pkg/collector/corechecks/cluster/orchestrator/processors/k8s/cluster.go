// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

// Package k8s defines handlers for processing kubernetes resources
package k8s

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"

	model "github.com/DataDog/agent-payload/v5/process"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/processors"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/processors/manifest"
	k8sTransformers "github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/transformers/k8s"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/util"
	"github.com/DataDog/datadog-agent/pkg/orchestrator"
	"github.com/DataDog/datadog-agent/pkg/util/log"

	jsoniter "github.com/json-iterator/go"
	"github.com/twmb/murmur3"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	corev1Client "k8s.io/client-go/kubernetes/typed/core/v1"
)

var (
	extendedResourcesBlacklist = map[corev1.ResourceName]struct{}{
		corev1.ResourceCPU:    {},
		corev1.ResourceMemory: {},
		corev1.ResourcePods:   {},
	}
)

// ClusterProcessor is a processor for Kubernetes clusters. There is no
// concept of cluster per se in Kubernetes. The model is created by aggregating
// data from the Kubernetes Node resource and pulling API Server information.
// This is why that processor is custom and not following the generic logic like
// other resources.
type ClusterProcessor struct {
	nodeHandlers processors.Handlers
}

var _ processors.ListProcessor = (*ClusterProcessor)(nil)

// NewClusterProcessor creates a new processor for the Kubernetes cluster
// resource.
func NewClusterProcessor() *ClusterProcessor {
	return &ClusterProcessor{
		nodeHandlers: new(NodeHandlers),
	}
}

// buildCluster aggregates the nodes into the cluster, with the information of the API server.
func buildCluster(pctx *processors.K8sProcessorContext, resourceList []interface{}) (*model.Cluster, error) {
	// Cluster information is an aggregation of node list data.
	var (
		kubeletVersions              = make(map[string]int32)
		cpuAllocatable               uint64
		cpuCapacity                  uint64
		memoryAllocatable            uint64
		memoryCapacity               uint64
		podAllocatable               uint32
		podCapacity                  uint32
		extendedResourcesCapacity    = make(map[string]int64)
		extendedResourcesAllocatable = make(map[string]int64)
	)
	nodeCount := int32(len(resourceList))
	nodesInfo := make([]*model.ClusterNodeInfo, 0, len(resourceList))

	for _, resource := range resourceList {
		r := resource.(*corev1.Node)

		// Kubelet versions.
		kubeletVersions[r.Status.NodeInfo.KubeletVersion]++

		// CPU allocatable and capacity.
		cpuAllocatable += uint64(r.Status.Allocatable.Cpu().MilliValue())
		cpuCapacity += uint64(r.Status.Capacity.Cpu().MilliValue())

		// Memory allocatable and capacity.
		memoryAllocatable += uint64(r.Status.Allocatable.Memory().Value())
		memoryCapacity += uint64(r.Status.Capacity.Memory().Value())

		// Pod allocatable and capacity.
		podAllocatable += uint32(r.Status.Allocatable.Pods().Value())
		podCapacity += uint32(r.Status.Capacity.Pods().Value())

		// Unaggregated node information summary.
		nodesInfo = append(nodesInfo, k8sTransformers.ExtractClusterNodeInfo(r))

		// Extended resources capacity and allocatable.
		for name, quantity := range r.Status.Capacity {
			if _, found := extendedResourcesBlacklist[name]; !found {
				extendedResourcesCapacity[name.String()] += quantity.Value()
			}
		}
		for name, quantity := range r.Status.Allocatable {
			if _, found := extendedResourcesBlacklist[name]; !found {
				extendedResourcesAllocatable[name.String()] += quantity.Value()
			}
		}
	}

	clusterModel := &model.Cluster{
		CpuAllocatable:               cpuAllocatable,
		CpuCapacity:                  cpuCapacity,
		KubeletVersions:              kubeletVersions,
		MemoryAllocatable:            memoryAllocatable,
		MemoryCapacity:               memoryCapacity,
		NodeCount:                    nodeCount,
		PodAllocatable:               podAllocatable,
		PodCapacity:                  podCapacity,
		ExtendedResourcesCapacity:    extendedResourcesCapacity,
		ExtendedResourcesAllocatable: extendedResourcesAllocatable,
		NodesInfo:                    nodesInfo,
	}

	kubeSystemCreationTimestamp, err := getKubeSystemCreationTimeStamp(pctx.APIClient.Cl.CoreV1())
	if err != nil {
		return nil, fmt.Errorf("error getting server kube system creation timestamp: %s", err.Error())
	}

	apiVersion, err := pctx.APIClient.Cl.Discovery().ServerVersion()
	if err != nil {
		return nil, fmt.Errorf("error getting server apiVersion: %s", err.Error())
	}

	clusterModel.ApiServerVersions = map[string]int32{apiVersion.String(): 1}

	if !kubeSystemCreationTimestamp.IsZero() {
		clusterModel.CreationTimestamp = kubeSystemCreationTimestamp.Unix()
	}

	if err := fillClusterResourceVersion(clusterModel); err != nil {
		return nil, fmt.Errorf("failed to compute resource version: %s", err.Error())
	}

	return clusterModel, nil
}

// Process is used to process a list of node resources forming a cluster. It lists one resource: the cluster.
func (p *ClusterProcessor) Process(ctx processors.ProcessorContext, list interface{}) (processResult processors.ProcessResult, listed, processed int, err error) {
	listed, processed = 1, -1

	processResult = processors.ProcessResult{
		MetadataMessages: []model.MessageBody{},
		ManifestMessages: []model.MessageBody{},
	}

	defer processors.RecoverOnPanic()

	pctx := ctx.(*processors.K8sProcessorContext)
	clusterModel, err := buildCluster(pctx, p.nodeHandlers.ResourceList(ctx, list))
	if err != nil {
		return processResult, listed, 0, err
	}

	if orchestrator.SkipKubernetesResource(types.UID(pctx.ClusterID), clusterModel.ResourceVersion, orchestrator.K8sCluster) {
		stats := orchestrator.CheckStats{
			CacheHits: 1,
			CacheMiss: 0,
			NodeType:  orchestrator.K8sCluster,
		}
		orchestrator.KubernetesResourceCache.Set(orchestrator.BuildStatsKey(orchestrator.K8sCluster), stats, orchestrator.NoExpiration)
		return processResult, listed, 0, nil
	}

	yaml, err := json.Marshal(clusterModel)
	if err != nil {
		log.Warnc(processors.NewMarshallingError(err).Error(), orchestrator.ExtraLogContext...)
		return processResult, listed, 0, nil
	}

	metadataMessages := []model.MessageBody{
		&model.CollectorCluster{
			ClusterName:  pctx.Cfg.KubeClusterName,
			ClusterId:    pctx.ClusterID,
			GroupId:      pctx.MsgGroupID,
			Cluster:      clusterModel,
			Tags:         util.ImmutableTagsJoin(pctx.Cfg.ExtraTags, pctx.GetCollectorTags()),
			AgentVersion: ctx.GetAgentVersion(),
		},
	}
	manifestMessages := []model.MessageBody{}
	if ctx.IsManifestProducer() {
		manifestMessages = append(manifestMessages, clusterManifestMessage(pctx, []*model.Manifest{clusterManifest(pctx, clusterModel, yaml)}))
	}
	processResult = processors.ProcessResult{
		MetadataMessages: metadataMessages,
		ManifestMessages: manifestMessages,
	}

	return processResult, listed, 1, nil
}

func fillClusterResourceVersion(c *model.Cluster) error {
	// Nodes are collected from an informer-backed map whose iteration order is
	// not stable. Canonicalize the slice before hashing it so an unchanged
	// cluster always produces the same resource version and payload.
	sort.Slice(c.NodesInfo, func(i, j int) bool {
		return c.NodesInfo[i].GetName() < c.NodesInfo[j].GetName()
	})

	marshaller := jsoniter.ConfigCompatibleWithStandardLibrary
	jsonClustermodel, err := marshaller.Marshal(c)
	if err != nil {
		return fmt.Errorf("could not marshal model to JSON: %s", err)
	}

	version := murmur3.Sum64(jsonClustermodel)
	c.ResourceVersion = strconv.FormatUint(version, 10)

	return nil
}

// getKubeSystemCreationTimeStamp returns the timestamp of the kube-system namespace from the cluster
// We use it as the cluster timestamp as it is the first namespace which have been created by the cluster.
func getKubeSystemCreationTimeStamp(coreClient corev1Client.CoreV1Interface) (metav1.Time, error) {
	x, found := orchestrator.KubernetesResourceCache.Get(orchestrator.ClusterAgeCacheKey)
	if found {
		return x.(metav1.Time), nil
	}
	svc, err := coreClient.Namespaces().Get(context.TODO(), "kube-system", metav1.GetOptions{})
	if err != nil {
		return metav1.Time{}, err
	}
	ts := svc.GetCreationTimestamp()
	orchestrator.KubernetesResourceCache.Set(orchestrator.ClusterAgeCacheKey, svc.GetCreationTimestamp(), orchestrator.NoExpiration)
	return ts, nil
}

// clusterManifest returns the manifest of the cluster.
func clusterManifest(pctx *processors.K8sProcessorContext, clusterModel *model.Cluster, yaml []byte) *model.Manifest {
	return &model.Manifest{
		Content:         yaml,
		ContentType:     "json",
		ResourceVersion: clusterModel.ResourceVersion,
		Type:            int32(orchestrator.K8sCluster),
		Uid:             pctx.ClusterID,
		Version:         "v1",
		// when manifest get buffered, they share a common CollectorManifest - collector-specific tags
		// should be added to the Manifest only
		Tags: pctx.GetCollectorTags(),
	}
}

// clusterManifestMessage returns the payload of the manifests of the cluster.
func clusterManifestMessage(pctx *processors.K8sProcessorContext, manifests []*model.Manifest) *model.CollectorManifest {
	return &model.CollectorManifest{
		ClusterName:     pctx.Cfg.KubeClusterName,
		ClusterId:       pctx.ClusterID,
		GroupId:         pctx.MsgGroupID,
		HostName:        pctx.HostName,
		Manifests:       manifests,
		Tags:            pctx.Cfg.ExtraTags,
		AgentVersion:    pctx.GetAgentVersion(),
		OriginCollector: model.OriginCollector_datadogAgent,
	}
}

// ClusterManifestHandlers prepare the manifest of the Kubernetes cluster in the dedicated manifest pipeline. The cluster
// is one resource, which aggregates the nodes.
type ClusterManifestHandlers struct {
	nodeHandlers NodeHandlers
}

var _ manifest.Handlers = (*ClusterManifestHandlers)(nil)

// NewClusterManifestHandlers creates the manifest handlers of the Kubernetes cluster.
func NewClusterManifestHandlers() *ClusterManifestHandlers {
	return &ClusterManifestHandlers{}
}

// ResourceList aggregates a list of nodes into the cluster. It lists nothing when the API server does not give the
// information of the cluster.
func (h *ClusterManifestHandlers) ResourceList(ctx processors.ProcessorContext, list interface{}) []interface{} {
	clusterModel, err := buildCluster(ctx.(*processors.K8sProcessorContext), h.nodeHandlers.ResourceList(ctx, list))
	if err != nil {
		log.Warnc(fmt.Sprintf("Failed to build the cluster manifest: %s", err), orchestrator.ExtraLogContext...)
		return nil
	}
	return []interface{}{clusterModel}
}

// PrepareManifest returns the cluster, identified by the cluster ID, unless the pipeline sent this version.
func (h *ClusterManifestHandlers) PrepareManifest(ctx processors.ProcessorContext, resource interface{}, sent manifest.Sent) (manifest.Prepared, bool) {
	clusterModel := resource.(*model.Cluster)
	uid := types.UID(ctx.(*processors.K8sProcessorContext).ClusterID)
	if sent(uid, clusterModel.ResourceVersion) {
		return manifest.Prepared{}, true
	}
	return manifest.Prepared{Resource: clusterModel, UID: uid, ResourceVersion: clusterModel.ResourceVersion}, false
}

// BuildManifestMessageBody builds the payload of the cluster manifest of the existing pipeline.
func (h *ClusterManifestHandlers) BuildManifestMessageBody(ctx processors.ProcessorContext, manifests []interface{}, _ int) model.MessageBody {
	clusterManifests := make([]*model.Manifest, 0, len(manifests))
	for _, m := range manifests {
		clusterManifests = append(clusterManifests, m.(*model.Manifest))
	}
	return clusterManifestMessage(ctx.(*processors.K8sProcessorContext), clusterManifests)
}
