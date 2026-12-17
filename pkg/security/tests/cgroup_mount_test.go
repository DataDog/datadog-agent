// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux && functionaltests

// Package tests holds tests related files
package tests

import (
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/DataDog/datadog-agent/pkg/security/utils"
)

// These variables are set when the test binary runs again in its own mount and
// cgroup namespaces.
const (
	// cgroupMountLayoutEnv names the mount layout that run builds.
	cgroupMountLayoutEnv = "CWS_CGROUP_MOUNT_LAYOUT"
	// cgroupMountTaskEnv holds the pid of the task whose cgroup that run finds.
	cgroupMountTaskEnv = "CWS_CGROUP_MOUNT_TASK"
	// cgroupMountParentEnv names the host cgroup, below the root, that holds the
	// test's cgroups.
	cgroupMountParentEnv = "CWS_CGROUP_MOUNT_PARENT"
)

// TestCGroupHierarchyRootMount checks, in a cgroup namespace, that a path with a
// leading /.. is resolved from /proc only when the agent's mount is the root of the
// host's cgroup v2 hierarchy and holds the agent's own cgroup.
func TestCGroupHierarchyRootMount(t *testing.T) {
	if layout := os.Getenv(cgroupMountLayoutEnv); layout != "" {
		checkCGroupMountLayout(t, layout)
		return
	}
	if testEnvironment == DockerEnvironment {
		t.Skip("skipping cgroup mount test in docker")
	}
	SkipIfNotAvailable(t)
	if !utils.IsPureCGroupV2Available() {
		t.Skip("cgroup v2 unified hierarchy not available")
	}
	var stx unix.Statx_t
	if err := unix.Statx(unix.AT_FDCWD, "/sys/fs/cgroup", 0, unix.STATX_MNT_ID, &stx); err != nil || stx.Mask&unix.STATX_MNT_ID == 0 {
		t.Skip("the kernel does not report STATX_MNT_ID")
	}
	if _, err := os.Stat("/sys/fs/cgroup/user.slice"); err != nil {
		t.Skip("no user.slice cgroup to stack a mount on")
	}
	require.True(t, utils.IsHierarchyRoot("/sys/fs/cgroup"))

	// The test cgroups sort after user.slice, so that a walk of a bind of the host's
	// root reaches a mount stacked on user.slice before the agent's own cgroup.
	parent := "/sys/fs/cgroup/zz-cws-hierarchy-root"
	removeLeftoverCGroup(t, parent)
	require.NoError(t, os.MkdirAll(parent, 0o755))
	t.Cleanup(func() { _ = os.Remove(parent) })
	cgroupFD := func(name string) int {
		dir := filepath.Join(parent, name)
		require.NoError(t, os.MkdirAll(dir, 0o755))
		t.Cleanup(func() { _ = os.Remove(dir) })
		f, err := os.Open(dir)
		require.NoError(t, err)
		t.Cleanup(func() { _ = f.Close() })
		return int(f.Fd())
	}
	sleep := func(name string) int {
		cmd := exec.Command("sleep", "30")
		cmd.SysProcAttr = &syscall.SysProcAttr{UseCgroupFD: true, CgroupFD: cgroupFD(name)}
		require.NoError(t, cmd.Start())
		t.Cleanup(func() {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		})
		return cmd.Process.Pid
	}
	nsFD := cgroupFD("ns")
	// ns/z is the agent's child z; the task is in the host cgroup cgroup/z.
	cgroupFD("ns/z")
	cgroupFD("cgroup")
	unifiedTask, userSliceTask, cgroupZTask := sleep("unified"), sleep("user.slice"), sleep("cgroup/z")

	executable, err := os.Executable()
	require.NoError(t, err)
	for _, tc := range []struct {
		name, layout string
		task         int
	}{
		{"namespace mount", "namespace", cgroupZTask},
		{"tmpfs holding a namespace mount", "tmpfs", unifiedTask},
		{"namespace mount stacked on a host root bind", "stacked", userSliceTask},
		{"host root bind", "bind", userSliceTask},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.Command(executable, "-test.run", "^TestCGroupHierarchyRootMount$", "-expedite-rcu=false")
			cmd.Env = append(os.Environ(),
				cgroupMountLayoutEnv+"="+tc.layout,
				cgroupMountTaskEnv+"="+strconv.Itoa(tc.task),
				cgroupMountParentEnv+"="+filepath.Base(parent),
				"HOST_SYS="+filepath.Join(t.TempDir(), "sys"))
			cmd.SysProcAttr = &syscall.SysProcAttr{Cloneflags: unix.CLONE_NEWNS | unix.CLONE_NEWCGROUP, UseCgroupFD: true, CgroupFD: nsFD}
			out, err := cmd.CombinedOutput()
			require.NoError(t, err, string(out))
			require.Contains(t, string(out), "cgroup mount layout "+tc.layout+" checked", string(out))
		})
	}
}

