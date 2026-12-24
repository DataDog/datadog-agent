// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

package watcher

import (
	"time"

	"k8s.io/client-go/tools/cache"

	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/discovery"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/manifest"
)

// Skipped stands in for the collector of a target that the check could not start, with the reason, until it tries
// again or until the informer of the collector syncs. It collects nothing.
type Skipped struct {
	target discovery.Target
	// unsynced is the started collector whose informer did not sync in time, if any.
	unsynced Collector
	// Reason is why the check skips the target, and Since when it did.
	Reason error
	Since  time.Time
	// Quiet reports that the check status does not mention the target, because the user did not ask for it.
	Quiet bool
}

var _ Collector = (*Skipped)(nil)

// NewSkipped returns the stand-in of a skipped target.
func NewSkipped(target discovery.Target, reason error, since time.Time) *Skipped {
	return &Skipped{target: target, Reason: reason, Since: since}
}

// NewUnsynced returns the stand-in of a started collector whose informer did not sync in time. The informer keeps
// loading, and Synced returns the collector once it is done.
func NewUnsynced(c Collector, reason error, since time.Time) *Skipped {
	return &Skipped{target: c.Target(), unsynced: c, Reason: reason, Since: since}
}

// Synced returns the collector that the check can use instead of the stand-in, or nil while there is none.
func (s *Skipped) Synced() Collector {
	if s.unsynced == nil || !s.unsynced.Informer().HasSynced() {
		return nil
	}
	return s.unsynced
}

// Target returns the skipped target.
func (s *Skipped) Target() discovery.Target { return s.target }

// Informer returns nil: the check waits only for the informers of the collectors that it starts.
func (s *Skipped) Informer() cache.SharedIndexInformer { return nil }

// Start does nothing.
func (s *Skipped) Start() {}

// Stop stops the unsynced collector, if any.
func (s *Skipped) Stop() {
	if s.unsynced != nil {
		s.unsynced.Stop()
	}
}

// Collect returns nothing.
func (s *Skipped) Collect() (Collection, error) { return Collection{}, nil }

// TakeDeleted returns the objects deleted from the unsynced collector, if any.
func (s *Skipped) TakeDeleted() []manifest.Object {
	if s.unsynced == nil {
		return nil
	}
	return s.unsynced.TakeDeleted()
}

// QueueDeletions starts or stops queueing the deletions of the unsynced collector, if any.
func (s *Skipped) QueueDeletions(queue bool) {
	if s.unsynced != nil {
		s.unsynced.QueueDeletions(queue)
	}
}
