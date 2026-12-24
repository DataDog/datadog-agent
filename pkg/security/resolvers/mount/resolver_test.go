// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

// Package mount holds mount related files
package mount

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"testing/synctest"
	"time"
	"unsafe"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
	"github.com/DataDog/datadog-agent/pkg/util/kernel"
)

func TestMountResolver(t *testing.T) {
	// Prepare test cases
	type testCase struct {
		mountID           uint32
		device            uint32
		expectedMountPath string
		expectedError     error
	}
	type event struct {
		mount  *model.MountEvent
		umount *model.UmountEvent
	}
	type args struct {
		events []event
		cases  []testCase
	}
	tests := []struct {
		name string
		args args
	}{

		{
			"insert_root",
			args{
				[]event{
					{
						mount: &model.MountEvent{
							Mount: model.Mount{
								MountID: 27,
								Device:  1,
								ParentPathKey: model.PathKey{
									MountID: 1,
								},
								FSType:        "ext4",
								MountPointStr: "/",
								RootStr:       "",
							},
						},
					},
				},
				[]testCase{
					{
						27,
						1,
						"/",
						nil,
					},
				},
			},
		},
		{
			"insert_overlay",
			args{
				[]event{
					{
						mount: &model.MountEvent{
							Mount: model.Mount{
								MountID: 127,
								Device:  52,
								ParentPathKey: model.PathKey{
									MountID: 27,
								},
								FSType:        "overlay",
								MountPointStr: "/var/lib/docker/overlay2/f44b5a1fe134f57a31da79fa2e76ea09f8659a34edfa0fa2c3b4f52adbd91963/merged",
								RootStr:       "",
							},
						},
					},
				},
				[]testCase{
					{
						127,
						0,
						"/var/lib/docker/overlay2/f44b5a1fe134f57a31da79fa2e76ea09f8659a34edfa0fa2c3b4f52adbd91963/merged",
						nil,
					},
					{
						0,
						0,
						"",
						ErrMountUndefined,
					},
					{
						22,
						0,
						"",
						&ErrMountNotFound{MountID: 22},
					},
				},
			},
		},
		{
			"remove_overlay",
			args{
				[]event{
					{
						umount: &model.UmountEvent{
							MountID: 127,
						},
					},
				},
				[]testCase{
					{
						127,
						0,
						"",
						&ErrMountNotFound{MountID: 127},
					},
				},
			},
		},
		{
			"mount_points_lineage",
			args{
				[]event{
					{
						mount: &model.MountEvent{
							Mount: model.Mount{
								MountID: 27,
								Device:  1,
								ParentPathKey: model.PathKey{
									MountID: 1,
								},
								FSType:        "ext4",
								MountPointStr: "/",
								RootStr:       "",
							},
						},
					},
					{
						mount: &model.MountEvent{
							Mount: model.Mount{
								MountID: 22,
								Device:  21,
								ParentPathKey: model.PathKey{
									MountID: 27,
								},
								FSType:        "sysfs",
								MountPointStr: "/sys",
								RootStr:       "",
							},
						},
					},
					{
						mount: &model.MountEvent{
							Mount: model.Mount{
								MountID: 31,
								Device:  26,
								ParentPathKey: model.PathKey{
									MountID: 22,
								},
								FSType:        "tmpfs",
								MountPointStr: "/fs/cgroup",
								RootStr:       "",
							},
						},
					},
				},
				[]testCase{
					{
						27,
						0,
						"/",
						nil,
					},
					{
						22,
						0,
						"/sys",
						nil,
					},
					{
						31,
						0,
						"/sys/fs/cgroup",
						nil,
					},
				},
			},
		},
		{
			"container_creation",
			args{
				[]event{
					{
						mount: &model.MountEvent{
							Mount: model.Mount{
								MountID: 27,
								Device:  1,
								ParentPathKey: model.PathKey{
									MountID: 1,
								},
								FSType:        "ext4",
								MountPointStr: "/",
								RootStr:       "",
							},
						},
					},
					{
						mount: &model.MountEvent{
							Mount: model.Mount{
								MountID: 176,
								Device:  52,
								ParentPathKey: model.PathKey{
									MountID: 27,
								},
								FSType:        "overlay",
								MountPointStr: "/var/lib/docker/overlay2/f44b5a1fe134f57a31da79fa2e76ea09f8659a34edfa0fa2c3b4f52adbd91963/merged",
								RootStr:       "",
							},
						},
					},
					{
						mount: &model.MountEvent{
							Mount: model.Mount{
								MountID: 638,
								Device:  53,
								ParentPathKey: model.PathKey{
									MountID: 635,
								},
								FSType:        "bind",
								MountPointStr: "/",
								RootStr:       "",
							},
						},
					},
					{
						mount: &model.MountEvent{
							Mount: model.Mount{
								MountID: 639,
								Device:  54,
								ParentPathKey: model.PathKey{
									MountID: 638,
								},
								FSType:        "proc",
								MountPointStr: "proc",
								RootStr:       "",
							},
						},
					},
				},
				[]testCase{
					{
						639,
						0,
						"/proc",
						nil,
					},
				},
			},
		},
		{
			"identical_mountpoints",
			args{
				[]event{
					{
						mount: &model.MountEvent{
							Mount: model.Mount{
								MountID: 32,
								Device:  97,
								ParentPathKey: model.PathKey{
									MountID: 638,
								},
								MountPointStr: "/",
							},
						},
					},
					{
						mount: &model.MountEvent{
							Mount: model.Mount{
								MountID: 41,
								Device:  98,
								ParentPathKey: model.PathKey{
									MountID: 32,
								},
								MountPointStr: "/tmp",
							},
						},
					},
					{
						mount: &model.MountEvent{
							Mount: model.Mount{
								MountID: 42,
								Device:  99,
								ParentPathKey: model.PathKey{
									MountID: 41,
								},
								MountPointStr: "/tmp",
							},
						},
					},
				},
				[]testCase{
					{
						32,
						0,
						"/",
						nil,
					},
					{
						41,
						0,
						"/tmp",
						nil,
					},
					{
						42,
						0,
						"/tmp/tmp",
						nil,
					},
				},
			},
		},
	}

	var (
		pid uint32 = 1
	)

	// Create mount resolver
	mr, _ := NewResolver(nil, nil, ResolverOpts{})
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for _, evt := range tt.args.events {
				if evt.mount != nil {
					mr.insert(&evt.mount.Mount)
				}
				if evt.umount != nil {
					mount, _, _, err := mr.ResolveMount(evt.umount.MountID, pid)
					if err != nil {
						t.Fatal(err)
					}
					mr.delete(mount)
				}
			}

			for _, testC := range tt.args.cases {
				p, _, _, err := mr.ResolveMountPath(testC.mountID, pid)
				if err != nil {
					if testC.expectedError != nil {
						assert.Equal(t, testC.expectedError.Error(), err.Error())
					} else {
						t.Fatalf("case %v: %v", testC, err)
					}
					continue
				}
				assert.Equal(t, testC.expectedMountPath, p)
			}
		})
	}
}

