// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

// Package procfs holds procfs related files
package procfs

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/DataDog/datadog-agent/pkg/security/probe/procfs/procmaps"
	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
	"github.com/DataDog/datadog-agent/pkg/security/utils"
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
		var fields model.FileFields
		if strings.HasSuffix(entry.Pathname, procmaps.DeletedSuffix) {
			// A file replaced under the process is gone from its path, which
			// procfs suffixes. The link of its mapping in map_files leads to
			// the file, given CAP_SYS_ADMIN. The fields stay zero on an error
			// of the stat, or for another inode than that of the line, which
			// a mapping made since gives.
			fields = statFileFields(kernel.HostProc(strconv.FormatUint(uint64(pid), 10), "map_files", fmt.Sprintf("%x-%x", entry.StartAddr, entry.EndAddr)))
			if fields.Inode != entry.Inode {
				fields = model.FileFields{}
			}
		} else {
			fields = statProcessFile(pid, entry.Pathname)
		}
		mmapedFiles = append(mmapedFiles, MmapedFile{
			Path:       entry.Pathname,
			FileFields: fields,
		})
	}

	return mmapedFiles, nil
}

// statProcessFile returns the metadata of the file at path in the root of the
// process pid. The root goes away when the process exits, so callers read the
// metadata soon after they find the process. Best effort, zero values are
// returned for a file that cannot be stat'ed.
func statProcessFile(pid uint32, path string) model.FileFields {
	return statFileFields(utils.ProcRootFilePath(pid, path))
}

// statFileFields returns the metadata of the file at p, following a final
// link, or zero values on an error.
func statFileFields(p string) model.FileFields {
	var fileStats unix.Statx_t
	if err := unix.Statx(unix.AT_FDCWD, p, 0, unix.STATX_ALL, &fileStats); err != nil {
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
