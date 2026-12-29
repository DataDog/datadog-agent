// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

package watcher

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"

	jsoniter "github.com/json-iterator/go"
	"github.com/twmb/murmur3"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"

	model "github.com/DataDog/agent-payload/v5/process"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/discovery"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/manifest"
)

const (
	labelInstanceType           = "node.kubernetes.io/instance-type"
	labelInstanceTypeDeprecated = "beta.kubernetes.io/instance-type"
	labelRegion                 = "topology.kubernetes.io/region"
	labelRegionDeprecated       = "failure-domain.beta.kubernetes.io/region"
)

// aggregatedResources are the node resources that the cluster reports in their own fields.
var aggregatedResources = []corev1.ResourceName{corev1.ResourceCPU, corev1.ResourceMemory, corev1.ResourcePods}

// Cluster is the collector of the cluster, which no API serves: it aggregates the nodes into one object, identified by
// the cluster ID and versioned by a hash of its content.
type Cluster struct {
	target    discovery.Target
	nodes     *Watcher
	client    kubernetes.Interface
	clusterID string
	// createdAt is the creation time of the kube-system namespace, the first one of the cluster.
	createdAt *metav1.Time

	// mu protects the last cluster, since the check can stop while it runs. The last cluster is reused while the nodes
	// and the API server version do not change.
	mu            sync.Mutex
	last          *model.Cluster
	lastNodes     uint64
	serverVersion string
}

var _ Collector = (*Cluster)(nil)

// NewCluster returns the collector of the cluster, which reads the nodes of a watcher and asks the API server for the
// rest.
func NewCluster(target discovery.Target, nodes *Watcher, client kubernetes.Interface, clusterID string) *Cluster {
	return &Cluster{target: target, nodes: nodes, client: client, clusterID: clusterID}
}

// Target returns the target of the cluster.
func (c *Cluster) Target() discovery.Target { return c.target }

// Informer returns the informer of the nodes.
func (c *Cluster) Informer() cache.SharedIndexInformer { return c.nodes.Informer() }

// Start does nothing: the cluster has no deletions, and the check runs the shared informer of the nodes.
func (c *Cluster) Start() {}

// Stop does nothing.
func (c *Cluster) Stop() {}

// QueueDeletions does nothing: the cluster is never deleted.
func (c *Cluster) QueueDeletions(bool) {}

// TakeDeleted returns nothing: the cluster is never deleted.
func (c *Cluster) TakeDeleted() []manifest.Object { return nil }

// Collect returns the cluster, which is never deleted.
func (c *Cluster) Collect() (Collection, error) {
	cluster, err := c.cluster()
	if err != nil {
		return Collection{}, err
	}
	return Collection{Objects: []manifest.Object{&manifest.Derived{UID: types.UID(c.clusterID), ResourceVersion: cluster.ResourceVersion, Content: cluster}}}, nil
}

// cluster returns the cluster, rebuilt only when a node or the API server version changed. Like the existing cluster
// processor, it asks the API server version at each run.
func (c *Cluster) cluster() (*model.Cluster, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	nodes, err := c.nodes.List()
	if err != nil {
		return nil, err
	}
	serverVersion, err := c.client.Discovery().ServerVersion()
	if err != nil {
		return nil, fmt.Errorf("failed to get the API server version: %w", err)
	}
	if serverVersion.String() != c.serverVersion {
		c.last, c.serverVersion = nil, serverVersion.String()
	}
	fingerprint := nodesFingerprint(nodes)
	if c.last != nil && fingerprint == c.lastNodes {
		return c.last, nil
	}
	cluster, err := c.build(nodes)
	if err != nil {
		return nil, err
	}
	c.last, c.lastNodes = cluster, fingerprint
	return cluster, nil
}

// nodesFingerprint hashes the UIDs and versions of the nodes, whatever their order in the informer store.
func nodesFingerprint(nodes []manifest.Object) uint64 {
	versions := make([]string, 0, len(nodes))
	for _, node := range nodes {
		versions = append(versions, string(node.GetUID())+"/"+node.GetResourceVersion())
	}
	slices.Sort(versions)
	return murmur3.StringSum64(strings.Join(versions, ","))
}

