// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package interp

import (
	"bytes"
	"context"
	"errors"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"mvdan.cc/sh/v3/expand"
	"mvdan.cc/sh/v3/syntax"
)

func runExpansionScript(t *testing.T, script string, opts ...RunnerOption) (string, string, error) {
	t.Helper()
	prog, err := ParseScript(script, "")
	if err != nil {
		t.Fatalf("ParseScript: %v", err)
	}
	var stdout, stderr bytes.Buffer
	opts = append(opts, StdIO(nil, &stdout, &stderr))
	runner, err := New(opts...)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { runner.Close() })
	err = runner.Run(context.Background(), prog)
	return stdout.String(), stderr.String(), err
}

func requireExitStatus(t *testing.T, err error, want ExitStatus) {
	t.Helper()
	var status ExitStatus
	if !errors.As(err, &status) || status != want {
		t.Fatalf("exit error = %v, want status %d", err, want)
	}
}

func TestDeniedCommandSkipsRemainingArgumentExpansion(t *testing.T) {
	stdout, stderr, err := runExpansionScript(t,
		"cat \"$(echo SIDE_EFFECT >&2)\"\nevilcmd_not_allowed {1..3000000}",
		AllowedCommands([]string{"rshell:echo"}),
	)
	requireExitStatus(t, err, 127)
	if stdout != "" {
		t.Fatalf("stdout = %q, want empty", stdout)
	}
	if strings.Contains(stderr, "SIDE_EFFECT") {
		t.Fatalf("denied command expanded a later argument: stderr=%q", stderr)
	}
	if !strings.Contains(stderr, "cat: command not allowed") {
		t.Fatalf("stderr = %q, want command-policy rejection", stderr)
	}
	if !strings.Contains(stderr, "evilcmd_not_allowed: command not allowed") {
		t.Fatalf("stderr = %q, want brace PoC command-policy rejection", stderr)
	}
	if strings.Contains(stderr, "expansion exceeds") {
		t.Fatalf("denied command evaluated brace expansion: stderr=%q", stderr)
	}
}

func TestBraceExpansionLimit(t *testing.T) {
	_, stderr, err := runExpansionScript(t,
		"true {1..100000}",
		AllowedCommands([]string{"rshell:true"}),
	)
	requireExitStatus(t, err, 1)
	if !strings.Contains(stderr, "expansion exceeds maximum field count") {
		t.Fatalf("stderr = %q, want field-count limit", stderr)
	}
}

func TestBraceExpansionWorkLimit(t *testing.T) {
	chain := strings.Repeat("{a..a}", 6000)
	for name, script := range map[string]string{
		"chained single-valued ranges": "true " + chain,
		"nested alternatives":          "true " + strings.Repeat("{a,", 1000) + strings.Repeat("}", 1000),
		"unclosed braces":              "true " + strings.Repeat("{a", 2000),
		"many parts beside braces":     "true " + strings.Repeat("{a,b}", 8) + strings.Repeat("$e", 20000),
		"alternatives without fields":  "true " + strings.Repeat("{$e,$e}", 14) + strings.Repeat("$e", 5000),
		"blank values in alternatives": "true " + strings.Repeat("{$S,$S}", 8),
		"command name":                 chain,
		"for-loop word list":           "for v in " + chain + "; do :; done",
	} {
		t.Run(name, func(t *testing.T) {
			start := time.Now()
			stdout, stderr, err := runExpansionScript(t, script+"\necho AFTER",
				AllowedCommands([]string{"rshell:true", "rshell:echo"}),
				Env("S="+strings.Repeat(" ", 64<<10)),
			)
			if elapsed := time.Since(start); elapsed > 5*time.Second {
				t.Fatalf("expansion took %v, want rejection before expanding", elapsed)
			}
			requireExitStatus(t, err, 1)
			if stdout != "" {
				t.Fatalf("stdout = %q, want script aborted before echo", stdout)
			}
			if !strings.Contains(stderr, "brace expansion exceeds maximum word complexity") {
				t.Fatalf("stderr = %q, want brace complexity limit", stderr)
			}
		})
	}
}

