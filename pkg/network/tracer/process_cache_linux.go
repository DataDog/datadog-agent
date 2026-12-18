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

// resolveProcessFromProcfs reads the process running as pid from the host's
// procfs; see procfsReader.resolve.
func resolveProcessFromProcfs(pid uint32) *events.Process {
	return hostProcfsReader().resolve(pid)
}

// procfsReader reads the parts of a process that resolve needs. Tests replace
// its functions to simulate procfs.
type procfsReader struct {
	// startTime returns the process's start time in Unix nanoseconds
	startTime   func(pid uint32) (int64, bool)
	containerID func(pid uint32) string
	environ     func(pid uint32) []string
}

func hostProcfsReader() procfsReader {
	procRoot := kernel.ProcFSRoot()
	ctx := context.WithValue(context.Background(), common.EnvKey, common.EnvMap{common.HostProcEnvKey: procRoot})
	return procfsReader{
		// The start time is derived from /proc/<pid>/stat and the boot time the
		// way the event monitor's startup snapshot derives it, so it compares
		// with connection timestamps the same way the snapshot's entries do.
		startTime: func(pid uint32) (int64, bool) {
			// a new process object each call: gopsutil caches the start time in it
			proc, err := process.NewProcessWithContext(ctx, int32(pid))
			if err != nil {
				return 0, false
			}
			createTime, err := proc.CreateTimeWithContext(ctx)
			if err != nil {
				return 0, false
			}
			return time.UnixMilli(createTime).UnixNano(), true
		},
		containerID: func(pid uint32) string {
			return containerIDFromProcfs(procRoot, pid)
		},
		environ: func(pid uint32) []string {
			envs, err := (&process.Process{Pid: int32(pid)}).EnvironWithContext(ctx)
			if err != nil {
				return nil
			}
			return envs
		},
	}
}

// resolve reads the process running as pid, with its start time, the container
// ID in its cgroup, and the service, env and version tags its DD_SERVICE, DD_ENV
// and DD_VERSION environment variables set. It returns nil if the process is
// gone, or has neither a container nor tags, like the process events the cache
// skips.
//
// The start time is read again after the other reads, and nothing is returned
// if it changed: the PID was reused while it was read, so the container and tags
// may belong to the new process while the start time belongs to the old one.
//
// Tags from tracer metadata are not recovered: finding the tracer's memfd means
// reading the link of every descriptor the process has open, too costly for the
// connection path.
func (r procfsReader) resolve(pid uint32) *events.Process {
	startTime, ok := r.startTime(pid)
	if !ok {
		return nil
	}

	p := &events.Process{Pid: pid, StartTime: startTime}
	if cid := r.containerID(pid); cid != "" {
		p.ContainerID = intern.GetByString(cid)
	}
	p.Tags = events.TagsFromEnv(r.environ(pid))

	if p.ContainerID == nil && len(p.Tags) == 0 {
		return nil
	}
	if again, ok := r.startTime(pid); !ok || again != startTime {
		return nil
	}
	return p
}
