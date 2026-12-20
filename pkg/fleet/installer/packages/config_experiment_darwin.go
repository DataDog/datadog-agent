// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build darwin

package packages

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/DataDog/datadog-agent/pkg/fleet/installer/packages/experiment"
	"github.com/DataDog/datadog-agent/pkg/fleet/installer/packages/launchd"
	"github.com/DataDog/datadog-agent/pkg/fleet/installer/paths"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

// configExperimentDeadlinePath is where the experiment's deadline is persisted. A package-level
// var, not a constant, so tests can point it at a temporary file instead of the real, root-owned
// directory — the same indirection launchdJobDir uses for job definitions.
//
// The unit supervisor and the experiment hooks act on this file, so it lives in a directory only
// root may write to (paths.ConfigExperimentStatePath), never in the Agent's run directory.
var configExperimentDeadlinePath = filepath.Join(paths.ConfigExperimentStatePath, "experiment-deadline")

// configExperimentStateOwner is the uid the deadline file and its directory must belong to before
// they are trusted: root. A package-level var so unprivileged tests can use their own uid.
var configExperimentStateOwner = 0

// launchdUnits adapts a launchd job set to unitSet.
type launchdUnits struct{ launchd.JobSet }

func (u launchdUnits) Labels() []string { return u.JobSet.Labels }

func (u launchdUnits) Write(variant experiment.Variant) error {
	return u.JobSet.Write(launchdVariant(variant))
}

func (u launchdUnits) Remove(variant experiment.Variant) error {
	return u.JobSet.Remove(launchdVariant(variant))
}

func (u launchdUnits) Start(ctx context.Context, variant experiment.Variant) error {
	return u.JobSet.Start(ctx, launchdVariant(variant))
}

func (u launchdUnits) Stop(ctx context.Context, variant experiment.Variant) error {
	return u.JobSet.Stop(ctx, launchdVariant(variant))
}

func (u launchdUnits) Swap(ctx context.Context, label string, from, to experiment.Variant) error {
	return u.JobSet.Swap(ctx, label, launchdVariant(from), launchdVariant(to))
}

func (u launchdUnits) Loaded(ctx context.Context, label string, variant experiment.Variant) (bool, error) {
	return u.JobSet.Client.Loaded(ctx, label+string(launchdVariant(variant)))
}

// experimentDeadline is the configuration experiment's deadline file.
func experimentDeadline() experiment.Deadline {
	return experiment.Deadline{Path: configExperimentDeadlinePath, OwnerUID: configExperimentStateOwner}
}

// secureExperimentConfig gives the experiment configuration the ownership, modes and access control
// entries the .dmg set-up gives the stable one (secureConfig). The installer's copy of the stable
// tree (cp -a) does not carry inherited access control entries, the only access the Agent's
// account has to a root-owned file added after the .dmg set-up, and Fleet operations write files
// with the Linux modes. The copy has been checked for hard links when it was made
// (config.Directories.WriteExperiment), so secureConfig hands the Agent only what the stable tree
// already holds. A var so tests can replace it.
var secureExperimentConfig = func(ctx context.Context) error {
	dir := configExperimentDirs.ExperimentPath
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("no configuration experiment is deployed at %s", dir)
	}
	return secureConfig(ctx, dir)
}

// ensureProcmgr makes sure the process manager is running on its stable job once an experiment
// ends, loading it if anything left it unloaded, and restarting it when restart is set so it picks
// up a promoted configuration.
//
// A configuration experiment never swaps the process manager (see procmgrJob), so nothing in the
// experiment should have stopped it. This is the backstop that keeps it from staying stopped if
// something did. Failures are logged rather than returned: the process manager is not part of the
// experiment, and failing a stop or a promote over it would misreport the experiment's outcome.
func ensureProcmgr(ctx context.Context, restart bool) {
	ctx = context.WithoutCancel(ctx)
	client := launchdClient()
	loaded, err := client.Loaded(ctx, procmgrJob)
	if err != nil {
		log.Warnf("could not tell whether %s is loaded: %v", procmgrJob, err)
		return
	}
	if !loaded {
		log.Warnf("%s is not loaded after the configuration experiment, loading it", procmgrJob)
		set := launchd.JobSet{Labels: []string{procmgrJob}, Dir: launchdJobDir, Client: client}
		if err := set.Start(ctx, launchd.Stable); err != nil {
			log.Warnf("could not load %s: %v", procmgrJob, err)
		}
		return
	}
	if restart {
		if err := client.Kickstart(ctx, procmgrJob, true); err != nil {
			log.Warnf("could not restart %s on the promoted configuration: %v", procmgrJob, err)
		}
	}
}
