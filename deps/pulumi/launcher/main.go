// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

// Command launcher links the Pulumi installation in its runfiles into the Pulumi home, then runs a
// program: the Pulumi CLI, or the program its first argument names, as a rlocation path:
//
//	launcher [<program>] [<args>...]
//
// Under `bazel test`, the Pulumi home is a file backend of its own in TEST_TMPDIR, also made the
// test's home and temporary directory, else PULUMI_HOME or ~/.pulumi, keeping its login.
package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/bazelbuild/rules_go/go/runfiles"
)

// Set through x_defs.
var (
	installation string // the rlocation path of the installation's listing
	program      string // the rlocation path of the program to run, if not the first argument
	cli          string // "true" to run the installation's CLI instead
)

func main() {
	listing, err := rlocation(installation)
	if err != nil {
		fail(err)
	}
	test := os.Getenv("TEST_TMPDIR")
	home := filepath.Join(test, ".pulumi")
	switch {
	case test != "":
	case os.Getenv("PULUMI_HOME") != "":
		home = os.Getenv("PULUMI_HOME")
	default:
		current, err := user.Current() // as Pulumi, which ignores HOME
		if err != nil {
			fail(err)
		}
		home = filepath.Join(current.HomeDir, ".pulumi")
	}
	if err := link(listing, home); err != nil {
		fail(err)
	}
	if test != "" {
		// What `pulumi login file://<dir>` writes, before parallel subtests race to.
		if err := os.WriteFile(filepath.Join(home, "meta.yaml"), []byte("version: 1\n"), 0o600); err != nil {
			fail(err)
		}
		for key, value := range map[string]string{
			"PULUMI_HOME":        home,
			"PULUMI_BACKEND_URL": "file://" + filepath.ToSlash(test),
			"USERPROFILE":        test, // os.UserHomeDir on Windows, where Bazel only sets HOME
			"TMP":                test, // os.TempDir on Windows, which Bazel shares across tests
			"TMPDIR":             test, // and on Unix
		} {
			if err := os.Setenv(key, value); err != nil {
				fail(err)
			}
		}
	}

	name, args := program, os.Args[1:]
	switch {
	case cli == "true":
		name = filepath.Join(home, "bin", "pulumi")
		if runtime.GOOS == "windows" {
			name += ".exe"
		}
	case name == "" && len(args) == 0:
		fail(errors.New("usage: launcher <program> [<args>...]"))
	case name == "":
		name, args = args[0], args[1:]
		fallthrough
	default:
		if name, err = rlocation(name); err != nil { // absolute, for rules_go's test to rerun itself on Windows
			fail(err)
		}
	}
	cmd := exec.Command(name, args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			os.Exit(exit.ExitCode())
		}
		fail(err)
	}
}

// rlocation returns the absolute path of a runfile, as RUNFILES_DIR may be relative and the program
// change directory.
func rlocation(path string) (string, error) {
	path, err := runfiles.Rlocation(path)
	if err != nil {
		return "", err
	}
	return filepath.Abs(path)
}

// link links into home the files of the installation's listing, as symbolic links to their final
// paths, which survive rebuilds and spare Pulumi the junctions of Windows runfiles.
func link(listing, home string) error {
	content, err := os.ReadFile(listing)
	if err != nil {
		return err
	}
	for _, line := range strings.Split(strings.TrimSpace(string(content)), "\n") {
		dest, rloc, ok := strings.Cut(line, "\t")
		if !ok {
			return fmt.Errorf("unexpected line %q in %s", line, listing)
		}
		path, err := rlocation(rloc)
		if err != nil {
			return err
		}
		target := filepath.Join(home, filepath.FromSlash(dest))
		if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
			return err
		}
		if err := symlink(path, target); err != nil {
			return err
		}
	}
	return nil
}

// symlink points link at the final path of path, unless it already leads to that file, as when
// concurrent runs link it too.
func symlink(path, link string) error {
	final, err := finalPath(path)
	if err != nil {
		return err
	}
	file, err := os.Stat(final)
	if err != nil {
		return err
	}
	if sameFile(link, file) {
		return nil
	}
	if err := os.Remove(link); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := os.Symlink(final, link); err != nil && !sameFile(link, file) {
		return err
	}
	return nil
}

func sameFile(path string, file fs.FileInfo) bool {
	info, err := os.Stat(path)
	return err == nil && os.SameFile(info, file)
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, "launcher:", err)
	os.Exit(1)
}
