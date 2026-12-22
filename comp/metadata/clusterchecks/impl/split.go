// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build clusterchecks

package clusterchecksimpl

import (
	"encoding/json"
	"fmt"

	"github.com/DataDog/datadog-agent/pkg/serializer/marshaler"
	"github.com/DataDog/datadog-agent/pkg/serializer/sizeguard"
)

var _ sizeguard.Splitter = (*Payload)(nil)

// clusterChecksChunk is one chunk of a split Payload: every field of the payload but its split
// sections, plus a partial view of exactly one split section. Its fields are those of Payload, with
// the split sections last and omitted when empty, so that a chunk is its marshalled base followed by
// its section (see Split).
type clusterChecksChunk struct {
	Clustername                   string                 `json:"clustername"`
	ClusterID                     string                 `json:"cluster_id"`
	Timestamp                     int64                  `json:"timestamp"`
	ClusterCheckStatus            map[string]interface{} `json:"clustercheck_status,omitempty"`
	UUID                          string                 `json:"uuid"`
	ClusterCheckMetadata          map[string][]metadata  `json:"clustercheck_metadata,omitempty"`
	ClusterCheckIntegrationStatus map[string][]metadata  `json:"clustercheck_integration_status,omitempty"`
}

// PayloadType implements marshaler.TypedJSONMarshaler
func (c *clusterChecksChunk) PayloadType() marshaler.MetadataPayloadType {
	return marshaler.MetadataPayloadTypeClusterCheck
}

// MarshalJSON implements marshaler.TypedJSONMarshaler
func (c *clusterChecksChunk) MarshalJSON() ([]byte, error) {
	type alias clusterChecksChunk
	return json.Marshal((*alias)(c))
}

// splitSection is a section of the payload that Split may spread over several chunks.
type splitSection struct {
	name   string
	groups map[string][]metadata
	set    func(*clusterChecksChunk, map[string][]metadata)
}

// Split implements sizeguard.Splitter. It is the split the intake (propjoe) applies to the
// cluster checks payload: each chunk carries the payload's other fields and a partial view of one
// of clustercheck_metadata and clustercheck_integration_status, whose entries are spread over the
// chunks. Downstream, each entry of these sections is stored as its own record, keyed by cluster
// and configuration, with no per-integration aggregate and no tombstone, so a split loses nothing.
//
// Sections are visited in that order, and share the chunk budget. Each chunk is built from the
// marshalled base and the section PackGroups marshalled while packing, so no entry is marshalled
// twice.
func (p *Payload) Split(target, maxChunks int) ([]sizeguard.Chunk, error) {
	base := clusterChecksChunk{
		Clustername:        p.Clustername,
		ClusterID:          p.ClusterID,
		Timestamp:          p.Timestamp,
		ClusterCheckStatus: p.ClusterCheckStatus,
		UUID:               p.UUID,
	}
	baseJSON, err := base.MarshalJSON()
	if err != nil {
		return nil, err
	}
	sections := []splitSection{
		{"clustercheck_metadata", p.ClusterCheckMetadata, func(c *clusterChecksChunk, g map[string][]metadata) { c.ClusterCheckMetadata = g }},
		{"clustercheck_integration_status", p.ClusterCheckIntegrationStatus, func(c *clusterChecksChunk, g map[string][]metadata) { c.ClusterCheckIntegrationStatus = g }},
	}

	var chunks []sizeguard.Chunk
	for _, s := range sections {
		// An empty section carries nothing: it is left out of every chunk.
		if len(s.groups) == 0 {
			continue
		}
		if len(chunks) >= maxChunks {
			return nil, sizeguard.ErrTooManyChunks
		}
		// The base always has members, so adding the section adds a comma.
		emptySection, err := sizeguard.MemberSize(s.name, struct{}{})
		if err != nil {
			return nil, err
		}
		packs, err := sizeguard.PackGroups(s.groups, len(baseJSON)+1+emptySection, target, maxChunks-len(chunks))
		if err != nil {
			return nil, fmt.Errorf("%s: %w", s.name, err)
		}
		for _, pack := range packs {
			c := base
			s.set(&c, pack.Groups)
			body, err := sizeguard.AppendRawMember(baseJSON, s.name, pack.Section)
			if err != nil {
				return nil, err
			}
			chunks = append(chunks, sizeguard.Chunk{Payload: &c, Body: body, Size: len(body)})
		}
	}
	if len(chunks) == 0 {
		// Both sections are empty: the rest of the payload alone is over the target.
		return nil, sizeguard.ErrUnitTooLarge
	}
	return chunks, nil
}
