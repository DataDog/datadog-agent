// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2024-present Datadog, Inc.

// Package common provides common utilities that are useful when interacting with the tagger.
package common

import (
	"github.com/DataDog/datadog-agent/comp/core/tagger/types"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

// BuildTaggerEntityID builds tagger entity id based on workloadmeta entity id
func BuildTaggerEntityID(entityID workloadmeta.EntityID) types.EntityID {
	switch entityID.Kind {
	case workloadmeta.KindContainer:
		return types.NewEntityID(types.ContainerID, entityID.ID)
	case workloadmeta.KindKubernetesPod:
		return types.NewEntityID(types.KubernetesPodUID, entityID.ID)
	case workloadmeta.KindECSTask:
		return types.NewEntityID(types.ECSTask, entityID.ID)
	case workloadmeta.KindContainerImageMetadata:
		return types.NewEntityID(types.ContainerImageMetadata, entityID.ID)
	case workloadmeta.KindProcess:
		return types.NewEntityID(types.Process, entityID.ID)
	case workloadmeta.KindKubernetesDeployment:
		return types.NewEntityID(types.KubernetesDeployment, entityID.ID)
	case workloadmeta.KindKubernetesMetadata:
		return types.NewEntityID(types.KubernetesMetadata, entityID.ID)
	case workloadmeta.KindKubernetesNode:
		return types.NewEntityID(types.KubernetesNode, entityID.ID)
	case workloadmeta.KindKubernetesKueueQueue:
		return types.NewEntityID(types.KubernetesKueueQueue, entityID.ID)
	case workloadmeta.KindKubernetesKueueResourceFlavor:
		return types.NewEntityID(types.KueueResourceFlavor, entityID.ID)
	case workloadmeta.KindKubernetesKueueWorkload:
		return types.NewEntityID(types.KueueWorkload, entityID.ID)
	case workloadmeta.KindGPU:
		return types.NewEntityID(types.GPU, entityID.ID)
	case workloadmeta.KindKubelet:
		return types.NewEntityID(types.Kubelet, entityID.ID)
	case workloadmeta.KindCRD:
		return types.NewEntityID(types.Crd, entityID.ID)
	case workloadmeta.KindKubeCapabilities:
		return types.NewEntityID(types.KubernetesCapabilities, entityID.ID)
	default:
		log.Errorf("can't recognize entity %q with kind %q; trying %s://%s as tagger entity",
			entityID.ID, entityID.Kind, entityID.ID, entityID.Kind)
		return types.NewEntityID(types.EntityIDPrefix(entityID.Kind), entityID.ID)
	}
}

// BuildAutoscaledWorkloadEntityID returns the tagger entity ID of an autoscaler target.
func BuildAutoscaledWorkloadEntityID(target workloadmeta.AutoscalerTarget) types.EntityID {
	return types.NewKubernetesAutoscaledWorkloadEntityID(string(target.Kind), target.Namespace, target.Name)
}
