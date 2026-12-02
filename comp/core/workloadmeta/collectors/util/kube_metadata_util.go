// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2023-present Datadog, Inc.

package util

import (
	"fmt"
	"strings"

	taggertypes "github.com/DataDog/datadog-agent/comp/core/tagger/types"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes"
)

// GenerateKubeMetadataEntityID generates and returns a unique entity id for KubernetesMetadata entity
// for namespaced objects, the id will have the format {group}/{resourceType}/{namespace}/{name} (e.g. app/deployments/default/app )
// for cluster scoped objects, the id will have the format {group}/{resourceType}//{name} (e.g. /nodes//master-node)
func GenerateKubeMetadataEntityID(group, resource, namespace, name string) workloadmeta.KubeMetadataEntityID {
	return workloadmeta.KubeMetadataEntityID(group + "/" + resource + "/" + namespace + "/" + name)
}

// HasDedicatedTaggerEntity reports whether workloadmeta collects the objects of a kind as their own entity kind. Their
// tagger entity doesn't need the resource name, which callers can skip resolving.
func HasDedicatedTaggerEntity(group, kind string) bool {
	_, ok := dedicatedTaggerEntityID(group, kind, "", "", "")
	return ok
}

// BuildKubernetesTaggerEntityID returns the tagger entity of a Kubernetes object, using the resource name only for
// Kubernetes metadata entities. An empty group matches the built-in pods, deployments and nodes, because some object
// references, such as event involved objects, have no API version.
func BuildKubernetesTaggerEntityID(group, kind, resource, namespace, name, uid string) taggertypes.EntityID {
	if entityID, ok := dedicatedTaggerEntityID(group, kind, namespace, name, uid); ok {
		return entityID
	}
	return taggertypes.NewEntityID(taggertypes.KubernetesMetadata,
		string(GenerateKubeMetadataEntityID(group, resource, namespace, name)))
}

// dedicatedTaggerEntityID returns the tagger entity of the objects that workloadmeta collects as their own entity kind
// instead of Kubernetes metadata entities.
func dedicatedTaggerEntityID(group, kind, namespace, name, uid string) (taggertypes.EntityID, bool) {
	switch {
	case group == "" && kind == kubernetes.PodKind:
		return taggertypes.NewEntityID(taggertypes.KubernetesPodUID, uid), true
	case (group == "" || group == "apps" || group == "extensions") && kind == kubernetes.DeploymentKind:
		return taggertypes.NewEntityID(taggertypes.KubernetesDeployment, namespace+"/"+name), true
	case group == "" && kind == kubernetes.NodeKind:
		return taggertypes.NewEntityID(taggertypes.KubernetesNode, name), true
	}
	if group != kubernetes.KueueGroupName {
		return taggertypes.EntityID{}, false
	}
	switch kind {
	case kubernetes.KueueLocalQueueKind:
		id, _ := workloadmeta.GenerateKueueQueueEntityID(workloadmeta.KueueLocalQueue, namespace, name)
		return taggertypes.NewEntityID(taggertypes.KubernetesKueueQueue, id), true
	case kubernetes.KueueClusterQueueKind:
		id, _ := workloadmeta.GenerateKueueQueueEntityID(workloadmeta.KueueClusterQueue, namespace, name)
		return taggertypes.NewEntityID(taggertypes.KubernetesKueueQueue, id), true
	case kubernetes.KueueResourceFlavorKind:
		return taggertypes.NewEntityID(taggertypes.KueueResourceFlavor, workloadmeta.GenerateKueueResourceFlavorEntityID(name)), true
	case kubernetes.KueueWorkloadKind:
		return taggertypes.NewEntityID(taggertypes.KueueWorkload, workloadmeta.GenerateKueueWorkloadEntityID(namespace, name)), true
	}
	return taggertypes.EntityID{}, false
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
