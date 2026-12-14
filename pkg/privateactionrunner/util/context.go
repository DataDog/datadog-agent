// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package util

import (
	"context"
	"errors"
	"fmt"
	"time"

	log "github.com/DataDog/datadog-agent/pkg/privateactionrunner/adapters/logging"
)

// CreateTimeoutContext applies a positive timeout to ctx.
// Otherwise, it returns the original context with a no-op cancel function.
func CreateTimeoutContext(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	if timeout > 0 {
		return context.WithTimeout(ctx, timeout)
	}
	return ctx, func() {}
}

// HandleTimeoutError checks if an error occurred due to context deadline exceeded,
// logs a warning if so, and returns whether a timeout occurred along with a formatted error message.
// The timeout is the selected execution budget, which may be shorter than the global ceiling.
func HandleTimeoutError(ctx context.Context, err error, timeout time.Duration, logger log.Logger) (bool, error) {
	if timeout > 0 && err != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		logger.Warn("task execution timed out",
			log.Int32("timeout_seconds", int32(timeout/time.Second)))
		return true, fmt.Errorf("task execution exceeded timeout of %d seconds", int64(timeout/time.Second))
	}
	return false, nil
}
