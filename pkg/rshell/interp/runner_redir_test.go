// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package interp

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestRunnerRedir_ReadOnlyModeBlocksFileTarget verifies that file-target output
// redirects are blocked at validation time (exit 2) in read-only mode.
func TestRunnerRedir_ReadOnlyModeBlocksFileTarget(t *testing.T) {
	scripts := []string{
		"echo x > out.txt",
		"echo x >> out.txt",
		"echo x 2> out.txt",
		"echo x &> out.txt",
	}
	for _, script := range scripts {
		t.Run(script, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			r, err := New(allowAllCommandsOpt(), StdIO(nil, &stdout, &stderr))
			require.NoError(t, err)
			t.Cleanup(func() { _ = r.Close() })

			err = r.Run(context.Background(), parseScript(t, script))
			require.Error(t, err)
			var es ExitStatus
			require.True(t, errors.As(err, &es))
			assert.Equal(t, ExitStatus(2), es, "read-only file redirect must be exit 2, not %d", int(es))
			assert.Empty(t, stdout.String())
		})
	}
}

// TestRunnerRedir_DevNullAlwaysAccepted verifies /dev/null redirects work in
// both modes without touching the sandbox.
func TestRunnerRedir_DevNullAlwaysAccepted(t *testing.T) {
	cases := []struct {
		script     string
		wantStdout string
	}{
		// > /dev/null discards stdout; nothing on stdout.
		{"echo x > /dev/null", ""},
		// 2> /dev/null discards stderr; stdout still has the echo output.
		{"echo x 2> /dev/null", "x\n"},
		// &> /dev/null discards both; nothing on stdout.
		{"echo x &> /dev/null", ""},
	}
	for _, remMode := range []bool{false, true} {
		for _, tc := range cases {
			t.Run(tc.script, func(t *testing.T) {
				var stdout, stderr bytes.Buffer
				opts := []RunnerOption{allowAllCommandsOpt(), StdIO(nil, &stdout, &stderr)}
				if remMode {
					opts = append(opts, WithMode(ModeRemediation))
				}
				r, err := New(opts...)
				require.NoError(t, err)
				t.Cleanup(func() { _ = r.Close() })

				err = r.Run(context.Background(), parseScript(t, tc.script))
				require.NoError(t, err, "stderr=%q", stderr.String())
				assert.Equal(t, tc.wantStdout, stdout.String())
			})
		}
	}
}

// TestRunnerRedir_RemediationModeTruncatesOnOverwrite verifies that a second >
// truncates the previous content.
func TestRunnerRedir_RemediationModeTruncatesOnOverwrite(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "out.txt"), []byte("old-content\n"), 0o600))

	var stdout, stderr bytes.Buffer
	r, err := New(
		allowAllCommandsOpt(),
		StdIO(nil, &stdout, &stderr),
		AllowedPaths([]string{dir + ":rw"}),
		WithMode(ModeRemediation),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = r.Close() })
	r.Dir = dir

	err = r.Run(context.Background(), parseScript(t, "echo new > out.txt"))
	require.NoError(t, err)

	data, err := os.ReadFile(filepath.Join(dir, "out.txt"))
	require.NoError(t, err)
	assert.Equal(t, "new\n", string(data), "second > must truncate, not append")
}

// TestRunnerRedir_FdCheckPreventsCommandSubstitution verifies that fd validation
// happens before word expansion. In remediation mode, 3>$(cmd) must be caught
// at validation time (exit 2) — the substitution must not execute.
func TestRunnerRedir_FdCheckPreventsCommandSubstitution(t *testing.T) {
	dir := t.TempDir()
	sentinel := filepath.Join(dir, "executed")

	var stdout, stderr bytes.Buffer
	r, err := New(
		allowAllCommandsOpt(),
		StdIO(nil, &stdout, &stderr),
		AllowedPaths([]string{dir}),
		WithMode(ModeRemediation),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = r.Close() })
	r.Dir = dir

	// If the substitution runs, it creates the sentinel file.
	script := `echo x 3>$(echo ` + sentinel + `)`
	err = r.Run(context.Background(), parseScript(t, script))
	require.Error(t, err)

	var es ExitStatus
	require.True(t, errors.As(err, &es))
	assert.Equal(t, ExitStatus(2), es, "3> must be rejected at validation, not at runtime")

	_, statErr := os.Stat(sentinel)
	assert.True(t, errors.Is(statErr, os.ErrNotExist),
		"command substitution inside 3> target must not execute; sentinel was created")
}