func TestBraceExpansionBelowWorkLimit(t *testing.T) {
	stdout, stderr, err := runExpansionScript(t,
		"echo pre{a,b}mid{1..3}post {x,{y,z}}w\necho "+strings.Repeat("{a..a}", 300)+
			"\necho "+strings.Repeat("{}", 2000),
		AllowedCommands([]string{"rshell:echo"}),
	)
	if err != nil {
		t.Fatalf("Run: %v, stderr=%q", err, stderr)
	}
	want := "preamid1post preamid2post preamid3post prebmid1post prebmid2post prebmid3post xw yw zw\n" +
		strings.Repeat("a", 300) + "\n" + strings.Repeat("{}", 2000) + "\n"
	if stdout != want {
		t.Fatalf("stdout = %q, want %q", stdout, want)
	}

	// A wide list costs each alternative only its own element.
	list := make([]string, 6000)
	for i := range list {
		list[i] = strconv.Itoa(i)
	}
	stdout, stderr, err = runExpansionScript(t, "echo {"+strings.Join(list, ",")+"}",
		AllowedCommands([]string{"rshell:echo"}),
	)
	if err != nil {
		t.Fatalf("Run: %v, stderr=%q", err, stderr)
	}
	if got := strings.Fields(stdout); len(got) != len(list) || got[len(got)-1] != "5999" {
		t.Fatalf("got %d fields, want %d ending in 5999", len(got), len(list))
	}

	// The most alternatives expand.BracesSeq allows still expand.
	stdout, stderr, err = runExpansionScript(t, "echo "+strings.Repeat("{a,b}", 14)+"\necho {1..16384}",
		AllowedCommands([]string{"rshell:echo"}),
	)
	if err != nil {
		t.Fatalf("Run: %v, stderr=%q", err, stderr)
	}
	if got := len(strings.Fields(stdout)); got != 2*16384 {
		t.Fatalf("got %d fields, want %d", got, 2*16384)
	}
}

func TestRedirectExpansionLimits(t *testing.T) {
	for _, script := range []string{
		"true < {1..100000}",
		"true < " + strings.Repeat("$X", 11),
		"value=$(< " + strings.Repeat("$X", 11) + ")",
	} {
		t.Run(script, func(t *testing.T) {
			stdout, stderr, err := runExpansionScript(t, script+"\necho SHOULD_NOT_RUN",
				Env("X="+strings.Repeat("x", 1<<20)),
				AllowedCommands([]string{"rshell:true", "rshell:echo", "rshell:cat"}),
			)
			requireExitStatus(t, err, 1)
			if stdout != "" || !strings.Contains(stderr, "expansion exceeds") {
				t.Fatalf("stdout=%q, stderr=%q, want fatal expansion limit", stdout, stderr)
			}
		})
	}
}

func TestExpandedArgumentCountLimitSpansWords(t *testing.T) {
	_, stderr, err := runExpansionScript(t,
		"true {1..8192} {1..8193}",
		AllowedCommands([]string{"rshell:true"}),
	)
	requireExitStatus(t, err, 1)
	if !strings.Contains(stderr, "expansion exceeds maximum field count") {
		t.Fatalf("stderr = %q, want field-count limit", stderr)
	}
}

func TestExpandedArgumentCountLimitAllowsBoundary(t *testing.T) {
	_, stderr, err := runExpansionScript(t,
		"true {1..16384}",
		AllowedCommands([]string{"rshell:true"}),
	)
	if err != nil {
		t.Fatalf("Run: %v, stderr=%q", err, stderr)
	}
}

func TestNonWhitespaceIFSEmptyFieldsCountTowardLimit(t *testing.T) {
	for _, count := range []int{MaxExpandedArgumentsPerCommand, MaxExpandedArgumentsPerCommand + 1} {
		stdout, stderr, err := runExpansionScript(t, "IFS=:; true $X\necho after",
			Env("X="+strings.Repeat(":", count)),
			AllowedCommands([]string{"rshell:true", "rshell:echo"}),
		)
		if count == MaxExpandedArgumentsPerCommand {
			if err != nil || stdout != "after\n" || stderr != "" {
				t.Fatalf("at limit: stdout=%q, stderr=%q, err=%v", stdout, stderr, err)
			}
		} else {
			requireExitStatus(t, err, 1)
			if stdout != "" || !strings.Contains(stderr, "expansion exceeds maximum field count") {
				t.Fatalf("over limit: stdout=%q, stderr=%q", stdout, stderr)
			}
		}
	}

	// Empty fields from an unquoted command substitution are charged before a
	// following substitution runs.
	stdout, stderr, err := runExpansionScript(t,
		"IFS=:; true {1..16383} $(printf '::')$(echo REACHED >&2)\necho after",
		AllowedCommands([]string{"rshell:true", "rshell:printf", "rshell:echo"}),
	)
	requireExitStatus(t, err, 1)
	if stdout != "" || strings.Contains(stderr, "REACHED") || !strings.Contains(stderr, "expansion exceeds maximum field count") {
		t.Fatalf("subst empty-field limit: stdout=%q, stderr=%q", stdout, stderr)
	}

	// Expanding a parameter followed by a command substitution in the same word
	// must stay within the field budget at the exact argument limit.
	stdout, stderr, err = runExpansionScript(t,
		"IFS=:; P='a:b:c'; true {1..16380} $P$(printf ':d')\necho after",
		AllowedCommands([]string{"rshell:true", "rshell:printf", "rshell:echo"}),
	)
	if err != nil || stdout != "after\n" || stderr != "" {
		t.Fatalf("param+subst at limit: stdout=%q, stderr=%q, err=%v", stdout, stderr, err)
	}
}