func TestMountGetParentPath(t *testing.T) {
	mounts := map[uint32]*model.Mount{
		1: {
			MountID:       1,
			MountPointStr: "/",
		},
		2: {
			MountID: 2,
			ParentPathKey: model.PathKey{
				MountID: 1,
			},
			MountPointStr: "/a",
		},
		3: {
			MountID: 3,
			ParentPathKey: model.PathKey{
				MountID: 2,
			},
			MountPointStr: "/b",
		},
		4: {
			MountID: 4,
			ParentPathKey: model.PathKey{
				MountID: 3,
			},
			MountPointStr: "/c",
		},
	}

	// Create mount resolver
	mr, _ := NewResolver(nil, nil, ResolverOpts{})
	for _, m := range mounts {
		mr.mounts.Add(m.MountID, m)
	}

	parentPath, _, _, err := mr.getMountPath(4, 1)
	assert.NoError(t, err)
	assert.Equal(t, "/a/b/c", parentPath)
}

func TestMountLoop(t *testing.T) {
	mounts := map[uint32]*model.Mount{
		1: {
			MountID:       1,
			MountPointStr: "/",
		},
		2: {
			MountID: 2,
			ParentPathKey: model.PathKey{
				MountID: 4,
			},
			MountPointStr: "/a",
		},
		3: {
			MountID: 3,
			ParentPathKey: model.PathKey{
				MountID: 2,
			},
			MountPointStr: "/b",
		},
		4: {
			MountID: 4,
			ParentPathKey: model.PathKey{
				MountID: 3,
			},
			MountPointStr: "/c",
		},
	}

	// Create mount resolver
	mr, _ := NewResolver(nil, nil, ResolverOpts{})
	for _, m := range mounts {
		mr.mounts.Add(m.MountID, m)
	}

	parentPath, _, _, err := mr.getMountPath(3, 1)
	assert.Equal(t, ErrMountLoop, err)
	assert.Equal(t, "", parentPath)
}

func TestIterateNamespacePreservesPivotedContainerMounts(t *testing.T) {
	const (
		containerNs  = uint32(4026532200)
		containerPid = uint32(42)
		clonedNs     = uint32(4026532201)
		clonedPid    = uint32(43)
	)

	fakeProc := t.TempDir()
	origProcFSRoot := kernel.ProcFSRoot
	kernel.ProcFSRoot = func() string { return fakeProc }
	t.Cleanup(func() {
		kernel.ProcFSRoot = origProcFSRoot
	})

	writeFakeProcPid := func(t *testing.T, pid uint32, nsIno uint32, mountInfo string) {
		t.Helper()
		pidDir := filepath.Join(fakeProc, strconv.FormatUint(uint64(pid), 10))
		require.NoError(t, os.MkdirAll(filepath.Join(pidDir, "ns"), 0o755))
		require.NoError(t, os.Symlink(fmt.Sprintf("mnt:[%d]", nsIno), filepath.Join(pidDir, "ns", "mnt")))
		require.NoError(t, os.WriteFile(filepath.Join(pidDir, "mountinfo"), []byte(mountInfo), 0o644))
	}

	writeFakeProcPid(t, containerPid, containerNs, ""+
		"700 699 0:45 / / rw,relatime - overlay overlay rw\n"+
		"701 700 0:30 /@/tmp/test-dir /tmp/test-dir rw,relatime - btrfs /dev/sda1 rw,subvol=/@/tmp/test-dir\n")

	mr, err := NewResolver(nil, nil, ResolverOpts{UseProcFS: true})
	require.NoError(t, err)

	require.NoError(t, mr.Insert(model.Mount{
		MountID:        700,
		NamespaceInode: containerNs,
		FSType:         "overlay",
		MountPointStr:  "/",
		Path:           "/",
		RootStr:        "/",
		Origin:         model.MountOriginPivotRoot,
	}))
	require.NoError(t, mr.Insert(model.Mount{
		MountID:        701,
		NamespaceInode: containerNs,
		ParentPathKey:  model.PathKey{MountID: 700},
		FSType:         "btrfs",
		MountPointStr:  "/tmp/test-dir",
		RootStr:        "/test-dir",
		Origin:         model.MountOriginEvent,
	}))

	var visited []*model.Mount
	mr.IterateNamespace(containerNs, containerPid, func(m *model.Mount) {
		visited = append(visited, m)
	})
	assert.Len(t, visited, 2)

	rootPath, _, origin, err := mr.ResolveMountRoot(701, containerPid)
	require.NoError(t, err)
	assert.Equal(t, "/test-dir", rootPath)
	assert.Equal(t, model.MountOriginEvent, origin)

	writeFakeProcPid(t, clonedPid, clonedNs, ""+
		"499 1 8:1 / / rw,relatime - ext4 /dev/sda1 rw\n"+
		"500 499 0:25 / /dev/shm rw,relatime - tmpfs tmpfs rw\n"+
		"600 500 0:26 / /dev/shm rw,relatime - tmpfs tmpfs rw\n")

	require.NoError(t, mr.Insert(model.Mount{
		MountID:        600,
		NamespaceInode: clonedNs,
		ParentPathKey:  model.PathKey{MountID: 500},
		FSType:         "tmpfs",
		MountPointStr:  "/",
		RootStr:        "/",
		Origin:         model.MountOriginEvent,
	}))

	visited = nil
	mr.IterateNamespace(clonedNs, clonedPid, func(m *model.Mount) {
		visited = append(visited, m)
	})
	assert.Len(t, visited, 3)
}

func TestGetPidProcfsZombieLeaderFallback(t *testing.T) {
	const (
		zombieLeaderPid = uint32(100)
		workerTid       = uint32(101)
		expectedNs      = uint32(4026532351)
	)

	fakeProc := t.TempDir()
	leaderTaskDir := filepath.Join(fakeProc, strconv.FormatUint(uint64(zombieLeaderPid), 10), "task", strconv.FormatUint(uint64(zombieLeaderPid), 10))
	require.NoError(t, os.MkdirAll(leaderTaskDir, 0o755))

	workerTaskDir := filepath.Join(fakeProc, strconv.FormatUint(uint64(zombieLeaderPid), 10), "task", strconv.FormatUint(uint64(workerTid), 10))
	require.NoError(t, os.MkdirAll(filepath.Join(workerTaskDir, "ns"), 0o755))
	require.NoError(t, os.Symlink(fmt.Sprintf("mnt:[%d]", expectedNs), filepath.Join(workerTaskDir, "ns", "mnt")))
	require.NoError(t, os.WriteFile(filepath.Join(workerTaskDir, "mountinfo"), []byte("800 799 8:1 / / rw,relatime - ext4 /dev/sda1 rw\n"), 0o644))

	var mounts []*model.Mount
	err := GetPidProcfs(fakeProc, zombieLeaderPid, func(m *model.Mount) {
		mounts = append(mounts, m)
	})
	require.NoError(t, err)
	require.Len(t, mounts, 1)
	assert.Equal(t, uint32(800), mounts[0].MountID)
	assert.Equal(t, expectedNs, mounts[0].NamespaceInode)
}

