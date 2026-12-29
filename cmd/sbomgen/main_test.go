// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && trivy && containerd && docker && crio

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// runMainEnv makes the test binary run sbomgen in place of the tests.
const runMainEnv = "SBOMGEN_TEST_RUN_MAIN"

func TestMain(m *testing.M) {
	if os.Getenv(runMainEnv) == "1" {
		main()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// sbomgenCmd returns the command that runs sbomgen with args, in a TMPDIR
// of its own that sbomgen must leave empty.
func sbomgenCmd(t *testing.T, args ...string) *exec.Cmd {
	t.Helper()
	exe, err := os.Executable()
	require.NoError(t, err)
	tmp := t.TempDir()
	t.Cleanup(func() {
		entries, err := os.ReadDir(tmp)
		require.NoError(t, err)
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		assert.Empty(t, names, "left in TMPDIR")
	})
	cmd := exec.Command(exe, args...)
	cmd.Env = append(os.Environ(), runMainEnv+"=1", "TMPDIR="+tmp)
	return cmd
}

// exitCode returns the exit status of a command whose Run returned err.
func exitCode(t *testing.T, err error) int {
	t.Helper()
	if exit, ok := errors.AsType[*exec.ExitError](err); ok {
		return exit.ExitCode()
	}
	require.NoError(t, err)
	return 0
}

// runSbomgen runs sbomgen with args and returns its exit status, standard
// output and standard error.
func runSbomgen(t *testing.T, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	cmd := sbomgenCmd(t, args...)
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	code = exitCode(t, cmd.Run())
	return code, out.String(), errOut.String()
}

// writeRoot writes files, by path and content, under a new directory and
// returns it.
func writeRoot(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for name, data := range files {
		path := filepath.Join(root, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(data), 0o644))
	}
	return root
}

// assertProfile checks that path holds a CPU profile, which pprof writes
// gzipped.
func assertProfile(t *testing.T, path string) {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.True(t, bytes.HasPrefix(data, []byte{0x1f, 0x8b}), "the CPU profile holds %d bytes, gzip expected", len(data))
}

// TestExitStatus checks that sbomgen exits with status 1 on an error, and
// prints the usage for the errors cobra finds in the command line alone.
func TestExitStatus(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing")
	tests := []struct {
		name      string
		args      []string
		want      string // a part of standard error
		wantUsage bool
	}{
		{name: "missing argument", args: []string{"fs"}, want: "requires at least 1 arg(s)", wantUsage: true},
		{name: "unknown flag", args: []string{"fs", "--bogus", missing}, want: "unknown flag: --bogus", wantUsage: true},
		{name: "unknown log level", args: []string{"--log-level=bogus", "fs", t.TempDir()}, want: "unknown log level: bogus"},
		{name: "missing scan root", args: []string{"fs", missing}, want: "cannot read scan root"},
		{name: "CPU profile in a missing directory", args: []string{"--cpuprofile", filepath.Join(missing, "cpu.pprof"), "fs", t.TempDir()}, want: "error creating CPU profile"},
		{name: "unknown strategy", args: []string{"docker", "--strategy=bogus", "{}"}, want: "unknown strategy: bogus"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			code, stdout, stderr := runSbomgen(t, tt.args...)
			assert.Equal(t, 1, code, "stderr: %s", stderr)
			assert.Empty(t, stdout)
			assert.Contains(t, stderr, "Error: ")
			assert.Contains(t, stderr, tt.want)
			assert.Equal(t, tt.wantUsage, strings.Contains(stderr, "Usage:"), "stderr: %s", stderr)
			if tt.wantUsage {
				assert.Contains(t, stderr, `(default "info")`)
			}
		})
	}
}

// TestCPUProfileOnError checks that sbomgen writes its CPU profile when the
// scan returns an error.
func TestCPUProfileOnError(t *testing.T) {
	profile := filepath.Join(t.TempDir(), "cpu.pprof")
	code, _, stderr := runSbomgen(t, "--cpuprofile", profile, "fs", filepath.Join(t.TempDir(), "missing"))
	assert.Equal(t, 1, code, "stderr: %s", stderr)
	assertProfile(t, profile)
}

