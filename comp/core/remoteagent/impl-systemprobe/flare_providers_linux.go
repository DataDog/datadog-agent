// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux

package systemprobeimpl

import (
	"bufio"
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"

	flarebuilder "github.com/DataDog/datadog-agent/comp/core/flare/builder"
	flaretypes "github.com/DataDog/datadog-agent/comp/core/flare/types"
	sysprobeconfig "github.com/DataDog/datadog-agent/comp/core/sysprobeconfig/def"
	sysprobeclient "github.com/DataDog/datadog-agent/pkg/system-probe/api/client"
	sysconfigtypes "github.com/DataDog/datadog-agent/pkg/system-probe/config/types"
	"github.com/DataDog/datadog-agent/pkg/util/defaultpaths"
)

// datadogBinaries is the list of Datadog agent binary names used to filter
// system logs (e.g. SELinux audit entries) for diagnostics.
var datadogBinaries = []string{
	"datadog-agent",
	"system-probe",
	"sysprobe",
	"security-agent",
	"process-agent",
	"trace-agent",
}

// linuxSystemProbeFlareProviders returns the Linux-only system-probe flare
// providers.
func linuxSystemProbeFlareProviders(sysConfig sysprobeconfig.Component, socketPath string) []*flaretypes.FlareFiller {
	providers := []*flaretypes.FlareFiller{
		newHTTPFileFiller(socketPath, "conntrack_cached.log", sysprobeclient.ModuleURL(sysconfigtypes.NetworkTracerModule, "/debug/conntrack/cached")),
		newHTTPFileFiller(socketPath, "conntrack_host.log", sysprobeclient.ModuleURL(sysconfigtypes.NetworkTracerModule, "/debug/conntrack/host")),
		newHTTPFileFiller(socketPath, "ebpf_btf_loader.log", sysprobeclient.DebugURL("/ebpf_btf_loader_info")),
		newHTTPFileFiller(socketPath, "dmesg.log", sysprobeclient.DebugURL("/dmesg")),
		newHTTPFileFiller(socketPath, "selinux_sestatus.log", sysprobeclient.DebugURL("/selinux_sestatus")),
		newHTTPFileFiller(socketPath, "selinux_semodule_list.log", sysprobeclient.DebugURL("/selinux_semodule_list")),
		flaretypes.NewFiller(provideLinuxAuditLogs),
		flaretypes.NewFiller(func(_ context.Context, fb flarebuilder.FlareBuilder) error {
			// Copy the dynamic instrumentation tombstone file if it exists.
			// This file persists probe definitions across restarts and is
			// valuable for debugging even when system-probe is not running.
			tombstonePath := filepath.Join(defaultpaths.GetDefaultRunPath(), "system-probe", "dynamic-instrumentation", "debugger-probes-tombstone.json")
			_ = fb.CopyFileTo(tombstonePath, "dyninst_tombstone.json")
			return nil
		}),
		flaretypes.NewFiller(func(_ context.Context, fb flarebuilder.FlareBuilder) error {
			if bpfDir := sysConfig.GetString("system_probe_config.bpf_dir"); bpfDir != "" {
				fb.RegisterDirPerm(bpfDir)
			}
			fb.RegisterDirPerm(filepath.Dir(socketPath))
			return nil
		}),
	}

	if sysConfig.GetBool("discovery.enabled") {
		providers = append(providers,
			newHTTPFileFiller(socketPath, "discovery.log", sysprobeclient.ModuleURL(sysconfigtypes.DiscoveryModule, "/state")),
		)
	}

	return providers
}

// provideLinuxAuditLogs reads /var/log/audit/audit.log and returns lines
// mentioning Datadog agent binaries, useful for diagnosing SELinux AVC denials.
func provideLinuxAuditLogs(_ context.Context, fb flarebuilder.FlareBuilder) error {
	_ = fb.AddFileFromFunc("selinux_audit.log", getLinuxAuditLogs)
	return nil
}

func getLinuxAuditLogs() ([]byte, error) {
	const auditLogPath = "/var/log/audit/audit.log"

	f, err := os.Open(auditLogPath)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	var result bytes.Buffer
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := scanner.Text()
		for _, binary := range datadogBinaries {
			if strings.Contains(line, binary) {
				result.WriteString(line)
				result.WriteByte('\n')
				break
			}
		}
	}

	if err := scanner.Err(); err != nil {
		return result.Bytes(), err
	}
	return result.Bytes(), nil
}
