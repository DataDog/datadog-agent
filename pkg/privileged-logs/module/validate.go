// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

//go:build linux

package module

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/DataDog/datadog-agent/pkg/privileged-logs/common"
)

func isAllowed(path, allowedPrefix string) bool {
	// File names ending with .log are allowed regardless of where they are
	// located in the file system.
	if strings.ToLower(filepath.Ext(path)) == ".log" {
		return true
	}

	// Files in the allowed prefix are allowed regardless of the file name.
	if !strings.HasSuffix(allowedPrefix, "/") {
		allowedPrefix = allowedPrefix + "/"
	}
	if strings.HasPrefix(path, allowedPrefix) {
		return true
	}

	// Files which have any ancestor directory named "logs" are allowed
	// regardless of the file name.
	dir := filepath.Dir(path)
	parts := strings.SplitSeq(dir, "/")
	for part := range parts {
		if strings.ToLower(part) == "logs" {
			return true
		}
	}

	return false
}

// isTextFile reports whether file looks like a text file; see
// common.IsTextFile.  A file that cannot be read is not a text file.
func isTextFile(file *os.File) bool {
	ok, err := common.IsTextFile(file)
	return err == nil && ok
}

func validateAndOpenWithPrefix(path, allowedPrefix string, toctou func()) (*os.File, error) {
	resolvedPath, err := resolveFollowPath(path)
	if err != nil {
		return nil, err
	}

	// Callback for tests to change the filesystem after we called EvalSymlinks,
	// in order to simulate a TOCTOU attack.
	if toctou != nil {
		toctou()
	}

	return validateResolvedAndOpen(resolvedPath, allowedPrefix)
}

func validateAndOpenNoFollowWithPrefix(path, allowedPrefix string) (*os.File, error) {
	resolvedPath, err := resolveNoFollowPath(path)
	if err != nil {
		return nil, err
	}
	return validateResolvedAndOpen(resolvedPath, allowedPrefix)
}

func resolveFollowPath(path string) (string, error) {
	if path == "" {
		return "", errors.New("empty file path provided")
	}

	if !filepath.IsAbs(path) {
		return "", fmt.Errorf("relative path not allowed: %s", path)
	}

	resolvedPath, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", fmt.Errorf("failed to resolve path %s: %w", path, err)
	}
	return resolvedPath, nil
}

func resolveNoFollowPath(path string) (string, error) {
	if path == "" {
		return "", errors.New("empty file path provided")
	}

	if !filepath.IsAbs(path) {
		return "", fmt.Errorf("relative path not allowed: %s", path)
	}

	// The caller has already canonicalized no-follow paths.
	return filepath.Clean(path), nil
}

func validateResolvedAndOpen(resolvedPath, allowedPrefix string) (*os.File, error) {
	if !isAllowed(resolvedPath, allowedPrefix) {
		return nil, fmt.Errorf("non-log file not allowed: %s", resolvedPath)
	}

	// Reject symlinks introduced after path resolution and all symlinks in
	// no-follow mode.
	file, err := common.OpenPathWithoutSymlinks(resolvedPath)
	if err != nil {
		return nil, fmt.Errorf("failed to open path %s: %w", resolvedPath, err)
	}

	fi, err := file.Stat()
	if err != nil {
		file.Close()
		// err already contains the path
		return nil, err
	}

	if !fi.Mode().IsRegular() {
		file.Close()
		return nil, fmt.Errorf("not a regular file: %s", resolvedPath)
	}

	if !isTextFile(file) {
		file.Close()
		return nil, fmt.Errorf("not a text file: %s", resolvedPath)
	}

	return file, nil
}

func validateAndOpen(path string) (*os.File, error) {
	return validateAndOpenWithPrefix(path, "/var/log/", nil)
}

func validateAndOpenNoFollow(path string) (*os.File, error) {
	return validateAndOpenNoFollowWithPrefix(path, "/var/log/")
}
