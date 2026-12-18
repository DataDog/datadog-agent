// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux && bpf

package tracer

import (
	"context"
	"strconv"
	"time"

	"github.com/shirou/gopsutil/v4/common"
	"github.com/shirou/gopsutil/v4/process"
	"go4.org/intern"

	"github.com/DataDog/datadog-agent/pkg/network/events"
	"github.com/DataDog/datadog-agent/pkg/util/cgroups"
	"github.com/DataDog/datadog-agent/pkg/util/kernel"
)

const defaultBaseController = "memory"

// defaultProcfsResolver recovers processes missing from the process cache
var defaultProcfsResolver = resolveProcessFromProcfs

func rescueEventWithProcfs(entry *events.Process) *events.Process {
	if cid := containerIDFromProcfs(kernel.ProcFSRoot(), entry.Pid); cid != "" {
		entry.ContainerID = intern.GetByString(cid)
		return entry
	}
	return nil
}

// containerIDFromProcfs returns the container ID in the cgroup of pid, or ""
func containerIDFromProcfs(procRoot string, pid uint32) string {
	pidStr := strconv.FormatUint(uint64(pid), 10)

	// Try cgroup v2 first (controller ""), then fall back to v1 ("memory").
	cid, _ := cgroups.IdentiferFromCgroupReferences(procRoot, pidStr, "", cgroups.ContainerFilter)
	if cid == "" {
		cid, _ = cgroups.IdentiferFromCgroupReferences(procRoot, pidStr, defaultBaseController, cgroups.ContainerFilter)
	}
	return cid
}

// resolveProcessFromProcfs reads the process running as pid from procfs, with
// its start time, the container ID in its cgroup, and the service, env and
// version tags its DD_SERVICE, DD_ENV and DD_VERSION environment variables set.
// It returns nil if the process is gone, or has neither a container nor tags,
// like the process events the cache skips.
//
// The start time is derived from /proc/<pid>/stat and the boot time the way the
// event monitor's startup snapshot derives it, so it compares with connection
// timestamps the same way the snapshot's entries do.
//
// Tags from tracer metadata are not recovered: finding the tracer's memfd means
// reading the link of every descriptor the process has open, too costly for the
// connection path.
func resolveProcessFromProcfs(pid uint32) *events.Process {
	procRoot := kernel.ProcFSRoot()
	ctx := context.WithValue(context.Background(), common.EnvKey, common.EnvMap{common.HostProcEnvKey: procRoot})

	proc, err := process.NewProcessWithContext(ctx, int32(pid))
	if err != nil {
		return nil
	}
	createTime, err := proc.CreateTimeWithContext(ctx)
	if err != nil {
		return nil
	}

	p := &events.Process{
		Pid:       pid,
		StartTime: time.UnixMilli(createTime).UnixNano(),
	}
	if cid := containerIDFromProcfs(procRoot, pid); cid != "" {
		p.ContainerID = intern.GetByString(cid)
	}
	if envs, err := proc.EnvironWithContext(ctx); err == nil {
		p.Tags = events.TagsFromEnv(envs)
	}

	if p.ContainerID == nil && len(p.Tags) == 0 {
		return nil
	}
	return p
}
