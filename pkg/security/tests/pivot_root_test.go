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
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"golang.org/x/sys/unix"

	sprobe "github.com/DataDog/datadog-agent/pkg/security/probe"
	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
	"github.com/DataDog/datadog-agent/pkg/security/secl/rules"
	"github.com/DataDog/datadog-agent/pkg/security/utils"
)

func TestPivotRoot(t *testing.T) {
	SkipIfNotAvailable(t)

	if ebpfLessEnabled {
		t.Skip("not supported in ebpfless mode")
	}

	if testEnvironment == DockerEnvironment {
		t.Skip("pivot_root test cannot run in Docker environment")
	}

	const testTargetFileName = "registry.json.tmp1436701283"

	ruleDefs := []*rules.RuleDefinition{{
		ID:         "test_pivot_root_recycled_mount_open",
		Expression: fmt.Sprintf("open.file.name == %q", testTargetFileName),
	}}

	test, err := newTestModule(t, nil, ruleDefs)
	if err != nil {
		t.Fatal(err)
	}
	defer test.CloseTest()

	tmpDir := t.TempDir()
	newRoot := filepath.Join(tmpDir, "newroot")
	putOld := filepath.Join(newRoot, "old")

	if err := os.MkdirAll(newRoot, 0o755); err != nil {
		t.Fatal(err)
	}

	if err := unix.Mount("tmpfs", newRoot, "tmpfs", 0, "size=1M"); err != nil {
		t.Fatalf("failed to mount tmpfs at new root: %v", err)
	}
	defer unix.Unmount(newRoot, unix.MNT_DETACH)

	if err := os.MkdirAll(putOld, 0o755); err != nil {
		t.Fatal(err)
	}

	test.DrainProbeEvents()

	t.Run("pivot-root-generates-pivot-root-events", func(t *testing.T) {
		var eventCount atomic.Int32

		err = test.GetProbeEvent(t.Context(), func() error {
			return utils.RunOnDisposableOSThread(func() error {
				if err := unix.Unshare(unix.CLONE_NEWNS); err != nil {
					return fmt.Errorf("unshare: %w", err)
				}

				if err := unix.Mount("", "/", "", unix.MS_REC|unix.MS_PRIVATE, ""); err != nil {
					return fmt.Errorf("make mounts private: %w", err)
				}

				if err := unix.PivotRoot(newRoot, putOld); err != nil {
					return fmt.Errorf("pivot_root: %w", err)
				}

				unix.Unmount("/old", unix.MNT_DETACH)
				return nil
			})
		}, func(event *model.Event) bool {
			if event.GetType() != "pivot_root" {
				return false
			}

			if event.ProcessContext.Pid != testSuitePid {
				return false
			}

			if p, ok := test.probe.PlatformProbe.(*sprobe.EBPFProbe); ok {
				mount, _, _, err := p.Resolvers.MountResolver.ResolveMount(event.Mount.MountID, 0)
				if err == nil && mount != nil {
					t.Logf("pivot_root event: mount_id=%d parent_mount_id=%d mountpoint=%q path=%q fstype=%s",
						event.Mount.MountID, mount.ParentPathKey.MountID, mount.MountPointStr, mount.Path, event.Mount.FSType)
					assert.NotEmpty(t, mount.Path, "pivoted mount path should be populated")
				}
			}

			assert.NotEqual(t, uint32(0), event.Mount.MountID, "mount ID should be non-zero")

			count := eventCount.Add(1)
			// pivot_root internally calls attach_mnt twice, producing 2 events
			return count >= 2
		}, 10*time.Second, model.PivotRootEventType)

		if err != nil {
			t.Error("timeout waiting for pivot_root events")
		}
		assert.GreaterOrEqual(t, eventCount.Load(), int32(2),
			"pivot_root should produce at least 2 pivot_root events")
	})

	t.Run("recycled-parent-mount-id-via-real-syscalls", func(t *testing.T) {
		parentDir := filepath.Join(tmpDir, "parent-mnt")
		bindTarget := filepath.Join(tmpDir, "etc-passwd")
		if err := os.MkdirAll(parentDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(bindTarget, []byte(""), 0o644); err != nil {
			t.Fatal(err)
		}

		// 1. Mount parent tmpfs (gets MountID = M_parent) and wait for its mount event.
		var parentMountID uint32
		if err := test.GetProbeEvent(t.Context(), func() error {
			if err := unix.Mount("tmpfs", parentDir, "tmpfs", 0, "size=1M"); err != nil {
				return err
			}
			var err error
			parentMountID, err = getMountID(parentDir)
			return err
		}, func(event *model.Event) bool {
			return event.GetEventType() == model.FileMountEventType && event.Mount.MountID == parentMountID
		}, 5*time.Second, model.FileMountEventType); err != nil {
			t.Fatalf("failed to mount parent tmpfs: %v", err)
		}

		// 2. Mount child tmpfs at parentDir/opt/datadog-agent/run (gets MountID = M_child, parent = M_parent)
		childDir := filepath.Join(parentDir, "opt", "datadog-agent", "run")
		if err := os.MkdirAll(childDir, 0o755); err != nil {
			t.Fatal(err)
		}
		var childMountID uint32
		if err := test.GetProbeEvent(t.Context(), func() error {
			if err := unix.Mount("tmpfs", childDir, "tmpfs", 0, "size=1M"); err != nil {
				return err
			}
			var err error
			childMountID, err = getMountID(childDir)
			return err
		}, func(event *model.Event) bool {
			return event.GetEventType() == model.FileMountEventType && event.Mount.MountID == childMountID
		}, 5*time.Second, model.FileMountEventType); err != nil {
			t.Fatalf("failed to mount child tmpfs: %v", err)
		}

		// Hold an open directory FD on M_child so M_child stays alive when parentDir is lazy-unmounted.
		childDirFD, err := unix.Open(childDir, unix.O_RDONLY|unix.O_DIRECTORY, 0)
		if err != nil {
			t.Fatalf("open childDir failed: %v", err)
		}
		defer unix.Close(childDirFD)

		// 3. Lazy-unmount parentDir (MNT_DETACH): M_parent has no open FDs so the kernel frees M_parent's
		// 32-bit MountID immediately, while M_child stays alive because childDirFD is still open.
		if err := test.GetProbeEvent(t.Context(), func() error {
			return unix.Unmount(parentDir, unix.MNT_DETACH)
		}, func(event *model.Event) bool {
			return event.GetEventType() == model.FileUmountEventType && event.Umount.MountID == parentMountID
		}, 5*time.Second, model.FileUmountEventType); err != nil {
			t.Fatalf("lazy unmount parentDir failed: %v", err)
		}

		// 4. Bind-mount /etc/passwd onto bindTarget; kernel IDA reuses the lowest free MountID (M_parent).
		var bindMountID uint32
		if err := test.GetProbeEvent(t.Context(), func() error {
			if err := unix.Mount("/etc/passwd", bindTarget, "", unix.MS_BIND, ""); err != nil {
				return err
			}
			var err error
			bindMountID, err = getMountID(bindTarget)
			return err
		}, func(event *model.Event) bool {
			return event.GetEventType() == model.FileMountEventType && event.Mount.MountID == bindMountID
		}, 5*time.Second, model.FileMountEventType); err != nil {
			t.Fatalf("bind mount /etc/passwd failed: %v", err)
		}
		defer unix.Unmount(bindTarget, unix.MNT_DETACH)
		t.Logf("M_parent=%d, M_child=%d, bind(/etc/passwd)=%d", parentMountID, childMountID, bindMountID)
		if bindMountID != parentMountID {
			t.Skipf("kernel did not recycle mount id %d (got %d); scenario not exercised", parentMountID, bindMountID)
		}

		// 5. Create and open registry.json.tmp1436701283 through childDirFD on M_child.
		var resolvedPath string
		var resolvedMountPath string
		var resolvedErr error
		err = test.GetProbeEvent(t.Context(), func() error {
			fd, err := unix.Openat(childDirFD, testTargetFileName, unix.O_CREAT|unix.O_RDWR, 0o644)
			if err != nil {
				return err
			}
			return unix.Close(fd)
		}, func(event *model.Event) bool {
			if event.GetType() != "open" || event.Open.File.MountID != childMountID || event.ProcessContext.Pid != testSuitePid {
				return false
			}
			p := event.FieldHandlers.ResolveFilePath(event, &event.Open.File)
			if !strings.HasSuffix(p, testTargetFileName) {
				return false
			}
			resolvedPath = p
			resolvedMountPath = event.Open.File.MountPath
			resolvedErr = event.Open.File.PathResolutionError
			return true
		}, 5*time.Second, model.FileOpenEventType)
		if err != nil {
			t.Fatalf("failed to get openat event: %v", err)
		}

		t.Logf("openat event on M_child=%d: file.mount_path=%q file.path=%q err=%v",
			childMountID, resolvedMountPath, resolvedPath, resolvedErr)
		assert.NoError(t, resolvedErr)
		assert.NotContains(t, resolvedPath, bindTarget, "recycled /etc/passwd bind mount must not be prepended to child mount path")
		assert.Equal(t, filepath.Join(childDir, testTargetFileName), resolvedPath)
		assert.Equal(t, childDir, resolvedMountPath)
	})

	t.Run("recycled-file-bind-mount-does-not-corrupt-file-path", func(t *testing.T) {
		mntDir := filepath.Join(tmpDir, "recycled-mnt")
		if err := os.MkdirAll(mntDir, 0o755); err != nil {
			t.Fatal(err)
		}
		var mountID uint32
		if err := test.GetProbeEvent(t.Context(), func() error {
			if err := unix.Mount("tmpfs", mntDir, "tmpfs", 0, "size=1M"); err != nil {
				return err
			}
			var err error
			mountID, err = getMountID(mntDir)
			return err
		}, func(event *model.Event) bool {
			return event.GetEventType() == model.FileMountEventType && event.Mount.MountID == mountID
		}, 5*time.Second, model.FileMountEventType); err != nil {
			t.Fatalf("failed to mount tmpfs: %v", err)
		}
		defer unix.Unmount(mntDir, unix.MNT_DETACH)

		targetDir := filepath.Join(mntDir, "opt", "datadog-agent", "run")
		if err := os.MkdirAll(targetDir, 0o755); err != nil {
			t.Fatal(err)
		}
		targetFile := filepath.Join(targetDir, testTargetFileName)

		p, ok := test.probe.PlatformProbe.(*sprobe.EBPFProbe)
		if !ok {
			t.Skip("not ebpf probe")
		}

		// Simulate a stale /etc/passwd regular-file bind mount from a previous container
		// still occupying the same 32-bit MountID in MountResolver.
		if err := p.Resolvers.MountResolver.Insert(model.Mount{
			MountID:        mountID,
			MountIDUnique:  999999999,
			NamespaceInode: 12345678,
			MountPointStr:  "/etc/passwd",
			Path:           "/etc/passwd",
			RootStr:        "/etc/passwd",
			FSType:         "ext4",
			Origin:         model.MountOriginProcfs,
			Visible:        true,
		}); err != nil {
			t.Fatal(err)
		}

		var resolvedPath string
		var resolvedMountPath string
		var resolvedErr error
		err := test.GetProbeEvent(t.Context(), func() error {
			f, err := os.OpenFile(targetFile, os.O_CREATE|os.O_RDWR, 0o644)
			if err != nil {
				return err
			}
			return f.Close()
		}, func(event *model.Event) bool {
			if event.GetType() != "open" || event.Open.File.MountID != mountID || event.ProcessContext.Pid != testSuitePid {
				return false
			}
			resolvedPath = event.FieldHandlers.ResolveFilePath(event, &event.Open.File)
			resolvedMountPath = event.Open.File.MountPath
			resolvedErr = event.Open.File.PathResolutionError
			return true
		}, 5*time.Second, model.FileOpenEventType)
		if err != nil {
			t.Fatalf("failed to get open event: %v", err)
		}

		t.Logf("open event on mount_id=%d: file.mount_path=%q file.path=%q err=%v (expected %q)",
			mountID, resolvedMountPath, resolvedPath, resolvedErr, targetFile)
		assert.NoError(t, resolvedErr)
		assert.Equal(t, targetFile, resolvedPath, "stale /etc/passwd mount should not corrupt file.path")
		assert.Equal(t, mntDir, resolvedMountPath, "stale /etc/passwd mount should be resynced to real mount path")
	})
}
