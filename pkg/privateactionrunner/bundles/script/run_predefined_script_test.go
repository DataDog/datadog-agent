// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

//go:build !windows

// Regression tests for VULN-21287: runPredefinedScript task parameters must
// never be able to alter the shell syntax of the command they are interpolated
// into. The shell-invoking connection template used below (a shell -c command
// string with an interpolated parameter) is the platform-documented
// script-credentials-v1 pattern, and the parameterSchema is a plain type:string
// that passes shell metacharacters through validation.

package com_datadoghq_script

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/libs/privateconnection"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/types"
)

// runPredefinedScriptForTest drives the real RunPredefinedScriptHandler.Run
// with a script-credentials-v1 connection whose "hello" script command is the
// given YAML flow sequence, and the given task parameters.
func runPredefinedScriptForTest(t *testing.T, commandYAML string, parameters map[string]interface{}) (*RunPredefinedScriptOutputs, error) {
	t.Helper()
	connectionYAML := fmt.Sprintf(`
schemaId: script-credentials-v1
runPredefinedScript:
  hello:
    command: %s
    parameterSchema:
      properties:
        message:
          type: string
      required: ["message"]
`, commandYAML)

	task := &types.Task{}
	task.Data.Attributes = &types.Attributes{
		Name:     "runPredefinedScript",
		BundleID: "com.datadoghq.script",
		JobId:    "test-job-vuln21287",
		Inputs: map[string]interface{}{
			"scriptName": "hello",
			"parameters": parameters,
			"timeout":    30,
		},
	}
	credentials := &privateconnection.PrivateCredentials{
		Type: privateconnection.TokenAuthType,
		Tokens: []privateconnection.PrivateCredentialsToken{
			{Name: "configFileLocation", Value: connectionYAML},
		},
	}

	out, err := NewRunPredefinedScriptHandler().Run(context.Background(), task, credentials)
	if err != nil {
		return nil, err
	}
	outputs, ok := out.(*RunPredefinedScriptOutputs)
	if !ok {
		t.Fatalf("unexpected output type %T", out)
	}
	return outputs, nil
}

const shellTemplateCommand = `["/bin/sh", "-c", "echo '{{ parameters.message }}'"]`

// TestRunPredefinedScript_ShellCommandParameterStaysData reproduces the
// VULN21287 triage POC: a task parameter containing shell metacharacters,
// rendered into a shell-invoking connection command, must reach the shell
// strictly as data instead of being executed as shell syntax.
func TestRunPredefinedScript_ShellCommandParameterStaysData(t *testing.T) {
	markerPath := filepath.Join(t.TempDir(), "VULN21287_MARKER.txt")
	// Breakout payload from the triage POC: closes the operator's single
	// quote and would run `id` writing to the marker file.
	payload := fmt.Sprintf("x'; id > %s 2>&1; echo 'VULN21287_PWNED", markerPath)

	outputs, err := runPredefinedScriptForTest(t, shellTemplateCommand, map[string]interface{}{"message": payload})
	if err != nil {
		t.Fatalf("handler Run failed: %v", err)
	}

	// The payload must be echoed back verbatim: it is data in the script, not
	// code. Pre-fix, the injected `echo 'VULN21287_PWNED'` would have run and
	// its marker appeared in stdout on its own.
	if outputs.Stdout != payload {
		t.Errorf("stdout = %q, want the payload %q echoed back verbatim", outputs.Stdout, payload)
	}

	// The injected `id` must NOT have run.
	if _, err := os.Stat(markerPath); err == nil {
		t.Errorf("marker file %s was created: the parameter was executed as shell syntax", markerPath)
	} else {
		t.Logf("marker file %s correctly absent — the parameter stayed data", markerPath)
	}
}

// TestRunPredefinedScript_ShellCommandLegitimateValuesStillWork pins the
// legitimate values that must keep behaving exactly as before the fix.
func TestRunPredefinedScript_ShellCommandLegitimateValuesStillWork(t *testing.T) {
	tests := []struct {
		name    string
		message string
	}{
		{"spaces", "hello world"},
		{"unicode", "héllo wörld ✓"},
		{"dollar stays literal", "$HOME and `backticks` stay data"},
		// An apostrophe used to abort the shell with an unterminated quote
		// (echo 'it's a test'); with escaping it now prints correctly.
		{"apostrophe", "it's a test"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			outputs, err := runPredefinedScriptForTest(t, shellTemplateCommand, map[string]interface{}{"message": tc.message})
			if err != nil {
				t.Fatalf("handler Run failed: %v", err)
			}
			if outputs.Stdout != tc.message {
				t.Errorf("stdout = %q, want %q", outputs.Stdout, tc.message)
			}
		})
	}
}

