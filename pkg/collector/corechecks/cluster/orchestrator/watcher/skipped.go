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
// again. It collects nothing.
type Skipped struct {
	target discovery.Target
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

// Target returns the skipped target.
func (s *Skipped) Target() discovery.Target { return s.target }

// Informer returns nil: the check waits only for the informers of the collectors that it starts.
func (s *Skipped) Informer() cache.SharedIndexInformer { return nil }

// Start does nothing.
func (s *Skipped) Start() {}

// Stop does nothing.
func (s *Skipped) Stop() {}

// Collect returns nothing.
func (s *Skipped) Collect() (Collection, error) { return Collection{}, nil }

// QueueDeletions does nothing.
func (s *Skipped) QueueDeletions(bool) {}

// TakeDeleted returns nothing: a skipped collector does not watch.
func (s *Skipped) TakeDeleted() []manifest.Object { return nil }
