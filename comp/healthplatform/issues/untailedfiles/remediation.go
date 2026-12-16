// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

package untailedfiles

import (
	"fmt"
	"strconv"

	"github.com/DataDog/agent-payload/v5/healthplatform"

	"github.com/DataDog/datadog-agent/comp/healthplatform/issues/internal/logsissue"
)

// What the issue tells a customer to do, kept apart from detection so a copy edit
// touches one file. Summary is plain text (not rendered as markdown).
const remediationSummary = "Let the Agent tail every file your log configurations match, by raising the open files limit or matching fewer files."

// overMatchFactor is how many times the limit a wildcard must match before the
// remediation stops suggesting a limit that covers every match. Past it the
// wildcard likely catches files nobody needs (rotated or archived logs), and
// each tailed file costs a file descriptor and a tailer, so narrowing comes first.
const overMatchFactor = 2

const (
	statusStep = "Run the Agent `status` command (`sudo datadog-agent status` on Linux). In the Logs Agent section, each wildcard source shows how many of its matching files are tailed, and a warning says the open files limit was reached. On Kubernetes, run it inside the Agent pod: `kubectl exec <agent-pod> -- agent status`."
	narrowStep = "Narrow wildcard `path` patterns to the files you need, or skip rotated and archived files with `exclude_paths` (for example `/var/log/app/*.gz`)."
	recentStep = "If the limit cannot go higher and you don't already use it, set `logs_config.file_wildcard_selection_mode` to `by_modification_time` so the most recently written files are tailed first."
	// The status lines named here come from the file provider
	// (pkg/logs/launchers/file/provider/file_provider.go).
	statusCheck = "Run the Agent `status` command again. In the Logs Agent section, confirm each wildcard source shows `N files tailed out of N files matching` with both numbers equal, and that the warning `The limit on the maximum number of files in use (N) has been reached` is gone."
	checkStep   = statusCheck + " This issue clears within an hour after the limit was last reached."
	// zeroCheckStep is checkStep for a limit of 0, which is never "reached".
	zeroCheckStep = statusCheck + " This issue clears within an hour after the Agent last found files it could not tail."
	fdLimit       = " On Linux and macOS, also keep the Agent process's file descriptor limit (`ulimit -n`, or `LimitNOFILE` for its service) above that value."
)

// remediation orders the steps cheapest to most invasive, per the component's
// remediation rules, with the real limit and file count filled in. When the
// configurations match far more files than the limit, narrowing them comes
// first and no figure to raise the limit to is given.
func remediation(limit, matched int64) *healthplatform.Remediation {
	if limit <= 0 {
		// Nothing is tailed: narrowing or reordering the matches cannot help.
		setTo := "the number of files you need to tail"
		if matched > 0 {
			setTo = "at least " + strconv.FormatInt(matched, 10)
		}
		return &healthplatform.Remediation{
			Summary: remediationSummary,
			Steps: logsissue.Steps(
				statusStep,
				fmt.Sprintf("Set `logs_config.open_files_limit` (DD_LOGS_CONFIG_OPEN_FILES_LIMIT) to %s, or remove it to use the default (500, or 200 on macOS)."+fdLimit, setTo),
				zeroCheckStep,
			),
		}
	}
	if matched > overMatchFactor*limit {
		return &healthplatform.Remediation{
			Summary: remediationSummary,
			Steps: logsissue.Steps(
				statusStep,
				narrowStep,
				fmt.Sprintf("If you still need more files tailed at once, raise `logs_config.open_files_limit` (DD_LOGS_CONFIG_OPEN_FILES_LIMIT) from %d to the number of files you need to tail."+fdLimit, limit),
				recentStep,
				checkStep,
			),
		}
	}
	raiseTo := "the number of files you need to tail"
	if matched > 0 {
		raiseTo = "at least " + strconv.FormatInt(matched, 10)
	}
	return &healthplatform.Remediation{
		Summary: remediationSummary,
		Steps: logsissue.Steps(
			statusStep,
			fmt.Sprintf("Raise `logs_config.open_files_limit` (DD_LOGS_CONFIG_OPEN_FILES_LIMIT) from %d to %s."+fdLimit, limit, raiseTo),
			narrowStep,
			recentStep,
			checkStep,
		),
	}
}
