// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

package flare

import (
	"bufio"
	"bytes"
	"os"
	"path/filepath"
	"strings"

	flaretypes "github.com/DataDog/datadog-agent/comp/core/flare/types"
	"github.com/DataDog/datadog-agent/pkg/config/model"
	"github.com/DataDog/datadog-agent/pkg/flare/priviledged"
	sysprobeclient "github.com/DataDog/datadog-agent/pkg/system-probe/api/client"
	sysconfigtypes "github.com/DataDog/datadog-agent/pkg/system-probe/config/types"
	"github.com/DataDog/datadog-agent/pkg/util/defaultpaths"
)

// DatadogBinaries is the list of Datadog agent binary names used to filter
// system logs (e.g. SELinux audit entries) for diagnostics.
var DatadogBinaries = []string{
	"datadog-agent",
	"system-probe",
	"sysprobe",
	"security-agent",
	"process-agent",
	"trace-agent",
}

func addSystemProbePlatformSpecificEntries(syscfg model.Reader, fb flaretypes.FlareBuilder) {
	systemProbeConfigBPFDir := syscfg.GetString("system_probe_config.bpf_dir")
	if systemProbeConfigBPFDir != "" {
		fb.RegisterDirPerm(systemProbeConfigBPFDir)
	}

	sysprobeSocketLocation := priviledged.GetSystemProbeSocketPath(syscfg)
	if sysprobeSocketLocation != "" {
		fb.RegisterDirPerm(filepath.Dir(sysprobeSocketLocation))
	}

	_ = fb.AddFileFromFunc(filepath.Join("system-probe", "selinux_audit.log"), getLinuxAuditLogs)

	if syscfg.GetBool("system_probe_config.enabled") {
		_ = fb.AddFileFromFunc(filepath.Join("system-probe", "conntrack_cached.log"), func() ([]byte, error) { return getSystemProbeConntrackCached(syscfg) })
		_ = fb.AddFileFromFunc(filepath.Join("system-probe", "conntrack_host.log"), func() ([]byte, error) { return getSystemProbeConntrackHost(syscfg) })
		_ = fb.AddFileFromFunc(filepath.Join("system-probe", "ebpf_btf_loader.log"), func() ([]byte, error) { return getSystemProbeBTFLoaderInfo(syscfg) })
		_ = fb.AddFileFromFunc(filepath.Join("system-probe", "dmesg.log"), func() ([]byte, error) { return priviledged.GetLinuxDmesg(syscfg) })
		_ = fb.AddFileFromFunc(filepath.Join("system-probe", "selinux_sestatus.log"), func() ([]byte, error) { return getSystemProbeSelinuxSestatus(syscfg) })
		_ = fb.AddFileFromFunc(filepath.Join("system-probe", "selinux_semodule_list.log"), func() ([]byte, error) { return getSystemProbeSelinuxSemoduleList(syscfg) })

		if syscfg.GetBool("discovery.enabled") {
			_ = fb.AddFileFromFunc(filepath.Join("system-probe", "discovery.log"), func() ([]byte, error) { return getSystemProbeDiscoveryState(syscfg) })
		}

		// Copy the dynamic instrumentation tombstone file if it exists.
		// This file persists probe definitions across restarts and is
		// valuable for debugging even when system-probe is not running.
		dyninstTombstonePath := filepath.Join(defaultpaths.GetDefaultRunPath(), "system-probe", "dynamic-instrumentation", "debugger-probes-tombstone.json")
		fb.CopyFileTo(dyninstTombstonePath, filepath.Join("system-probe", "dyninst_tombstone.json")) //nolint:errcheck
	}
}

func getSystemProbeConntrackCached(syscfg model.Reader) ([]byte, error) {
	sysProbeClient := sysprobeclient.Get(priviledged.GetSystemProbeSocketPath(syscfg))
	url := sysprobeclient.ModuleURL(sysconfigtypes.NetworkTracerModule, "/debug/conntrack/cached")
	return priviledged.GetHTTPData(sysProbeClient, url)
}

func getSystemProbeConntrackHost(syscfg model.Reader) ([]byte, error) {
	sysProbeClient := sysprobeclient.Get(priviledged.GetSystemProbeSocketPath(syscfg))
	url := sysprobeclient.ModuleURL(sysconfigtypes.NetworkTracerModule, "/debug/conntrack/host")
	return priviledged.GetHTTPData(sysProbeClient, url)
}

func getSystemProbeBTFLoaderInfo(syscfg model.Reader) ([]byte, error) {
	sysProbeClient := sysprobeclient.Get(priviledged.GetSystemProbeSocketPath(syscfg))
	url := sysprobeclient.DebugURL("/ebpf_btf_loader_info")
	return priviledged.GetHTTPData(sysProbeClient, url)
}

func getSystemProbeSelinuxSestatus(syscfg model.Reader) ([]byte, error) {
	sysProbeClient := sysprobeclient.Get(priviledged.GetSystemProbeSocketPath(syscfg))
	url := sysprobeclient.DebugURL("/selinux_sestatus")
	return priviledged.GetHTTPData(sysProbeClient, url)
}

func getSystemProbeSelinuxSemoduleList(syscfg model.Reader) ([]byte, error) {
	sysProbeClient := sysprobeclient.Get(priviledged.GetSystemProbeSocketPath(syscfg))
	url := sysprobeclient.DebugURL("/selinux_semodule_list")
	return priviledged.GetHTTPData(sysProbeClient, url)
}

func getSystemProbeDiscoveryState(syscfg model.Reader) ([]byte, error) {
	sysProbeClient := sysprobeclient.Get(priviledged.GetSystemProbeSocketPath(syscfg))
	url := sysprobeclient.ModuleURL(sysconfigtypes.DiscoveryModule, "/state")
	return priviledged.GetHTTPData(sysProbeClient, url)
}

// getLinuxAuditLogs reads /var/log/audit/audit.log and returns lines mentioning
// Datadog agent binaries. This is useful for diagnosing SELinux AVC denials.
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
		for _, binary := range DatadogBinaries {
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
