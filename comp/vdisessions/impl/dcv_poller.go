// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package vdisessionsimpl

import (
	"context"
	"sync"
	"time"

	"golang.org/x/time/rate"

	"github.com/DataDog/datadog-agent/pkg/vdi/lifecycleevents"
	"github.com/DataDog/datadog-agent/pkg/vdi/workspaces"
)

const dcvPollInterval = 10 * time.Second

func pollDCV(ctx context.Context, mu *sync.Mutex, tracker *workspaces.Tracker, src workspaces.DCVLog, enqueue func(lifecycleevents.Event) error, save func() error, warn func(string)) {
	readWarnings := rate.NewLimiter(rate.Every(time.Minute), 1)
	gapWarnings := rate.NewLimiter(rate.Every(time.Minute), 1)
	dropWarnings := rate.NewLimiter(rate.Every(time.Minute), 1)
	checkpointWarnings := rate.NewLimiter(rate.Every(time.Minute), 1)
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
		if err != nil && readWarnings.Allow() {
			warn("WorkSpaces lifecycle events: could not read DCV records")
		}
		if poll.Gap && gapWarnings.Allow() {
			warn("WorkSpaces lifecycle events: DCV log coverage is partial")
		}
		if poll.Dropped > 0 && dropWarnings.Allow() {
			warn("WorkSpaces lifecycle events: could not enqueue DCV connection events; events dropped")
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
