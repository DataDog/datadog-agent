// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package utils

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"

	securejoin "github.com/cyphar/filepath-securejoin"
)

type Process interface {
	Uids() ([]uint32, error)
	Gids() ([]uint32, error)
}

// PathInRoot returns the path of the file name relative to root, with the links
// on its way resolved inside root. os.Root refuses an absolute link.
func PathInRoot(root *os.Root, name string) (string, error) {
	dir := filepath.Clean(root.Name())
	path, err := securejoin.SecureJoinVFS(dir, name, &boundedFS{left: maxLookups})
	if err != nil {
		return "", err
	}
	return filepath.Rel(dir, path)
}

// maxLookups bounds the elements that PathInRoot looks up, those of the links on
// the way included. Each lookup walks the path up to its element.
const maxLookups = 1000

// boundedFS is the file system of the operating system, up to a number of lookups.
type boundedFS struct {
	left int
}

func (fs *boundedFS) Lstat(name string) (os.FileInfo, error) {
	if fs.left == 0 {
		return nil, &os.PathError{Op: "lstat", Path: name, Err: syscall.ELOOP}
	}
	fs.left--
	return os.Lstat(name)
}

func (fs *boundedFS) Readlink(name string) (string, error) {
	return os.Readlink(name)
}

// ReadProcessFileLimit reads a file from a process's file system. It will
// resolve it using the provided *os.Root, and check that the file is properly
// accessible by the process.
func ReadProcessFileLimit(proc Process, root *os.Root, name string, maxFileSize int64) ([]byte, os.FileInfo, error) {
	name, err := PathInRoot(root, name)
	if err != nil {
		return nil, nil, err
	}
	uids, err := proc.Uids()
	if err != nil {
		return nil, nil, err
	}
	gids, err := proc.Gids()
	if err != nil {
		return nil, nil, err
	}
	if len(uids) < 2 || len(gids) < 2 {
		return nil, nil, errors.New("invalid process IDs")
	}
	p, err := root.OpenFile(name, openHandle, 0)
	if err != nil {
		return nil, nil, err
	}
	defer p.Close()
	fi, err := p.Stat()
	if err != nil {
		return nil, nil, err
	}
	if fi.IsDir() {
		return nil, nil, fmt.Errorf("file %s is a directory", p.Name())
	}
	if !fi.Mode().IsRegular() {
		return nil, nil, fmt.Errorf("file %s is not a regular file", p.Name())
	}
	isExecutable := fi.Mode().Perm()&0111 > 0
	if isExecutable {
		return nil, nil, fmt.Errorf("file %s is executable", p.Name())
	}
	if err := checkFilePermissions(fi, uids, gids); err != nil {
		return nil, nil, err
	}
	f, err := reopen(p)
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()
	r := io.LimitReader(f, maxFileSize)
	b, err := io.ReadAll(r)
	if err != nil {
		return nil, nil, err
	}
	return b, fi, nil
}
