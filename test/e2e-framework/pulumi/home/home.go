// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package home

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"

	"github.com/bazelbuild/rules_go/go/runfiles"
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
	var home string
	var err error
	if tmpdir := os.Getenv("TEST_TMPDIR"); tmpdir != "" { // called from `bazel test`
		home = tmpdir
		err = fromRunfiles(home)
	} else if execroot := os.Getenv("BUILD_EXECROOT"); execroot != "" { // called from `bazel run`
		home = filepath.Join(filepath.Dir(filepath.Dir(execroot)), "pulumi")
		err = fromRunfiles(home)
	} else { // called from `go test`
		home, err = fromBazelRun()
	}
	if err != nil {
		return "", err
	}
	return home, setenv(map[string]string{
		"PULUMI_HOME":                   home,
		"PULUMI_IGNORE_AMBIENT_PLUGINS": "true",
		"PULUMI_SKIP_UPDATE_CHECK":      "true",
	})
})

// SetTestEnv, under `bazel test`, puts temporary directories in TEST_TMPDIR.
// It also defaults the Pulumi backend to HOME, as `pulumi login --local` does.
var SetTestEnv = sync.OnceValue(func() error {
	tmpdir := os.Getenv("TEST_TMPDIR")
	if tmpdir == "" {
		return nil
	}
	home := os.Getenv("HOME")
	vars := map[string]string{}
	if _, ok := os.LookupEnv("PULUMI_BACKEND_URL"); !ok {
		vars["PULUMI_BACKEND_URL"] = "file://" + filepath.ToSlash(home)
	}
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
