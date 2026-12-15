// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build !windows

package coat

import (
	"path/filepath"
	"runtime"

	"github.com/DataDog/datadog-agent/pkg/util/defaultpaths"
)

func agentInstallRoot() string {
	return defaultpaths.GetInstallPath()
}

func procmgrConfigPath(installRoot, configFile string) string {
	return filepath.Join(installRoot, processesDirRel, configFile)
}

// daemonLogLocation names where dd-procmgrd's own log can be read.
//
// On Linux the daemon writes to /var/log/datadog/dd-procmgr.log (unless disabled or moved) and
// stdout goes to the journal on systemd hosts along with supervised process output.
// On macOS launchd captures stdout and stderr to <install root>/logs/launchd_procmgr.log.
//
// The journal is named as a command to run rather than collected into the flare on purpose. The
// provider runs inside the core agent, which systemd starts as User=dd-agent, and packaging does
// not put that user in systemd-journal or adm. Collecting it here would usually yield an empty file
// or a permission error, which misleads a reader as surely as a path that does not exist.
func daemonLogLocation() string {
	if runtime.GOOS == "darwin" {
		return filepath.Join(agentInstallRoot(), "logs", "launchd_procmgr.log") + " (captured by launchd)"
	}
	const journal = "the journal, via: journalctl -u datadog-agent-procmgr (or -exp for the experiment unit)"
	if runtime.GOOS != "linux" {
		return journal
	}
	return "logs/dd-procmgr.log for the daemon's own log (in this flare when the Agent logs to its default directory, and absent when disable_file_logging is set or when DD_PM_LOG_FILE moves it), and, on systemd hosts, " + journal + " for the output of the supervised processes and any fallback output"
}

// installMarkerPaths returns paths to check for an installed payload on !windows.
func installMarkerPaths(installRoot string, service MigratableService) []string {
	out := make([]string, 0, len(service.InstallMarkerRels))
	for _, rel := range service.InstallMarkerRels {
		if rel == "" {
			continue
		}
		out = append(out, filepath.Join(installRoot, filepath.FromSlash(rel)))
	}
	return out
}
