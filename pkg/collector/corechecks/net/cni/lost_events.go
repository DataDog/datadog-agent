// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build kubelet

package cni

import (
	"sync"

	"github.com/DataDog/datadog-agent/pkg/aggregator/sender"
)

// lostEventTable counts the events a CNI lost between flushes, per source.
// Only the providers whose CNI reports its losses report them. It is written
// by the provider and drained by the flush loop.
type lostEventTable struct {
	mu     sync.Mutex
	counts map[string]uint64
}

func newLostEventTable() *lostEventTable {
	return &lostEventTable{counts: make(map[string]uint64)}
}

// add counts lost events of a source.
func (lt *lostEventTable) add(source string, count uint64) {
	lt.mu.Lock()
	defer lt.mu.Unlock()
	lt.counts[source] += count
}

// drain returns the events lost per source since the last flush, and resets
// them.
func (lt *lostEventTable) drain() map[string]uint64 {
	lt.mu.Lock()
	defer lt.mu.Unlock()
	out := lt.counts
	lt.counts = make(map[string]uint64)
	return out
}

// flushLostEvents reports the events a CNI lost since the last flush, per
// source, on this node's host: loss happens per node.
func (c *Check) flushLostEvents(s sender.Sender, cni *cniState) {
	cniTag := cni.cniTag()
	for source, n := range cni.lost.drain() {
		s.Count(metricLostEvents, float64(n), c.hostname, []string{cniTag, "lost_event_source:" + source})
	}
}
