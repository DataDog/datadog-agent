// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package checks

import (
	"os/user"
	"strconv"

	model "github.com/DataDog/agent-payload/v5/process"

	pkgconfigmodel "github.com/DataDog/datadog-agent/pkg/config/model"
	"github.com/DataDog/datadog-agent/pkg/process/procutil"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

const (
	configCustomSensitiveWords = "process_config.custom_sensitive_words"
	configScrubArgs            = "process_config.scrub_args"
	configStripProcArgs        = "process_config.strip_proc_arguments"
)

// InitScrubber configures the scrubber
func InitScrubber(config pkgconfigmodel.Reader, scrubber *procutil.DataScrubber) {
	// Enable/Disable the DataScrubber to obfuscate process args
	scrubber.Enabled = config.GetBool(configScrubArgs)

	if scrubber.Enabled { // Scrubber is enabled by default when it's created
		log.Debug("Starting process collection with Scrubber enabled")
	}

	// A custom word list to enhance the default one used by the DataScrubber
	if words := config.GetStringSlice(configCustomSensitiveWords); len(words) > 0 {
		scrubber.AddCustomSensitiveWords(words)
		log.Debug("Adding custom sensitives words to Scrubber:", words)
	}

	// Strips all process arguments
	if config.GetBool(configStripProcArgs) {
		log.Debug("Strip all process arguments enabled")
		scrubber.StripAllArguments = true
	}
}

// FormatCommand returns a Command model
func FormatCommand(fp *procutil.Process) *model.Command {
	return &model.Command{
		Args:   fp.Cmdline,
		Cwd:    fp.Cwd,
		Root:   "",    // TODO
		OnDisk: false, // TODO
		Ppid:   fp.Ppid,
		Exe:    fp.Exe,
		Comm:   fp.Comm,
	}
}

// FormatUser returns a ProcessUser model
func FormatUser(fp *procutil.Process, uidProbe *LookupIDProbe) *model.ProcessUser {
	var username string
	var uid, gid int32
	if len(fp.Uids) > 0 {
		var (
			u   *user.User
			err error
		)
		uidString := strconv.Itoa(int(fp.Uids[0]))
		if uidProbe == nil {
			// If the probe is nil, skip it and call user.LookupId directly.
			u, err = user.LookupId(uidString)
		} else {
			u, err = uidProbe.LookupID(uidString)
		}
		if err == nil {
			username = u.Username
		}
		uid = fp.Uids[0]
	}
	if len(fp.Gids) > 0 {
		gid = fp.Gids[0]
	}

	return &model.ProcessUser{
		Name: username,
		Uid:  uid,
		Gid:  gid,
	}
}