// removeLeftoverCGroup removes the cgroup tree at dir that a killed run of this test
// left behind, after it kills the processes in that tree.
func removeLeftoverCGroup(t *testing.T, dir string) {
	if _, err := os.Stat(dir); err != nil {
		require.ErrorIs(t, err, os.ErrNotExist)
		return
	}
	t.Logf("removing %s, left by an earlier run", dir)
	var dirs []string
	require.NoError(t, filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			dirs = append(dirs, path)
		}
		return err
	}))
	// Deepest first, so that each directory is empty when it is removed.
	slices.Reverse(dirs)
	// thaw is the cgroup.freeze file to write 0 to if the removal does not finish, so
	// that a failure leaves no process of the tree frozen.
	thaw := ""
	defer func() {
		if thaw != "" {
			_ = os.WriteFile(thaw, []byte("0"), 0o644)
		}
	}()
	kill := filepath.Join(dir, "cgroup.kill")
	if _, err := os.Stat(kill); err == nil {
		require.NoError(t, os.WriteFile(kill, []byte("1"), 0o644))
	} else {
		// cgroup.kill exists from Linux 5.14. Before it, freeze the tree, so that no
		// process in it can exit and free its pid, then kill each process it lists: a
		// frozen task still dies on SIGKILL.
		require.ErrorIs(t, err, os.ErrNotExist)
		freeze := filepath.Join(dir, "cgroup.freeze")
		_, err := os.Stat(freeze)
		require.NoError(t, err, "no cgroup.kill or cgroup.freeze to stop the processes in %s", dir)
		t.Logf("%s has no cgroup.kill, freezing it and killing each process in it", dir)
		thaw = freeze
		require.NoError(t, os.WriteFile(freeze, []byte("1"), 0o644))
		waitCGroupEvent(t, dir, "frozen 1")
		for _, d := range dirs {
			procs, err := os.ReadFile(filepath.Join(d, "cgroup.procs"))
			require.NoError(t, err)
			for _, field := range strings.Fields(string(procs)) {
				pid, err := strconv.Atoi(field)
				require.NoError(t, err)
				// A task outside this pid namespace reads as 0, and kill(0) would signal
				// the test's own process group.
				if pid <= 0 {
					continue
				}
				require.NoError(t, unix.Kill(pid, unix.SIGKILL))
			}
		}
	}
	waitCGroupEvent(t, dir, "populated 0")
	for _, d := range dirs {
		require.NoError(t, os.Remove(d))
	}
	thaw = ""
}

// waitCGroupEvent waits until the cgroup.events file of dir holds line.
func waitCGroupEvent(t *testing.T, dir, line string) {
	require.Eventually(t, func() bool {
		events, err := os.ReadFile(filepath.Join(dir, "cgroup.events"))
		return err == nil && slices.Contains(strings.Split(string(events), "\n"), line)
	}, 10*time.Second, 10*time.Millisecond, "%s/cgroup.events never held %q", dir, line)
}

// checkCGroupMountLayout builds layout under HOST_SYS, in the mount namespace of
// this run, and checks how the agent's cgroup detection reads it. This run is at the
// root of its cgroup namespace, the test's ns cgroup.
func checkCGroupMountLayout(t *testing.T, layout string) {
	// Keep the mounts below out of the test's mount namespace.
	require.NoError(t, unix.Mount("", "/", "", unix.MS_REC|unix.MS_PRIVATE, ""))
	mount := filepath.Join(os.Getenv("HOST_SYS"), "fs", "cgroup")
	require.NoError(t, os.MkdirAll(mount, 0o755))
	task, err := strconv.Atoi(os.Getenv(cgroupMountTaskEnv))
	require.NoError(t, err)
	parent := os.Getenv(cgroupMountParentEnv)

	var wantRoot, taskCGroup, wantPath string
	var wantHostRootMount bool
	var wantErr error
	switch layout {
	case "namespace":
		// A cgroup2 mount made in this namespace, so rooted at this run's cgroup: the
		// task's cgroup/z joins to the agent's child z.
		require.NoError(t, unix.Mount("cgroup2", mount, "cgroup2", 0, ""))
		wantRoot, taskCGroup = mount, "cgroup/z"
		wantHostRootMount, wantPath, wantErr = false, "", os.ErrNotExist
	case "tmpfs":
		// A tmpfs holding a cgroup2 mount made in this namespace.
		unified := filepath.Join(mount, "unified")
		require.NoError(t, unix.Mount("tmpfs", mount, "tmpfs", 0, ""))
		require.NoError(t, os.Mkdir(unified, 0o755))
		require.NoError(t, unix.Mount("cgroup2", unified, "cgroup2", 0, ""))
		wantRoot, taskCGroup = unified, "unified"
		wantHostRootMount, wantPath, wantErr = false, "", os.ErrNotExist
	case "stacked":
		// A bind of the host's root, with a cgroup2 mount made in this namespace
		// stacked on its user.slice.
		require.NoError(t, unix.Mount("/sys/fs/cgroup", mount, "", unix.MS_BIND, ""))
		require.NoError(t, unix.Mount("cgroup2", filepath.Join(mount, "user.slice"), "cgroup2", 0, ""))
		wantRoot, taskCGroup = filepath.Join(mount, "user.slice"), "user.slice"
		wantHostRootMount, wantPath, wantErr = false, "", os.ErrNotExist
	case "bind":
		// A bind of the host's root, which holds this run's own cgroup.
		require.NoError(t, unix.Mount("/sys/fs/cgroup", mount, "", unix.MS_BIND, ""))
		wantRoot, taskCGroup = filepath.Join(mount, parent, "ns"), "user.slice"
		wantHostRootMount, wantPath, wantErr = true, filepath.Join(mount, parent, "user.slice"), nil
	default:
		t.Fatalf("unknown cgroup mount layout %q", layout)
	}
	line, err := os.ReadFile(fmt.Sprintf("/proc/%d/cgroup", task))
	require.NoError(t, err)
	require.Equal(t, "0::/../"+taskCGroup+"\n", string(line))

	cfs := utils.DefaultCGroupFS()
	require.Equal(t, wantRoot, cfs.GetRootCGroupPath())
	require.Equal(t, wantHostRootMount, cfs.HostRootMount())
	_, _, path, err := cfs.FindCGroupContext(uint32(task), uint32(task))
	require.ErrorIs(t, err, wantErr)
	require.Equal(t, wantPath, path)
	fmt.Printf("cgroup mount layout %s checked\n", layout)
}
