// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

// Package mount holds mount related files
package mount

import (
	"os"
	"path/filepath"
	"strconv"

	"github.com/moby/sys/mountinfo"

	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
	"github.com/DataDog/datadog-agent/pkg/security/utils"
	"github.com/DataDog/datadog-agent/pkg/util/kernel"
)

// newMountFromMountInfo - Creates a new Mount from parsed MountInfo data
func newMountFromMountInfo(mnt *mountinfo.Info) *model.Mount {
	root := normalizeSnapshotMountRoot(mnt.FSType, mnt.Root, mnt.VFSOptions, true)

	// create a Mount out of the parsed MountInfo
	return &model.Mount{
		MountID: uint32(mnt.ID),
		Device:  utils.Mkdev(uint32(mnt.Major), uint32(mnt.Minor)),
		ParentPathKey: model.PathKey{
			MountID: uint32(mnt.Parent),
		},
		FSType:        mnt.FSType,
		MountPointStr: mnt.Mountpoint,
		Path:          mnt.Mountpoint,
		RootStr:       root,
		Origin:        model.MountOriginProcfs,
		Visible:       true,
		Detached:      false,
		MountFlags:    model.NormalizeMountFlagsFromOptions(mnt.Options),
	}
}

func readProcDirMounts(procDir string) ([]*model.Mount, error) {
	linkTarget, err := os.Readlink(filepath.Join(procDir, "ns", "mnt"))
	if err != nil {
		return nil, err
	}

	ino, err := getInodeNumFromLink(linkTarget)
	if err != nil {
		return nil, err
	}

	f, err := os.Open(filepath.Join(procDir, "mountinfo"))
	if err != nil {
		return nil, err
	}
	defer f.Close()

	mnts, err := mountinfo.GetMountsFromReader(f, nil)
	if err != nil {
		return nil, err
	}

	return newMountsFromMountInfo(mnts, ino), nil
}

func readPidMountNsInode(procfs string, pid uint32) (uint32, error) {
	pidStr := strconv.Itoa(int(pid))
	pidDir := filepath.Join(procfs, pidStr)
	linkTarget, err := os.Readlink(filepath.Join(pidDir, "ns", "mnt"))
	if err != nil {
		entries, readDirErr := os.ReadDir(filepath.Join(pidDir, "task"))
		if readDirErr == nil {
			for _, entry := range entries {
				tidStr := entry.Name()
				if tidStr == pidStr {
					continue
				}
				if taskTarget, taskErr := os.Readlink(filepath.Join(pidDir, "task", tidStr, "ns", "mnt")); taskErr == nil {
					linkTarget, err = taskTarget, nil
					break
				}
			}
		}
	}
	if err != nil {
		return 0, err
	}
	ino, err := getInodeNumFromLink(linkTarget)
	if err != nil {
		return 0, err
	}
	return uint32(ino), nil
}

func readThreadSelfBtrfsMountOpts(procfs string) map[uint32]string {
	f, err := os.Open(filepath.Join(procfs, "thread-self", "mountinfo"))
	if err != nil {
		return nil
	}
	defer f.Close()

	mnts, err := mountinfo.GetMountsFromReader(f, func(mi *mountinfo.Info) (bool, bool) {
		return baseFSType(mi.FSType) != "btrfs", false
	})
	if err != nil || len(mnts) == 0 {
		return nil
	}
	opts := make(map[uint32]string, len(mnts))
	for _, mi := range mnts {
		opts[uint32(mi.ID)] = mi.VFSOptions + "," + mi.Options
	}
	return opts
}

// GetPidProcfs lists the mounts of a specific pid and calls cb() for each entry found
func GetPidProcfs(procfs string, pid uint32, cb func(*model.Mount)) error {
	pidStr := strconv.Itoa(int(pid))
	pidDir := filepath.Join(procfs, pidStr)
	mounts, err := readProcDirMounts(pidDir)
	if err != nil {
		entries, readDirErr := os.ReadDir(filepath.Join(pidDir, "task"))
		if readDirErr == nil {
			for _, entry := range entries {
				tidStr := entry.Name()
				if tidStr == pidStr {
					continue
				}
				if taskMounts, taskErr := readProcDirMounts(filepath.Join(pidDir, "task", tidStr)); taskErr == nil {
					mounts, err = taskMounts, nil
					break
				}
			}
		}
	}
	if err != nil {
		return err
	}

	for _, mnt := range mounts {
		cb(mnt)
	}

	return nil
}

func newMountsFromMountInfo(mnts []*mountinfo.Info, ino uint64) []*model.Mount {
	mounts := make([]*model.Mount, 0, len(mnts))
	for _, m := range mnts {
		mnt := newMountFromMountInfo(m)
		mnt.NamespaceInode = uint32(ino)
		mounts = append(mounts, mnt)
	}
	relativizeSnapshotMountPoints(mounts)
	return mounts
}

// GetAllProcfs iterates over all the mount namespaces and gets all the mounts using procfs
func GetAllProcfs(procfs string, cb func(*model.Mount)) error {
	seen := make(map[uint64]struct{})

	pids, err := os.ReadDir(procfs)
	if err != nil {
		return err
	}
	for _, p := range pids {
		if !p.IsDir() {
			continue
		}
		pid := p.Name()
		pidInt, err := strconv.Atoi(pid)
		if err != nil {
			continue
		}
		p := filepath.Join(procfs, pid, "ns", "mnt")
		linkTarget, err := os.Readlink(p)
		if err != nil {
			continue
		}

		ino, err := getInodeNumFromLink(linkTarget)
		if err != nil {
			continue
		}

		if _, ok := seen[ino]; ok {
			continue
		}

		mnts, err := kernel.ParseMountInfoFile(int32(pidInt))
		if err != nil {
			// TODO: Report error here??
			continue
		}

		for _, mnt := range newMountsFromMountInfo(mnts, ino) {
			cb(mnt)
		}

		seen[ino] = struct{}{}
	}
	return nil
}
