// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux && test

package utils

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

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
	cfs := &CGroupFS{cGroupMountPoints: []string{mount}, procfsMembership: true}
	_, _, got, err := cfs.FindCGroupContext(100, 100)
	require.NoError(t, err)
	require.Equal(t, filepath.Join(mount, "a"), got)
}

// namespaceFixture fakes /proc and a host cgroup mount for an agent whose cgroup
// namespace root is <mount>/a/b, and writes task 100 with the given Tgid and cgroup file.
func namespaceFixture(t *testing.T, tgid, cgroupFile string) (*CGroupFS, string) {
	root := t.TempDir()
	kernel.WithFakeProcFS(t, filepath.Join(root, "proc"))
	mount := filepath.Join(root, "cgroup")
	writeFile(t, StatusPath(100), "State:\tS\nTgid:\t"+tgid+"\nThreads:\t1\n")
	writeFile(t, CgroupTaskPath(100, 100), cgroupFile)
	return &CGroupFS{cGroupMountPoints: []string{mount}, rootCGroupPath: filepath.Join(mount, "a", "b"), inCGroupNamespace: true, procfsMembership: true, hostRootMount: true}, mount
}

func TestFindCGroupContextRelativePathAtMount(t *testing.T) {
	t.Run("listed in agent cgroup", func(t *testing.T) {
		cfs, mount := namespaceFixture(t, "100", "0::/../..\n")
		writeFile(t, filepath.Join(cfs.rootCGroupPath, "cgroup.type"), "domain\n")
		writeFile(t, filepath.Join(cfs.rootCGroupPath, "cgroup.procs"), "100\n")
		writeFile(t, filepath.Join(mount, "cgroup.procs"), "100\n")
		_, context, path, err := cfs.FindCGroupContext(100, 100)
		require.NoError(t, err)
		require.Equal(t, cfs.rootCGroupPath, path)
		require.Equal(t, "/a/b", string(context.CGroupID))
	})
	t.Run("not listed in agent cgroup", func(t *testing.T) {
		cfs, mount := namespaceFixture(t, "100", "0::/../..\n")
		writeFile(t, filepath.Join(cfs.rootCGroupPath, "cgroup.type"), "domain\n")
		writeFile(t, filepath.Join(cfs.rootCGroupPath, "cgroup.procs"), "")
		writeFile(t, filepath.Join(mount, "cgroup.procs"), "100\n")
		_, _, _, err := cfs.FindCGroupContext(100, 100)
		require.ErrorIs(t, err, os.ErrNotExist)
	})
	t.Run("host root list is not read", func(t *testing.T) {
		cfs, mount := namespaceFixture(t, "100", "0::/../..\n")
		writeFile(t, filepath.Join(cfs.rootCGroupPath, "cgroup.type"), "domain\n")
		writeFile(t, filepath.Join(cfs.rootCGroupPath, "cgroup.procs"), "")
		require.NoError(t, os.MkdirAll(filepath.Join(mount, "cgroup.procs"), 0o755))
		_, _, _, err := cfs.FindCGroupContext(100, 100)
		require.ErrorIs(t, err, os.ErrNotExist)
	})
	t.Run("host root task is not attributed to agent", func(t *testing.T) {
		cfs, _ := namespaceFixture(t, "100", "0::/../..\n")
		writeFile(t, filepath.Join(cfs.rootCGroupPath, "cgroup.type"), "domain\n")
		got, err := cfs.checkPidExists(cfs.rootCGroupPath, 100)
		require.NoError(t, err)
		require.False(t, got)
	})
	t.Run("agent task at the namespace root", func(t *testing.T) {
		cfs, _ := namespaceFixture(t, "100", "0::/\n")
		writeFile(t, filepath.Join(cfs.rootCGroupPath, "cgroup.type"), "domain\n")
		_, context, path, err := cfs.FindCGroupContext(100, 100)
		require.NoError(t, err)
		require.Equal(t, cfs.rootCGroupPath, path)
		require.Equal(t, "/a/b", string(context.CGroupID))
	})
}

