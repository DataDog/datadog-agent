// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

package k8s

import (
	"strings"

	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/processors"

	corev1 "k8s.io/api/core/v1"

	model "github.com/DataDog/agent-payload/v5/process"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/transformers"
)

// ExtractPersistentVolume returns the protobuf model corresponding to a Kubernetes
// PersistentVolume resource.
//
//nolint:revive
func ExtractPersistentVolume(ctx processors.ProcessorContext, pv *corev1.PersistentVolume) *model.PersistentVolume {
	message := &model.PersistentVolume{
		Metadata: extractMetadata(&pv.ObjectMeta),
		Spec: &model.PersistentVolumeSpec{
			Capacity:                      map[string]int64{},
			PersistentVolumeReclaimPolicy: string(pv.Spec.PersistentVolumeReclaimPolicy),
			StorageClassName:              pv.Spec.StorageClassName,
			MountOptions:                  pv.Spec.MountOptions,
		},
		Status: &model.PersistentVolumeStatus{
			Phase:   string(pv.Status.Phase),
			Message: pv.Status.Message,
			Reason:  pv.Status.Reason,
		},
	}

	if pv.Spec.VolumeMode != nil {
		message.Spec.VolumeMode = string(*pv.Spec.VolumeMode)
	}

	modes := pv.Spec.AccessModes
	if len(modes) > 0 {
		ams := make([]string, len(modes))
		for i, mode := range modes {
			ams[i] = string(mode)
		}
		message.Spec.AccessModes = ams
	}

	claimRef := pv.Spec.ClaimRef
	if claimRef != nil {
		message.Spec.ClaimRef = &model.ObjectReference{
			Kind:            claimRef.Kind,
			Namespace:       claimRef.Namespace,
			Name:            claimRef.Name,
			Uid:             string(claimRef.UID),
			ApiVersion:      claimRef.APIVersion,
			ResourceVersion: claimRef.ResourceVersion,
			FieldPath:       claimRef.FieldPath,
		}
	}

	nodeAffinity := pv.Spec.NodeAffinity
	if nodeAffinity != nil {
		selectorTerms := make([]*model.NodeSelectorTerm, len(nodeAffinity.Required.NodeSelectorTerms))
		terms := nodeAffinity.Required.NodeSelectorTerms
		for i, term := range terms {
			selectorTerms[i] = &model.NodeSelectorTerm{
				MatchExpressions: extractPVSelector(term.MatchExpressions),
				MatchFields:      extractPVSelector(term.MatchFields),
			}
		}
		message.Spec.NodeAffinity = selectorTerms
	}

	addVolumeSource(message, pv.Spec.PersistentVolumeSource)

	st := pv.Spec.Capacity.Storage()
	if !st.IsZero() {
		message.Spec.Capacity[corev1.ResourceStorage.String()] = st.Value()
	}

	message.Tags = append(message.Tags, persistentVolumeTags(pv, message.Spec.PersistentVolumeType)...)

	return message
}

// PersistentVolumeTags returns the tags that the content of the resource gives: its phase and type tags, unified
// service tags and team tag.
func PersistentVolumeTags(pv *corev1.PersistentVolume) []string {
	return persistentVolumeTags(pv, persistentVolumeType(pv.Spec.PersistentVolumeSource))
}

// persistentVolumeTags returns the tags of PersistentVolumeTags from the volume type, which ExtractPersistentVolume has
// already computed.
func persistentVolumeTags(pv *corev1.PersistentVolume, volumeType string) []string {
	tags := []string{
		"pv_phase:" + strings.ToLower(string(pv.Status.Phase)),
		"pv_type:" + strings.ToLower(volumeType),
	}
	return append(tags, transformers.RetrieveResourceTags(pv.ObjectMeta.Labels, pv.ObjectMeta.Annotations)...)
}

func extractPVSelector(ls []corev1.NodeSelectorRequirement) []*model.LabelSelectorRequirement {
	if len(ls) == 0 {
		return nil
	}

	labelSelectors := make([]*model.LabelSelectorRequirement, len(ls))
	for i, v := range ls {
		labelSelectors[i] = &model.LabelSelectorRequirement{
			Key:      v.Key,
			Operator: string(v.Operator),
			Values:   v.Values,
		}
	}
	return labelSelectors
}

// persistentVolumeType returns the type of the volume source of a persistent volume.
func persistentVolumeType(volume corev1.PersistentVolumeSource) string {
	switch {
	case volume.Local != nil:
		return "LocalVolume"
	case volume.HostPath != nil:
		return "HostPath"
	case volume.GCEPersistentDisk != nil:
		return "GCEPersistentDisk"
	case volume.AWSElasticBlockStore != nil:
		return "AWSElasticBlockStore"
	case volume.Quobyte != nil:
		return "Quobyte"
	case volume.Cinder != nil:
		return "Cinder"
	case volume.PhotonPersistentDisk != nil:
		return "PhotonPersistentDisk"
	case volume.PortworxVolume != nil:
		return "PortworxVolume"
	case volume.ScaleIO != nil:
		return "ScaleIO"
	case volume.CephFS != nil:
		return "CephFS"
	case volume.StorageOS != nil:
		return "StorageOS"
	case volume.FC != nil:
		return "FC"
	case volume.AzureFile != nil:
		return "AzureFile"
	case volume.AzureDisk != nil:
		return "AzureDisk"
	case volume.FlexVolume != nil:
		return "FlexVolume"
	case volume.Flocker != nil:
		return "Flocker"
	case volume.CSI != nil:
		return "CSI"
	default:
		return "<unknown>"
	}
}

