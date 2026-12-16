// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

package securityprofile

import (
	"path/filepath"

	"github.com/DataDog/datadog-agent/pkg/security/secl/containerutils"
	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
	"github.com/DataDog/datadog-agent/pkg/security/seclog"
	"github.com/DataDog/datadog-agent/pkg/security/utils"
	"github.com/DataDog/datadog-agent/pkg/security/utils/cgroup"
	"github.com/DataDog/datadog-agent/pkg/util/defaultpaths"
)

// agentWorkload matches the scanners of the Datadog Agent: the core agent,
// which reads the files of the host and of its containers to build SBOMs, and
// security-agent and oscap-io, which read them for compliance benchmarks. It
// matches them by executable, in the pod of system-probe, in Kubernetes, or in
// its container elsewhere, so it matches the checks and the log tailing of the
// core agent as well.
type agentWorkload struct {
	podUID      string
	containerID containerutils.ContainerID
	scanners    map[string]struct{}
}

// newAgentWorkload returns the matcher of the Agent scanners of the pod
// podUID, or of the container containerID when podUID is empty.
func newAgentWorkload(podUID string, containerID containerutils.ContainerID) *agentWorkload {
	installPath := defaultpaths.GetInstallPath()
	return &agentWorkload{
		podUID:      podUID,
		containerID: containerID,
		scanners: map[string]struct{}{
			filepath.Join(installPath, "bin/agent/agent"):             {},
			filepath.Join(installPath, "embedded/bin/security-agent"): {},
			filepath.Join(installPath, "embedded/bin/oscap-io"):       {},
		},
	}
}

// newOwnAgentWorkload returns the matcher of the Agent scanners of the
// workload of system-probe. It reads the cgroup of system-probe from the first
// line of its /proc cgroup file that names a container or a pod, as the
// controllers of cgroup v1 can differ, or from the walk of the cgroup tree
// when a cgroup namespace hides it. Outside a container it matches nothing.
func newOwnAgentWorkload() *agentWorkload {
	pid := utils.Getpid()
	cgroups, err := utils.GetProcControlGroups(pid, pid)
	if err != nil {
		seclog.Debugf("unable to read the cgroups of system-probe: %v", err)
	}
	id := workloadCGroup(cgroups, utils.DefaultCGroupFS().GetRootCGroupPath())
	a := newAgentWorkload(containerutils.FindPodUID(id), containerutils.FindContainerID(id))
	switch {
	case a.podUID != "":
		seclog.Infof("security profiles skip the sampled file opens of the agent scanners of pod %s", a.podUID)
	case a.containerID != "":
		seclog.Infof("security profiles skip the sampled file opens of the agent scanners of container %s", a.containerID)
	default:
		seclog.Debugf("security profiles keep the file opens of the agent scanners, whose container is unknown")
	}
	return a
}

// workloadCGroup returns the first path of cgroups that names a container or a
// pod, or root, the path of the cgroup of system-probe in the cgroup tree.
func workloadCGroup(cgroups []cgroup.ControlGroup, root string) containerutils.CGroupID {
	for _, cg := range cgroups {
		id := containerutils.CGroupID(cg.Path)
		if containerutils.FindContainerID(id) != "" || containerutils.FindPodUID(id) != "" {
			return id
		}
	}
	return containerutils.CGroupID(root)
}

// Match reports whether process is an Agent scanner. A nil receiver matches
// nothing.
func (a *agentWorkload) Match(process *model.Process) bool {
	switch {
	case a == nil:
		return false
	case a.podUID != "":
		if process.ContainerContext.PodUID != a.podUID {
			return false
		}
	case a.containerID != "":
		if process.ContainerContext.ContainerID != a.containerID {
			return false
		}
	default:
		return false
	}
	_, ok := a.scanners[process.FileEvent.PathnameStr]
	return ok
}
