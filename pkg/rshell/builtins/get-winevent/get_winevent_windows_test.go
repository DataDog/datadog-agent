// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build windows

package get_winevent

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/DataDog/datadog-agent/pkg/rshell/allowedpaths"
	"github.com/DataDog/datadog-agent/pkg/rshell/builtins"
)

func TestPathValidationUsesShellWorkDir(t *testing.T) {
	workDir := t.TempDir()
	var opened string
	var stderr bytes.Buffer
	callCtx := &builtins.CallContext{
		Stderr:  &stderr,
		WorkDir: func() string { return workDir },
		OpenFilePinned: func(_ context.Context, path string) (builtins.PinnedFile, error) {
			opened = path
			return nil, errors.New("denied by test sandbox")
		},
		PortableErr: func(err error) string { return err.Error() },
	}

	result := runQueryFile(context.Background(), callCtx, options{path: `logs\copy.evtx`})
	if result.Code != 1 {
		t.Errorf("runQueryFile code = %d, want 1", result.Code)
	}
	if want := filepath.Join(workDir, `logs\copy.evtx`); opened != want {
		t.Errorf("sandbox OpenFilePinned path = %q, want %q", opened, want)
	}
	if !strings.Contains(stderr.String(), "denied by test sandbox") {
		t.Errorf("stderr = %q, want sandbox denial", stderr.String())
	}
}

func TestPathIdentityMismatchAbortsBeforeWritingEvents(t *testing.T) {
	path := filepath.Join(t.TempDir(), "copy.evtx")
	if out, err := exec.Command("wevtutil.exe", "epl", "Application", path).CombinedOutput(); err != nil {
		t.Skipf("cannot export Application log fixture: %v: %s", err, out)
	}

	var stdout, stderr bytes.Buffer
	identityCalls := 0
	callCtx := &builtins.CallContext{
		Stdout:  &stdout,
		Stderr:  &stderr,
		WorkDir: func() string { return filepath.Dir(path) },
		OpenFilePinned: func(_ context.Context, name string) (builtins.PinnedFile, error) {
			return os.Open(name)
		},
		StatFile: func(_ context.Context, name string) (fs.FileInfo, error) {
			return os.Stat(name)
		},
		FileIdentity: func(_ string, _ fs.FileInfo) (builtins.FileID, bool) {
			identityCalls++
			// Model the path having been replaced after EvtQuery opened it.
			return builtins.FileID{Ino: uint64(identityCalls)}, true
		},
		PortableErr: func(err error) string { return err.Error() },
	}

	result := runQueryFile(context.Background(), callCtx, options{
		path:      path,
		output:    "tsv",
		maxEvents: 1,
		columns:   nil,
	})
	if result.Code != 1 {
		t.Errorf("runQueryFile code = %d, want 1", result.Code)
	}
	if identityCalls != 2 {
		t.Errorf("FileIdentity called %d times, want validation plus post-open verification", identityCalls)
	}
	if stdout.Len() != 0 {
		t.Errorf("stdout = %q, want no event rows after identity mismatch", stdout.String())
	}
	if !strings.Contains(stderr.String(), "changed identity") {
		t.Errorf("stderr = %q, want identity mismatch", stderr.String())
	}
}

func mustExport(t *testing.T, channel, dst string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("wevtutil.exe", "epl", channel, dst).CombinedOutput(); err != nil {
		t.Skipf("cannot export %s log fixture: %v: %s", channel, err, out)
	}
}

func mustJunction(t *testing.T, link, target string) {
	t.Helper()
	if out, err := exec.Command("cmd.exe", "/c", "mklink", "/J", link, target).CombinedOutput(); err != nil {
		t.Fatalf("mklink /J %s %s: %v: %s", link, target, err, out)
	}
}

// The pin locks only directories that contain the file. A link above the
// AllowedPaths root is not one, so it can be retargeted while the pin is held,
// and the sandbox (anchored to its root handle) would still see the approved
// file and pass VerifyAfterOpen. EvtQuery must therefore get the pin's real
// path. This retargets the link right after the pin is taken, the window
// before EvtQuery runs, and checks the approved file is still the one read.
func TestPathThroughLinkedRootReadsPinnedFile(t *testing.T) {
	lab := t.TempDir()
	mustExport(t, "Application", filepath.Join(lab, "real", "root", "x.evtx"))
	mustExport(t, "System", filepath.Join(lab, "evil", "root", "x.evtx"))
	link := filepath.Join(lab, "J")
	mustJunction(t, link, filepath.Join(lab, "real"))
	t.Cleanup(func() { _ = os.Remove(link) })

	sb, _, err := allowedpaths.New([]string{filepath.Join(link, "root")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sb.Close() })

	var stdout, stderr bytes.Buffer
	retargeted := false
	callCtx := &builtins.CallContext{
		Stdout:  &stdout,
		Stderr:  &stderr,
		WorkDir: func() string { return lab },
		OpenFilePinned: func(_ context.Context, name string) (builtins.PinnedFile, error) {
			pin, err := sb.OpenPinned(name, lab)
			if err != nil {
				return nil, err
			}
			if err := os.Remove(link); err != nil {
				pin.Close()
				return nil, err
			}
			mustJunction(t, link, filepath.Join(lab, "evil"))
			retargeted = true
			return pin, nil
		},
		StatFile: func(_ context.Context, name string) (fs.FileInfo, error) {
			return sb.Stat(name, lab)
		},
		FileIdentity: func(name string, info fs.FileInfo) (builtins.FileID, bool) {
			dev, ino, ok := allowedpaths.FileIdentity(name, info, sb)
			return builtins.FileID{Dev: dev, Ino: ino}, ok
		},
		PortableErr: func(err error) string { return err.Error() },
	}

	result := runQueryFile(context.Background(), callCtx, options{
		path:      filepath.Join(link, "root", "x.evtx"),
		output:    "jsonl",
		maxEvents: 1,
		noMessage: true,
	})
	if !retargeted {
		t.Fatalf("link was not retargeted; stderr %q", stderr.String())
	}
	if result.Code != 0 {
		t.Fatalf("code %d, stderr %q", result.Code, stderr.String())
	}
	if !strings.Contains(stdout.String(), `"Channel":"Application"`) {
		t.Errorf("read the file the link was retargeted to, not the approved one: %.300s", stdout.String())
	}
}

func TestIsRealPath(t *testing.T) {
	for _, tc := range []struct {
		written, real string
		want          bool
	}{
		{`C:\logs\app.evtx`, `\\?\C:\logs\app.evtx`, true},
		{`c:\LOGS\App.evtx`, `\\?\C:\logs\app.evtx`, true},
		{`C:\J\root\x.evtx`, `\\?\C:\real\root\x.evtx`, false},
		{`C:\PROGRA~1\x.evtx`, `\\?\C:\Program Files\x.evtx`, false},
		{`C:\logs\app.evtx`, `C:\logs\app.evtx`, false},
		{`Z:\x.evtx`, `\\?\UNC\server\share\x.evtx`, false},
	} {
		if got := isRealPath(tc.written, tc.real); got != tc.want {
			t.Errorf("isRealPath(%q, %q) = %v, want %v", tc.written, tc.real, got, tc.want)
		}
	}
}