// TestRunnerRedir_DashHdocTabStripping verifies POSIX/Bash <<- tab stripping:
// leading tabs on physical lines are removed before expansion, tabs following
// expansions or non-tab characters on the same line are preserved, and tabs
// produced by expansions are untouched.
func TestRunnerRedir_DashHdocTabStripping(t *testing.T) {
	cases := []struct {
		name       string
		script     string
		wantStdout string
	}{
		{
			name:       "tab after variable expansion",
			script:     "x=first\ncat <<-EOF\n\t$x\tsecond\n\tEOF\n",
			wantStdout: "first\tsecond\n",
		},
		{
			name:       "variable at col 0 followed by tab",
			script:     "x=first\ncat <<-EOF\n$x\tsecond\nEOF\n",
			wantStdout: "first\tsecond\n",
		},
		{
			name:       "empty variable before tab preserves tab",
			script:     "x=\"\"\ncat <<-EOF\n\t$x\tafter\n\tEOF\n",
			wantStdout: "\tafter\n",
		},
		{
			name:       "multiple expansions separated by tabs",
			script:     "a=1\nb=2\nc=3\ncat <<-EOF\n\t$a\t$b\t$c\n\tEOF\n",
			wantStdout: "1\t2\t3\n",
		},
		{
			name:       "command substitution followed by tab",
			script:     "cat <<-EOF\n\t$(echo hi)\tafter\n\tEOF\n",
			wantStdout: "hi\tafter\n",
		},
		{
			name:       "tabs produced by variable expansion preserved",
			script:     "x=$(printf '\\tline1\\n\\tline2')\ncat <<-EOF\n\t$x\n\tEOF\n",
			wantStdout: "\tline1\n\tline2\n",
		},
		{
			name:       "tabs produced by command substitution preserved",
			script:     "cat <<-EOF\n\t$(printf '\\tfoo\\n\\tbar')\tbaz\n\tEOF\n",
			wantStdout: "\tfoo\n\tbar\tbaz\n",
		},
		{
			name:       "leading empty line preserved",
			script:     "cat <<-EOF\n\n\thello\n\tEOF\n",
			wantStdout: "\nhello\n",
		},
		{
			name:       "leading tab-only line preserved as blank line",
			script:     "cat <<-EOF\n\t\n\thello\n\tEOF\n",
			wantStdout: "\nhello\n",
		},
		{
			name:       "only a single tab-only line",
			script:     "cat <<-EOF\n\t\n\tEOF\n",
			wantStdout: "\n",
		},
		{
			name:       "quoted delimiter preserves dollar and internal tab",
			script:     "x=first\ncat <<-'EOF'\n\t$x\tsecond\n\tEOF\n",
			wantStdout: "$x\tsecond\n",
		},
		{
			name:       "line continuation after text preserves tab on next physical line",
			script:     "cat <<-EOF\n\tfoo\\\n\tbar\n\tEOF\n",
			wantStdout: "foo\tbar\n",
		},
		{
			name:       "line continuation after only tabs strips next line tabs",
			script:     "cat <<-EOF\n\t\\\n\tbar\n\tEOF\n",
			wantStdout: "bar\n",
		},
		{
			name:       "repeated execution in loop does not mutate AST",
			script:     "for x in a b; do\ncat <<-EOF\n\t$x\tcol2\n\tEOF\ndone\n",
			wantStdout: "a\tcol2\nb\tcol2\n",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			r, err := New(allowAllCommandsOpt(), StdIO(nil, &stdout, &stderr))
			require.NoError(t, err)
			t.Cleanup(func() { _ = r.Close() })

			err = r.Run(context.Background(), parseScript(t, tc.script))
			require.NoError(t, err, "stderr=%q", stderr.String())
			assert.Equal(t, tc.wantStdout, stdout.String())
			assert.Empty(t, stderr.String())
		})
	}
}

// TestRunnerRedir_DashHdocPerLineExpansionLimits verifies that <<- expands one
// physical line at a time so per-CmdSubst intermediate reservations do not
// accumulate across lines, while per-line intermediate limits and total
// accumulated heredoc size limits are still enforced.
func TestRunnerRedir_DashHdocPerLineExpansionLimits(t *testing.T) {
	t.Run("many cmdsubst lines succeed", func(t *testing.T) {
		const lines = 12
		script := "cat <<-EOF\n" + strings.Repeat("\t$(echo x)\tcol2\n", lines) + "\tEOF\n"
		want := strings.Repeat("x\tcol2\n", lines)

		var stdout, stderr bytes.Buffer
		r, err := New(allowAllCommandsOpt(), StdIO(nil, &stdout, &stderr))
		require.NoError(t, err)
		t.Cleanup(func() { _ = r.Close() })

		err = r.Run(context.Background(), parseScript(t, script))
		require.NoError(t, err, "stderr=%q", stderr.String())
		assert.Equal(t, want, stdout.String())
		assert.Empty(t, stderr.String())
	})

	t.Run("accumulated size across lines enforces MaxHeredocBytes", func(t *testing.T) {
		value := strings.Repeat("x", 1<<20)
		script := "cat <<-EOF\n" + strings.Repeat("\t$X\n", 11) + "\tEOF\necho SHOULD_NOT_RUN\n"

		var stdout, stderr bytes.Buffer
		r, err := New(allowAllCommandsOpt(), Env("X="+value), StdIO(nil, &stdout, &stderr))
		require.NoError(t, err)
		t.Cleanup(func() { _ = r.Close() })

		err = r.Run(context.Background(), parseScript(t, script))
		require.Error(t, err)
		assert.Empty(t, stdout.String())
		assert.Contains(t, stderr.String(), "heredoc: content exceeds maximum size")
	})

	t.Run("single line exceeding intermediate cmdsubst reservation still rejected", func(t *testing.T) {
		script := "cat <<-EOF\n\t" + strings.Repeat("$(echo x)", 11) + "\n\tEOF\n"

		var stdout, stderr bytes.Buffer
		r, err := New(allowAllCommandsOpt(), StdIO(nil, &stdout, &stderr))
		require.NoError(t, err)
		t.Cleanup(func() { _ = r.Close() })

		err = r.Run(context.Background(), parseScript(t, script))
		require.Error(t, err)
		assert.Empty(t, stdout.String())
		assert.Contains(t, stderr.String(), "expansion exceeds maximum intermediate size")
	})
}