// TestRunPredefinedScript_ArgvPositionParametersUnchanged pins that parameters
// interpolated into plain argv positions of non-shell commands keep being
// rendered raw — payload or not.
func TestRunPredefinedScript_ArgvPositionParametersUnchanged(t *testing.T) {
	markerPath := filepath.Join(t.TempDir(), "VULN21287_ARGVCTL.txt")
	payload := fmt.Sprintf("x'; id > %s 2>&1; echo 'VULN21287_PWNED", markerPath)

	outputs, err := runPredefinedScriptForTest(t, `["/usr/bin/printf", "%s\n", "{{ parameters.message }}"]`, map[string]interface{}{"message": payload})
	if err != nil {
		t.Fatalf("handler Run failed: %v", err)
	}
	if outputs.Stdout != payload {
		t.Errorf("stdout = %q, want the payload %q rendered raw (trailing newline stripped)", outputs.Stdout, payload)
	}
	if _, err := os.Stat(markerPath); err == nil {
		t.Errorf("marker file %s created in argv position — unexpected execution", markerPath)
	}

	// A benign value with spaces must also keep its exact raw rendering.
	outputs, err = runPredefinedScriptForTest(t, `["/usr/bin/printf", "%s\n", "{{ parameters.message }}"]`, map[string]interface{}{"message": "hello world"})
	if err != nil {
		t.Fatalf("handler Run failed: %v", err)
	}
	if outputs.Stdout != "hello world" {
		t.Errorf("stdout = %q, want %q", outputs.Stdout, "hello world")
	}
}

// TestRunPredefinedScript_ShellPositionalArgsNotEscaped pins that elements
// after the shell command string (the script's $0, $1, … positional arguments)
// are argv positions: they keep being rendered raw and must not gain quotes.
func TestRunPredefinedScript_ShellPositionalArgsNotEscaped(t *testing.T) {
	command := `["/bin/sh", "-c", "printf %s \"$1\"", "sh", "{{ parameters.message }}"]`
	outputs, err := runPredefinedScriptForTest(t, command, map[string]interface{}{"message": "hello world"})
	if err != nil {
		t.Fatalf("handler Run failed: %v", err)
	}
	if outputs.Stdout != "hello world" {
		t.Errorf("stdout = %q, want %q (positional argument must stay raw and unquoted)", outputs.Stdout, "hello world")
	}
}

// TestRunPredefinedScript_ShellScriptFileModeNotEscaped pins that when the
// shell runs a script file, the following arguments are plain argv positions
// and keep their raw rendering.
func TestRunPredefinedScript_ShellScriptFileModeNotEscaped(t *testing.T) {
	scriptFile := filepath.Join(t.TempDir(), "script.sh")
	if err := os.WriteFile(scriptFile, []byte("printf '%s\\n' \"$1\"\n"), 0o644); err != nil {
		t.Fatalf("failed to write script file: %v", err)
	}
	command := fmt.Sprintf(`["/bin/sh", %q, "{{ parameters.message }}"]`, scriptFile)
	outputs, err := runPredefinedScriptForTest(t, command, map[string]interface{}{"message": "hello world"})
	if err != nil {
		t.Fatalf("handler Run failed: %v", err)
	}
	if outputs.Stdout != "hello world" {
		t.Errorf("stdout = %q, want %q (script file argument must stay raw)", outputs.Stdout, "hello world")
	}
}

// TestRunPredefinedScript_AmbiguousShellTemplateFailsClosed pins the fail-closed
// behavior for shell templates whose quoting context a parameter cannot be
// safely interpolated into.
func TestRunPredefinedScript_AmbiguousShellTemplateFailsClosed(t *testing.T) {
	markerPath := filepath.Join(t.TempDir(), "VULN21287_AMBIGUOUS.txt")
	payload := fmt.Sprintf("x'; id > %s 2>&1; echo 'VULN21287_PWNED", markerPath)

	command := `["/bin/sh", "-c", "echo $(date) '{{ parameters.message }}'"]`
	_, err := runPredefinedScriptForTest(t, command, map[string]interface{}{"message": payload})
	if err == nil {
		t.Fatal("expected an error for a shell template using command substitution, got none")
	}
	if !strings.Contains(err.Error(), "shell command string") {
		t.Errorf("expected a clear shell-escaping error, got: %v", err)
	}
	if _, statErr := os.Stat(markerPath); statErr == nil {
		t.Errorf("marker file %s was created: the parameter was executed as shell syntax", markerPath)
	}
}

// TestRunPredefinedScript_EvaluatedCommandStaysScoped pins the assembled
// command evaluation for the shell pattern at the unit seam.
func TestRunPredefinedScript_EvaluateScriptWithParameters(t *testing.T) {
	config := RunPredefinedScriptConfig{
		Command: []string{"/bin/sh", "-c", "echo '{{ parameters.message }}'"},
		ParameterSchema: map[string]interface{}{
			"properties": map[string]interface{}{"message": map[string]interface{}{"type": "string"}},
			"required":   []interface{}{"message"},
		},
	}

	// POC payload: escaped, never spliced raw.
	evaluated, err := evaluateScriptWithParameters(config, map[string]interface{}{"message": "x'; id"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if want := []string{"/bin/sh", "-c", `echo 'x'\''; id'`}; !equalStrings(evaluated, want) {
		t.Errorf("evaluated = %q, want %q", evaluated, want)
	}

	// Benign value: identical to the pre-fix rendering.
	evaluated, err = evaluateScriptWithParameters(config, map[string]interface{}{"message": "hello world"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if want := []string{"/bin/sh", "-c", "echo 'hello world'"}; !equalStrings(evaluated, want) {
		t.Errorf("evaluated = %q, want %q", evaluated, want)
	}

	// Non-shell command: raw rendering, payload untouched.
	config.Command = []string{"/usr/bin/printf", "%s", "{{ parameters.message }}"}
	evaluated, err = evaluateScriptWithParameters(config, map[string]interface{}{"message": "x'; id"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if want := []string{"/usr/bin/printf", "%s", "x'; id"}; !equalStrings(evaluated, want) {
		t.Errorf("evaluated = %q, want %q", evaluated, want)
	}
}

func equalStrings(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}
