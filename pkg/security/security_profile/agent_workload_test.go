// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

package securityprofile

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/DataDog/datadog-agent/pkg/security/secl/containerutils"
	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
	"github.com/DataDog/datadog-agent/pkg/security/utils/cgroup"
	"github.com/DataDog/datadog-agent/pkg/util/defaultpaths"
)

const agentPodUID = "48d25824-cbe2-4fdc-9928-5bb49e05473d"

// agentTestProcess returns a process that runs path in the container of pod.
func agentTestProcess(path, pod, container string) *model.Process {
	p := &model.Process{}
	p.FileEvent.PathnameStr = path
	p.ContainerContext.PodUID = pod
	p.ContainerContext.ContainerID = containerutils.ContainerID(container)
	return p
}

func TestAgentWorkloadMatch(t *testing.T) {
	installPath := defaultpaths.GetInstallPath()
	agent := filepath.Join(installPath, "bin/agent/agent")
	securityAgent := filepath.Join(installPath, "embedded/bin/security-agent")
	oscap := filepath.Join(installPath, "embedded/bin/oscap-io")
	traceAgent := filepath.Join(installPath, "embedded/bin/trace-agent")
	otherPod := "0d1e2f3a-4b5c-6d7e-8f90-a1b2c3d4e5f6"

	inPod := newAgentWorkload(agentPodUID, "system-probe")
	inContainer := newAgentWorkload("", "agent")
	nowhere := newAgentWorkload("", "")

	for _, tt := range []struct {
		name     string
		workload *agentWorkload
		process  *model.Process
		want     bool
	}{
		{"agent in the pod", inPod, agentTestProcess(agent, agentPodUID, "agent"), true},
		{"security-agent in the pod", inPod, agentTestProcess(securityAgent, agentPodUID, "security-agent"), true},
		{"oscap-io in the pod", inPod, agentTestProcess(oscap, agentPodUID, "security-agent"), true},
		{"trace-agent in the pod", inPod, agentTestProcess(traceAgent, agentPodUID, "trace-agent"), false},
		{"lookalike path in the pod", inPod, agentTestProcess(agent+"-old", agentPodUID, "agent"), false},
		{"agent path under another directory in the pod", inPod, agentTestProcess(filepath.Join("/tmp", agent), agentPodUID, "agent"), false},
		{"agent path in another pod", inPod, agentTestProcess(agent, otherPod, "app"), false},
		{"agent in the container", inContainer, agentTestProcess(agent, "", "agent"), true},
		{"agent path in another container", inContainer, agentTestProcess(agent, "", "app"), false},
		{"agent outside a container", nowhere, agentTestProcess(agent, "", ""), false},
		{"nil workload", nil, agentTestProcess(agent, agentPodUID, "agent"), false},
	} {
		assert.Equal(t, tt.want, tt.workload.Match(tt.process), tt.name)
	}
}

func TestWorkloadCGroup(t *testing.T) {
	pod := "/kubepods/besteffort/pod" + agentPodUID + "/" + strings.Repeat("a1", 32)
	root := "/host/sys/fs/cgroup" + pod

	for _, tt := range []struct {
		name    string
		cgroups []cgroup.ControlGroup
		want    string
	}{
		{"cgroup v1, first controller outside the pod", []cgroup.ControlGroup{
			{ID: 12, Controllers: []string{"cpuset"}, Path: "/"},
			{ID: 1, Controllers: []string{"name=systemd"}, Path: pod},
		}, pod},
		{"cgroup namespace", []cgroup.ControlGroup{{Path: "/"}}, root},
		{"host service", []cgroup.ControlGroup{{Path: "/system.slice/datadog-agent.service"}}, root},
	} {
		got := workloadCGroup(tt.cgroups, root)
		assert.Equal(t, containerutils.CGroupID(tt.want), got, tt.name)
	}
	assert.Equal(t, agentPodUID, containerutils.FindPodUID(workloadCGroup([]cgroup.ControlGroup{{Path: pod}}, "")))
}