func TestFindCGroupContextInCGroupNamespace(t *testing.T) {
	t.Run("plain path reads host list", func(t *testing.T) {
		// As on main, a path without "/.." is joined to the host mount, whose list
		// does not hold the task.
		cfs, mount := namespaceFixture(t, "100", "0::/x\n")
		writeFile(t, filepath.Join(mount, "x", "cgroup.type"), "domain\n")
		writeFile(t, filepath.Join(mount, "x", "cgroup.procs"), "")
		_, _, _, err := cfs.FindCGroupContext(100, 100)
		require.ErrorIs(t, err, os.ErrNotExist)
	})
	t.Run("relative path listed", func(t *testing.T) {
		cfs, mount := namespaceFixture(t, "100", "0::/../y\n")
		writeFile(t, filepath.Join(mount, "a", "y", "cgroup.type"), "domain\n")
		writeFile(t, filepath.Join(mount, "a", "y", "cgroup.procs"), "100\n")
		_, _, path, err := cfs.FindCGroupContext(100, 100)
		require.NoError(t, err)
		require.Equal(t, filepath.Join(mount, "a", "y"), path)
	})
	t.Run("relative path not listed", func(t *testing.T) {
		cfs, mount := namespaceFixture(t, "90", "0::/../y\n")
		writeFile(t, filepath.Join(mount, "a", "y", "cgroup.type"), "domain\n")
		writeFile(t, filepath.Join(mount, "a", "y", "cgroup.procs"), "90\n")
		_, _, _, err := cfs.FindCGroupContext(100, 100)
		require.ErrorIs(t, err, os.ErrNotExist)
	})
	t.Run("relative path on host-root mount keeps procfs check", func(t *testing.T) {
		cfs, mount := namespaceFixture(t, "100", "0::/../y\n")
		writeFile(t, filepath.Join(mount, "a", "y", "cgroup.type"), "domain\n")
		_, _, path, err := cfs.FindCGroupContext(100, 100)
		require.NoError(t, err)
		require.Equal(t, filepath.Join(mount, "a", "y"), path)
	})
	t.Run("relative path on other mount reads list", func(t *testing.T) {
		// The mount is not known to show the host's root cgroup, so the joined path
		// may not be the task's host directory.
		cfs, mount := namespaceFixture(t, "100", "0::/../y\n")
		cfs.hostRootMount = false
		writeFile(t, filepath.Join(mount, "a", "y", "cgroup.type"), "domain\n")
		writeFile(t, filepath.Join(mount, "a", "y", "cgroup.procs"), "90\n")
		_, _, _, err := cfs.FindCGroupContext(100, 100)
		require.ErrorIs(t, err, os.ErrNotExist)
	})
	t.Run("no namespace keeps procfs check", func(t *testing.T) {
		cfs, mount := namespaceFixture(t, "100", "0::/x\n")
		cfs.rootCGroupPath, cfs.inCGroupNamespace, cfs.hostRootMount = "", false, false
		writeFile(t, filepath.Join(mount, "x", "cgroup.type"), "domain\n")
		_, _, path, err := cfs.FindCGroupContext(100, 100)
		require.NoError(t, err)
		require.Equal(t, filepath.Join(mount, "x"), path)
	})
}