func TestTrimMountRoot(t *testing.T) {
	tests := []struct {
		name string
		path string
		root string
		want string
	}{
		{
			name: "empty root",
			path: "/a/b",
			root: "",
			want: "/a/b",
		},
		{
			name: "slash root",
			path: "/a/b",
			root: "/",
			want: "/a/b",
		},
		{
			name: "same as mount root",
			path: "/a",
			root: "/a",
			want: "/",
		},
		{
			name: "same as mount root without leading slash",
			path: "a",
			root: "/a",
			want: "/",
		},
		{
			name: "nested under mount root",
			path: "/a/b",
			root: "/a",
			want: "b",
		},
		{
			name: "deeply nested under mount root",
			path: "/a/b/c",
			root: "/a/b",
			want: "c",
		},
		{
			name: "sibling with shared prefix",
			path: "/alphabet/b",
			root: "/a",
			want: "/alphabet/b",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, TrimMountRoot(tc.path, tc.root))
		})
	}
}

func TestInsertReusedMountIDDifferentUniqueID(t *testing.T) {
	mr, err := NewResolver(nil, nil, ResolverOpts{})
	require.NoError(t, err)

	require.NoError(t, mr.Insert(model.Mount{
		MountID:       1,
		MountPointStr: "/",
	}))
	require.NoError(t, mr.Insert(model.Mount{
		MountID:       42,
		MountIDUnique: 100,
		ParentPathKey: model.PathKey{MountID: 1},
		MountPointStr: "/old",
		Origin:        model.MountOriginEvent,
	}))
	require.NoError(t, mr.Insert(model.Mount{
		MountID:       43,
		MountIDUnique: 101,
		ParentPathKey: model.PathKey{MountID: 42},
		MountPointStr: "/sub",
		Origin:        model.MountOriginEvent,
	}))

	require.NoError(t, mr.Insert(model.Mount{
		MountID:       42,
		MountIDUnique: 200,
		ParentPathKey: model.PathKey{MountID: 1},
		MountPointStr: "/new",
		Origin:        model.MountOriginEvent,
	}))

	reused, _, _, err := mr.ResolveMount(42, 0)
	require.NoError(t, err)
	assert.Empty(t, reused.Children)

	p, _, _, err := mr.ResolveMountPath(42, 0)
	require.NoError(t, err)
	assert.Equal(t, "/new", p)
}

func TestProcfsOutOfOrderDanglingAndResyncCleanup(t *testing.T) {
	mr, err := NewResolver(nil, nil, ResolverOpts{UseProcFS: true})
	require.NoError(t, err)

	require.NoError(t, mr.Insert(model.Mount{
		MountID:       1,
		MountPointStr: "/",
		Path:          "/",
		Origin:        model.MountOriginProcfs,
	}))
	require.NoError(t, mr.Insert(model.Mount{
		MountID:       51,
		ParentPathKey: model.PathKey{MountID: 50},
		MountPointStr: "sub",
		Path:          "/mnt/sub",
		Origin:        model.MountOriginProcfs,
	}))
	assert.Equal(t, 1, mr.dangling.Len())

	require.NoError(t, mr.Insert(model.Mount{
		MountID:       50,
		ParentPathKey: model.PathKey{MountID: 1},
		MountPointStr: "mnt",
		Path:          "/mnt",
		Origin:        model.MountOriginProcfs,
	}))
	assert.Equal(t, 0, mr.dangling.Len())

	parent, _, _, err := mr.ResolveMount(50, 0)
	require.NoError(t, err)
	assert.Equal(t, []uint32{51}, parent.Children)

	require.NoError(t, mr.Insert(model.Mount{
		MountID:       50,
		ParentPathKey: model.PathKey{MountID: 1},
		MountPointStr: "/moved",
		Origin:        model.MountOriginEvent,
	}))

	childPath, _, _, err := mr.ResolveMountPath(51, 0)
	require.NoError(t, err)
	assert.Equal(t, "/moved/sub", childPath)
}

func TestRecycledParentMountIDDoesNotAdoptOrCorruptChild(t *testing.T) {
	mr, err := NewResolver(nil, nil, ResolverOpts{})
	require.NoError(t, err)

	require.NoError(t, mr.Insert(model.Mount{
		MountID:       1,
		MountPointStr: "/",
	}))

	// Child arrives while its real parent (MountID=76, MountIDUnique=100) has already been unmounted.
	require.NoError(t, mr.Insert(model.Mount{
		MountID:             77,
		MountIDUnique:       101,
		ParentMountIDUnique: 100,
		ParentPathKey:       model.PathKey{MountID: 76},
		MountPointStr:       "/opt/datadog-agent/run",
		RootStr:             "/",
		Origin:              model.MountOriginEvent,
	}))
	assert.Equal(t, 1, mr.dangling.Len())

	// MountID=76 is recycled for a bind mount of /etc/passwd with MountIDUnique=200.
	require.NoError(t, mr.Insert(model.Mount{
		MountID:       76,
		MountIDUnique: 200,
		ParentPathKey: model.PathKey{MountID: 1},
		MountPointStr: "/etc/passwd",
		RootStr:       "/etc/passwd",
		Origin:        model.MountOriginEvent,
	}))

	reusedParent, _, _, err := mr.ResolveMount(76, 0)
	require.NoError(t, err)
	assert.Empty(t, reusedParent.Children, "recycled /etc/passwd mount must not adopt dangling child of previous mount")

	_, _, _, err = mr.ResolveMountPath(77, 0)
	require.Error(t, err, "child mount must not resolve its path through recycled /etc/passwd parent mount")

	// Also verify pre-6.8 kernels where MountIDUnique == 0: parent.RootStr="/etc/passwd" cannot be parent of MountPointStr="/opt/datadog-agent/run".
	mrPre68, err := NewResolver(nil, nil, ResolverOpts{})
	require.NoError(t, err)
	require.NoError(t, mrPre68.Insert(model.Mount{
		MountID:       1,
		MountPointStr: "/",
	}))
	require.NoError(t, mrPre68.Insert(model.Mount{
		MountID:       76,
		ParentPathKey: model.PathKey{MountID: 1},
		MountPointStr: "/etc/passwd",
		RootStr:       "/etc/passwd",
		Origin:        model.MountOriginEvent,
	}))
	require.NoError(t, mrPre68.Insert(model.Mount{
		MountID:       77,
		ParentPathKey: model.PathKey{MountID: 76},
		MountPointStr: "/opt/datadog-agent/run",
		RootStr:       "/",
		Origin:        model.MountOriginEvent,
	}))
	_, _, _, err = mrPre68.ResolveMountPath(77, 0)
	require.Error(t, err, "pre-6.8 child mount with MountPointStr outside parent.RootStr must not resolve through recycled bind mount")
}

