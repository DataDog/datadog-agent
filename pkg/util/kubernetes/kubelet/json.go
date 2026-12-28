// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubelet

package kubelet

import (
	"errors"
	"io"
	"maps"
	"slices"
	"time"
	"unsafe"

	jsoniter "github.com/json-iterator/go"
	"github.com/modern-go/reflect2"

	pkgconfigsetup "github.com/DataDog/datadog-agent/pkg/config/setup"
)

// maxPodMetadataEntries caps the labels, and separately the annotations, kept
// per pod so that memory held for the pod list grows with the number of pods
// rather than with the size of their metadata.
const maxPodMetadataEntries = 1000

const podListReadBufferSize = 32 * 1024

// podListType mirrors jsoniter's own pattern of pre-computing a reflect2.Type
var podListType = reflect2.TypeOfPtr((*PodList)(nil)).Elem()

// jsoniterConfig mirrors jsoniter.ConfigFastest
var jsonConfig = jsoniter.Config{
	EscapeHTML:                    false,
	MarshalFloatWith6Digits:       true,
	ObjectFieldMustBeSimpleString: true,
}

// PodUnmarshaller handles unmarshalling and filtering the podlist contents
// according to the kubernetes_pod_expiration_duration setting. It uses jsoniter
// under the hood, with a custom decoder.
type PodUnmarshaller struct {
	jsonConfig            jsoniter.API
	podExpirationDuration time.Duration
	timeNowFunction       func() time.Time // Allows to mock time in tests
}

// podListDecoder adapts PodUnmarshaller.filteringDecoder to jsoniter.ValDecoder
type podListDecoder struct {
	pu *PodUnmarshaller
}

func (d *podListDecoder) Decode(ptr unsafe.Pointer, iter *jsoniter.Iterator) {
	d.pu.filteringDecoder(ptr, iter)
}

// NewPodUnmarshaller creates a PodUnmarshaller with its own private jsoniter
// config, so registering the pod list decoder on it can't race with any
// other jsoniter user in the process.
func NewPodUnmarshaller() *PodUnmarshaller {
	pu := &PodUnmarshaller{
		podExpirationDuration: pkgconfigsetup.Datadog().GetDuration("kubernetes_pod_expiration_duration") * time.Second,
		timeNowFunction:       time.Now,
	}

	cfg := jsonConfig.Froze()
	cfg.RegisterExtension(jsoniter.DecoderExtension{podListType: &podListDecoder{pu: pu}})
	pu.jsonConfig = cfg
	return pu
}

// Unmarshal is a drop-in replacement for json.Unmarshal
func (pu *PodUnmarshaller) Unmarshal(data []byte, v interface{}) error {
	return pu.jsonConfig.Unmarshal(data, v)
}

// Decode reads a pod list from r one pod at a time, without buffering the
// whole document.
func (pu *PodUnmarshaller) Decode(r io.Reader, v *PodList) error {
	iter := jsoniter.Parse(pu.jsonConfig, r, podListReadBufferSize)
	iter.ReadVal(v)
	return endOfDocument(iter)
}

// endOfDocument returns the iterator's decoding error, or an error if data
// follows the decoded value.
func endOfDocument(iter *jsoniter.Iterator) error {
	if iter.Error != nil {
		// io.EOF here means the document is truncated.
		return iter.Error
	}
	iter.WhatIsNext()
	switch iter.Error {
	case io.EOF:
		return nil
	case nil:
		return errors.New("unexpected data after the pod list")
	default:
		return iter.Error
	}
}

// limitMetadata returns m, or if it has more than maxPodMetadataEntries
// entries, a copy holding those with the smallest keys so that the result is
// the same on every pull.
func limitMetadata(m map[string]string) map[string]string {
	if len(m) <= maxPodMetadataEntries {
		return m
	}
	limited := make(map[string]string, maxPodMetadataEntries)
	for _, k := range slices.Sorted(maps.Keys(m))[:maxPodMetadataEntries] {
		limited[k] = m[k]
	}
	return limited
}

func limitPodMetadata(pod *Pod) {
	pod.Metadata.Labels = limitMetadata(pod.Metadata.Labels)
	pod.Metadata.Annotations = limitMetadata(pod.Metadata.Annotations)
	for _, volume := range pod.Spec.Volumes {
		if volume.Ephemeral != nil && volume.Ephemeral.VolumeClaimTemplate != nil {
			template := &volume.Ephemeral.VolumeClaimTemplate.Metadata
			template.Labels = limitMetadata(template.Labels)
			template.Annotations = limitMetadata(template.Annotations)
		}
	}
}

func (pu *PodUnmarshaller) filteringDecoder(ptr unsafe.Pointer, iter *jsoniter.Iterator) {
	p := (*PodList)(ptr)
	*p = PodList{}
	cutoffTime := pu.timeNowFunction().Add(-1 * pu.podExpirationDuration)

	podCallback := func(iter *jsoniter.Iterator) bool {
		if iter.ReadNil() {
			return true
		}
		pod := &Pod{}
		iter.ReadVal(pod)
		limitPodMetadata(pod)

		// Quick exit for running/pending containers
		if pu.podExpirationDuration <= 0 || pod.Status.Phase == "Running" || pod.Status.Phase == "Pending" {
			p.Items = append(p.Items, pod)
			return true
		}

		// Only keep terminated pods where at least one container
		// terminated after the cutoffTime
		expired := true
		for _, ctr := range pod.Status.Containers {
			if ctr.State.Terminated == nil ||
				ctr.State.Terminated.FinishedAt.IsZero() ||
				ctr.State.Terminated.FinishedAt.After(cutoffTime) {
				expired = false
				break
			}
		}

		if !expired {
			p.Items = append(p.Items, pod)
		} else {
			p.ExpiredCount++
		}
		return true
	}

	iter.ReadObjectCB(func(iter *jsoniter.Iterator, field string) bool {
		if field == "items" {
			// consider null pod list as an error
			if iter.WhatIsNext() == jsoniter.NilValue {
				return false
			}
			iter.ReadArrayCB(podCallback)
		} else {
			iter.Skip()
		}
		return true
	})
}
