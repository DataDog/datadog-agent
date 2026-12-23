// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

package util

import (
	"context"
	"math"
	"time"

	log "github.com/DataDog/datadog-agent/pkg/privateactionrunner/adapters/logging"
)

// BackoffRetry retries failures with capped exponential backoff and an additional
// cooldown after each cycle of failed attempts. It has no total attempt limit.
type BackoffRetry struct {
	name             string
	minBackoff       time.Duration
	maxBackoff       time.Duration
	cooldown         time.Duration
	attemptsPerCycle int32
}

func NewBackoffRetry(name string, minBackoff, maxBackoff, cooldown time.Duration, attemptsPerCycle int32) *BackoffRetry {
	return &BackoffRetry{
		name:             name,
		minBackoff:       minBackoff,
		maxBackoff:       maxBackoff,
		cooldown:         cooldown,
		attemptsPerCycle: attemptsPerCycle,
	}
}

// Do calls fn until it succeeds or ctx is canceled. Each call starts a new retry cycle.
func (r *BackoffRetry) Do(ctx context.Context, fn func() error) {
	var attempt int32 = 1

	for {
		select {
		case <-ctx.Done():
			return
		default:
		}

		if attempt > r.attemptsPerCycle {
			log.FromContext(ctx).Warnf("%s failed after %d attempts; waiting %v before retrying...", r.name, r.attemptsPerCycle, r.cooldown)
			sleepWithCtx(ctx, r.cooldown)
			attempt = 1
			continue
		}

		err := fn()
		if err != nil {
			backoff := min(time.Duration(float64(r.minBackoff)*math.Pow(2, float64(attempt-1))), r.maxBackoff)

			sleepWithCtx(ctx, backoff)
			attempt++
			continue
		}
		break
	}
}

func sleepWithCtx(ctx context.Context, duration time.Duration) {
	t := time.NewTimer(duration)
	select {
	case <-ctx.Done():
		t.Stop()
	case <-t.C:
	}
}
