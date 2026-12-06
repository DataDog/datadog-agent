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
// Like the Windows service, the Unix daemon appends its own log lines to dd-procmgr.log in the
// Agent's default log directory (/var/log/datadog on Linux, the install directory's logs on
// macOS). The flare's log directory sweep collects the directories the Agent logs to, so the file
// is in the flare only when the Agent logs to the default one: a custom log_file or
// DD_COMMON_ROOT leaves it out, which the note says rather than promise it. The file is also absent
// when disable_file_logging is set, and elsewhere when DD_PM_LOG_FILE moves it, which the note says
// too.
//
// The daemon's stdout is a different stream. The daemon still writes its lines there unless
// log_to_console is off, and always when the file could not be used. The output of the processes it
// supervises goes there too, because they inherit the daemon's stdio by default, and that output
// has not moved to the file. On a systemd host the unit sends stdout to the journal. On macOS the
// LaunchDaemon sends it to logs/launchd_procmgr.log, which the flare collects like the rest of the
// log directory.
//
// The journal is named as a command to run rather than collected into the flare on purpose. The
// provider runs inside the core agent, which systemd starts as User=dd-agent, and packaging does
// not put that user in systemd-journal or adm. Collecting it here would usually yield an empty file
// or a permission error, which misleads a reader as surely as a path that does not exist. There is
// no journal on macOS, so only the files are named there.
func daemonLogLocation() string {
	const file = "logs/dd-procmgr.log for the daemon's own log (in this flare when the Agent logs to its default directory, and absent when disable_file_logging is set or, elsewhere, when DD_PM_LOG_FILE moves it)"
	switch runtime.GOOS {
	case "linux":
		return file + ", and, on systemd hosts, the journal for the output of the supervised processes and any fallback output, via: journalctl -u datadog-agent-procmgr (or -exp for the experiment unit)"
	case "darwin":
		return file + ", and logs/launchd_procmgr.log for the output of the supervised processes and any fallback output"
	}
	return file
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
