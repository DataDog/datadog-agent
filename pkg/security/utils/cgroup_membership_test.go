// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux && test

package utils

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/util/kernel"
)

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
}

func TestFindCGroupContextWithoutReadingV2ProcessList(t *testing.T) {
	root := t.TempDir()
	proc := filepath.Join(root, "proc")
	kernel.WithFakeProcFS(t, proc)
	mount := filepath.Join(root, "cgroup")
	writeFile(t, filepath.Join(mount, "a", "cgroup.type"), "domain\n")
	writeFile(t, filepath.Join(proc, "100", "status"), "Name:\ttest\nState:\tS (sleeping)\nTgid:\t100\nThreads:\t1\n")
	writeFile(t, filepath.Join(proc, "100", "task", "100", "cgroup"), "0::/a\n")
	cfs := &CGroupFS{cGroupMountPoints: []string{mount}}
	_, _, got, err := cfs.FindCGroupContext(100, 100)
	require.NoError(t, err)
	require.Equal(t, filepath.Join(mount, "a"), got)
}

func TestFindCGroupContextRelativePathAtMount(t *testing.T) {
	root := t.TempDir()
	proc := filepath.Join(root, "proc")
	kernel.WithFakeProcFS(t, proc)
	mount := filepath.Join(root, "cgroup")
	agentCgroup := filepath.Join(mount, "a", "b")
	writeFile(t, filepath.Join(mount, "cgroup.procs"), "100\n")
	writeFile(t, filepath.Join(agentCgroup, "cgroup.type"), "domain\n")
	writeFile(t, StatusPath(100), "State:\tS\nTgid:\t100\nThreads:\t1\n")
	writeFile(t, CgroupTaskPath(100, 100), "0::/../..\n")
	cfs := &CGroupFS{cGroupMountPoints: []string{mount}, rootCGroupPath: agentCgroup}
	t.Run("listed in agent cgroup", func(t *testing.T) {
		writeFile(t, filepath.Join(agentCgroup, "cgroup.procs"), "100\n")
		_, context, path, err := cfs.FindCGroupContext(100, 100)
		require.NoError(t, err)
		require.Equal(t, agentCgroup, path)
		require.Equal(t, "/a/b", string(context.CGroupID))
	})
	t.Run("not listed in agent cgroup", func(t *testing.T) {
		writeFile(t, filepath.Join(agentCgroup, "cgroup.procs"), "")
		_, _, _, err := cfs.FindCGroupContext(100, 100)
		require.ErrorIs(t, err, os.ErrNotExist)
	})
	t.Run("host root list is not read", func(t *testing.T) {
		rootList := filepath.Join(mount, "cgroup.procs")
		require.NoError(t, os.Remove(rootList))
		require.NoError(t, os.Mkdir(rootList, 0o755))
		_, _, _, err := cfs.FindCGroupContext(100, 100)
		require.ErrorIs(t, err, os.ErrNotExist)
	})
	t.Run("host root task is not attributed to agent", func(t *testing.T) {
		const hostRootPid = 101
		writeFile(t, StatusPath(hostRootPid), "State:\tS\nTgid:\t101\nThreads:\t1\n")
		writeFile(t, CgroupTaskPath(hostRootPid, hostRootPid), "0::/../..\n")
		got, err := cfs.checkPidExists(agentCgroup, hostRootPid)
		require.NoError(t, err)
		require.False(t, got)
	})
}

