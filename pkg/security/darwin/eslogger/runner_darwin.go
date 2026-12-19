// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package eslogger

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// Path is the system eslogger binary. It ships pre-entitled for Endpoint
// Security, which is what lets a proof of concept run without an Apple
// entitlement of our own.
const Path = "/usr/bin/eslogger"

// Runner spawns eslogger and exposes its stdout.
type Runner struct {
	events []string
	cmd    *exec.Cmd
	stderr stderrBuffer
}

// NewRunner returns a Runner subscribing to the given ES event names.
func NewRunner(events []string) *Runner {
	return &Runner{events: events}
}

// Start launches eslogger and returns its stdout.
//
// Two preconditions are easy to get wrong and fail in confusingly different
// ways. The process must run as root, which fails loudly with
// ES_NEW_CLIENT_RESULT_ERR_NOT_PRIVILEGED. The calling context must also hold
// Full Disk Access, which fails with
// ES_NEW_CLIENT_RESULT_ERR_NOT_PERMITTED — or, worse, presents as eslogger
// starting normally and emitting nothing at all. Stderr is therefore captured
// and surfaced by Stderr() rather than discarded.
func (r *Runner) Start(ctx context.Context) (io.ReadCloser, error) {
	if len(r.events) == 0 {
		return nil, errors.New("no events requested")
	}

	return r.start(exec.CommandContext(ctx, Path, r.events...))
}

func (r *Runner) start(cmd *exec.Cmd) (io.ReadCloser, error) {
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("stdout pipe: %w", err)
	}

	// A writer lets Cmd.Wait drain stderr before returning. With StderrPipe,
	// Wait can close the pipe before a separate reader sees the final error.
	cmd.Stderr = &r.stderr
	cmd.WaitDelay = 2 * time.Second
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start %s: %w", cmd.Path, err)
	}
	r.cmd = cmd
	return stdout, nil
}

type stderrBuffer struct {
	mu     sync.Mutex
	buffer bytes.Buffer
}

func (b *stderrBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buffer.Write(p)
}

// Stderr returns whatever eslogger wrote to stderr so far.
func (r *Runner) Stderr() []string {
	r.stderr.mu.Lock()
	raw := r.stderr.buffer.String()
	r.stderr.mu.Unlock()

	var lines []string
	for line := range strings.Lines(raw) {
		if line = strings.TrimSpace(line); line != "" {
			lines = append(lines, line)
		}
	}
	return lines
}

// Wait waits for eslogger to exit.
func (r *Runner) Wait() error {
	if r.cmd == nil {
		return nil
	}
	return r.cmd.Wait()
}
