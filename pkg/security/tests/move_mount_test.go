// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux && functionaltests

// Package tests holds tests related files
package tests

import (
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	sprobe "github.com/DataDog/datadog-agent/pkg/security/probe"
	"github.com/DataDog/datadog-agent/pkg/security/tests/testutils"

	"golang.org/x/sys/unix"

	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
)

func TestMoveMount(t *testing.T) {
	SkipIfNotAvailable(t)

	if ebpfLessEnabled {
		t.Skip("not supported in ebpfless mode")
	}

	if !testutils.SyscallExists(unix.SYS_MOVE_MOUNT) {
		t.Skip("move_mount syscall is not supported on this platform")
	}

	mountDir := t.TempDir()
	fsmountfd := 0
	// Create a temporary mount
	fdTmp, err := TmpMountAt(mountDir)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(fdTmp)
	defer func() {
		if err := unix.Unmount(mountDir, unix.MNT_DETACH); err != nil {
			t.Logf("Failed to unmount %s: %v", mountDir, err)
		}
	}()

	// Make this mount private, so that the second mount doesn't propagate to all namespaces
	err = unix.Mount("", mountDir, "", unix.MS_REC|unix.MS_PRIVATE, "")
	if err != nil {
		t.Fatal(err)
	}

	submountDir := mountDir + "/subdir"
	err = os.Mkdir(submountDir, 0o777)
	if err != nil {
		t.Fatal(fmt.Errorf("error making directory: %w", err))
	}

	openfd, err := unix.Fsopen("tmpfs", unix.FSOPEN_CLOEXEC)
	if err != nil {
		t.Fatal("fsopen error %w", err)
	}
	defer unix.Close(openfd)

	_ = fsconfigStr(openfd, unix.FSCONFIG_SET_STRING, "source", "tmpfs", 0)
	_ = fsconfigStr(openfd, unix.FSCONFIG_SET_STRING, "size", "1M", 0)
	_ = fsconfig(openfd, unix.FSCONFIG_CMD_CREATE, nil, nil, 0)
	fsmountfd, err = unix.Fsmount(openfd, unix.FSMOUNT_CLOEXEC, 0)
	if err != nil {
		t.Fatal(fmt.Errorf("fsmount error %w", err))
	}
	defer unix.Close(fsmountfd)

	test, err := newTestModule(t, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer test.CloseTest()

	submountMoved := false
	defer func() {
		if submountMoved {
			if err := unix.Unmount(submountDir, unix.MNT_DETACH); err != nil {
				t.Logf("Failed to unmount %s: %v", submountDir, err)
			}
		}
	}()

	t.Run("move-detached-no-propagation", func(t *testing.T) {
		err = test.GetProbeEvent(t.Context(), func() error {
			err = unix.MoveMount(fsmountfd, "", unix.AT_FDCWD, submountDir, unix.MOVE_MOUNT_F_EMPTY_PATH)
			if err != nil {
				t.Fatal("Could not move mount: ", err)
				return err
			}
			submountMoved = true

			return nil
		}, func(event *model.Event) bool {
			if event.GetType() != "move_mount" || event.ProcessContext.Pid != testSuitePid {
				return false
			}
			p, ok := test.probe.PlatformProbe.(*sprobe.EBPFProbe)
			if !ok {
				return false
			}
			mountPtr, _, _, err := p.Resolvers.MountResolver.ResolveMount(event.Mount.MountID, 0)
			if assert.NoError(t, err) && assert.NotNil(t, mountPtr) {
				assert.Equal(t, submountDir, mountPtr.Path, "Wrong mountpoint path")
			}
			assert.NotEqual(t, 0, event.Mount.NamespaceInode, "Namespace inode not captured")
			return true
		}, 10*time.Second, model.FileMoveMountEventType)

		if err != nil {
			t.Fatal("Test timeout without any event")
		}
	})
}

type MountEnvironment struct {
	fsmountfd      int
	tounmount      []string
	mountDir       string
	submountDirSrc string
	submountDirDst string
}

func newTestEnvironment(private bool, mountDir string) (env *MountEnvironment, retErr error) {
	r := MountEnvironment{}

	// Prepare the source directory:
	r.mountDir = mountDir

	fd, err := TmpMountAt(mountDir)
	if err != nil {
		return nil, err
	}
	unix.Close(fd)
	r.tounmount = []string{mountDir}
	defer func() {
		if retErr != nil {
			r.UnmountAll()
		}
	}()

	if private {
		// Make this mount private, so that the second mount doesn't propagate to all namespaces
		err := unix.Mount("", mountDir, "", unix.MS_REC|unix.MS_PRIVATE, "")
		if err != nil {
			return nil, fmt.Errorf("could not mount: %w", err)
		}
	}

	r.submountDirSrc = mountDir + "/src"
	err = os.Mkdir(r.submountDirSrc, 0o777)
	if err != nil {
		return nil, fmt.Errorf("error making directory: %w", err)
	}

	r.submountDirDst = mountDir + "/dst"
	err = os.Mkdir(r.submountDirDst, 0o777)
	if err != nil {
		return nil, fmt.Errorf("error making directory: %w", err)
	}

	// Mount the following directory struct in /tmp:
	// + /tmp/<tmpdir>        (tmpfs, 1MB)
	// |-- /tmp/<tmpdir>/tmp1 (tmpfs, 1MB)
	// |-- /tmp/<tmpdir>/tmp2 (tmpfs, 1MB)
	// In which `tmp1` and `tmp2` are have 001 as the parent mount
	// This is using the new mount api, but could have been accomplished with the mount() syscall too
	// because this isn't the part that we're testing
	mountIDsToPath := make(map[uint32]string)

	r.tounmount = append(r.tounmount, r.submountDirSrc)

	r.fsmountfd, err = TmpMountAt(r.submountDirSrc)
	if err != nil {
		// Syscall not available in this kernel
		return nil, err
	}

	id, err := getMountID(r.submountDirSrc)
	if err != nil {
		return nil, err
	}

	mountIDsToPath[id] = "/"

	mountSubDir := func(subdir string) error {
		fullpath := r.submountDirSrc + "/" + subdir
		err = os.Mkdir(fullpath, 0755)

		r.tounmount = append(r.tounmount, fullpath)

		if err != nil {
			return err
		}
		fd2, err := TmpMountAt(fullpath)
		if err != nil {
			return err
		}
		unix.Close(fd2)

		id, err := getMountID(fullpath)
		if err != nil {
			return err
		}

		mountIDsToPath[id] = "/" + subdir
		return nil
	}

	if err := mountSubDir("tmp1"); err != nil {
		return nil, err
	}
	if err := mountSubDir("tmp2"); err != nil {
		return nil, err
	}

	return &r, nil
}

func (r *MountEnvironment) UnmountAll() {
	for _, v := range slices.Backward(r.tounmount) {
		unix.Unmount(v, syscall.MNT_DETACH)
	}
	if r.fsmountfd > 0 {
		unix.Close(r.fsmountfd)
	}
}

func TestMoveMountRecursiveNoPropagation(t *testing.T) {
	SkipIfNotAvailable(t)

	if ebpfLessEnabled {
		t.Skip("not supported in ebpfless mode")
	}

	if !testutils.SyscallExists(unix.SYS_MOVE_MOUNT) {
		t.Skip("move_mount syscall is not supported on this platform")
	}

	te, err := newTestEnvironment(true, t.TempDir())
	if err != nil {
		t.Fatal("Error creating new test environment", err)
	}
	defer te.UnmountAll()

	test, err := newTestModule(t, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer test.CloseTest()

	t.Run("moved-attached-recursive-no-propagation", func(t *testing.T) {
		err = test.GetProbeEvent(t.Context(), func() error {
			err = unix.MoveMount(te.fsmountfd, "", unix.AT_FDCWD, te.submountDirDst, unix.MOVE_MOUNT_F_EMPTY_PATH)
			if err == nil {
				for i := 0; i != len(te.tounmount); i++ {
					te.tounmount[i] = strings.Replace(te.tounmount[i], te.submountDirSrc, te.submountDirDst, 1)
				}
			}
			return nil
		}, func(event *model.Event) bool {
			if event.GetType() != "move_mount" {
				return false
			}
			p, ok := test.probe.PlatformProbe.(*sprobe.EBPFProbe)
			if !ok {
				return false
			}
			mount, _, _, err := p.Resolvers.MountResolver.ResolveMount(event.Mount.MountID, 0)
			if assert.NoError(t, err, "Error resolving mount") && assert.NotNil(t, mount) {
				assert.Equal(t, 2, len(mount.Children), "Wrong number of child mounts")
				for _, childMountID := range mount.Children {
					child, _, _, err := p.Resolvers.MountResolver.ResolveMount(childMountID, 0)
					if assert.NoError(t, err, "Error resolving child mount") && assert.NotNil(t, child) {
						assert.True(t, strings.HasPrefix(child.Path, te.submountDirDst), "Path wasn't updated")
					}
				}
			}
			assert.NotEqual(t, 0, event.Mount.NamespaceInode, "Namespace inode not captured")

			return true
		}, 10*time.Second, model.FileMoveMountEventType)

		if err != nil {
			t.Fatal("Test timeout without any event")
		}
	})
}

func TestMoveMountRecursivePropagation(t *testing.T) {
	SkipIfNotAvailable(t)

	if ebpfLessEnabled {
		t.Skip("not supported in ebpfless mode")
	}

	// Docker messes up with the propagation
	if testEnvironment == DockerEnvironment {
		t.Skip("Skip test in Docker environment")
	}

	if !testutils.SyscallExists(unix.SYS_MOVE_MOUNT) {
		t.Skip("move_mount syscall is not supported on this platform")
	}

	test, err := newTestModule(t, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer test.CloseTest()

	t.Run("moved-recursive-with-propagation", func(t *testing.T) {
		// allMounts is written from the probe event handler goroutine and read
		// from the test goroutine after GetProbeEvent returns. GetProbeEvent
		// does not wait for in-flight callbacks on timeout, so we need our own
		// synchronization to avoid a data race.
		var allMountsMu sync.Mutex
		allMounts := map[uint32]uint32{}

		te, err := newTestEnvironment(false, t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		defer te.UnmountAll()

		fd := -1
		defer func() {
			if fd >= 0 {
				unix.Close(fd)
			}
		}()

		var openTreeMu sync.Mutex
		openTreeMounts := make(map[uint32]struct{})
		var lastOpenTreeTimestamp uint64
		err = test.GetProbeEvent(t.Context(), func() error {
			var openErr error
			fd, openErr = unix.OpenTree(0, te.submountDirSrc, unix.OPEN_TREE_CLONE|unix.AT_RECURSIVE)
			return openErr
		}, func(event *model.Event) bool {
			if event.GetType() != "mount" || event.Mount.Origin != model.MountOriginOpenTree || event.ProcessContext.Pid != testSuitePid {
				return false
			}
			openTreeMu.Lock()
			defer openTreeMu.Unlock()
			openTreeMounts[event.Mount.MountID] = struct{}{}
			if event.TimestampRaw > lastOpenTreeTimestamp {
				lastOpenTreeTimestamp = event.TimestampRaw
			}
			return len(openTreeMounts) == 3
		}, 10*time.Second, model.FileMountEventType)
		if err != nil {
			t.Fatalf("failed waiting for open_tree clone events: %v", err)
		}

		openTreeMu.Lock()
		minMoveTimestamp := lastOpenTreeTimestamp
		openTreeMu.Unlock()

		err = test.GetProbeEvent(t.Context(), func() error {
			err = unix.MoveMount(fd, "", unix.AT_FDCWD, te.submountDirDst, unix.MOVE_MOUNT_F_EMPTY_PATH)

			if err != nil {
				t.Fatal("Err moving mount:", err)
			}
			if err == nil {
				for i := 0; i != len(te.tounmount); i++ {
					te.tounmount[i] = strings.Replace(te.tounmount[i], te.submountDirSrc, te.submountDirDst, 1)
				}
			}
			return nil
		}, func(event *model.Event) bool {
			if event.GetType() != "move_mount" || event.Mount.FSType != "tmpfs" || event.ProcessContext.Pid != testSuitePid || event.TimestampRaw < minMoveTimestamp {
				return false
			}
			assert.NotEqual(t, 0, event.Mount.NamespaceInode, "Namespace inode not captured")
			allMountsMu.Lock()
			allMounts[event.Mount.MountID]++
			allMountsMu.Unlock()
			return false
		}, 5*time.Second, model.FileMoveMountEventType)

		allMountsMu.Lock()
		assert.GreaterOrEqual(t, len(allMounts), 3, "Not all mount events were obtained")
		mountIDs := make([]uint32, 0, len(allMounts))
		for id := range allMounts {
			mountIDs = append(mountIDs, id)
		}
		allMountsMu.Unlock()

		p, _ := test.probe.PlatformProbe.(*sprobe.EBPFProbe)
		for _, i := range mountIDs {
			path, _, _, _ := p.Resolvers.MountResolver.ResolveMountPath(i, 0)

			if len(path) == 0 || !strings.Contains(path, "tmp1") && !strings.Contains(path, "tmp2") {
				// Some paths aren't being fully resolved due to missing mounts in the chain
				// Need to figure out what are these mount points and why they aren't to be found anywhere
				continue
			}

			assert.True(t, strings.Contains(path, te.submountDirDst), fmt.Sprintf("Path %s wasn't moved. Destination=%s", path, te.submountDirDst))
		}
	})
}
