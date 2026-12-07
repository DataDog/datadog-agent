// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestCheckGoModAllowsCleanModule(t *testing.T) {
	dir := t.TempDir()
	mod := "module example.com/clean\n\ngo 1.24\n\nrequire golang.org/x/mod v0.20.0\n"
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte(mod), 0o600); err != nil {
		t.Fatalf("write go.mod: %v", err)
	}
	if err := checkGoMod(dir, parseDenyList("github.com/DataDog/datadog-agent")); err != nil {
		t.Fatalf("expected clean module to pass, got: %v", err)
	}
}

func TestCheckGoModRejectsDeniedImport(t *testing.T) {
	dir := t.TempDir()
	mod := "module example.com/bad\n\ngo 1.24\n\nrequire github.com/DataDog/datadog-agent v0.0.0\n"
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte(mod), 0o600); err != nil {
		t.Fatalf("write go.mod: %v", err)
	}
	err := checkGoMod(dir, parseDenyList("github.com/DataDog/datadog-agent"))
	if err == nil {
		t.Fatal("expected denied import to fail, got nil")
	}
	if !strings.Contains(err.Error(), "github.com/DataDog/datadog-agent") {
		t.Fatalf("expected error to name denied module, got: %v", err)
	}
}

func TestCheckGoModRejectsDeniedImportInRequireBlock(t *testing.T) {
	dir := t.TempDir()
	mod := "module example.com/bad\n\ngo 1.24\n\nrequire (\n\tgithub.com/DataDog/datadog-agent v0.0.0\n)\n"
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte(mod), 0o600); err != nil {
		t.Fatalf("write go.mod: %v", err)
	}
	if err := checkGoMod(dir, parseDenyList("github.com/DataDog/datadog-agent")); err == nil {
		t.Fatal("expected denied import in require block to fail, got nil")
	}
}

func TestCheckGoModFailsClosedOnMissingFile(t *testing.T) {
	err := checkGoMod(filepath.Join(t.TempDir(), "does-not-exist"), parseDenyList("github.com/DataDog/datadog-agent"))
	if err == nil {
		t.Fatal("expected missing go.mod to fail closed, got nil")
	}
}

func TestCheckGoModFailsClosedOnMalformedFile(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("not valid go.mod (((\n"), 0o600); err != nil {
		t.Fatalf("write go.mod: %v", err)
	}
	if err := checkGoMod(dir, parseDenyList("github.com/DataDog/datadog-agent")); err == nil {
		t.Fatal("expected malformed go.mod to fail closed, got nil")
	}
}

func TestCheckGoModFailsClosedOnEmptyOrCommentOnlyFile(t *testing.T) {
	for _, tc := range []struct {
		name    string
		content string
	}{
		{"empty", ""},
		{"comment-only", "// comment without module directive\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte(tc.content), 0o600); err != nil {
				t.Fatalf("write go.mod: %v", err)
			}
			if err := checkGoMod(dir, parseDenyList("github.com/DataDog/datadog-agent")); err == nil {
				t.Fatalf("expected %s go.mod without module directive to fail closed, got nil", tc.name)
			}
		})
	}
}

// TestHelperProcess runs main() in a child OS process so TestCLIMainExitCodes
// exercises real CLI flag parsing and process exit codes across Linux, macOS,
// and Windows without relying on Bash.
func TestHelperProcess(_ *testing.T) {
	if os.Getenv("INDEPENDENT_LINT_HELPER_MAIN") != "1" {
		return
	}
	for i, arg := range os.Args {
		if arg == "--" {
			os.Args = append([]string{"independent-lint"}, os.Args[i+1:]...)
			break
		}
	}
	main()
	os.Exit(0)
}

func runCLIMain(t *testing.T, args ...string) ([]byte, error) {
	t.Helper()
	cmdArgs := append([]string{"-test.run=^TestHelperProcess$", "--"}, args...)
	cmd := exec.Command(os.Args[0], cmdArgs...)
	cmd.Env = append(os.Environ(), "INDEPENDENT_LINT_HELPER_MAIN=1")
	return cmd.CombinedOutput()
}

func assertCLIExitCodeOne(t *testing.T, label string, out []byte, err error) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected %s to exit 1, got exit 0 (output: %s)", label, out)
	}
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		t.Fatalf("expected %s to fail with *exec.ExitError, got %T: %v (output: %s)", label, err, err, out)
	}
	if exitErr.ExitCode() != 1 {
		t.Fatalf("expected %s to exit 1, got exit %d (output: %s)", label, exitErr.ExitCode(), out)
	}
}

func TestCLIMainExitCodes(t *testing.T) {
	cleanDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(cleanDir, "go.mod"), []byte("module example.com/clean\n\ngo 1.24\n"), 0o600); err != nil {
		t.Fatalf("write clean go.mod: %v", err)
	}
	if out, err := runCLIMain(t, "-path", cleanDir); err != nil {
		t.Fatalf("expected clean go.mod to exit 0, got: %v (output: %s)", err, out)
	}

	deniedDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(deniedDir, "go.mod"), []byte("module example.com/bad\n\ngo 1.24\n\nrequire github.com/DataDog/datadog-agent v0.0.0\n"), 0o600); err != nil {
		t.Fatalf("write denied go.mod: %v", err)
	}
	out, err := runCLIMain(t, "-path", deniedDir)
	assertCLIExitCodeOne(t, "denied go.mod", out, err)

	emptyDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(emptyDir, "go.mod"), []byte(""), 0o600); err != nil {
		t.Fatalf("write empty go.mod: %v", err)
	}
	out, err = runCLIMain(t, "-path", emptyDir)
	assertCLIExitCodeOne(t, "empty go.mod", out, err)

	malformedDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(malformedDir, "go.mod"), []byte("not valid (((\n"), 0o600); err != nil {
		t.Fatalf("write malformed go.mod: %v", err)
	}
	out, err = runCLIMain(t, "-path", malformedDir)
	assertCLIExitCodeOne(t, "malformed go.mod", out, err)

	missingDir := filepath.Join(t.TempDir(), "missing")
	out, err = runCLIMain(t, "-path", missingDir)
	assertCLIExitCodeOne(t, "missing go.mod", out, err)
}
