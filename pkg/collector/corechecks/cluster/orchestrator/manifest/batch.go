// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

package manifest

import (
	model "github.com/DataDog/agent-payload/v5/process"
)

// Envelope holds the fields of the payloads that do not depend on their manifests.
type Envelope struct {
	ClusterName  string
	ClusterID    string
	HostName     string
	Tags         []string
	SystemInfo   *model.SystemInfo
	AgentVersion *model.AgentVersion
}

// Limits bound the payloads: their number of manifests and the size of their content.
type Limits struct {
	MaxCount int
	MaxBytes int
}

// Batch groups manifests of any kind into payloads, and sends each payload when it is full or flushed.
type Batch struct {
	envelope Envelope
	limits   Limits
	groupID  func() int32
	send     func(model.MessageBody)

	manifests []*model.Manifest
	bytes     int
	maxBytes  int
}

// NewBatch returns a batch. groupID returns the group ID of each payload.
func NewBatch(envelope Envelope, limits Limits, groupID func() int32, send func(model.MessageBody)) *Batch {
	return &Batch{envelope: envelope, limits: limits, groupID: groupID, send: send}
}

// Add adds a manifest. A positive maxBytes is the size budget of its kind instead of the batch one, so the manifests of
// the kinds with other budgets do not share payloads.
func (b *Batch) Add(m *model.Manifest, maxBytes int) {
	if maxBytes <= 0 {
		maxBytes = b.limits.MaxBytes
	}
	if len(b.manifests) > 0 && (maxBytes != b.maxBytes || len(b.manifests) >= b.limits.MaxCount || b.bytes+len(m.Content) > maxBytes) {
		b.Flush()
	}
	b.maxBytes = maxBytes
	b.manifests = append(b.manifests, m)
	b.bytes += len(m.Content)
}

// Flush sends the batched manifests.
func (b *Batch) Flush() {
	if len(b.manifests) == 0 {
		return
	}
	b.send(&model.CollectorManifest{
		ClusterName:     b.envelope.ClusterName,
		ClusterId:       b.envelope.ClusterID,
		GroupId:         b.groupID(),
		GroupSize:       1,
		HostName:        b.envelope.HostName,
		Manifests:       b.manifests,
		Tags:            b.envelope.Tags,
		SystemInfo:      b.envelope.SystemInfo,
		AgentVersion:    b.envelope.AgentVersion,
		OriginCollector: model.OriginCollector_datadogAgent,
	})
	b.manifests, b.bytes = nil, 0
}