func TestCheckPidExistsV2(t *testing.T) {
	root := t.TempDir()
	proc := filepath.Join(root, "proc")
	kernel.WithFakeProcFS(t, proc)
	mount := filepath.Join(root, "cgroup")
	for path, kind := range map[string]string{
		"a": "domain", "b": "domain", "t": "domain threaded",
		"t/t1": "threaded", "memory/x": "domain",
	} {
		writeFile(t, filepath.Join(mount, path, "cgroup.type"), kind+"\n")
	}
	cfs := &CGroupFS{cGroupMountPoints: []string{mount}}
	tests := []struct {
		name, target, tgid, state, threads, membership string
		want                                           bool
	}{
		{"leader", "a", "100", "S", "1", "0::/a\n", true},
		{"other cgroup", "b", "100", "S", "1", "0::/a\n", false},
		{"thread in domain", "a", "90", "S", "2", "0::/a\n", false},
		{"thread in threaded cgroup", "t/t1", "90", "S", "2", "0::/t/t1\n", true},
		{"threaded subtree leader", "t", "100", "S", "1", "0::/t/t1\n", true},
		{"threaded subtree thread", "t", "90", "S", "2", "0::/t/t1\n", false},
		{"unrelated sibling", "t", "100", "S", "1", "0::/t2\n", false},
		{"v1 line is not v2 membership", "memory/x", "100", "S", "1", "4:memory:/x\n0::/a\n", false},
		{"zombie leader", "a", "100", "Z", "1", "0::/a\n", false},
		{"dead leader", "a", "100", "X", "1", "0::/a\n", false},
		{"exited leader with thread", "a", "100", "Z", "2", "0::/a\n", true},
		{"exited threaded task", "t/t1", "100", "Z", "2", "0::/t/t1\n", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			writeFile(t, StatusPath(100), "Name:\ttest\nState:\t"+tc.state+"\nTgid:\t"+tc.tgid+"\nThreads:\t"+tc.threads+"\n")
			writeFile(t, CgroupTaskPath(100, 100), tc.membership)
			got, err := cfs.checkPidExists(filepath.Join(mount, tc.target), 100)
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
	t.Run("move and pid reuse", func(t *testing.T) {
		writeFile(t, StatusPath(100), "State:\tS\nTgid:\t100\nThreads:\t1\n")
		writeFile(t, CgroupTaskPath(100, 100), "0::/a\n")
		got, err := cfs.checkPidExists(filepath.Join(mount, "a"), 100)
		require.NoError(t, err)
		require.True(t, got)
		writeFile(t, CgroupTaskPath(100, 100), "0::/b\n")
		got, err = cfs.checkPidExists(filepath.Join(mount, "a"), 100)
		require.NoError(t, err)
		require.False(t, got)
		got, err = cfs.checkPidExists(filepath.Join(mount, "b"), 100)
		require.NoError(t, err)
		require.True(t, got)
		require.NoError(t, os.RemoveAll(filepath.Join(proc, "100")))
		got, err = cfs.checkPidExists(filepath.Join(mount, "b"), 100)
		require.NoError(t, err)
		require.False(t, got)
		writeFile(t, StatusPath(100), "State:\tS\nTgid:\t90\nThreads:\t2\n")
		writeFile(t, CgroupTaskPath(100, 100), "0::/a\n")
		got, err = cfs.checkPidExists(filepath.Join(mount, "a"), 100)
		require.NoError(t, err)
		require.False(t, got)
	})
	t.Run("hybrid mounts", func(t *testing.T) {
		writeFile(t, filepath.Join(mount, "systemd", "a", "cgroup.procs"), "")
		writeFile(t, StatusPath(100), "State:\tS\nTgid:\t100\nThreads:\t1\n")
		writeFile(t, CgroupTaskPath(100, 100), "1:name=systemd:/\n0::/a\n")
		hybrid := &CGroupFS{cGroupMountPoints: []string{filepath.Join(mount, "systemd"), mount}}
		got, err := hybrid.checkPidExists(filepath.Join(mount, "systemd", "a"), 100)
		require.NoError(t, err)
		require.False(t, got)
		got, err = hybrid.checkPidExists(filepath.Join(mount, "a"), 100)
		require.NoError(t, err)
		require.True(t, got)
	})
	t.Run("reaped task", func(t *testing.T) {
		got, err := cfs.checkPidExists(filepath.Join(mount, "a"), 999)
		require.NoError(t, err)
		require.False(t, got)
	})
	t.Run("missing cgroup", func(t *testing.T) {
		got, err := cfs.checkPidExists(filepath.Join(mount, "missing"), 100)
		require.ErrorIs(t, err, os.ErrNotExist)
		require.False(t, got)
	})
	t.Run("not a cgroup", func(t *testing.T) {
		require.NoError(t, os.MkdirAll(filepath.Join(mount, "directory"), 0o755))
		got, err := cfs.checkPidExists(filepath.Join(mount, "directory"), 100)
		require.ErrorIs(t, err, os.ErrNotExist)
		require.False(t, got)
	})
	t.Run("v1 reads process list", func(t *testing.T) {
		writeFile(t, filepath.Join(mount, "systemd", "a", "cgroup.procs"), "100\n")
		got, err := cfs.checkPidExists(filepath.Join(mount, "systemd", "a"), 100)
		require.NoError(t, err)
		require.True(t, got)
	})
	t.Run("v2 root reads process list", func(t *testing.T) {
		writeFile(t, filepath.Join(mount, "cgroup.procs"), "100\n")
		got, err := cfs.checkPidExists(mount, 100)
		require.NoError(t, err)
		require.True(t, got)
	})
}
