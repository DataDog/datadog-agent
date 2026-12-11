// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build darwin

package launchd

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// Deadline is a wall-clock bound on an experiment, persisted to disk so it survives a restart of
// whichever process enforces it. It is the only coverage for an experiment that is alive but hung:
// launchd reports a job that exits, nothing else.
//
// The root unit supervisor and the experiment hooks act on what this file says, so it is only trusted when
// it and the directory holding it are owned by OwnerUID and writable by nobody else: a file another
// account could have planted or replaced is refused rather than read.
type Deadline struct {
	// Path is the file the deadline is persisted to.
	Path string
	// OwnerUID is the account the file and its directory must belong to. The zero value is root,
	// which is what production uses; tests running unprivileged set their own uid.
	OwnerUID int
}

// checkOwnership verifies that info, the result of an Lstat or an Fstat, belongs to the deadline's
// owner and is writable by no one else.
func (d Deadline) checkOwnership(path string, info os.FileInfo) error {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("could not read the ownership of %s", path)
	}
	if int(st.Uid) != d.OwnerUID {
		return fmt.Errorf("%s is owned by uid %d, expected uid %d", path, st.Uid, d.OwnerUID)
	}
	if info.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("%s is writable by its group or by others (mode %s)", path, info.Mode().Perm())
	}
	return nil
}

// checkDir verifies that the directory holding the deadline file is a real directory, owned by
// the deadline's owner and writable by no one else, so nobody else can plant, swap or remove the
// file in it.
func (d Deadline) checkDir() error {
	dir := filepath.Dir(d.Path)
	info, err := os.Lstat(dir)
	if err != nil {
		return fmt.Errorf("could not stat the deadline directory: %w", err)
	}
	if !info.IsDir() {
		return fmt.Errorf("the deadline directory %s is not a directory", dir)
	}
	if err := d.checkOwnership(dir, info); err != nil {
		return fmt.Errorf("refusing to trust the deadline directory: %w", err)
	}
	return nil
}

// readRaw returns the deadline file's content, or "" when it or its directory is absent. Only the
// directory is checked: once nobody else can write to it, nobody else can plant or swap the file.
func (d Deadline) readRaw() (string, error) {
	err := d.checkDir()
	if err == nil {
		var raw []byte
		raw, err = os.ReadFile(d.Path)
		if err == nil {
			return strings.TrimSpace(string(raw)), nil
		}
	}
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	return "", fmt.Errorf("could not read deadline file: %w", err)
}

// Write persists a deadline of now+window, to the nanosecond so that no two writes persist the
// same value (see Read). The write goes to a temporary file in the same directory and is renamed
// into place, matching the convention Job.Write uses for job definitions, so neither a reader nor a power
// loss can leave a partially written deadline.
func (d Deadline) Write(window time.Duration) error {
	return d.write(time.Now().Add(window).Format(time.RFC3339Nano))
}

func (d Deadline) write(deadline string) error {
	path := d.Path
	if err := d.checkDir(); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp")
	if err != nil {
		return fmt.Errorf("could not create temporary deadline file: %w", err)
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.WriteString(deadline); err != nil {
		tmp.Close()
		return fmt.Errorf("could not write deadline file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return fmt.Errorf("could not flush deadline file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("could not close deadline file: %w", err)
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return fmt.Errorf("could not move deadline file into place: %w", err)
	}
	return nil
}

// Clear removes the deadline file. It succeeds when the file is already absent, matching the
// idempotency convention the rest of this package follows for teardown.
func (d Deadline) Clear() error {
	if err := os.Remove(d.Path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("could not remove deadline file: %w", err)
	}
	return nil
}

// Read returns the deadline exactly as persisted, or "" when the file is absent. No two Writes
// persist the same value, so it also identifies the experiment the deadline bounds: a process that
// read it earlier can tell its own experiment apart from one started since.
func (d Deadline) Read() (string, error) {
	return d.readRaw()
}

// Expired reports whether the deadline has passed, is unparseable, is implausibly far in the
// future by more than maxSkew -- the host's clock having moved backwards since the deadline was
// written -- or cannot be read. All four are treated as expired: a hung experiment must not survive
// a bound that cannot be checked. A missing file reports not expired, since there is nothing to
// enforce.
func (d Deadline) Expired(maxSkew time.Duration) (bool, error) {
	raw, err := d.readRaw()
	if err != nil {
		return true, err
	}
	if raw == "" {
		return false, nil
	}
	deadline, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return true, nil
	}
	now := time.Now()
	if now.After(deadline) {
		return true, nil
	}
	if deadline.Sub(now) > maxSkew {
		return true, nil
	}
	return false, nil
}