func TestPrepareSyncMountPreservesUniqueIDAndDetachesReplacedChildren(t *testing.T) {
	mr, err := NewResolver(nil, nil, ResolverOpts{})
	require.NoError(t, err)

	require.NoError(t, mr.Insert(model.Mount{
		MountID:       1,
		MountPointStr: "/",
	}))
	require.NoError(t, mr.Insert(model.Mount{
		MountID:       76,
		MountIDUnique: 500,
		ParentPathKey: model.PathKey{MountID: 1},
		MountPointStr: "/mnt/parent",
		RootStr:       "/",
		FSType:        "tmpfs",
		Origin:        model.MountOriginEvent,
	}))
	require.NoError(t, mr.Insert(model.Mount{
		MountID:             77,
		MountIDUnique:       501,
		ParentMountIDUnique: 500,
		ParentPathKey:       model.PathKey{MountID: 76},
		MountPointStr:       "/opt/datadog-agent/run",
		RootStr:             "/",
		FSType:              "tmpfs",
		Origin:              model.MountOriginEvent,
	}))

	// Same mount instance synced from procfs (MountIDUnique=0) preserves MountIDUnique=500.
	sameFromProcfs := &model.Mount{
		MountID:       76,
		ParentPathKey: model.PathKey{MountID: 1},
		MountPointStr: "/mnt/parent",
		Path:          "/mnt/parent",
		RootStr:       "/",
		FSType:        "tmpfs",
		Origin:        model.MountOriginProcfs,
	}
	mr.prepareSyncMount(sameFromProcfs)
	mr.insert(sameFromProcfs)
	assert.Equal(t, uint64(500), sameFromProcfs.MountIDUnique)

	// Different mount instance synced from procfs (/etc/passwd on ext4) detaches child 77.
	replacedFromProcfs := &model.Mount{
		MountID:       76,
		ParentPathKey: model.PathKey{MountID: 1},
		MountPointStr: "/etc/passwd",
		Path:          "/etc/passwd",
		RootStr:       "/etc/passwd",
		FSType:        "ext4",
		Origin:        model.MountOriginProcfs,
	}
	mr.prepareSyncMount(replacedFromProcfs)
	mr.insert(replacedFromProcfs)

	child, _, _, err := mr.ResolveMount(77, 0)
	require.NoError(t, err)
	assert.Equal(t, uint32(0), child.ParentPathKey.MountID, "child of replaced parent mount must be detached")
	childPath, _, _, err := mr.ResolveMountPath(77, 0)
	require.NoError(t, err)
	assert.Equal(t, "/mnt/parent/opt/datadog-agent/run", childPath, "detached child must retain its pre-detach path and not resolve through replaced /etc/passwd mount")

	assert.True(t, sameMountInstance(&model.Mount{FSType: "fuse.sshfs"}, &model.Mount{FSType: "fuse"}))
}

func TestStaleNamespaceSyncOneShotAndPreExistingCount(t *testing.T) {
	mr, err := NewResolver(nil, nil, ResolverOpts{UseProcFS: true})
	require.NoError(t, err)

	const (
		hostNs       = uint32(4026531840)
		containerNs  = uint32(4026532200)
		containerPid = uint32(999999)
	)

	require.NoError(t, mr.Insert(model.Mount{
		MountID:        1,
		MountPointStr:  "/",
		Path:           "/",
		NamespaceInode: hostNs,
		Origin:         model.MountOriginProcfs,
	}))
	require.NoError(t, mr.Insert(model.Mount{
		MountID:        42,
		ParentPathKey:  model.PathKey{MountID: 1},
		MountPointStr:  "/mnt/shared",
		Path:           "/mnt/shared",
		NamespaceInode: hostNs,
		Origin:         model.MountOriginProcfs,
	}))

	assert.True(t, mr.hasPreExistingNamespaceMountsLocked(hostNs))
	assert.False(t, mr.hasPreExistingNamespaceMountsLocked(containerNs))

	mr.SetPidMntNs(containerPid, containerNs)
	mnt, _ := mr.mounts.Get(42)
	require.NotNil(t, mnt)

	// First mismatch attempts sync once; subsequent lookups for the same (pidNs, mountID, mountNs) skip sync in O(1).
	assert.True(t, mr.syncIfStaleNamespaceLocked(mnt, containerPid))
	assert.False(t, mr.syncIfStaleNamespaceLocked(mnt, containerPid))

	require.NoError(t, mr.Delete(42, 0))
	assert.True(t, mr.hasPreExistingNamespaceMountsLocked(hostNs))
	require.NoError(t, mr.Delete(1, 0))
	assert.False(t, mr.hasPreExistingNamespaceMountsLocked(hostNs))
}

