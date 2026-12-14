// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package checks

import (
	"time"

	model "github.com/DataDog/agent-payload/v5/process"

	"github.com/DataDog/datadog-agent/pkg/util/log"
)

const (
	CacheValidityNoRT = 2 * time.Second
	CacheValidityRT   = 500 * time.Millisecond
)

func ConvertAndChunkContainers(containers []*model.Container, chunks int) [][]*model.ContainerStat {
	// Callers should already ensure this, but check just in case
	if chunks == 0 {
		log.Tracef("No chunks requested, returning nil slice")
		return nil
	}
	perChunk := (len(containers) / chunks) + 1
	chunked := make([][]*model.ContainerStat, chunks)
	chunk := make([]*model.ContainerStat, 0, perChunk)
	chunkIdx := 0

	for _, ctr := range containers {
		chunk = append(chunk, convertToContainerStat(ctr))
		if len(chunk) == perChunk {
			chunked[chunkIdx] = chunk
			chunkIdx++
			chunk = make([]*model.ContainerStat, 0, perChunk)
		}
	}
	if len(chunk) > 0 {
		chunked[chunkIdx] = chunk
	}
	return chunked
}

func convertToContainerStat(container *model.Container) *model.ContainerStat {
	return &model.ContainerStat{
		Id:           container.Id,
		UserPct:      container.UserPct,
		SystemPct:    container.SystemPct,
		TotalPct:     container.TotalPct,
		CpuUsageNs:   container.CpuUsageNs,
		CpuLimit:     container.CpuLimit,
		CpuRequest:   container.CpuRequest,
		MemUsage:     container.MemUsage,
		MemRss:       container.MemRss,
		MemCache:     container.MemCache,
		MemLimit:     container.MemoryLimit,
		MemAccounted: container.MemAccounted,
		Rbps:         container.Rbps,
		Wbps:         container.Wbps,
		NetRcvdPs:    container.NetRcvdPs,
		NetSentPs:    container.NetSentPs,
		NetRcvdBps:   container.NetRcvdBps,
		NetSentBps:   container.NetSentBps,
		State:        container.State,
		Health:       container.Health,
		Started:      container.Started,
		ThreadCount:  container.ThreadCount,
		ThreadLimit:  container.ThreadLimit,
	}
}