func TestCheckNonWhitespaceIFSAmbiguousRedirect(t *testing.T) {
	dir := t.TempDir()
	runner := checkRunner(t,
		AllowedPaths([]string{dir}),
		AllowedCommands([]string{"rshell:cat"}),
	)
	cases := []struct {
		name   string
		script string
	}{
		{
			// Without the empty-field fix, the leading "|" is dropped and Check allows
			// reading dir/input.txt instead of flagging an ambiguous redirect.
			name:   "leading delimiter",
			script: "IFS='|'\ntarget='|" + dir + "/input.txt'\ncat < $target\n",
		},
		{
			// Redirect checking stops after two fields, so a target expanding past
			// MaxExpandedArgumentsPerCommand+2 fields must still be classified as
			// deterministically ambiguous rather than requiring execution.
			name:   "exceeds argument limit",
			script: "IFS=:\ntarget='" + strings.Repeat(":", MaxExpandedArgumentsPerCommand+10) + "'\ncat < $target\n",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := checkScript(t, runner, tc.script)
			if res.Status != CheckDenied {
				t.Fatalf("status = %v, want %v (issues: %+v)", res.Status, CheckDenied, res.Issues)
			}
			if checkHasIssue(res, CheckRequiresExecution) {
				t.Fatalf("unexpected CheckRequiresExecution in %+v", res.Commands)
			}
			foundAmbiguous := false
			for _, cmd := range res.Commands {
				for _, issue := range cmd.Issues {
					if issue.Code == CheckInvalidArguments && strings.Contains(issue.Message, "ambiguous redirect") {
						foundAmbiguous = true
					}
				}
			}
			if !foundAmbiguous {
				t.Fatalf("expected ambiguous redirect issue in %+v", res.Commands)
			}
		})
	}
}

func TestForEachCheckFieldNonWhitespaceIFSBraces(t *testing.T) {
	cases := []struct {
		name   string
		script string
		env    []string
		want   []string
	}{
		{
			name:   "split expansion inside brace",
			script: `echo {$x,b}`,
			env:    []string{"IFS=:", "x=p:q"},
			want:   []string{"p", "q", "b"},
		},
		{
			name:   "vanished expansion does not re-run SplitBraces",
			script: `echo {1${x}..3}`,
			env:    []string{"IFS=:", "x="},
			want:   []string{"{1..3}"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			prog, err := ParseScript(tc.script, "")
			if err != nil {
				t.Fatalf("ParseScript: %v", err)
			}
			call := prog.Stmts[0].Cmd.(*syntax.CallExpr)
			word := call.Args[1]
			cfg := &expand.Config{Env: expand.ListEnviron(tc.env...)}
			var got []string
			ok := forEachCheckField(cfg, word, func(field string, err error) bool {
				if err != nil {
					t.Fatalf("unexpected field error: %v", err)
				}
				got = append(got, field)
				return true
			})
			if !ok {
				t.Fatal("forEachCheckField returned ok=false")
			}
			if len(got) != len(tc.want) || strings.Join(got, "\x00") != strings.Join(tc.want, "\x00") {
				t.Fatalf("fields = %q, want %q", got, tc.want)
			}
		})
	}

	// Check() keeps unquoted braces indeterminate rather than running path
	// checks on unsplit brace fragments.
	dir := t.TempDir()
	runner := checkRunner(t,
		AllowedPaths([]string{dir}),
		AllowedCommands([]string{"rshell:cat"}),
	)
	res := checkScript(t, runner, "IFS=:; x=p:q; cat {$x,b}\n")
	if res.Status != CheckIndeterminate || !checkHasIssue(res, CheckRequiresExecution) || checkHasIssue(res, CheckPathNotAllowed) {
		t.Fatalf("Check with braces = %+v, want CheckIndeterminate without path denial", res)
	}
}

