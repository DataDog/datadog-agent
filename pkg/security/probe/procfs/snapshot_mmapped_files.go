// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

// Package procfs holds procfs related files
package procfs

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/DataDog/datadog-agent/pkg/security/probe/procfs/procmaps"
	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
	"github.com/DataDog/datadog-agent/pkg/util/kernel"
)

// MmapedFile represents a snapshotted memory-mapped file
type MmapedFile struct {
	Path string
	model.FileFields
}

// GetMmapedFiles returns the list of executable memory-mapped files for a given process
// Uses the shared GetMappedEntries utility with procmaps.FilterExecutableRegularFiles
func GetMmapedFiles(pid uint32) ([]MmapedFile, error) {
	// Use shared parsing utilities to get executable regular files (not [vdso], [stack], etc.)
	entries, err := GetMappedEntries(int32(pid), MaxMmapedFilesPerProcess, procmaps.FilterExecutableRegularFiles)
	if err != nil {
		return nil, err
	}

	mmapedFiles := make([]MmapedFile, 0, len(entries))
	for _, entry := range entries {
		mmapedFiles = append(mmapedFiles, MmapedFile{
			Path:       entry.Pathname,
			FileFields: statMapping(pid, entry),
		})
	}

	return mmapedFiles, nil
}

// statMapping returns the metadata of the file that the process pid maps at
// entry, through its link in map_files, which takes CAP_SYS_ADMIN to follow and
// leads to the file even once removed or hidden by a mount. The fields are zero
// on an error, for a file of another path, which the process mapped at entry
// since, and for a removed file of another inode than that of entry.
func statMapping(pid uint32, entry procmaps.MapsEntry) model.FileFields {
	link := kernel.HostProc(strconv.FormatUint(uint64(pid), 10), "map_files", fmt.Sprintf("%x-%x", entry.StartAddr, entry.EndAddr))
	fd, err := unix.Open(link, unix.O_PATH|unix.O_CLOEXEC, 0)
	if err != nil {
		return model.FileFields{}
	}
	defer unix.Close(fd)
	// The process can map another file at entry at any time, on a mount of its own
	// with an inode number of its choice, so one descriptor gives the path and the
	// metadata.
	if p, err := os.Readlink("/proc/self/fd/" + strconv.Itoa(fd)); err != nil || p != entry.Pathname {
		return model.FileFields{}
	}
	fields := statFileFields(fd, "", unix.AT_EMPTY_PATH)
	if fields.Inode != entry.Inode && strings.HasSuffix(entry.Pathname, procmaps.DeletedSuffix) {
		return model.FileFields{}
	}
	return fields
}

// statx is unix.Statx, which tests replace.
var statx = unix.Statx

// statFileFields returns the metadata of the file that statx names by dirfd, p
// and flags, or zero values on an error. AT_STATX_DONT_SYNC takes the attributes
// that a file system such as NFS or FUSE caches, sparing the round trip.
func statFileFields(dirfd int, p string, flags int) model.FileFields {
	var fileStats unix.Statx_t
	if err := statx(dirfd, p, flags|unix.AT_STATX_DONT_SYNC, unix.STATX_ALL, &fileStats); err != nil {
		return model.FileFields{}
	}

	fileFields := model.FileFields{
		Mode:   fileStats.Mode,
		UID:    fileStats.Uid,
		GID:    fileStats.Gid,
		CTime:  uint64(time.Unix(fileStats.Ctime.Sec, int64(fileStats.Ctime.Nsec)).UnixNano()),
		MTime:  uint64(time.Unix(fileStats.Mtime.Sec, int64(fileStats.Mtime.Nsec)).UnixNano()),
		Device: kernelDevice(fileStats.Dev_major, fileStats.Dev_minor),
		NLink:  fileStats.Nlink,
	}
	fileFields.Inode = fileStats.Ino
	fileFields.MountID = uint32(fileStats.Mnt_id)

	return fileFields
}

// kernelDevice returns the device major:minor in the encoding of the kernel,
// which the fields of an event carry.
func kernelDevice(major, minor uint32) uint32 {
	return major<<20 | minor
}
