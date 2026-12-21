// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package workspaces

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"
)

// ReadDCVServerLog reads only the fixed ProgramData DCV server.log.
func ReadDCVServerLog(req DCVReadRequest) (DCVLogChunk, error) {
	if !req.Valid() {
		return DCVLogChunk{}, ErrDCVRead
	}
	programData, err := windows.KnownFolderPath(windows.FOLDERID_ProgramData, 0)
	if err != nil || len(filepath.VolumeName(programData)) != 2 {
		return DCVLogChunk{}, ErrDCVRead
	}
	path := filepath.Join(programData, "NICE", "dcv", "log", "server.log")
	f, info, err := openDCVLog(path)
	if err != nil {
		return DCVLogChunk{}, ErrDCVRead
	}
	defer f.Close()
	return ReadDCVChunk(f, dcvFileID(info), int64(uint64(info.FileSizeHigh)<<32|uint64(info.FileSizeLow)), req)
}

func dcvFileID(info windows.ByHandleFileInformation) string {
	return fmt.Sprintf("%08x-%08x%08x", info.VolumeSerialNumber, info.FileIndexHigh, info.FileIndexLow)
}

func openDCVLog(path string) (*os.File, windows.ByHandleFileInformation, error) {
	var info windows.ByHandleFileInformation
	name, err := windows.UTF16FromString(path)
	if err != nil {
		return nil, info, ErrDCVRead
	}
	h, err := windows.CreateFile(&name[0], windows.GENERIC_READ,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return nil, info, ErrDCVRead
	}
	if err := windows.GetFileInformationByHandle(h, &info); err != nil ||
		info.FileAttributes&(windows.FILE_ATTRIBUTE_REPARSE_POINT|windows.FILE_ATTRIBUTE_DIRECTORY) != 0 {
		_ = windows.CloseHandle(h)
		return nil, info, ErrDCVRead
	}
	// Verify the opened handle, not the input spelling, before reading any bytes.
	final := make([]uint16, len(name)+4)
	n, err := windows.GetFinalPathNameByHandle(h, &final[0], uint32(len(final)), 0)
	if err != nil || n >= uint32(len(final)) || !strings.EqualFold(strings.TrimPrefix(windows.UTF16ToString(final[:n]), `\\?\`), path) {
		_ = windows.CloseHandle(h)
		return nil, info, ErrDCVRead
	}
	return os.NewFile(uintptr(h), path), info, nil
}