func TestProcfsSyncPreservesBtrfsBindRoot(t *testing.T) {
	const (
		hostNs       = uint32(4026531840)
		containerNs  = uint32(4026532200)
		containerPid = uint32(42)
	)

	fakeProc := t.TempDir()
	origProcFSRoot := kernel.ProcFSRoot
	kernel.ProcFSRoot = func() string { return fakeProc }
	t.Cleanup(func() {
		kernel.ProcFSRoot = origProcFSRoot
	})

	pidDir := filepath.Join(fakeProc, strconv.FormatUint(uint64(containerPid), 10))
	require.NoError(t, os.MkdirAll(filepath.Join(pidDir, "ns"), 0o755))
	require.NoError(t, os.Symlink(fmt.Sprintf("mnt:[%d]", containerNs), filepath.Join(pidDir, "ns", "mnt")))
	// Kernel 5.3 (openSUSE 15.3) reports the full bind-mount subpath in subvol= and the subvolume
	// anonymous device (0:53) instead of the btrfs superblock device (0:30) seen by eBPF.
	mountInfo := "" +
		"700 699 0:45 / / rw,relatime - overlay overlay rw\n" +
		"701 700 0:53 /@/tmp/test-dir /tmp/test-dir rw,relatime - btrfs /dev/vda3 rw,space_cache,subvolid=264,subvol=/@/tmp/test-dir\n"
	require.NoError(t, os.WriteFile(filepath.Join(pidDir, "mountinfo"), []byte(mountInfo), 0o644))

	mr, err := NewResolver(nil, nil, ResolverOpts{UseProcFS: true})
	require.NoError(t, err)

	require.NoError(t, mr.Insert(model.Mount{
		MountID:        700,
		NamespaceInode: containerNs,
		FSType:         "overlay",
		MountPointStr:  "/",
		Path:           "/",
		RootStr:        "/",
		Origin:         model.MountOriginPivotRoot,
	}))
	require.NoError(t, mr.Insert(model.Mount{
		MountID:        701,
		NamespaceInode: containerNs,
		ParentPathKey:  model.PathKey{MountID: 700},
		Device:         30, // sb->s_dev (0:30), differs from mountinfo subvolume anon_dev (0:53)
		FSType:         "btrfs",
		MountPointStr:  "/tmp/test-dir",
		RootStr:        "/test-dir",
		Origin:         model.MountOriginEvent,
	}))
	require.NoError(t, mr.Insert(model.Mount{
		MountID:        702,
		NamespaceInode: containerNs,
		ParentPathKey:  model.PathKey{MountID: 701},
		FSType:         "tmpfs",
		MountPointStr:  "/test-dir/sub",
		RootStr:        "/",
		Origin:         model.MountOriginEvent,
	}))
	// Unrelated host mount triggers syncIfStaleNamespaceLocked when accessed by containerPid.
	require.NoError(t, mr.Insert(model.Mount{
		MountID:        10,
		NamespaceInode: hostNs,
		FSType:         "devpts",
		MountPointStr:  "/",
		Path:           "/",
		Origin:         model.MountOriginProcfs,
	}))
	mr.SetPidMntNs(containerPid, containerNs)

	// First procfs sync triggered by cross-namespace mount lookup.
	_, _, _, err = mr.ResolveMountPath(10, containerPid)
	require.NoError(t, err)

	rootPath, _, _, err := mr.ResolveMountRoot(701, containerPid)
	require.NoError(t, err)
	assert.Equal(t, "/test-dir", rootPath)

	childPath, _, _, err := mr.ResolveMountPath(702, containerPid)
	require.NoError(t, err)
	assert.Equal(t, "/tmp/test-dir/sub", childPath)

	// A second procfs sync must still preserve the non-root btrfs RootStr.
	mr.lock.Lock()
	err = mr.syncPidProcfs(containerPid)
	mr.lock.Unlock()
	require.NoError(t, err)

	rootPath, _, _, err = mr.ResolveMountRoot(701, containerPid)
	require.NoError(t, err)
	assert.Equal(t, "/test-dir", rootPath)

	// After explicit eviction (e.g. stale mount eviction), procfs sync uses the fresh entry.
	require.NoError(t, mr.Delete(701, 0))
	rootPath, _, _, err = mr.ResolveMountRoot(701, containerPid)
	require.NoError(t, err)
	assert.Equal(t, "/", rootPath)
}

func TestNormalizeSnapshotMountRootAndBtrfsSubvol(t *testing.T) {
	const cgroupRelRoot = "/kubepods.slice/pod.slice/cri-containerd-abc.scope"
	origGetRelPath := getDefaultRootCGroupRelPath
	t.Cleanup(func() {
		getDefaultRootCGroupRelPath = origGetRelPath
	})

	getDefaultRootCGroupRelPath = func() string { return cgroupRelRoot }
	assert.Equal(t, cgroupRelRoot, normalizeSnapshotMountRoot("cgroup2", "/", "", false))
	assert.Equal(t, cgroupRelRoot+"/sub", normalizeSnapshotMountRoot("cgroup2", "/sub", "", false))
	assert.Equal(t, "/kubepods.slice/pod.slice", normalizeSnapshotMountRoot("cgroup2", "/..", "", false))
	assert.Equal(t, "/", normalizeSnapshotMountRoot("nsfs", "net:[4026532200]", "", false))
	assert.Equal(t, "/", normalizeSnapshotMountRoot("apparmorfs", "apparmorfs:[123]", "", false))

	getDefaultRootCGroupRelPath = func() string { return "" }
	assert.Equal(t, "/", normalizeSnapshotMountRoot("cgroup2", "/", "", false))
	assert.Equal(t, "/sub", normalizeSnapshotMountRoot("cgroup2", "/sub", "", false))
	assert.Equal(t, "/var/lib/foo", normalizeSnapshotMountRoot("ext4", "/var/lib/foo//deleted", "", false))
	assert.Equal(t, "/", normalizeSnapshotMountRoot("ext4", "//deleted", "", false))

	assert.Equal(t, "/var/log", normalizeSnapshotMountRoot("btrfs", "/@/var/log", "rw,subvolid=256,subvol=/@", true))
	assert.Equal(t, "/", normalizeSnapshotMountRoot("btrfs", "/@", "rw,subvolid=256,subvol=/@", true))
	assert.Equal(t, "/@home/user", normalizeSnapshotMountRoot("btrfs", "/@home/user", "rw,subvolid=256,subvol=/@", true))
	assert.Equal(t, "/var/log", normalizeSnapshotMountRoot("btrfs", "/var/log", "rw,subvolid=5,subvol=/", true))
	assert.Equal(t, "/@/var/log", normalizeSnapshotMountRoot("btrfs", "/@/var/log", "", false))
	assert.True(t, IsReliableRootFSType("f2fs"))
	assert.True(t, IsReliableDeviceFSType("f2fs"))

	fakeProc := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(fakeProc, "thread-self"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(fakeProc, "thread-self", "mountinfo"), []byte(
		"1 0 259:1 / / rw,relatime - ext4 /dev/nvme0n1p1 rw\n"+
			"701 1 0:53 /@/var/lib/kubelet /var/lib/kubelet rw,relatime - btrfs /dev/nvme0n1p2 rw,subvolid=256,subvol=/@\n",
	), 0o644))
	btrfsOpts := readThreadSelfBtrfsMountOpts(fakeProc)
	assert.Contains(t, btrfsOpts[701], "subvol=/@")
	assert.Equal(t, "/var/lib/kubelet", normalizeSnapshotMountRoot("btrfs", "/@/var/lib/kubelet", btrfsOpts[701], true))
}

