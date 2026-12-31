// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux && bpf

package tracer

import (
	"strconv"
	"sync"
	"time"

	"github.com/prometheus/procfs"
	"go4.org/intern"

	"github.com/DataDog/datadog-agent/pkg/network/events"
	"github.com/DataDog/datadog-agent/pkg/util/cgroups"
	"github.com/DataDog/datadog-agent/pkg/util/kernel"
	"github.com/DataDog/datadog-agent/pkg/util/ktime"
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

// userHZ is the unit of the start time in /proc/<pid>/stat: USER_HZ, 100 on
// every architecture the agent supports
const userHZ = 100

// bootTimeResolver converts times since boot to wall-clock times. It is created
// once, so its boot time is fixed: a boot time computed on each read, as gopsutil
// does from /proc/uptime in containers, moves by up to a second between reads.
var bootTimeResolver = sync.OnceValues(ktime.NewResolver)

// procfsReader reads the parts of a process that resolve needs. Tests replace
// its functions to simulate procfs.
type procfsReader struct {
	// startTicks returns the process's start time, in USER_HZ ticks since boot
	startTicks func(pid uint32) (uint64, bool)
	// wallTime converts start ticks to Unix nanoseconds
	wallTime    func(ticks uint64) (int64, bool)
	containerID func(pid uint32) string
	environ     func(pid uint32) []string
}

func hostProcfsReader() procfsReader {
	procRoot := kernel.ProcFSRoot()
	proc := func(pid uint32) (procfs.Proc, bool) {
		fs, err := procfs.NewFS(procRoot)
		if err != nil {
			return procfs.Proc{}, false
		}
		p, err := fs.Proc(int(pid))
		return p, err == nil
	}

	return procfsReader{
		startTicks: func(pid uint32) (uint64, bool) {
			p, ok := proc(pid)
			if !ok {
				return 0, false
			}
			stat, err := p.Stat()
			if err != nil {
				return 0, false
			}
			return stat.Starttime, true
		},
		// The start time is converted the way connection timestamps are, from a
		// time since boot through a boot time read once, so the two compare.
		wallTime: func(ticks uint64) (int64, bool) {
			r, err := bootTimeResolver()
			if err != nil {
				return 0, false
			}
			sinceBoot := ticks * uint64(time.Second/userHZ)
			return r.ResolveMonotonicTimestamp(sinceBoot).UnixNano(), true
		},
		containerID: func(pid uint32) string {
			return containerIDFromProcfs(procRoot, pid)
		},
		environ: func(pid uint32) []string {
			p, ok := proc(pid)
			if !ok {
				return nil
			}
			envs, err := p.Environ()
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
// The raw ticks are compared, so the check doesn't depend on the boot time.
//
// Tags from tracer metadata are not recovered: finding the tracer's memfd means
// reading the link of every descriptor the process has open, too costly for the
// connection path.
func (r procfsReader) resolve(pid uint32) *events.Process {
	ticks, ok := r.startTicks(pid)
	if !ok {
		return nil
	}
	startTime, ok := r.wallTime(ticks)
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
	if again, ok := r.startTicks(pid); !ok || again != ticks {
		return nil
	}
	return p
}