func TestExpandedArgumentByteLimit(t *testing.T) {
	value := strings.Repeat("x", 1<<20)
	script := "true " + strings.TrimSpace(strings.Repeat("$X ", 11))
	for _, prefix := range []string{"", "IFS=:; "} {
		_, stderr, err := runExpansionScript(t, prefix+script,
			Env("X="+value),
			AllowedCommands([]string{"rshell:true"}),
		)
		requireExitStatus(t, err, 1)
		if !strings.Contains(stderr, "expansion exceeds maximum command size") {
			t.Fatalf("stderr = %q, want command expansion byte limit", stderr)
		}
	}
}

func TestAssignmentExpansionCheckedBeforeJoining(t *testing.T) {
	value := strings.Repeat("x", 768<<10)
	stdout, stderr, err := runExpansionScript(t,
		"Y=$X$X\necho SHOULD_NOT_RUN",
		Env("X="+value),
		AllowedCommands([]string{"rshell:echo"}),
	)
	requireExitStatus(t, err, 1)
	if stdout != "" {
		t.Fatalf("stdout = %q, want empty", stdout)
	}
	if !strings.Contains(stderr, "Y: value too large") {
		t.Fatalf("stderr = %q, want assignment size limit", stderr)
	}
}

func TestAssignmentCommandSubstitutionWithLiteralAllowed(t *testing.T) {
	stdout, stderr, err := runExpansionScript(t,
		"X=prefix$(echo value)\necho $X",
		AllowedCommands([]string{"rshell:echo"}),
	)
	if err != nil {
		t.Fatalf("Run: %v, stderr=%q", err, stderr)
	}
	if stdout != "prefixvalue\n" {
		t.Fatalf("stdout = %q, want %q", stdout, "prefixvalue\\n")
	}
}

func TestHeredocExpansionCheckedBeforeJoining(t *testing.T) {
	value := strings.Repeat("x", 1<<20)
	script := "cat <<EOF\n" + strings.Repeat("$X", 11) + "\nEOF\necho SHOULD_NOT_RUN"
	stdout, stderr, err := runExpansionScript(t, script,
		Env("X="+value),
		AllowedCommands([]string{"rshell:cat", "rshell:echo"}),
	)
	requireExitStatus(t, err, 1)
	if stdout != "" {
		t.Fatalf("stdout = %q, want empty", stdout)
	}
	if !strings.Contains(stderr, "heredoc: content exceeds maximum size") {
		t.Fatalf("stderr = %q, want heredoc expansion limit", stderr)
	}
}

func TestExpansionRunBudgetSharedWithSubshell(t *testing.T) {
	runner, err := New()
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { runner.Close() })
	runner.Reset()
	runner.expansionByteCount = &atomic.Int64{}
	sub := runner.subshell(false)
	if sub.expansionByteCount != runner.expansionByteCount {
		t.Fatal("subshell did not inherit the run-wide expansion budget")
	}
	if err := runner.chargeExpansionBytes(MaxExpandedBytesPerRun); err != nil {
		t.Fatalf("charging exactly the run limit: %v", err)
	}
	if err := sub.chargeExpansionBytes(1); err == nil {
		t.Fatal("subshell expansion exceeded the shared run budget without an error")
	}
}

func TestExpansionLimitStopsOuterScript(t *testing.T) {
	for name, script := range map[string]string{
		"command substitution": `echo "$(true {1..100000})"`,
		"subshell":             `(true {1..100000})`,
		"pipeline":             `true {1..100000} | true`,
	} {
		t.Run(name, func(t *testing.T) {
			stdout, stderr, err := runExpansionScript(t,
				script+"\necho SHOULD_NOT_RUN",
				AllowedCommands([]string{"rshell:echo", "rshell:true"}),
			)
			requireExitStatus(t, err, 1)
			if stdout != "" {
				t.Fatalf("stdout = %q, want empty", stdout)
			}
			if !strings.Contains(stderr, "expansion exceeds maximum field count") {
				t.Fatalf("stderr = %q, want field-count limit", stderr)
			}
		})
	}
}