func TestParseStatmountMntOptsAndListmountBtrfsPreservation(t *testing.T) {
	var fixed statmountFixed
	fixed.Mask = StatmountSbBasic | StatmountMntBasic | StatmountMntRoot | StatmountMntPoint | StatmountFsType | StatmountMntOpts
	fixed.SbDevMajor = 0
	fixed.SbDevMinor = 53
	fixed.MntID = 900
	fixed.MntParentID = 800
	fixed.MntIDOld = 701
	fixed.MntParentIDOld = 700

	buf := make([]byte, unsafe.Sizeof(fixed)+256)
	offset := uint32(0)
	appendStr := func(s string) uint32 {
		start := offset
		copy(buf[int(unsafe.Sizeof(fixed))+int(offset):], s)
		offset += uint32(len(s)) + 1
		return start
	}
	fixed.MntRoot = appendStr("/@/var/lib/kubelet")
	fixed.MntPoint = appendStr("/var/lib/kubelet")
	fixed.FsType = appendStr("btrfs")
	fixed.MntOpts = appendStr("rw,relatime,subvolid=256,subvol=/@")
	fixed.Size = uint32(unsafe.Sizeof(fixed)) + offset

	rawFixed := (*[unsafe.Sizeof(fixed)]byte)(unsafe.Pointer(&fixed))[:]
	copy(buf, rawFixed)

	sm := parseStatmount(buf[:fixed.Size])
	assert.Equal(t, "rw,relatime,subvolid=256,subvol=/@", sm.MntOpts)

	mnt := newMountFromStatmount(&sm)
	assert.Equal(t, "/var/lib/kubelet", mnt.RootStr)
	assert.Equal(t, model.MountOriginListmount, mnt.Origin)

	existing := &model.Mount{
		MountID:        701,
		MountIDUnique:  900,
		NamespaceInode: 4026531840,
		ParentPathKey:  model.PathKey{MountID: 700},
		FSType:         "btrfs",
		Path:           "/var/lib/kubelet",
		RootStr:        "/var/lib/kubelet",
		Origin:         model.MountOriginEvent,
	}
	mr, err := NewResolver(nil, nil, ResolverOpts{})
	require.NoError(t, err)
	require.NoError(t, mr.Insert(model.Mount{
		MountID:        700,
		MountIDUnique:  800,
		NamespaceInode: 4026531840,
		FSType:         "btrfs",
		MountPointStr:  "/",
		Path:           "/",
		RootStr:        "/",
		Origin:         model.MountOriginEvent,
	}))
	require.NoError(t, mr.Insert(*existing))

	for range 2 {
		syncEntry := &model.Mount{
			MountID:        701,
			MountIDUnique:  900,
			NamespaceInode: 4026531840,
			ParentPathKey:  model.PathKey{MountID: 700},
			FSType:         "btrfs",
			MountPointStr:  "/var/lib/kubelet",
			Path:           "/var/lib/kubelet",
			RootStr:        "/@/var/lib/kubelet",
			Origin:         model.MountOriginListmount,
		}
		mr.prepareSyncMount(syncEntry)
		mr.insert(syncEntry)
		got, _, _, resolveErr := mr.ResolveMount(701, 0)
		require.NoError(t, resolveErr)
		assert.Equal(t, "/var/lib/kubelet", got.RootStr)
	}
}

func TestSameMountInstanceAuthoritativeUniqueIDAndVirtualRoot(t *testing.T) {
	cgroupEvent := &model.Mount{
		MountID:        35,
		MountIDUnique:  1001,
		NamespaceInode: 4026532200,
		FSType:         "cgroup2",
		RootStr:        "/kubepods.slice/pod.slice",
		Origin:         model.MountOriginEvent,
	}
	cgroupSnapshot := &model.Mount{
		MountID:        35,
		MountIDUnique:  1001,
		NamespaceInode: 4026532200,
		FSType:         "cgroup2",
		RootStr:        "/..",
		Origin:         model.MountOriginListmount,
	}
	assert.True(t, sameMountInstance(cgroupEvent, cgroupSnapshot))

	recycledUnique := &model.Mount{
		MountID:        35,
		MountIDUnique:  1002,
		NamespaceInode: 4026532200,
		FSType:         "cgroup2",
		RootStr:        "/kubepods.slice/pod.slice",
	}
	assert.False(t, sameMountInstance(cgroupEvent, recycledUnique))

	cgroupPre68A := *cgroupEvent
	cgroupPre68A.MountIDUnique = 0
	cgroupPre68B := *cgroupSnapshot
	cgroupPre68B.MountIDUnique = 0
	assert.True(t, sameMountInstance(&cgroupPre68A, &cgroupPre68B))

	childOnCgroup := &model.Mount{
		MountID:             36,
		ParentMountIDUnique: 1001,
		NamespaceInode:      4026532200,
		ParentPathKey:       model.PathKey{MountID: 35},
		MountPointStr:       "/other",
		Origin:              model.MountOriginEvent,
	}
	assert.True(t, sameParentMountInstance(cgroupSnapshot, childOnCgroup))

	btrfsEventA := &model.Mount{
		MountID:        40,
		NamespaceInode: 4026531840,
		Device:         53,
		FSType:         "btrfs",
		RootStr:        "/bind1",
		Origin:         model.MountOriginEvent,
	}
	btrfsEventB := &model.Mount{
		MountID:        40,
		NamespaceInode: 4026531840,
		Device:         53,
		FSType:         "btrfs",
		RootStr:        "/bind2",
		Origin:         model.MountOriginEvent,
	}
	assert.False(t, sameMountInstance(btrfsEventA, btrfsEventB))
	childOnBtrfsA := &model.Mount{
		MountID:        41,
		NamespaceInode: 4026531840,
		ParentPathKey:  model.PathKey{MountID: 40},
		MountPointStr:  "/bind1/sub",
		Origin:         model.MountOriginEvent,
	}
	assert.True(t, sameParentMountInstance(btrfsEventA, childOnBtrfsA))
	assert.False(t, sameParentMountInstance(btrfsEventB, childOnBtrfsA))
}

