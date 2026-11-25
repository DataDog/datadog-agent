// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

// Package procfs holds procfs related files
package procfs

import (
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/DataDog/datadog-agent/pkg/security/probe/procfs/procmaps"
	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
	"github.com/DataDog/datadog-agent/pkg/security/utils"
)

// MmapedFile represents a snapshotted memory-mapped file
type MmapedFile struct {
	Path string
	model.FileFields
}

// GetMmapedFiles returns the list of executable memory-mapped files for a given process
// Uses the shared GetMappedFiles utility with procmaps.FilterExecutableRegularFiles
func GetMmapedFiles(pid uint32) ([]MmapedFile, error) {
	// Use shared parsing utilities to get executable regular files (not [vdso], [stack], etc.)
	entries, err := GetMappedEntries(int32(pid), MaxMmapedFilesPerProcess, procmaps.FilterExecutableRegularFiles)
	if err != nil {
		return nil, err
	}

	mmapedFiles := make([]MmapedFile, 0, len(entries))
	for _, entry := range entries {
		fields := statProcessFile(pid, entry.Pathname)
		// A file replaced under the process is gone from its path, which
		// procfs suffixes, and its mapping holds its inode.
		if fields.Inode == 0 && strings.HasSuffix(entry.Pathname, deletedSuffix) {
			fields.Inode = entry.Inode
		}
		mmapedFiles = append(mmapedFiles, MmapedFile{
			Path:       entry.Pathname,
			FileFields: fields,
		})
	}

	return mmapedFiles, nil
}

// deletedSuffix ends the path that procfs gives a file replaced under a
// running process.
const deletedSuffix = " (deleted)"

// statProcessFile returns the metadata of the file at path in the root of the
// process pid. The root goes away when the process exits, so callers read the
// metadata soon after they find the process. Best effort, zero values are
// returned for a file that cannot be stat'ed.
func statProcessFile(pid uint32, path string) model.FileFields {
	var fileStats unix.Statx_t
	if err := unix.Statx(unix.AT_FDCWD, utils.ProcRootFilePath(pid, path), 0, unix.STATX_ALL, &fileStats); err != nil {
		return model.FileFields{}
	}

	fileFields := model.FileFields{
		Mode:   fileStats.Mode,
		UID:    fileStats.Uid,
		GID:    fileStats.Gid,
		CTime:  uint64(time.Unix(fileStats.Ctime.Sec, int64(fileStats.Ctime.Nsec)).UnixNano()),
		MTime:  uint64(time.Unix(fileStats.Mtime.Sec, int64(fileStats.Mtime.Nsec)).UnixNano()),
		Device: fileStats.Dev_major<<20 | fileStats.Dev_minor,
		NLink:  fileStats.Nlink,
	}
	fileFields.Inode = fileStats.Ino
	fileFields.MountID = uint32(fileStats.Mnt_id)

	return fileFields
}
