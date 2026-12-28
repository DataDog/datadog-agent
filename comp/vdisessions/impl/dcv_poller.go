// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package vdisessionsimpl

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"golang.org/x/time/rate"

	"github.com/DataDog/datadog-agent/pkg/vdi/lifecycleevents"
	"github.com/DataDog/datadog-agent/pkg/vdi/workspaces"
)

const dcvPollInterval = 10 * time.Second

func pollDCV(ctx context.Context, mu *sync.Mutex, tracker *workspaces.Tracker, src workspaces.DCVLog, enqueue func(lifecycleevents.Event) error, save func() error, warn func(string)) {
	newLimiter := func() *rate.Limiter { return rate.NewLimiter(rate.Every(time.Minute), 1) }
	unavailableWarnings, readWarnings, responseWarnings := newLimiter(), newLimiter(), newLimiter()
	formatWarnings, rotationWarnings := newLimiter(), newLimiter()
	dropWarnings, evictionWarnings, checkpointWarnings := newLimiter(), newLimiter(), newLimiter()
	var skipped, dropped, evicted int
	var build string
	ticker := time.NewTicker(dcvPollInterval)
	defer ticker.Stop()
	for ctx.Err() == nil {
		mu.Lock()
		poll, err := tracker.PollDCV(src, enqueue)
		saveErr := save()
		mu.Unlock()
		if ctx.Err() != nil {
			return
		}
		switch {
		case errors.Is(err, workspaces.ErrDCVUnavailable):
			if unavailableWarnings.Allow() {
				warn("WorkSpaces lifecycle events: could not reach the system-probe DCV reader; system-probe may still be starting or the vdi_sessions module is off")
			}
		case errors.Is(err, workspaces.ErrDCVResponse):
			if responseWarnings.Allow() {
				warn("WorkSpaces lifecycle events: system-probe returned an invalid DCV read response")
			}
		case err != nil:
			if readWarnings.Allow() {
				warn("WorkSpaces lifecycle events: system-probe could not read DCV server.log")
			}
		}
		skipped += poll.Skipped
		if poll.Build != "" {
			build = poll.Build
		}
		if skipped > 0 && formatWarnings.Allow() {
			if build == "" {
				build = "unknown"
			}
			warn(fmt.Sprintf("WorkSpaces lifecycle events: skipped %d DCV server.log lines with an unsupported format (DCV build %s)", skipped, build))
			skipped, build = 0, ""
		}
		if poll.Rotated && rotationWarnings.Allow() {
			warn("WorkSpaces lifecycle events: DCV server.log was rotated or truncated; records written before the switch may be missing")
		}
		dropped += poll.Dropped
		if dropped > 0 && dropWarnings.Allow() {
			warn(fmt.Sprintf("WorkSpaces lifecycle events: could not enqueue %d DCV connection events; events dropped", dropped))
			dropped = 0
		}
		evicted += poll.Evicted
		if evicted > 0 && evictionWarnings.Allow() {
			warn(fmt.Sprintf("WorkSpaces lifecycle events: dropped tracking for %d open DCV connections; more than 64 are open", evicted))
			evicted = 0
		}
		if saveErr != nil && checkpointWarnings.Allow() {
			warn("WorkSpaces lifecycle events: could not save DCV checkpoint")
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
