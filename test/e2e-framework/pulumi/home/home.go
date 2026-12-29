// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package home

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"

	"github.com/bazelbuild/rules_go/go/runfiles"
	"github.com/rogpeppe/go-internal/lockedfile"
)

// Prepare links the files of `@pulumi//:home` into a writable Pulumi home, points Pulumi at it
// without ambient plugins, and returns it, once per process.
// The home is in TEST_TMPDIR under `bazel test`, and in the output base otherwise, where plain
// `go test` has `bazel run @pulumi` link the files.
// Links are replaced on every run, which would repair those left dangling by `bazel clean`, or
// by a garbage collection of the repository contents cache.
var Prepare = sync.OnceValues(func() (string, error) {
	if err := SetTestEnv(); err != nil {
		return "", err
	}
	home, hasRunfiles := "", true
	if tmpdir := os.Getenv("TEST_TMPDIR"); tmpdir != "" { // called from `bazel test`
		home = tmpdir
	} else if execroot := os.Getenv("BUILD_EXECROOT"); execroot != "" { // called from `bazel run`
		home = filepath.Join(filepath.Dir(filepath.Dir(execroot)), "pulumi")
	} else { // called from `go test`
		hasRunfiles = false
		var err error
		if home, err = fromBazelRun(); err != nil {
			return "", err
		}
	}
	if err := os.MkdirAll(home, 0o700); err != nil {
		return "", err
	}
	// Pulumi's own lock, so that concurrent runs and logins wait for each other
	creds, err := lockedfile.OpenFile(filepath.Join(home, "credentials.json"), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return "", err
	}
	defer creds.Close()
	if hasRunfiles {
		if err := fromRunfiles(home); err != nil {
			return "", err
		}
	}
	if err := setenv(map[string]string{
		"PULUMI_HOME":                   home,
		"PULUMI_IGNORE_AMBIENT_PLUGINS": "true",
		"PULUMI_SKIP_UPDATE_CHECK":      "true",
	}); err != nil {
		return "", err
	}
	return home, ensureBackend(creds)
})

// SetTestEnv, under `bazel test`, puts temporary directories in TEST_TMPDIR.
var SetTestEnv = sync.OnceValue(func() error {
	tmpdir := os.Getenv("TEST_TMPDIR")
	if tmpdir == "" {
		return nil
	}
	home := os.Getenv("HOME")
	vars := map[string]string{}
	if runtime.GOOS == "windows" {
		vars["TEMP"], vars["TMP"] = tmpdir, tmpdir
		vars["USERPROFILE"] = home // Bazel sets HOME but os.UserHomeDir uses USERPROFILE
	} else {
		vars["TMPDIR"] = tmpdir
	}
	return setenv(vars)
})

func fromRunfiles(home string) error {
	files, err := runfiles.New()
	if err != nil {
		return err
	}
	return fs.WalkDir(files, "home", func(name string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		target, err := files.Rlocation(name)
		if err != nil {
			return err
		}
		if target, err = realPath(target); err != nil {
			return err
		}
		link := filepath.Join(home, filepath.FromSlash(strings.TrimPrefix(name, "home/")))
		if err := os.MkdirAll(filepath.Dir(link), 0o700); err != nil {
			return err
		}
		tmp := fmt.Sprintf("%s.%d", link, os.Getpid()) // for concurrent runs
		if err := os.Symlink(target, tmp); err != nil {
			return err
		}
		if err := os.Rename(tmp, link); err != nil {
			return errors.Join(err, os.Remove(tmp))
		}
		return nil
	})
}

func fromBazelRun() (string, error) {
	out, err := bazel("info", "output_base")
	if err != nil {
		return "", err
	}
	home := filepath.Join(strings.TrimSpace(string(out)), "pulumi")
	if _, err := bazel("run", "@pulumi", "version"); err != nil {
		return "", err
	}
	return home, nil
}

func bazel(args ...string) ([]byte, error) {
	cmd := exec.Command("bazelisk", args...)
	cmd.Stderr = os.Stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("%s: %w", cmd, err)
	}
	return out, nil
}

func setenv(vars map[string]string) error {
	for key, value := range vars {
		if err := os.Setenv(key, value); err != nil {
			return err
		}
	}
	return nil
}

// ensureBackend selects the backend in the user home, as `pulumi login --local` does, unless
// PULUMI_BACKEND_URL or a login in the Pulumi home selects another.
// A new backend is published with the meta.yaml that concurrent Pulumi processes would otherwise
// race to create.
func ensureBackend(credentials io.Reader) error {
	if os.Getenv("PULUMI_BACKEND_URL") != "" { // the CLI ignores an empty one
		return nil
	}
	data, err := io.ReadAll(credentials)
	if err != nil {
		return err
	}
	var creds struct { // parsed here instead of dragging the whole Pulumi SDK
		Current   string `json:"current"`
		Encrypted *int   `json:"$pulumiSecureStore"`
	}
	if len(data) > 0 && json.Unmarshal(data, &creds) != nil {
		return nil // let Pulumi fail with its instructions
	}
	if creds.Current != "" || creds.Encrypted != nil {
		return nil // keep the logged-in backend
	}
	userHome, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	backend := filepath.Join(userHome, ".pulumi")
	if _, err := os.Stat(backend); errors.Is(err, fs.ErrNotExist) {
		tmp, err := os.MkdirTemp(userHome, ".pulumi.")
		if err != nil {
			return err
		}
		defer func() { _ = os.RemoveAll(tmp) }()
		if err := os.WriteFile(filepath.Join(tmp, "meta.yaml"), []byte("version: 1\n"), 0o600); err != nil {
			return err
		}
		if err := os.Rename(tmp, backend); err != nil {
			if info, statErr := os.Stat(backend); statErr != nil || !info.IsDir() {
				return err
			}
		}
	} else if err != nil {
		return err
	}
	return os.Setenv("PULUMI_BACKEND_URL", "file://"+filepath.ToSlash(userHome))
}
