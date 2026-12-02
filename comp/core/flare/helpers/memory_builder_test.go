// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package helpers

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/DataDog/datadog-agent/comp/core/flare/types"
)

func newTestBuilder(t *testing.T) *MemoryFlareBuilder {
	t.Helper()
	fb, err := NewMemoryFlareBuilder(types.FlareArgs{})
	if err != nil {
		t.Fatalf("NewMemoryFlareBuilder returned an error: %v", err)
	}
	return fb
}

func TestMemoryFlareBuilderScrubbing(t *testing.T) {
	fb := newTestBuilder(t)

	// The scrubber replaces api keys in yaml files (ENC-aware) and in other files.
	if err := fb.AddFile("config.yaml", []byte("api_key: 0123456789abcdef0123456789abcdef\n")); err != nil {
		t.Fatalf("AddFile returned an error: %v", err)
	}
	if err := fb.AddFile("secrets.log", []byte("api_key: 0123456789abcdef0123456789abcdef\n")); err != nil {
		t.Fatalf("AddFile returned an error: %v", err)
	}
	if err := fb.AddFileFromFunc("fromfunc.yaml", func() ([]byte, error) {
		return []byte("api_key: 0123456789abcdef0123456789abcdef\n"), nil
	}); err != nil {
		t.Fatalf("AddFileFromFunc returned an error: %v", err)
	}
	if err := fb.AddFileWithoutScrubbing("raw.bin", []byte("api_key: 0123456789abcdef0123456789abcdef")); err != nil {
		t.Fatalf("AddFileWithoutScrubbing returned an error: %v", err)
	}

	files := fb.Files()
	for _, name := range []string{"config.yaml", "secrets.log", "fromfunc.yaml"} {
		if got := string(files[name]); strings.Contains(got, "0123456789abcdef") {
			t.Errorf("%s was not scrubbed, got:\n%s", name, got)
		}
	}
	if got := string(files["raw.bin"]); !strings.Contains(got, "0123456789abcdef") {
		t.Errorf("AddFileWithoutScrubbing scrubbed the content, got:\n%s", got)
	}
}

func TestMemoryFlareBuilderCopyFile(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "source.yaml")
	if err := os.WriteFile(src, []byte("api_key: 0123456789abcdef0123456789abcdef\n"), 0644); err != nil {
		t.Fatal(err)
	}
	nested := filepath.Join(dir, "nested.txt")
	if err := os.WriteFile(nested, []byte("api_key: 0123456789abcdef0123456789abcdef\n"), 0644); err != nil {
		t.Fatal(err)
	}

	fb := newTestBuilder(t)
	if err := fb.CopyFileTo(src, filepath.Join("etc", "source.yaml")); err != nil {
		t.Fatalf("CopyFileTo returned an error: %v", err)
	}
	if err := fb.CopyFile(src); err != nil {
		t.Fatalf("CopyFile returned an error: %v", err)
	}
	if err := fb.CopyDirTo(dir, "sub", func(string) bool { return true }); err != nil {
		t.Fatalf("CopyDirTo returned an error: %v", err)
	}

	files := fb.Files()
	for _, name := range []string{"etc/source.yaml", "source.yaml", "sub/source.yaml", "sub/nested.txt"} {
		if got := string(files[name]); strings.Contains(got, "0123456789abcdef") {
			t.Errorf("%s was not scrubbed, got:\n%s", name, got)
		}
	}
}

func TestMemoryFlareBuilderLogsAndPerms(t *testing.T) {
	fb := newTestBuilder(t)

	if err := fb.Logf("some log entry: %d", 42); err != nil {
		t.Fatalf("Logf returned an error: %v", err)
	}
	fb.RegisterFilePerm("memory_builder.go")

	files := fb.Files()
	log, ok := files[creationLogFileName]
	if !ok {
		t.Fatalf("expected a %s file, got %v", creationLogFileName, files)
	}
	if !strings.Contains(string(log), "some log entry: 42") {
		t.Errorf("flare log is missing the log entry, got:\n%s", log)
	}

	perms, ok := files[permissionsFileName]
	if !ok {
		t.Fatalf("expected a %s file, got %v", permissionsFileName, files)
	}
	// Same table format as the on-disk flare's permissions.log.
	if !strings.Contains(string(perms), "File path") || !strings.Contains(string(perms), "owner") {
		t.Errorf("permissions.log is not in the expected format, got:\n%s", perms)
	}
	if !strings.Contains(string(perms), "memory_builder.go") {
		t.Errorf("permissions.log is missing the file entry, got:\n%s", perms)
	}
}

func TestMemoryFlareBuilderUnsupported(t *testing.T) {
	fb := newTestBuilder(t)

	if _, err := fb.PrepareFilePath("some/path"); err == nil {
		t.Error("PrepareFilePath should return an error")
	}
	if _, err := fb.Save(); err == nil {
		t.Error("Save should return an error")
	}
	if fb.IsLocal() {
		t.Error("IsLocal should return false")
	}
}
