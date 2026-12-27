// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package cnm

import (
	"fmt"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"time"

	model "github.com/DataDog/agent-payload/v5/process"

	"github.com/DataDog/datadog-agent/pkg/zstd"
)

// Process intake headers (pkg/process/util/api/headers), copied because this module
// cannot import the Agent's root module.
const (
	headerHostname         = "X-Dd-Hostname"
	headerContainerCount   = "X-Dd-ContainerCount"
	headerContentType      = "Content-Type"
	headerTimestamp        = "X-DD-Agent-Timestamp"
	headerAgentStartTime   = "X-DD-Agent-Start-Time"
	headerProcessesEnabled = "X-DD-Processes-Enabled"
	headerServiceDiscovery = "X-DD-Service-Discovery-Enabled"
	protobufContentType    = "application/x-protobuf"
)

// headers returns the payload's headers. The Submitter adds the Agent's version and payload
// source, which this module can't know.
func (a *Assembler) headers(hostname string, now time.Time) http.Header {
	h := make(http.Header)
	h.Set(headerHostname, hostname)
	h.Set(headerContainerCount, "0")
	h.Set(headerContentType, protobufContentType)
	h.Set(headerTimestamp, strconv.FormatInt(now.Unix(), 10))
	h.Set(headerAgentStartTime, strconv.FormatInt(a.startTime.Unix(), 10))
	h.Set(headerProcessesEnabled, "false")
	h.Set(headerServiceDiscovery, "false")
	return h
}

// encodeMessages encodes records into CollectorConnections messages of at most maxPerMessage
// connections each, sharing one group ID so the backend treats them as one snapshot.
func encodeMessages(hostname string, records []record, names map[netip.Addr][]string, groupID int32, maxPerMessage int, containers ContainerResolver) ([][]byte, error) {
	groupSize := int32((len(records) + maxPerMessage - 1) / maxPerMessage)
	payloads := make([][]byte, 0, groupSize)
	for chunk := range slices.Chunk(records, maxPerMessage) {
		cc := &model.CollectorConnections{
			HostName:           hostname,
			GroupId:            groupID,
			GroupSize:          groupSize,
			AgentConfiguration: &model.AgentConfiguration{NpmEnabled: true},
			Connections:        make([]*model.Connection, 0, len(chunk)),
		}
		// Index 0 is a placeholder, as in system-probe's payloads.
		tags := model.NewV3TagEncoder()
		tags.Encode([]string{"-"})
		containerTags := make(map[string]int32)
		for _, r := range chunk {
			c := r.toProto()
			if containers != nil {
				addContainers(c, r, containers, tags, containerTags)
			}
			cc.Connections = append(cc.Connections, c)
		}
		cc.HostTagsIndex = int32(tags.Encode(nil))
		cc.EncodedTags = tags.Buffer()
		cc.EncodedConnectionsTags = model.NewV3TagEncoder().Buffer()

		if err := encodeDNS(cc, chunk, names); err != nil {
			return nil, err
		}

		b, err := encodeMessage(cc)
		if err != nil {
			return nil, err
		}
		payloads = append(payloads, b)
	}
	return payloads, nil
}

// encodeDNS writes the message's DNS v2 tables: the domain database and the remote IP lookups.
func encodeDNS(cc *model.CollectorConnections, chunk []record, names map[netip.Addr][]string) error {
	var domains []string
	domainIndex := make(map[string]int32)
	lookups := make(map[string]*model.DNSDatabaseEntry)
	for _, r := range chunk {
		remote := r.key.remote.Addr()
		ns, ok := names[remote]
		if !ok {
			continue
		}
		ip := remote.String()
		if _, done := lookups[ip]; done {
			continue
		}
		entry := &model.DNSDatabaseEntry{NameOffsets: make([]int32, 0, len(ns))}
		for _, n := range ns {
			idx, ok := domainIndex[n]
			if !ok {
				idx = int32(len(domains))
				domainIndex[n] = idx
				domains = append(domains, n)
			}
			entry.NameOffsets = append(entry.NameOffsets, idx)
		}
		lookups[ip] = entry
	}
	if len(lookups) == 0 {
		return nil
	}
	enc := model.NewV2DNSEncoder()
	db, indexToOffset, err := enc.EncodeDomainDatabase(domains)
	if err != nil {
		return fmt.Errorf("cnm: encode domain database: %w", err)
	}
	mapped, err := enc.EncodeMapped(lookups, indexToOffset)
	if err != nil {
		return fmt.Errorf("cnm: encode DNS lookups: %w", err)
	}
	cc.EncodedDomainDatabase = db
	cc.EncodedDnsLookups = mapped
	return nil
}

// addContainers sets a connection's container IDs and its local container's tags. Standalone
// DDOT has to carry the tags itself, since no process-agent sends container payloads.
func addContainers(c *model.Connection, r record, containers ContainerResolver, tags model.TagEncoder, tagIndexes map[string]int32) {
	if id, ok := containers.ContainerForEndpoint(r.key.local); ok {
		c.Laddr.ContainerId = id
		idx, seen := tagIndexes[id]
		if !seen {
			idx = -1
			if t := containers.ContainerTags(id); len(t) > 0 {
				idx = int32(tags.Encode(t))
			}
			tagIndexes[id] = idx
		}
		c.LocalContainerTagsIndex = idx
	}
	if r.agg.intraHost {
		if id, ok := containers.ContainerForEndpoint(r.key.remote); ok {
			c.Raddr.ContainerId = id
		}
	}
}

// encodeMessage frames cc as system-probe does: a V3 header for zstd-compressed protobuf
// (MessageEncodingZstd1xPB). The CNM pipeline drops MessageEncodingZstdPBxNoCgo messages after
// the intake accepts them. pkg/zstd writes a standard zstd frame with or without cgo.
func encodeMessage(cc *model.CollectorConnections) ([]byte, error) {
	raw, err := cc.Marshal()
	if err != nil {
		return nil, fmt.Errorf("cnm: marshal message: %w", err)
	}
	body, err := zstd.Compress(nil, raw)
	if err != nil {
		return nil, fmt.Errorf("cnm: compress message: %w", err)
	}
	// V3 header: version, encoding, type and subscription ID (one byte each), then org ID
	// (int32) and timestamp (int64), which the Agent leaves zero.
	b := make([]byte, 16, 16+len(body))
	b[0], b[1], b[2] = byte(model.MessageV3), byte(model.MessageEncodingZstd1xPB), byte(model.TypeCollectorConnections)
	return append(b, body...), nil
}