func TestFindCGroupContextDetectsNamespace(t *testing.T) {
	const agentPid = 4242
	// setup fakes /proc with the host init's cgroup namespace link, the agent's
	// link and cgroup file when given, and a host cgroup /x that does not list task 100.
	setup := func(t *testing.T, agentNS, agentCgroupFile, taskCgroupFile string) (*CGroupFS, string, string) {
		root := t.TempDir()
		proc := filepath.Join(root, "proc")
		kernel.WithFakeProcFS(t, proc)
		mount := filepath.Join(root, "cgroup")
		require.NoError(t, os.MkdirAll(filepath.Join(proc, "1", "ns"), 0o755))
		require.NoError(t, os.Symlink("cgroup:[1]", filepath.Join(proc, "1", "ns", "cgroup")))
		if agentNS != "" {
			agentNSDir := filepath.Join(proc, strconv.Itoa(agentPid), "ns")
			require.NoError(t, os.MkdirAll(agentNSDir, 0o755))
			require.NoError(t, os.Symlink(agentNS, filepath.Join(agentNSDir, "cgroup")))
		}
		if agentCgroupFile != "" {
			writeFile(t, CgroupTaskPath(agentPid, agentPid), agentCgroupFile)
		}
		writeFile(t, StatusPath(100), "State:\tS\nTgid:\t100\nThreads:\t1\n")
		writeFile(t, CgroupTaskPath(100, 100), taskCgroupFile)
		writeFile(t, filepath.Join(mount, "x", "cgroup.type"), "domain\n")
		return &CGroupFS{cGroupMountPoints: []string{mount}}, mount, root
	}
	notFound := func(t *testing.T, cfs *CGroupFS) {
		t.Helper()
		cfs.detectCGroupNamespace(agentPid, agentPid)
		require.Empty(t, cfs.rootCGroupPath)
		_, _, _, err := cfs.FindCGroupContext(100, 100)
		require.ErrorIs(t, err, os.ErrNotExist)
	}
	for _, tc := range []struct {
		name, agentNS, agentCgroupFile string
		agentListed                    bool // <mount>/sub lists the agent
	}{
		{"not at namespace root", "cgroup:[2]", "0::/sub\n", true},
		{"agent cgroup file unreadable", "cgroup:[2]", "", true},
		{"agent pid in no list", "cgroup:[2]", "0::/\n", false},
		{"namespace link unreadable", "", "0::/sub\n", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfs, mount, _ := setup(t, tc.agentNS, tc.agentCgroupFile, "0::/x\n")
			writeFile(t, filepath.Join(mount, "x", "cgroup.procs"), "")
			if tc.agentListed {
				writeFile(t, filepath.Join(mount, "sub", "cgroup.procs"), strconv.Itoa(agentPid)+"\n")
			}
			notFound(t, cfs)
		})
	}
	t.Run("relative path without namespace root", func(t *testing.T) {
		// With no rootCGroupPath, a path with a leading /.. names a directory on
		// the agent's own root filesystem.
		cfs, mount, root := setup(t, "cgroup:[2]", "0::/sub\n", "")
		writeFile(t, filepath.Join(mount, "sub", "cgroup.procs"), strconv.Itoa(agentPid)+"\n")
		agentFSDir := filepath.Join(root, "agentfs", "x")
		writeFile(t, CgroupTaskPath(100, 100), "0::/.."+agentFSDir+"\n")
		writeFile(t, filepath.Join(agentFSDir, "cgroup.type"), "domain\n")
		writeFile(t, filepath.Join(agentFSDir, "cgroup.procs"), "")
		notFound(t, cfs)
	})
	t.Run("relative path in host namespace", func(t *testing.T) {
		// The links read equal and procfs is on, but a path with a leading /.. has
		// no rootCGroupPath to join, as with 0::/../sys/fs/cgroup/system.slice.
		cfs, mount, root := setup(t, "cgroup:[1]", "0::/sub\n", "")
		writeFile(t, filepath.Join(mount, "sub", "cgroup.procs"), strconv.Itoa(agentPid)+"\n")
		agentFSDir := filepath.Join(root, "agentfs", "sys", "fs", "cgroup", "system.slice")
		writeFile(t, CgroupTaskPath(100, 100), "0::/.."+agentFSDir+"\n")
		writeFile(t, filepath.Join(agentFSDir, "cgroup.type"), "domain\n")
		writeFile(t, filepath.Join(agentFSDir, "cgroup.procs"), "")
		notFound(t, cfs)
		require.True(t, cfs.procfsMembership)
	})
	t.Run("task moved between reads", func(t *testing.T) {
		// The caller checks host /a/y from /../y; the re-read line /a/y is really
		// host /a/b/a/y, below the namespace root.
		cfs, mount := namespaceFixture(t, "100", "0::/a/y\n")
		writeFile(t, filepath.Join(mount, "a", "y", "cgroup.type"), "domain\n")
		got, err := cfs.checkPidExists(filepath.Join(mount, "a", "y"), 100)
		require.NoError(t, err)
		require.False(t, got)
	})
	t.Run("relative path on a namespace-rooted mount", func(t *testing.T) {
		// The agent is at its namespace root and the mount was made in the namespace,
		// so the mount is the namespace root, not the host's root cgroup. The task
		// is in host cgroup <root>/cgroup/z, which is not the agent's child z.
		cfs, mount, _ := setup(t, "cgroup:[2]", "0::/\n", "0::/../cgroup/z\n")
		writeFile(t, filepath.Join(mount, "cgroup.procs"), strconv.Itoa(agentPid)+"\n")
		writeFile(t, filepath.Join(mount, "z", "cgroup.type"), "domain\n")
		writeFile(t, filepath.Join(mount, "z", "cgroup.procs"), "")
		cfs.detectCGroupNamespace(agentPid, agentPid)
		require.Equal(t, mount, cfs.rootCGroupPath)
		_, _, _, err := cfs.FindCGroupContext(100, 100)
		require.ErrorIs(t, err, os.ErrNotExist)
	})
	t.Run("mount not agent's view", func(t *testing.T) {
		cfs, mount, _ := setup(t, "cgroup:[1]", "0::/sub\n", "0::/x\n")
		writeFile(t, filepath.Join(mount, "x", "cgroup.procs"), "")
		writeFile(t, filepath.Join(mount, "sub", "cgroup.procs"), "1\n")
		notFound(t, cfs)
	})
	t.Run("agent cgroup list unreadable", func(t *testing.T) {
		cfs, mount, _ := setup(t, "cgroup:[1]", "0::/sub\n", "0::/x\n")
		writeFile(t, filepath.Join(mount, "x", "cgroup.procs"), "")
		notFound(t, cfs)
	})
	t.Run("host namespace keeps procfs check", func(t *testing.T) {
		cfs, mount, _ := setup(t, "cgroup:[1]", "0::/sub\n", "0::/x\n")
		writeFile(t, filepath.Join(mount, "sub", "cgroup.procs"), strconv.Itoa(agentPid)+"\n")
		cfs.detectCGroupNamespace(agentPid, agentPid)
		_, _, path, err := cfs.FindCGroupContext(100, 100)
		require.NoError(t, err)
		require.Equal(t, filepath.Join(mount, "x"), path)
	})
}

