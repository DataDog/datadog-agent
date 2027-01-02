// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

//go:build linux

package systemprobeimpl

import (
	"path/filepath"

	"github.com/DataDog/ebpf-manager/tracefs"

	flarebuilder "github.com/DataDog/datadog-agent/comp/core/flare/builder"
	log "github.com/DataDog/datadog-agent/comp/core/log/def"
)

// collectRuntimeSecurityKernelArtifacts gathers kernel and tracefs artifacts
// used by CWS (runtime-security) to diagnose eBPF probe attachment. Previously
// collected by the `security-agent flare` command.
func collectRuntimeSecurityKernelArtifacts(logger log.Component, fb flarebuilder.FlareBuilder) {
	if err := fb.CopyFileTo("/proc/kallsyms", "kallsyms"); err != nil {
		logger.Debugf("failed to add kallsyms to flare: %v", err)
	}
	if err := fb.CopyFileTo("/proc/1/mountinfo", "pid1_mountinfo"); err != nil {
		logger.Debugf("failed to add pid1_mountinfo to flare: %v", err)
	}

	traceFSPath, err := tracefs.Root()
	if err != nil {
		logger.Debugf("tracefs not available for flare collection: %v", err)
		return
	}
	for _, name := range []string{"kprobe_events", "available_events", "available_filter_functions"} {
		if err := fb.CopyFileTo(filepath.Join(traceFSPath, name), name); err != nil {
			logger.Debugf("failed to add %q to flare: %v", name, err)
		}
	}
}
