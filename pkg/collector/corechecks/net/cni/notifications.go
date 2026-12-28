// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build kubelet

package cni

import (
	"sync"

	"github.com/DataDog/datadog-agent/pkg/aggregator/sender"
	"github.com/DataDog/datadog-agent/pkg/util/cni/provider"
)

// Every drop notification of a CNI is counted per node, whatever is reported
// of it as a drop, so that the stream's coverage can be measured against the
// CNI's own count of drops. Only the providers whose CNI notifies its drops
// report them.

// notificationKey is what the drop notifications count is split by: the
// reason and direction a CNI's drop counter carries too.
type notificationKey struct {
	Direction  provider.Direction
	Reason     string
	ReasonTags string
}

// notificationTable counts the drop notifications of a CNI between flushes.
// Its keys are bounded by the drop reasons and directions, so it is not
// capped. It is written by the provider and drained by the flush loop.
type notificationTable struct {
	mu     sync.Mutex
	counts map[notificationKey]uint64
}

func newNotificationTable() *notificationTable {
	return &notificationTable{counts: make(map[notificationKey]uint64)}
}

// add counts a drop notification.
func (nt *notificationTable) add(n provider.DropNotification) {
	key := notificationKey{Direction: n.Direction, Reason: n.Reason, ReasonTags: joinTags(n.ReasonTags)}
	nt.mu.Lock()
	defer nt.mu.Unlock()
	nt.counts[key]++
}

// drain returns the drop notifications of every key since the last flush,
// and resets them.
func (nt *notificationTable) drain() map[notificationKey]uint64 {
	nt.mu.Lock()
	defer nt.mu.Unlock()
	out := nt.counts
	nt.counts = make(map[notificationKey]uint64)
	return out
}

// notificationTags returns the tags of a series of the drop notifications
// count, named as on the drops metric.
func notificationTags(cniTag string, key notificationKey) []string {
	out := []string{cniTag, "direction:" + string(key.Direction)}
	return append(out, reasonTags(key.Reason, key.ReasonTags)...)
}

// flushNotifications reports the drop notifications of a CNI since the last
// flush, on this node's host: the count is compared with the CNI's per node.
func (c *Check) flushNotifications(s sender.Sender, cni *cniState) {
	cniTag := cni.cniTag()
	for key, n := range cni.notifications.drain() {
		s.Count(metricDropNotifications, float64(n), c.hostname, notificationTags(cniTag, key))
	}
}