func (c *Cluster) build(nodes []manifest.Object) (*model.Cluster, error) {
	cluster := &model.Cluster{
		KubeletVersions:              map[string]int32{},
		ExtendedResourcesCapacity:    map[string]int64{},
		ExtendedResourcesAllocatable: map[string]int64{},
		NodeCount:                    int32(len(nodes)),
		NodesInfo:                    make([]*model.ClusterNodeInfo, 0, len(nodes)),
	}
	for _, obj := range nodes {
		node, err := toNode(obj)
		if err != nil {
			return nil, err
		}
		addNode(cluster, node)
	}
	// The informer store is not ordered, but the version must not change while the nodes do not.
	slices.SortFunc(cluster.NodesInfo, func(a, b *model.ClusterNodeInfo) int { return strings.Compare(a.Name, b.Name) })

	createdAt, err := c.creationTime()
	if err != nil {
		return nil, fmt.Errorf("failed to get the creation time of the kube-system namespace: %w", err)
	}
	if !createdAt.IsZero() {
		cluster.CreationTimestamp = createdAt.Unix()
	}
	cluster.ApiServerVersions = map[string]int32{c.serverVersion: 1}

	content, err := jsoniter.ConfigCompatibleWithStandardLibrary.Marshal(cluster)
	if err != nil {
		return nil, err
	}
	cluster.ResourceVersion = strconv.FormatUint(murmur3.Sum64(content), 10)
	return cluster, nil
}

// toNode returns a node of the informer store, which the typed informer stores as is and the dynamic one unstructured.
func toNode(obj manifest.Object) (*corev1.Node, error) {
	switch o := obj.(type) {
	case *corev1.Node:
		return o, nil
	case *unstructured.Unstructured:
		var node corev1.Node
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(o.Object, &node); err != nil {
			return nil, fmt.Errorf("failed to read node %s: %w", o.GetName(), err)
		}
		return &node, nil
	}
	return nil, fmt.Errorf("unexpected node type %T", obj)
}

func (c *Cluster) creationTime() (metav1.Time, error) {
	if c.createdAt != nil {
		return *c.createdAt, nil
	}
	namespace, err := c.client.CoreV1().Namespaces().Get(context.TODO(), metav1.NamespaceSystem, metav1.GetOptions{})
	if err != nil {
		return metav1.Time{}, err
	}
	createdAt := namespace.GetCreationTimestamp()
	c.createdAt = &createdAt
	return createdAt, nil
}

// addNode adds a node to the totals of the cluster and to its node summaries.
func addNode(cluster *model.Cluster, node *corev1.Node) {
	status := node.Status
	cluster.KubeletVersions[status.NodeInfo.KubeletVersion]++
	cluster.CpuAllocatable += uint64(status.Allocatable.Cpu().MilliValue())
	cluster.CpuCapacity += uint64(status.Capacity.Cpu().MilliValue())
	cluster.MemoryAllocatable += uint64(status.Allocatable.Memory().Value())
	cluster.MemoryCapacity += uint64(status.Capacity.Memory().Value())
	cluster.PodAllocatable += uint32(status.Allocatable.Pods().Value())
	cluster.PodCapacity += uint32(status.Capacity.Pods().Value())
	for name, quantity := range status.Capacity {
		if !slices.Contains(aggregatedResources, name) {
			cluster.ExtendedResourcesCapacity[name.String()] += quantity.Value()
		}
	}
	for name, quantity := range status.Allocatable {
		if !slices.Contains(aggregatedResources, name) {
			cluster.ExtendedResourcesAllocatable[name.String()] += quantity.Value()
		}
	}
	cluster.NodesInfo = append(cluster.NodesInfo, &model.ClusterNodeInfo{
		Architecture:            status.NodeInfo.Architecture,
		ContainerRuntimeVersion: status.NodeInfo.ContainerRuntimeVersion,
		KernelVersion:           status.NodeInfo.KernelVersion,
		KubeletVersion:          status.NodeInfo.KubeletVersion,
		InstanceType:            label(node, labelInstanceType, labelInstanceTypeDeprecated),
		Name:                    node.Name,
		OperatingSystem:         status.NodeInfo.OperatingSystem,
		OperatingSystemImage:    status.NodeInfo.OSImage,
		Region:                  label(node, labelRegion, labelRegionDeprecated),
		ResourceAllocatable:     quantities(status.Allocatable),
		ResourceCapacity:        quantities(status.Capacity),
	})
}

// label returns the value of the first label that the node has.
func label(node *corev1.Node, keys ...string) string {
	for _, key := range keys {
		if value, found := node.Labels[key]; found {
			return value
		}
	}
	return ""
}

func quantities(resources corev1.ResourceList) map[string]string {
	result := make(map[string]string, len(resources))
	for name, quantity := range resources {
		result[string(name)] = quantity.String()
	}
	return result
}