func TestIsHierarchyRoot(t *testing.T) {
	t.Run("unreadable directory", func(t *testing.T) {
		require.False(t, isHierarchyRoot(filepath.Join(t.TempDir(), "missing")))
	})
	t.Run("directory that is not a hierarchy root", func(t *testing.T) {
		require.False(t, isHierarchyRoot(t.TempDir()))
	})
	t.Run("root of another filesystem", func(t *testing.T) {
		// The root of procfs has inode 1 too.
		var st unix.Stat_t
		if err := unix.Stat("/proc", &st); err != nil || st.Ino != 1 {
			t.Skip("/proc is not a procfs root with inode 1")
		}
		require.False(t, isHierarchyRoot("/proc"))
	})
}

func TestSameMount(t *testing.T) {
	t.Run("one mount", func(t *testing.T) {
		dir := t.TempDir()
		var stx unix.Statx_t
		if err := unix.Statx(unix.AT_FDCWD, dir, 0, unix.STATX_MNT_ID, &stx); err != nil || stx.Mask&unix.STATX_MNT_ID == 0 {
			t.Skip("the kernel does not report STATX_MNT_ID")
		}
		sub := filepath.Join(dir, "sub")
		require.NoError(t, os.Mkdir(sub, 0o755))
		require.True(t, sameMount(dir, sub))
	})
	t.Run("two mounts", func(t *testing.T) {
		require.False(t, sameMount("/proc", t.TempDir()))
	})
	t.Run("unreadable path", func(t *testing.T) {
		dir := t.TempDir()
		require.False(t, sameMount(dir, filepath.Join(dir, "missing")))
	})
}

// v2Fixture fakes /proc and a cgroup v2 mount with domain, threaded and v1-named
// directories, and returns the CGroupFS, the mount and the fake /proc.
func v2Fixture(t *testing.T) (*CGroupFS, string, string) {
	root := t.TempDir()
	proc := filepath.Join(root, "proc")
	kernel.WithFakeProcFS(t, proc)
	mount := filepath.Join(root, "cgroup")
	for path, kind := range map[string]string{
		"a": "domain", "a/c": "domain", "b": "domain", "t": "domain threaded",
		"t/t1": "threaded", "t/t1/t2": "threaded", "memory/x": "domain",
	} {
		writeFile(t, filepath.Join(mount, path, "cgroup.type"), kind+"\n")
	}
	return &CGroupFS{cGroupMountPoints: []string{mount}}, mount, proc
}

func TestCheckPidExistsV2(t *testing.T) {
	cfs, mount, proc := v2Fixture(t)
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
		{"child domain is not its parent", "a", "100", "S", "1", "0::/a/c\n", false},
		{"threaded child is not its threaded parent", "t/t1", "90", "S", "2", "0::/t/t1/t2\n", false},
		{"leader in domain threaded root", "t", "100", "S", "1", "0::/t\n", true},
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
	t.Run("reaped between reads", func(t *testing.T) {
		writeFile(t, StatusPath(104), "State:\tS\nTgid:\t104\nThreads:\t1\n")
		got, err := cfs.checkPidExists(filepath.Join(mount, "a"), 104)
		require.NoError(t, err)
		require.False(t, got)
	})
	t.Run("status without Tgid", func(t *testing.T) {
		writeFile(t, StatusPath(105), "State:\tS\nThreads:\t1\n")
		writeFile(t, CgroupTaskPath(105, 105), "0::/a\n")
		_, err := cfs.checkPidExists(filepath.Join(mount, "a"), 105)
		require.Error(t, err)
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