func TestSyncMountIfStaleCircuitBreakerReplacementAndEviction(t *testing.T) {
	const (
		hostNs       = uint32(4026531840)
		containerNs  = uint32(4026532200)
		hostPid      = uint32(101)
		containerPid = uint32(202)
		deadHostPid  = uint32(303)
		movedPid     = uint32(404)
	)

	fakeProc := t.TempDir()
	origProcFSRoot := kernel.ProcFSRoot
	kernel.ProcFSRoot = func() string { return fakeProc }
	t.Cleanup(func() {
		kernel.ProcFSRoot = origProcFSRoot
	})

	writeProcMountInfo := func(pid uint32, ns uint32, content string) string {
		pidDir := filepath.Join(fakeProc, strconv.FormatUint(uint64(pid), 10))
		require.NoError(t, os.MkdirAll(filepath.Join(pidDir, "ns"), 0o755))
		nsLink := filepath.Join(pidDir, "ns", "mnt")
		_ = os.Remove(nsLink)
		require.NoError(t, os.Symlink(fmt.Sprintf("mnt:[%d]", ns), nsLink))
		miPath := filepath.Join(pidDir, "mountinfo")
		require.NoError(t, os.WriteFile(miPath, []byte(content), 0o644))
		return miPath
	}

	hostMIPath := writeProcMountInfo(hostPid, hostNs,
		"1 0 259:1 / / rw,relatime - ext4 /dev/nvme0n1p1 rw\n"+
			"50 1 259:1 /bind /mnt/bind rw,relatime - ext4 /dev/nvme0n1p1 rw\n"+
			"51 1 259:1 /bind2 /mnt/bind2 rw,relatime - ext4 /dev/nvme0n1p1 rw\n",
	)
	writeProcMountInfo(containerPid, containerNs,
		"100 99 0:45 / / rw,relatime - overlay overlay rw\n",
	)
	writeProcMountInfo(movedPid, containerNs,
		"100 99 0:45 / / rw,relatime - overlay overlay rw\n",
	)

	mr, err := NewResolver(nil, nil, ResolverOpts{UseProcFS: true})
	require.NoError(t, err)

	require.NoError(t, mr.Insert(model.Mount{
		MountID:        1,
		NamespaceInode: hostNs,
		Device:         (259 << 20) | 1,
		FSType:         "ext4",
		MountPointStr:  "/",
		Path:           "/",
		RootStr:        "/",
		Origin:         model.MountOriginProcfs,
	}))
	require.NoError(t, mr.Insert(model.Mount{
		MountID:        50,
		ParentPathKey:  model.PathKey{MountID: 1},
		NamespaceInode: hostNs,
		Device:         (259 << 20) | 1,
		FSType:         "ext4",
		MountPointStr:  "/mnt/bind",
		Path:           "/mnt/bind",
		RootStr:        "/bind",
		Origin:         model.MountOriginProcfs,
	}))
	require.NoError(t, mr.Insert(model.Mount{
		MountID:        51,
		ParentPathKey:  model.PathKey{MountID: 1},
		NamespaceInode: hostNs,
		Device:         (259 << 20) | 1,
		FSType:         "ext4",
		MountPointStr:  "/mnt/bind2",
		Path:           "/mnt/bind2",
		RootStr:        "/bind2",
		Origin:         model.MountOriginProcfs,
	}))

	replaced, err := mr.SyncMountIfStale(50, hostPid, StaleMountReasonRootMismatch)
	require.NoError(t, err)
	assert.False(t, replaced)
	assert.Equal(t, int64(0), mr.StaleEvictions(StaleMountReasonRootMismatch))

	replaced, err = mr.SyncMountIfStale(51, hostPid, StaleMountReasonRootMismatch)
	require.NoError(t, err)
	assert.False(t, replaced)

	require.NoError(t, os.Remove(hostMIPath))
	replaced, err = mr.SyncMountIfStale(50, hostPid, StaleMountReasonRootMismatch)
	require.NoError(t, err)
	assert.False(t, replaced)

	mr.SetPidMntNs(deadHostPid, hostNs)
	mr.SetPidMntNs(movedPid, hostNs)
	mr.pidNs.Remove(hostPid)
	replaced, err = mr.SyncMountIfStale(50, deadHostPid, StaleMountReasonDeviceMismatch)
	require.Error(t, err)
	assert.False(t, replaced)
	mnt50, _, _, err := mr.ResolveMount(50, 0)
	require.NoError(t, err)
	assert.Equal(t, "/mnt/bind", mnt50.Path)

	replaced, err = mr.SyncMountIfStale(50, containerPid, StaleMountReasonRootMismatch)
	require.Error(t, err)
	assert.False(t, replaced)
	mnt50, _, _, err = mr.ResolveMount(50, hostPid)
	require.NoError(t, err)
	assert.Equal(t, "/mnt/bind", mnt50.Path)

	writeProcMountInfo(hostPid, hostNs,
		"1 0 259:1 / / rw,relatime - ext4 /dev/nvme0n1p1 rw\n"+
			"76 1 0:60 / /tmp/recycled rw,relatime - tmpfs tmpfs rw\n",
	)
	require.NoError(t, mr.Insert(model.Mount{
		MountID:        76,
		ParentPathKey:  model.PathKey{MountID: 1},
		NamespaceInode: hostNs,
		Device:         (259 << 20) | 1,
		FSType:         "ext4",
		MountPointStr:  "/etc/passwd",
		Path:           "/etc/passwd",
		RootStr:        "/etc/passwd",
		Origin:         model.MountOriginProcfs,
	}))
	replaced, err = mr.SyncMountIfStale(76, hostPid, StaleMountReasonDeviceMismatch)
	require.NoError(t, err)
	assert.True(t, replaced)
	assert.Equal(t, int64(1), mr.StaleEvictions(StaleMountReasonDeviceMismatch))
	mnt76, _, _, err := mr.ResolveMount(76, hostPid)
	require.NoError(t, err)
	assert.Equal(t, "tmpfs", mnt76.FSType)
	assert.Equal(t, "/tmp/recycled", mnt76.Path)

	writeProcMountInfo(hostPid, hostNs, "1 0 259:1 / / rw,relatime - ext4 /dev/nvme0n1p1 rw\n")
	replaced, err = mr.SyncMountIfStale(76, hostPid, StaleMountReasonUpperLayerMismatch)
	require.Error(t, err)
	assert.True(t, replaced)
	assert.Equal(t, int64(1), mr.StaleEvictions(StaleMountReasonUpperLayerMismatch))

	mrFallback, err := NewResolver(nil, nil, ResolverOpts{UseProcFS: true})
	require.NoError(t, err)
	mrFallback.SetPidMntNs(deadHostPid, hostNs)
	mrFallback.SetPidMntNs(movedPid, hostNs)
	mrFallback.SetPidMntNs(hostPid, hostNs)
	var visited []uint32
	mrFallback.IterateNamespace(hostNs, deadHostPid, func(m *model.Mount) {
		visited = append(visited, m.MountID)
	})
	assert.Equal(t, []uint32{1}, visited)
	_, deadStillCached := mrFallback.pidNs.Peek(deadHostPid)
	assert.False(t, deadStillCached)
	movedCachedNs, ok := mrFallback.pidNs.Peek(movedPid)
	assert.True(t, ok)
	assert.Equal(t, containerNs, movedCachedNs)
}

