// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubelet && kubeapiserver

package kubelet

import (
	"context"
	"fmt"
	"io"

	jsoniter "github.com/json-iterator/go"
	v1 "k8s.io/api/core/v1"
	clientsetscheme "k8s.io/client-go/kubernetes/scheme"
	kubeletv1alpha1 "k8s.io/kubelet/pkg/apis/stats/v1alpha1"
)

// KubeUtilInterface defines the interface for kubelet api
// and includes extra functions for the kubeapiserver build tag
type KubeUtilInterface interface {
	GetNodename(ctx context.Context) (string, error)
	GetLocalPodList(ctx context.Context) ([]*Pod, error)
	GetLocalPodListWithMetadata(ctx context.Context) (*PodList, error)
	QueryKubelet(ctx context.Context, path string) ([]byte, int, error)
	GetRawConnectionInfo() map[string]string
	GetRawMetrics(ctx context.Context) ([]byte, error)
	GetRawLocalPodList(ctx context.Context) ([]*v1.Pod, error)
	GetLocalStatsSummary(ctx context.Context) (*kubeletv1alpha1.Summary, error)
	StreamLogs(ctx context.Context, podNamespace, podName, containerName string, logOptions *StreamLogOptions) (io.ReadCloser, error)
	GetConfig(ctx context.Context) ([]byte, *ConfigDocument, error)
	GetDevicesList(ctx context.Context) ([]*Device, error)
}

// GetRawLocalPodList returns the unfiltered pod list from the kubelet
func (ku *KubeUtil) GetRawLocalPodList(ctx context.Context) ([]*v1.Pod, error) {
	body, err := ku.queryPodList(ctx)
	if err != nil {
		return nil, err
	}
	defer body.Close()

	// Decode pods one at a time so that only one pod's raw JSON is held beyond
	// the decoded list.
	podDecoder := clientsetscheme.Codecs.UniversalDecoder(v1.SchemeGroupVersion)
	var kind, apiVersion string
	pods := []*v1.Pod{}
	iter := jsoniter.Parse(jsoniter.ConfigDefault, body, podListReadBufferSize)
	iter.ReadObjectCB(func(iter *jsoniter.Iterator, field string) bool {
		switch field {
		case "kind":
			kind = iter.ReadString()
		case "apiVersion":
			apiVersion = iter.ReadString()
		case "items":
			iter.ReadArrayCB(func(iter *jsoniter.Iterator) bool {
				pod := &v1.Pod{}
				if _, _, err = podDecoder.Decode(iter.SkipAndReturnBytes(), nil, pod); err != nil {
					return false
				}
				limitRawPodMetadata(pod)
				pods = append(pods, pod)
				return true
			})
		default:
			iter.Skip()
		}
		return err == nil
	})
	if err == nil {
		err = endOfDocument(iter)
	}
	if err == nil && (kind != "PodList" || apiVersion != "v1") {
		err = fmt.Errorf("unexpected kind %q and apiVersion %q", kind, apiVersion)
	}
	if err != nil {
		return nil, fmt.Errorf("unable to decode the pod list: %w", err)
	}

	return pods, nil
}

func limitRawPodMetadata(pod *v1.Pod) {
	pod.Labels = limitMetadata(pod.Labels)
	pod.Annotations = limitMetadata(pod.Annotations)
	for _, volume := range pod.Spec.Volumes {
		if volume.Ephemeral != nil && volume.Ephemeral.VolumeClaimTemplate != nil {
			template := volume.Ephemeral.VolumeClaimTemplate
			template.Labels = limitMetadata(template.Labels)
			template.Annotations = limitMetadata(template.Annotations)
		}
	}
}
