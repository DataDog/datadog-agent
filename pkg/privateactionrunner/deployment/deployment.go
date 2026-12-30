// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

// Package deployment resolves the effective PAR deployment mode.
package deployment

import (
	"errors"
	"os"
	"runtime"
	"strings"

	configenv "github.com/DataDog/datadog-agent/pkg/config/env"
	"github.com/DataDog/datadog-agent/pkg/config/model"
	configutils "github.com/DataDog/datadog-agent/pkg/config/utils"
	"github.com/DataDog/datadog-agent/pkg/fips"
	par "github.com/DataDog/datadog-agent/pkg/privateactionrunner"
)

// Mode identifies the selected PAR deployment architecture.
type Mode string

const (
	// Monolithic runs PAR in the Go process, including unsupported split configurations.
	Monolithic Mode = "monolithic"
	// Split runs the Rust control plane with an on-demand Go executor.
	Split Mode = "split"
)

// Requested reports whether split deployment was explicitly selected.
func Requested(cfg model.Reader) bool {
	return requested(cfg.GetBool(par.SplitEnabled), configenv.IsContainerized(), os.Getenv("DD_PRIVATE_ACTION_RUNNER_SPLIT_ENABLED"))
}

func requested(configEnabled, containerized bool, envValue string) bool {
	if containerized {
		return envValue == "true"
	}
	return configEnabled
}

// ErrFIPSProxyUnsupported is returned when the legacy FIPS proxy (fips.enabled) is configured.
var ErrFIPSProxyUnsupported = errors.New("private action runner does not support the FIPS proxy (fips.enabled); use the FIPS Agent instead")

// ErrFIPSUnsupported is returned when PAR is started on a FIPS Agent.
var ErrFIPSUnsupported = errors.New("private action runner is not yet supported on FIPS Agents")

// ErrGovRequiresFIPS is returned when PAR targets a Datadog Government site from an Agent that is not a FIPS Agent.
var ErrGovRequiresFIPS = errors.New("private action runner on Datadog Government sites requires the FIPS Agent")

// ErrRemoteConfigDisabled is returned when Remote Configuration is disabled:
// PAR receives its task verification keys through it, so it could never run a task.
var ErrRemoteConfigDisabled = errors.New("private action runner requires Remote Configuration; set remote_configuration.enabled: true")

// IsUnsupportedEnvironment reports whether err means PAR must not run in this environment.
func IsUnsupportedEnvironment(err error) bool {
	return errors.Is(err, ErrFIPSProxyUnsupported) || errors.Is(err, ErrFIPSUnsupported) ||
		errors.Is(err, ErrGovRequiresFIPS) || errors.Is(err, ErrRemoteConfigDisabled)
}

// EnsureSupported returns an error matched by IsUnsupportedEnvironment when PAR must not run in this environment.
func EnsureSupported(cfg model.Reader) error {
	fipsAgent, err := isFIPSAgent(fips.BuiltForFIPS, fips.Enabled)
	if err != nil {
		return err
	}
	return ensureSupported(cfg, fipsAgent)
}

// isFIPSAgent reports whether the Agent is a FIPS build or runs in FIPS mode.
func isFIPSAgent(builtForFIPS func() bool, fipsEnabled func() (bool, error)) (bool, error) {
	if builtForFIPS() {
		return true, nil
	}
	return fipsEnabled()
}

func ensureSupported(cfg model.Reader, fipsAgent bool) error {
	if cfg.GetBool("fips.enabled") {
		return ErrFIPSProxyUnsupported
	}
	// Removed once FIPS Agent support is complete (ACTP-815).
	if fipsAgent {
		return ErrFIPSUnsupported
	}
	if targetsGov(cfg) && !fipsAgent {
		return ErrGovRequiresFIPS
	}
	// Fail before enrollment instead of enrolling a runner that waits forever for its keys.
	if !configutils.IsRemoteConfigEnabled(cfg) {
		return ErrRemoteConfigDisabled
	}
	return nil
}

const govDomain = "ddog-gov.com"

// targetsGov reports whether PAR targets a Datadog Government site via Agent or PAR site/URL settings.
func targetsGov(cfg model.Reader) bool {
	for _, value := range []string{par.AgentSite(cfg), par.Site(cfg), cfg.GetString("dd_url"), cfg.GetString(par.RunnerURL)} {
		if strings.Contains(strings.ToLower(value), govDomain) {
			return true
		}
	}
	return false
}

// Resolve applies the same deployment policy to monolithic startup and the core startup gate.
// Callers must not start either architecture when resolution fails.
func Resolve(cfg model.Reader) (Mode, error) {
	fipsAgent, err := isFIPSAgent(fips.BuiltForFIPS, fips.Enabled)
	if err != nil {
		return Monolithic, err
	}
	return resolve(cfg, runtime.GOOS, configenv.IsContainerized(), os.Getenv("DD_PRIVATE_ACTION_RUNNER_SPLIT_ENABLED"), fipsAgent)
}

func resolve(cfg model.Reader, goos string, containerized bool, envValue string, fipsAgent bool) (Mode, error) {
	if err := ensureSupported(cfg, fipsAgent); err != nil {
		return Monolithic, err
	}
	if !requested(cfg.GetBool(par.SplitEnabled), containerized, envValue) || !splitSupported(cfg, goos, containerized, fipsAgent) {
		return Monolithic, nil
	}
	return Split, nil
}

// splitSupported reports whether this platform can run split mode. FIPS Agents do not ship par-control.
func splitSupported(cfg model.Reader, goos string, containerized, fipsAgent bool) bool {
	if fipsAgent {
		return false
	}
	return goos == "linux" || (goos == "windows" && !containerized && cfg.GetBool("process_manager.enabled"))
}
