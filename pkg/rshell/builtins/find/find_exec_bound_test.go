// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package find_test

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/rshell/builtins/testutil"
	"github.com/DataDog/datadog-agent/pkg/rshell/interp"
)

// execAllocLimit is far above what a rejected -exec needs, and far below
// what building the oversized command line would allocate (about 300 MiB in
// each test below).
const execAllocLimit = 64 << 20

// allocDuring returns the bytes allocated process-wide while f runs.
func allocDuring(f func()) uint64 {
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	f()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

// longStartPath returns a starting point of about 1 KiB that names target.
// find substitutes the starting point verbatim for {}.
func longStartPath() string {
	return strings.Repeat("./", 500) + "target"
}

// VULN-4541: a command template that repeats {} must be rejected before the
// generated command is built, whether {} sits in the command name (which
// was expanded before the allowlist check) or in the arguments (which had
// no size check at all).
func TestFindExecRepeatedPlaceholderRejectedBeforeSubstitution(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "target"), nil, 0o644))
	// Quoted so the interpreter passes the template to find as one literal
	// word rather than brace-expanding it.
	markers := "'" + strings.Repeat("{}", 300_000) + "'" // 300k x ~1 KiB = ~300 MiB if built

	for _, tc := range []struct {
		name    string
		script  string
		allowed []string
	}{
		{
			name:    "command name, nested command not allowed",
			script:  "find " + longStartPath() + " -exec " + markers + " \\;",
			allowed: []string{"rshell:find"},
		},
		{
			name:    "arguments, nested command allowed",
			script:  "find " + longStartPath() + " -exec echo " + markers + " \\;",
			allowed: []string{"rshell:find", "rshell:echo"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr string
			var code int
			alloc := allocDuring(func() {
				stdout, stderr, code = testutil.RunScript(t, tc.script, dir,
					interp.AllowedPaths([]string{dir}),
					interp.AllowedCommands(tc.allowed))
			})
			assert.Equal(t, 1, code)
			assert.Empty(t, stdout, "the nested command must not run")
			assert.Equal(t, "find: -exec: argument list too long\n", stderr)
			assert.Less(t, alloc, uint64(execAllocLimit), "oversized -exec command line was materialized")
		})
	}
}

// Ordinary -exec and -execdir substitutions are unaffected.
func TestFindExecNormalSubstitutionUnaffected(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(dir, "sub"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "sub", "f.txt"), nil, 0o644))
	opts := []interp.RunnerOption{
		interp.AllowedPaths([]string{dir}),
		interp.AllowedCommands([]string{"rshell:find", "rshell:echo"}),
	}

	stdout, stderr, code := testutil.RunScript(t, "find sub -name f.txt -exec echo [{}] {}{} \\;", dir, opts...)
	assert.Equal(t, 0, code, "stderr=%q", stderr)
	assert.Equal(t, "[sub/f.txt] sub/f.txtsub/f.txt\n", stdout)

	stdout, stderr, code = testutil.RunScript(t, "find sub -name f.txt -execdir echo {} \\;", dir, opts...)
	assert.Equal(t, 0, code, "stderr=%q", stderr)
	assert.Equal(t, "./f.txt\n", stdout)
}

type epipeWriter struct{}

func (epipeWriter) Write([]byte) (int, error) { return 0, syscall.EPIPE }

// TestFindExecBrokenPipePreservesPredicateSemantics verifies that when a child
// command run via find -exec hits a broken stdout pipe (EPIPE), find preserves
// the child's exit code for predicate evaluation rather than unconditionally
// treating the predicate as false.
func TestFindExecBrokenPipePreservesPredicateSemantics(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "a.txt"), []byte("hello\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "z.txt"), []byte("world\n"), 0o644))

	t.Run("echo returning 0 on EPIPE evaluates true and does not trigger -o -quit", func(t *testing.T) {
		var errBuf bytes.Buffer
		_, _, code := testutil.RunScript(t,
			"find . \\( -exec echo {} \\; -o -quit \\) -name z.txt -exec cat missing_sentinel \\;",
			dir,
			interp.AllowedPaths([]string{dir}),
			interp.StdIO(nil, epipeWriter{}, &errBuf),
		)
		assert.Equal(t, 0, code)
		assert.Contains(t, errBuf.String(), "missing_sentinel",
			"find must continue past EPIPE to visit z.txt instead of triggering -o -quit")
	})

	t.Run("child returning non-zero after EPIPE still evaluates false", func(t *testing.T) {
		var errBuf bytes.Buffer
		_, _, code := testutil.RunScript(t,
			"find a.txt -exec cat missing_operand {} \\; -o -exec cat fallback_sentinel \\;",
			dir,
			interp.AllowedPaths([]string{dir}),
			interp.StdIO(nil, epipeWriter{}, &errBuf),
		)
		assert.Equal(t, 0, code)
		assert.Contains(t, errBuf.String(), "missing_operand")
		assert.Contains(t, errBuf.String(), "fallback_sentinel",
			"child returning non-zero alongside broken pipe must still take the -o fallback")
	})
}

// TestFindExecPipelineHeadNoSpuriousQuit verifies the real pipeline case
// `find ... -exec echo ... \; -o -quit | head -n 1`: once head -n 1 closes the
// pipe and subsequent echo invocations hit SIGPIPE/EPIPE, find must still treat
// echo (exit 0) as matched rather than executing -o -quit and stopping early.
func TestFindExecPipelineHeadNoSpuriousQuit(t *testing.T) {
	dir := t.TempDir()
	dir1 := filepath.Join(dir, "d1")
	dir2 := filepath.Join(dir, "d2")
	require.NoError(t, os.Mkdir(dir1, 0o755))
	require.NoError(t, os.Mkdir(dir2, 0o755))
	// 150 files * ~2.5 KiB per echo line ≈ 375 KiB, well above the 64 KiB OS
	// pipe buffer so head -n 1 closes the pipe while find is still in d1.
	for i := range 150 {
		require.NoError(t, os.WriteFile(filepath.Join(dir1, fmt.Sprintf("f%03d", i)), nil, 0o644))
	}
	require.NoError(t, os.WriteFile(filepath.Join(dir2, "sentinel.txt"), nil, 0o644))

	pad := strings.Repeat("x", 2500)
	script := fmt.Sprintf(
		"find d1 d2 \\( -exec echo %s {} \\; -o -quit \\) -name sentinel.txt -exec cat missing_sentinel \\; | head -n 1",
		pad,
	)
	stdout, stderr, code := testutil.RunScript(t, script, dir, interp.AllowedPaths([]string{dir}))
	assert.Equal(t, 0, code)
	assert.Equal(t, fmt.Sprintf("%s d1\n", pad), stdout)
	assert.Contains(t, stderr, "missing_sentinel",
		"find must finish d1 and reach d2/sentinel.txt without -o -quit firing on broken pipe")

	// Also exercise the exact expression from the review comment.
	stdout, stderr, code = testutil.RunScript(t, "find . -exec echo {} \\; -o -quit | head -n 1", dir, interp.AllowedPaths([]string{dir}))
	assert.Equal(t, 0, code)
	assert.Equal(t, ".\n", stdout)
	assert.Empty(t, stderr)
}