func addVolumeSource(pvModel *model.PersistentVolume, volume corev1.PersistentVolumeSource) {
	pvModel.Spec.PersistentVolumeType = persistentVolumeType(volume)
	// A persistent volume has one source, so the order of the cases does not matter.
	switch {
	case volume.GCEPersistentDisk != nil:
		pvModel.Spec.PersistentVolumeSource = &model.PersistentVolumeSource{
			GcePersistentDisk: extractGCEPersistentDiskVolumeSource(volume),
		}
	case volume.AWSElasticBlockStore != nil:
		pvModel.Spec.PersistentVolumeSource = &model.PersistentVolumeSource{
			AwsElasticBlockStore: extractAWSElasticBlockStoreVolumeSource(volume),
		}
	case volume.AzureFile != nil:
		pvModel.Spec.PersistentVolumeSource = &model.PersistentVolumeSource{
			AzureFile: extractAzureFilePersistentVolumeSource(volume),
		}
	case volume.AzureDisk != nil:
		pvModel.Spec.PersistentVolumeSource = &model.PersistentVolumeSource{
			AzureDisk: extractAzureDiskVolumeSource(volume),
		}
	case volume.CSI != nil:
		pvModel.Spec.PersistentVolumeSource = &model.PersistentVolumeSource{
			Csi: extractCSIVolumeSource(volume),
		}
	}
}

func extractGCEPersistentDiskVolumeSource(volume corev1.PersistentVolumeSource) *model.GCEPersistentDiskVolumeSource {
	return &model.GCEPersistentDiskVolumeSource{
		PdName:    volume.GCEPersistentDisk.PDName,
		FsType:    volume.GCEPersistentDisk.FSType,
		Partition: volume.GCEPersistentDisk.Partition,
		ReadOnly:  volume.GCEPersistentDisk.ReadOnly,
	}
}

func extractAWSElasticBlockStoreVolumeSource(volume corev1.PersistentVolumeSource) *model.AWSElasticBlockStoreVolumeSource {
	return &model.AWSElasticBlockStoreVolumeSource{
		VolumeID:  volume.AWSElasticBlockStore.VolumeID,
		FsType:    volume.AWSElasticBlockStore.FSType,
		Partition: volume.AWSElasticBlockStore.Partition,
		ReadOnly:  volume.AWSElasticBlockStore.ReadOnly,
	}
}

func extractAzureFilePersistentVolumeSource(volume corev1.PersistentVolumeSource) *model.AzureFilePersistentVolumeSource {
	m := &model.AzureFilePersistentVolumeSource{
		SecretName: volume.AzureFile.SecretName,
		ShareName:  volume.AzureFile.ShareName,
		ReadOnly:   volume.AzureFile.ReadOnly,
	}
	if volume.AzureFile.SecretNamespace != nil {
		m.SecretNamespace = *volume.AzureFile.SecretNamespace
	}
	return m
}

func extractAzureDiskVolumeSource(volume corev1.PersistentVolumeSource) *model.AzureDiskVolumeSource {
	m := &model.AzureDiskVolumeSource{
		DiskName: volume.AzureDisk.DiskName,
		DiskURI:  volume.AzureDisk.DataDiskURI,
	}
	if volume.AzureDisk.CachingMode != nil {
		m.CachingMode = string(*volume.AzureDisk.CachingMode)
	}
	if volume.AzureDisk.FSType != nil {
		m.FsType = *volume.AzureDisk.FSType
	}
	if volume.AzureDisk.ReadOnly != nil {
		m.ReadOnly = *volume.AzureDisk.ReadOnly
	}
	if volume.AzureDisk.Kind != nil {
		m.Kind = string(*volume.AzureDisk.Kind)
	}

	return m
}

func extractCSIVolumeSource(volume corev1.PersistentVolumeSource) *model.CSIVolumeSource {
	m := &model.CSIVolumeSource{
		Driver:           volume.CSI.Driver,
		VolumeHandle:     volume.CSI.VolumeHandle,
		ReadOnly:         volume.CSI.ReadOnly,
		FsType:           volume.CSI.FSType,
		VolumeAttributes: volume.CSI.VolumeAttributes,
	}

	m.ControllerPublishSecretRef = extractSecretReference(volume.CSI.ControllerPublishSecretRef)
	m.NodeStageSecretRef = extractSecretReference(volume.CSI.NodeStageSecretRef)
	m.NodePublishSecretRef = extractSecretReference(volume.CSI.NodePublishSecretRef)
	m.ControllerExpandSecretRef = extractSecretReference(volume.CSI.ControllerExpandSecretRef)
	return m
}

func extractSecretReference(ref *corev1.SecretReference) *model.SecretReference {
	if ref == nil {
		return nil
	}
	return &model.SecretReference{
		Name:      ref.Name,
		Namespace: ref.Namespace,
	}
}
