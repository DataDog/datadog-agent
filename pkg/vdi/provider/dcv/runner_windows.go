// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build windows

package dcv

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// CommandRunner directly executes the DCV CLI from the supported installation.
type CommandRunner struct{}

// Run executes a fixed read-only command under the system-probe identity.
func (CommandRunner) Run(ctx context.Context, args ...string) ([]byte, error) {
	if err := validateCommandArgs(args); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	programFiles, err := windows.KnownFolderPath(windows.FOLDERID_ProgramFiles, 0)
	if err != nil {
		return nil, fmt.Errorf("locate Program Files: %w", err)
	}
	systemDir, err := windows.GetSystemDirectory()
	if err != nil {
		return nil, fmt.Errorf("locate Windows system directory: %w", err)
	}
	windowsDir, err := windows.GetSystemWindowsDirectory()
	if err != nil {
		return nil, fmt.Errorf("locate Windows directory: %w", err)
	}
	bin := filepath.Join(programFiles, "NICE", "DCV", "Server", "bin")
	if err := verifyInstallDirectory(ctx, bin); err != nil {
		return nil, fmt.Errorf("verify DCV installation: %w", err)
	}
	executable := filepath.Join(bin, "dcv.exe")
	// Request file data access so Windows enforces the sharing restrictions
	// while this handle is open. Windows treats metadata-only handles differently.
	handle, err := openInstallPath(executable, windows.FILE_READ_DATA)
	if err != nil {
		return nil, fmt.Errorf("open DCV executable: %w", err)
	}
	defer windows.CloseHandle(handle) //nolint:errcheck
	if err := verifyPathHandle(handle, false, pathMutationRights); err != nil {
		return nil, fmt.Errorf("verify DCV executable: %w", err)
	}

	ctx, cancel := context.WithTimeout(ctx, CollectionTimeout)
	defer cancel()
	command := exec.CommandContext(ctx, executable, args...)
	command.Dir = systemDir
	command.Env = []string{"SystemRoot=" + windowsDir, "WINDIR=" + windowsDir, "PATH=" + systemDir}
	command.WaitDelay = 250 * time.Millisecond
	output := &commandOutput{cancel: cancel}
	command.Stdout = output
	err = command.Run()
	if output.overflow {
		return nil, errors.New("DCV command output exceeded 1 MiB")
	}
	if err != nil {
		return nil, fmt.Errorf("DCV command failed: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return output.buffer.Bytes(), nil
}

type commandOutput struct {
	buffer   bytes.Buffer
	cancel   context.CancelFunc
	overflow bool
}

func (w *commandOutput) Write(p []byte) (int, error) {
	if w.buffer.Len()+len(p) > maxOutputBytes {
		w.overflow = true
		w.cancel()
		return 0, errors.New("DCV command output exceeded 1 MiB")
	}
	return w.buffer.Write(p)
}

// Only administrators, LocalSystem and Windows servicing may be able to modify
// the binary, its dependencies, or the directories used to resolve their paths.
const (
	fileDeleteChild    = 0x0040
	replaceRights      = windows.DELETE | fileDeleteChild | windows.WRITE_OWNER | windows.WRITE_DAC
	pathMutationRights = replaceRights | windows.FILE_WRITE_DATA | windows.FILE_APPEND_DATA |
		windows.FILE_WRITE_EA | windows.FILE_WRITE_ATTRIBUTES
)

func verifyInstallDirectory(ctx context.Context, bin string) error {
	volume := filepath.VolumeName(bin)
	if len(volume) != 2 || volume[1] != ':' || !filepath.IsAbs(bin) {
		return errors.New("DCV requires a local installation")
	}
	root := volume + `\`
	rootPtr, err := windows.UTF16PtrFromString(root)
	if err != nil || windows.GetDriveType(rootPtr) != windows.DRIVE_FIXED {
		return errors.New("DCV requires a fixed local drive")
	}

	// Validate from the root down, before following any child path. The drive
	// root can grant creation of unrelated sibling directories.
	var dirs []string
	for path := bin; path != root; path = filepath.Dir(path) {
		dirs = append(dirs, path)
	}
	if err := verifyProtectedPath(root, true, replaceRights); err != nil {
		return err
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		if err := verifyProtectedPath(dirs[i], true, pathMutationRights); err != nil {
			return err
		}
	}

	// Check installed dependencies as well as the executable. A protected bin
	// directory can still contain an individually writable file.
	remaining := 4096
	return filepath.WalkDir(bin, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		remaining--
		if remaining < 0 {
			return errors.New("DCV installation exceeds verification limit")
		}
		if path == bin {
			return nil
		}
		return verifyProtectedPath(path, entry.IsDir(), pathMutationRights)
	})
}

func verifyProtectedPath(path string, directory bool, rights uint32) error {
	handle, err := openInstallPath(path, 0)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(handle) //nolint:errcheck
	return verifyPathHandle(handle, directory, rights)
}

func openInstallPath(path string, access uint32) (windows.Handle, error) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0, err
	}
	return windows.CreateFile(name, access|windows.READ_CONTROL|windows.FILE_READ_ATTRIBUTES, windows.FILE_SHARE_READ,
		nil, windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT|windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
}

func verifyPathHandle(handle windows.Handle, directory bool, rights uint32) error {
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(handle, &info); err != nil {
		return err
	}
	if info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 ||
		(info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0) != directory {
		return errors.New("unexpected file type or reparse point in DCV installation")
	}
	sd, err := windows.GetSecurityInfo(handle, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return err
	}
	return verifyPathPermissions(sd, rights)
}

func verifyPathPermissions(sd *windows.SECURITY_DESCRIPTOR, rights uint32) error {
	owner, _, err := sd.Owner()
	if err != nil || !trustedInstallSID(owner) {
		return errors.New("DCV installation has an untrusted owner")
	}
	dacl, _, err := sd.DACL()
	if err != nil || dacl == nil {
		return errors.New("DCV installation has no verifiable access list")
	}
	for i := uint32(0); i < uint32(dacl.AceCount); i++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(dacl, i, &ace); err != nil {
			return err
		}
		if ace.Header.AceFlags&windows.INHERIT_ONLY_ACE != 0 || ace.Header.AceType == windows.ACCESS_DENIED_ACE_TYPE {
			continue
		}
		if ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE {
			return errors.New("unsupported DCV installation access rule")
		}
		if uint32(ace.Mask)&(rights|windows.GENERIC_WRITE|windows.GENERIC_ALL) != 0 &&
			!trustedInstallSID((*windows.SID)(unsafe.Pointer(&ace.SidStart))) {
			return errors.New("DCV installation can be modified by an untrusted account")
		}
	}
	return nil
}

func trustedInstallSID(sid *windows.SID) bool {
	const trustedInstaller = "S-1-5-80-956008885-3418522649-1831038044-1853292631-2271478464"
	return sid != nil && (sid.IsWellKnown(windows.WinLocalSystemSid) ||
		sid.IsWellKnown(windows.WinBuiltinAdministratorsSid) || sid.String() == trustedInstaller)
}
