// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2023-present Datadog, Inc.

package util

import (
	"fmt"
	"slices"
	"strings"

	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes"
)

// GenerateKubeMetadataEntityID generates and returns a unique entity id for KubernetesMetadata entity
// for namespaced objects, the id will have the format {group}/{resourceType}/{namespace}/{name} (e.g. app/deployments/default/app )
// for cluster scoped objects, the id will have the format {group}/{resourceType}//{name} (e.g. /nodes//master-node)
func GenerateKubeMetadataEntityID(group, resource, namespace, name string) workloadmeta.KubeMetadataEntityID {
	return workloadmeta.KubeMetadataEntityID(group + "/" + resource + "/" + namespace + "/" + name)
}

type dedicatedResource struct {
	group, kind, resource string
}

// dedicatedResources lists the resources that workloadmeta never collects as Kubernetes metadata, because it has their
// own stores, which some configurations don't start. Deployments also match an empty group, because event involved
// objects can have no API version.
var dedicatedResources = []dedicatedResource{
	{group: "", kind: kubernetes.PodKind, resource: "pods"},
	{group: "", kind: kubernetes.DeploymentKind, resource: "deployments"},
	{group: "apps", kind: kubernetes.DeploymentKind, resource: "deployments"},
	{group: "extensions", kind: kubernetes.DeploymentKind, resource: "deployments"},
	{group: "", kind: kubernetes.NodeKind, resource: "nodes"},
}

// IsDedicatedResource reports whether workloadmeta never collects a resource as Kubernetes metadata.
func IsDedicatedResource(group, resource string) bool {
	return slices.ContainsFunc(dedicatedResources, func(r dedicatedResource) bool {
		return r.group == group && r.resource == resource
	})
}

// HasDedicatedEntityKind reports whether the objects of a kind have their own workloadmeta entity kind instead of
// Kubernetes metadata. Their entity doesn't need the resource name, which callers can skip resolving.
func HasDedicatedEntityKind(group, kind string) bool {
	// Kueue objects are not included: they have their own entity kind only when Kueue collection is enabled.
	return slices.ContainsFunc(dedicatedResources, func(r dedicatedResource) bool {
		return r.group == group && r.kind == kind
	})
}

// KubernetesObjectEntityID returns the workloadmeta entity of a Kubernetes object, using the resource name only for
// Kubernetes metadata entities. An empty group matches the built-in pods, deployments and nodes, because some object
// references, such as event involved objects, have no API version.
func KubernetesObjectEntityID(group, kind, resource, namespace, name, uid string) workloadmeta.EntityID {
	if HasDedicatedEntityKind(group, kind) {
		switch kind {
		case kubernetes.PodKind:
			return workloadmeta.EntityID{Kind: workloadmeta.KindKubernetesPod, ID: uid}
		case kubernetes.DeploymentKind:
			return workloadmeta.EntityID{Kind: workloadmeta.KindKubernetesDeployment, ID: namespace + "/" + name}
		case kubernetes.NodeKind:
			return workloadmeta.EntityID{Kind: workloadmeta.KindKubernetesNode, ID: name}
		}
	}
	return workloadmeta.EntityID{
		Kind: workloadmeta.KindKubernetesMetadata,
		ID:   string(GenerateKubeMetadataEntityID(group, resource, namespace, name)),
	}
}

// ParseKubeMetadataEntityID parses a metadata entity ID and returns the resource type, namespace and resource name.
// The parsed id should be in the following format: <resourceType>/<namespace>/<name>
// The namespace field is left empty for cluster-scoped objects.
// Examples:
// - app/deployments/default/app
// - /namespaces//default
// If the parsed id is malformatted, this function will return empty strings and a non nil error
func ParseKubeMetadataEntityID(id workloadmeta.KubeMetadataEntityID) (group, resource, namespace, name string, err error) {
	parts := strings.Split(string(id), "/")
	if len(parts) != 4 {
		err := fmt.Errorf("malformatted metadata entity id: %s", id)
		return "", "", "", "", err
	}

	return parts[0], parts[1], parts[2], parts[3], nil
}