func TestSyncMountIfStaleReasonScopingAndCooldownExpiry(t *testing.T) {
	const (
		hostNs  = uint32(4026531840)
		livePid = uint32(101)
		deadPid = uint32(99999)
	)

	fakeProc := t.TempDir()
	origProcFSRoot := kernel.ProcFSRoot
	kernel.ProcFSRoot = func() string { return fakeProc }
	t.Cleanup(func() {
		kernel.ProcFSRoot = origProcFSRoot
	})

	pidDir := filepath.Join(fakeProc, strconv.FormatUint(uint64(livePid), 10))
	require.NoError(t, os.MkdirAll(filepath.Join(pidDir, "ns"), 0o755))
	require.NoError(t, os.Symlink(fmt.Sprintf("mnt:[%d]", hostNs), filepath.Join(pidDir, "ns", "mnt")))
	miPath := filepath.Join(pidDir, "mountinfo")
	require.NoError(t, os.WriteFile(miPath, []byte(
		"1 0 259:1 / / rw,relatime - ext4 /dev/nvme0n1p1 rw\n"+
			"50 1 259:1 /bind /mnt/bind rw,relatime - ext4 /dev/nvme0n1p1 rw\n",
	), 0o644))

	synctest.Test(t, func(t *testing.T) {
		mr, err := NewResolver(nil, nil, ResolverOpts{UseProcFS: true})
		require.NoError(t, err)

		require.NoError(t, mr.Insert(model.Mount{
			MountID:        1,
			NamespaceInode: hostNs,
			Device:         (259 << 20) | 1,
			FSType:         "ext4",
			MountPointStr:  "/",
			Path:           "/",
			RootStr:        "/",
			Origin:         model.MountOriginProcfs,
		}))
		require.NoError(t, mr.Insert(model.Mount{
			MountID:        50,
			ParentPathKey:  model.PathKey{MountID: 1},
			NamespaceInode: hostNs,
			Device:         (259 << 20) | 1,
			FSType:         "ext4",
			MountPointStr:  "/mnt/bind",
			Path:           "/mnt/bind",
			RootStr:        "/bind",
			Origin:         model.MountOriginProcfs,
		}))

		replaced, err := mr.SyncMountIfStale(50, livePid, StaleMountReasonRootMismatch)
		require.NoError(t, err)
		assert.False(t, replaced)

		require.NoError(t, os.WriteFile(miPath, []byte(
			"1 0 259:1 / / rw,relatime - ext4 /dev/nvme0n1p1 rw\n"+
				"50 1 0:60 / /tmp/recycled rw,relatime - tmpfs tmpfs rw\n",
		), 0o644))

		replaced, err = mr.SyncMountIfStale(50, livePid, StaleMountReasonRootMismatch)
		require.NoError(t, err)
		assert.False(t, replaced)

		replaced, err = mr.SyncMountIfStale(50, livePid, StaleMountReasonDeviceMismatch)
		require.NoError(t, err)
		assert.True(t, replaced)
		mnt50, _, _, err := mr.ResolveMount(50, livePid)
		require.NoError(t, err)
		assert.Equal(t, "tmpfs", mnt50.FSType)
		assert.Equal(t, "/tmp/recycled", mnt50.Path)

		replaced, err = mr.SyncMountIfStale(50, livePid, StaleMountReasonRootMismatch)
		require.NoError(t, err)
		assert.False(t, replaced)

		require.NoError(t, os.WriteFile(miPath, []byte(
			"1 0 259:1 / / rw,relatime - ext4 /dev/nvme0n1p1 rw\n"+
				"50 1 259:1 /newbind /mnt/newbind rw,relatime - ext4 /dev/nvme0n1p1 rw\n",
		), 0o644))
		time.Sleep(staleMountSyncCooldown + time.Millisecond)
		replaced, err = mr.SyncMountIfStale(50, livePid, StaleMountReasonRootMismatch)
		require.NoError(t, err)
		assert.True(t, replaced)
		mnt50, _, _, err = mr.ResolveMount(50, livePid)
		require.NoError(t, err)
		assert.Equal(t, "/mnt/newbind", mnt50.Path)

		require.NoError(t, os.WriteFile(miPath, []byte("malformed mountinfo line\n"), 0o644))
		_, err = mr.SyncMountIfStale(50, livePid, StaleMountReasonDeviceMismatch)
		require.Error(t, err)

		require.NoError(t, os.WriteFile(miPath, []byte(
			"1 0 259:1 / / rw,relatime - ext4 /dev/nvme0n1p1 rw\n"+
				"50 1 0:77 / /tmp/recovered rw,relatime - tmpfs tmpfs rw\n",
		), 0o644))
		_, err = mr.SyncMountIfStale(50, livePid, StaleMountReasonDeviceMismatch)
		require.Error(t, err)

		time.Sleep(staleMountSyncCooldown + time.Millisecond)
		replaced, err = mr.SyncMountIfStale(50, livePid, StaleMountReasonDeviceMismatch)
		require.NoError(t, err)
		assert.True(t, replaced)
		mnt50, _, _, err = mr.ResolveMount(50, livePid)
		require.NoError(t, err)
		assert.Equal(t, "/tmp/recovered", mnt50.Path)

		_, err = mr.SyncMountIfStale(50, deadPid, StaleMountReasonRootMismatch)
		require.Error(t, err)
		time.Sleep(staleMountSyncCooldown + time.Millisecond)
		_, err = mr.SyncMountIfStale(50, deadPid, StaleMountReasonDeviceMismatch)
		require.Error(t, err)
	})

	mrListMount, err := NewResolver(nil, nil, ResolverOpts{UseProcFS: true})
	require.NoError(t, err)
	mrListMount.opts.SnapshotUsingListMount = true
	require.NoError(t, mrListMount.Insert(model.Mount{
		MountID:        50,
		NamespaceInode: hostNs,
		Device:         (259 << 20) | 1,
		FSType:         "ext4",
		MountPointStr:  "/",
		Path:           "/",
		RootStr:        "/",
		Origin:         model.MountOriginListmount,
	}))
	_, err = mrListMount.SyncMountIfStale(50, deadPid, StaleMountReasonDeviceMismatch)
	require.Error(t, err)
	assert.True(t, mrListMount.opts.SnapshotUsingListMount)
}

func TestGetAllFromListEmpty(t *testing.T) {
	called := false
	err := getAllFromList("/proc", nil, func(*model.Mount) {
		called = true
	})
	require.NoError(t, err)
	assert.False(t, called)
}

func BenchmarkGetParentPath(b *testing.B) {
	// Create mount resolver
	mr, _ := NewResolver(nil, nil, ResolverOpts{})

	mr.mounts.Add(1, &model.Mount{
		MountID:       1,
		MountPointStr: "/",
	})

	for i := uint32(1); i != 100; i++ {
		mr.mounts.Add(i+1, &model.Mount{
			MountID: i + 1,
			ParentPathKey: model.PathKey{
				MountID: i,
			},
			MountPointStr: fmt.Sprintf("/%d", i+1),
		})
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _, _, _ = mr.getMountPath(100, 1)
	}
}