// TestOutput checks that a scan prints the SBOM alone on standard output, and
// its log messages and usage index on standard error.
func TestOutput(t *testing.T) {
	root := writeRoot(t, map[string]string{
		"etc/os-release":       "ID=alpine\nVERSION_ID=3.20.0\n",
		"lib/apk/db/installed": "P:musl\nV:1.2.5-r0\nA:x86_64\no:musl\n\n",
	})
	for _, tt := range []struct {
		name  string
		args  []string
		debug bool
	}{
		{name: "default"},
		{name: "debug", args: []string{"--log-level", "debug", "--usage-index"}, debug: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			profile := filepath.Join(t.TempDir(), "cpu.pprof")
			args := slices.Concat(tt.args, []string{"--analyzers", "os", "--cpuprofile", profile, "fs", root})
			code, stdout, stderr := runSbomgen(t, args...)
			require.Equal(t, 0, code, "stderr: %s", stderr)
			assert.NotContains(t, stderr, "Error:")
			assert.True(t, strings.HasSuffix(stdout, "\n"), "stdout: %s", stdout)
			bom, ok := strings.CutPrefix(stdout, "sbom: ")
			require.True(t, ok, "stdout: %s", stdout)
			var doc struct {
				Components []struct {
					Name string `json:"name"`
				} `json:"components"`
			}
			require.NoError(t, json.Unmarshal([]byte(bom), &doc))
			var names []string
			for _, c := range doc.Components {
				names = append(names, c.Name)
			}
			assert.Contains(t, names, "musl")
			if tt.debug {
				assert.Regexp(t, `(?m)^DEBUG `, stderr)
				assert.Regexp(t, `(?m)^usage index: 1 components, \d+ anchors, \d+ bytes$`, stderr)
			} else {
				assert.NotContains(t, stderr, "DEBUG")
				assert.NotContains(t, stderr, "usage index")
			}
			assertProfile(t, profile)
		})
	}
}

// TestUnreadablePaths checks that sbomgen prints the "could not read" message
// of a scan at its default level.
func TestUnreadablePaths(t *testing.T) {
	root := t.TempDir()
	secret := filepath.Join(root, "secret")
	require.NoError(t, os.Mkdir(secret, 0o000))
	if f, err := os.Open(secret); err == nil {
		f.Close()
		t.Skip("this user reads a directory of mode 0")
	}
	code, stdout, stderr := runSbomgen(t, "--analyzers", "languages", "fs", root)
	require.Equal(t, 0, code, "stderr: %s", stderr)
	assert.True(t, strings.HasPrefix(stdout, "sbom: "), "stdout: %s", stdout)
	assert.Contains(t, stderr, "INFO SBOM scan of "+root+" could not read 1 path")
}

// TestWriteError checks that an error writing the SBOM gives exit status 1.
func TestWriteError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stdout")
	require.NoError(t, os.WriteFile(path, nil, 0o644))
	stdout, err := os.Open(path)
	require.NoError(t, err)
	defer stdout.Close()
	cmd := sbomgenCmd(t, "--analyzers", "os", "fs", t.TempDir())
	var stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = stdout, &stderr
	assert.Equal(t, 1, exitCode(t, cmd.Run()), "stderr: %s", stderr.String())
	assert.Contains(t, stderr.String(), "bad file descriptor")
}

func TestUnmarshalImageMetadataFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "meta.json")
	require.NoError(t, os.WriteFile(path, []byte(`{"ID":"sha256:3333","Name":"alpine"}`), 0o644))

	imageMeta, err := unmarshalImageMetadata("@" + path)
	require.NoError(t, err)
	assert.Equal(t, "sha256:3333", imageMeta.ID)
	assert.Equal(t, "alpine", imageMeta.Name)
}
