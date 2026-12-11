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
	"strings"

	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
	"github.com/DataDog/datadog-agent/pkg/security/utils"
	"github.com/DataDog/datadog-agent/pkg/util/kernel"
	"github.com/moby/sys/mountinfo"
)

// newMountFromMountInfo - Creates a new Mount from parsed MountInfo data
func newMountFromMountInfo(mnt *mountinfo.Info) *model.Mount {
	root := mnt.Root

	if mnt.FSType == "btrfs" {
		var subvol string
		for opt := range strings.SplitSeq(mnt.VFSOptions, ",") {
			name, val, ok := strings.Cut(opt, "=")
			if ok && name == "subvol" {
				subvol = val
			}
		}

		if subvol != "" {
			root = strings.TrimPrefix(root, subvol)
		}

		if root == "" {
			root = "/"
		}
	}

	if mnt.FSType == "cgroup2" && strings.HasPrefix(root, "/..") {
		cfs := utils.DefaultCGroupFS()
		root = filepath.Join(cfs.GetRootCGroupPath(), root)
	}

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
