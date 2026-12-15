// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package workerclient runs the e2ectl-worker binary (the Pulumi executor)
// for cloud provisioning. The core CLI stays Pulumi-free: every Pulumi import
// lives in the worker, and this package is the only bridge — a versioned job
// JSON in, streamed logs out.
package workerclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/DataDog/datadog-agent/test/e2e-framework/cmd/internal/envconfig/fixtures"
)

// ProtocolVersion guards the typed-config handoff: an old executor may
// otherwise ignore new fields and provision with different defaults.
const ProtocolVersion = 1

// Base IDs — the one shared place where the two binaries agree.
const (
	BaseEC2Host = "ec2-host"
)

// Actions.
const (
	ActionProvision = "provision"
	ActionDestroy   = "destroy"
)

// Job is the versioned JSON contract with the Pulumi executor. New scenarios
// register a base and a params schema on the worker side, not new fields on
// this envelope.
type Job struct {
	ProtocolVersion int              `json:"protocol_version"`
	Action          string           `json:"action"`
	Base            string           `json:"base"`
	// Fixtures carries the shared fixture switches resolved by the core.
	Fixtures *fixtures.Config `json:"fixtures"`
	// Params is the normalized driver-owned YAML section with defaults
	// already materialized, strict-decoded again by the worker against the
	// same schema.
	Params string `json:"params,omitempty"`
	// StackName is the Pulumi stack for this environment: executor-wide
	// bookkeeping, computed deterministically by the driver.
	StackName string `json:"stack_name,omitempty"`
	// EnvDir is the envstore entry directory (snapshot + outputs live there).
	EnvDir string `json:"env_dir"`
}

// Run writes the job to dir and executes the worker with it. The worker's
// stdout/stderr stream through.
func Run(dir string, job Job) error {
	if job.ProtocolVersion != ProtocolVersion || job.Fixtures == nil {
		return fmt.Errorf("invalid executor job: protocol version %d and explicit fixture settings are required", ProtocolVersion)
	}
	worker, err := binaryPath()
	if err != nil {
		return err
	}
	// Negotiate the protocol before starting any infrastructure operation.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	version, err := exec.CommandContext(ctx, worker, "--protocol-version").Output()
	if err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			return fmt.Errorf("executor %s did not answer --protocol-version within 10s", worker)
		}
		if execErr := (&exec.ExitError{}); errors.As(err, &execErr) {
			return fmt.Errorf("executor %s failed to report its protocol version (exit status %d)", worker, execErr.ExitCode())
		}
		return fmt.Errorf("running executor %s (is it executable, and built for this platform?)", worker)
	}
	if strings.TrimSpace(string(version)) != strconv.Itoa(ProtocolVersion) {
		return fmt.Errorf("executor %s reports protocol %s, expected %d; rebuild both e2ectl and e2ectl-worker from the same checkout", worker, strings.TrimSpace(string(version)), ProtocolVersion)
	}
	jobPath := filepath.Join(dir, "job.json")
	data, err := json.MarshalIndent(job, "", "  ")
	if err != nil {
		return err
	}
	// The job may contain explicit runtime settings. Replace even an older
	// permissive job file with a new private file.
	f, err := os.CreateTemp(dir, ".job-*.json")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(f.Name(), jobPath); err != nil {
		return err
	}

	cmd := exec.Command(worker, jobPath)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("e2ectl-worker %s %s: %w", job.Action, job.Base, err)
	}
	return nil
}

// binaryPath locates the e2ectl-worker binary: next to the running binary, or
// from $E2ECTL_WORKER.
func binaryPath() (string, error) {
	if p := os.Getenv("E2ECTL_WORKER"); p != "" {
		return p, nil
	}
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	dir := filepath.Dir(exe)
	candidate := filepath.Join(dir, "e2ectl-worker"+ext())
	if _, err := os.Stat(candidate); err == nil {
		return candidate, nil
	}
	return "", fmt.Errorf("e2ectl-worker binary not found next to %s (set $E2ECTL_WORKER or build both binaries)", exe)
}

func ext() string {
	if runtime.GOOS == "windows" {
		return ".exe"
	}
	return ""
}
