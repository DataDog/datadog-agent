// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build windows

package allowedpaths

import (
	"errors"
	"fmt"
	"os"
	"sync"
	"syscall"

	"golang.org/x/sys/windows"
)

// procReOpenFile is kernel32!ReOpenFile, which x/sys/windows does not wrap.
// It is looked up in the system directory only.
var procReOpenFile = windows.NewLazySystemDLL("kernel32.dll").NewProc("ReOpenFile")

// pinnedFile is a read-only handle with share mode READ|WRITE (no DELETE).
type pinnedFile struct {
	once sync.Once
	h    syscall.Handle
	name string
	err  error
}

func (p *pinnedFile) Name() string { return p.name }

func (p *pinnedFile) Close() error {
	p.once.Do(func() { p.err = syscall.CloseHandle(p.h) })
	return p.err
}

// openPinned opens path through the sandbox and pins the opened object; see
// Sandbox.OpenPinned.
func (s *Sandbox) openPinned(path, cwd string) (PinnedFile, error) {
	// OpenRegular refuses directories and devices, and checks that the object
	// it opened is the one it stat-ed.
	f, err := s.OpenRegular(path, cwd)
	if err != nil {
		return nil, err
	}
	// The pin (if any) holds the object from here on.
	defer f.Close()
	of, ok := f.(*os.File)
	if !ok {
		return nil, &os.PathError{Op: "open", Path: path, Err: os.ErrInvalid}
	}
	pin, err := pinNoDelete(s, toAbs(path, cwd), of)
	if err != nil {
		return nil, &os.PathError{Op: "pin", Path: path, Err: err}
	}
	return pin, nil
}

// pinNoDelete re-opens the object behind f (by handle, not by path) with
// FILE_SHARE_READ|FILE_SHARE_WRITE and no FILE_SHARE_DELETE, then checks that
// the object is the one the sandbox resolves absPath to.
func pinNoDelete(s *Sandbox, absPath string, f *os.File) (*pinnedFile, error) {
	r, _, callErr := procReOpenFile.Call(
		f.Fd(),
		uintptr(windows.GENERIC_READ),
		uintptr(windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE),
		0,
	)
	h := syscall.Handle(r)
	if h == syscall.InvalidHandle {
		return nil, fmt.Errorf("ReOpenFile: %w", callErr)
	}
	pin := &pinnedFile{h: h}

	var info syscall.ByHandleFileInformation
	if err := syscall.GetFileInformationByHandle(h, &info); err != nil {
		_ = pin.Close()
		return nil, err
	}
	gotVol := uint64(info.VolumeSerialNumber)
	gotIdx := uint64(info.FileIndexHigh)<<32 | uint64(info.FileIndexLow)

	// The name may have been swapped between the sandbox open and the pin.
	wantVol, wantIdx, ok := FileIdentity(absPath, nil, s)
	if !ok {
		_ = pin.Close()
		return nil, errors.New("could not determine file identity")
	}
	if gotVol != wantVol || gotIdx != wantIdx {
		_ = pin.Close()
		return nil, errors.New("path changed identity while being pinned")
	}

	// Read the name from the pinned handle itself, after the identity check,
	// so it names the approved object.
	name, err := finalPathName(h)
	if err != nil {
		_ = pin.Close()
		return nil, fmt.Errorf("could not read the file's real path: %w", err)
	}
	pin.name = name
	return pin, nil
}

// GetFinalPathNameByHandle flags: VOLUME_NAME_DOS (a drive-letter or UNC path)
// and FILE_NAME_NORMALIZED (links resolved, long names). Both are 0; x/sys
// does not define them. A volume with no drive letter fails here, closed.
const finalPathDOSNormalized = 0

// finalPathName returns the real path of the object behind h.
func finalPathName(h syscall.Handle) (string, error) {
	buf := make([]uint16, 512)
	for {
		n, err := windows.GetFinalPathNameByHandle(windows.Handle(h), &buf[0], uint32(len(buf)), finalPathDOSNormalized)
		if err != nil {
			return "", err
		}
		if int(n) < len(buf) {
			return windows.UTF16ToString(buf[:n]), nil
		}
		// Too small: n is the size needed, including the terminating NUL.
		buf = make([]uint16, n)
	}
}
