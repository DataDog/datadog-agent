// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build windows

package allowedpaths

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows"

	"github.com/DataDog/datadog-agent/pkg/rshell/allowedpaths/internal/writeopen"
)

// TestOpenPinnedBlocksPathSwaps checks the property get-winevent --Path relies
// on: while an OpenPinned handle is held, the validated entry cannot be renamed
// or deleted and its parent directory cannot be renamed. A plain sandbox
// handle (os.Root, FILE_SHARE_DELETE) is the control: it does not block the
// leaf rename, which is what allows a final-component symlink swap.
func TestOpenPinnedBlocksPathSwaps(t *testing.T) {
	setup := func(t *testing.T) (sb *Sandbox, root, dir, leaf string) {
		t.Helper()
		root = t.TempDir()
		dir = filepath.Join(root, "dir")
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		leaf = filepath.Join(dir, "log.evtx")
		if err := os.WriteFile(leaf, []byte("fixture"), 0o644); err != nil {
			t.Fatal(err)
		}
		sb, _, err := New([]string{root})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { sb.Close() })
		return sb, root, dir, leaf
	}

	t.Run("control: plain sandbox handle allows leaf rename", func(t *testing.T) {
		sb, root, _, leaf := setup(t)
		f, err := sb.Open(leaf, root, os.O_RDONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if err := os.Rename(leaf, leaf+".orig"); err != nil {
			t.Fatalf("control invalid: sandbox handle was expected to allow rename, got %v", err)
		}
	})

	t.Run("pinned: leaf and parent swaps are denied until Close", func(t *testing.T) {
		sb, root, dir, leaf := setup(t)
		pin, err := sb.OpenPinned(leaf, root)
		if err != nil {
			t.Fatalf("OpenPinned: %v", err)
		}
		// The pin denies FILE_SHARE_DELETE, so these fail with a sharing
		// violation; the control shows a plain sandbox handle allows them.
		if err := os.Rename(leaf, leaf+".orig"); !errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
			t.Errorf("leaf rename while pinned: got %v, want a sharing violation", err)
		}
		if err := os.Remove(leaf); !errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
			t.Errorf("leaf delete while pinned: got %v, want a sharing violation", err)
		}
		// NTFS refuses to rename a directory while any handle to a file under
		// it is open, whatever its share mode (a plain handle gets the same
		// error), so this only shows the pin is still held.
		if err := os.Rename(dir, dir+".real"); !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
			t.Errorf("parent directory rename while pinned: got %v, want access denied", err)
		}
		if err := pin.Close(); err != nil {
			t.Fatal(err)
		}
		if err := pin.Close(); err != nil {
			t.Errorf("second Close: %v", err)
		}
		if err := os.Rename(leaf, leaf+".orig"); err != nil {
			t.Errorf("leaf rename after Close failed: %v", err)
		}
	})

	t.Run("directories are refused", func(t *testing.T) {
		sb, root, dir, _ := setup(t)
		pin, err := sb.OpenPinned(dir, root)
		if err == nil {
			pin.Close()
			t.Fatal("OpenPinned accepted a directory")
		}
		if !errors.Is(err, writeopen.ErrNotRegularFile) {
			t.Errorf("got %v, want ErrNotRegularFile", err)
		}
		if err := os.Rename(dir, dir+".x"); err != nil {
			t.Errorf("refused directory is still held: %v", err)
		}
	})

	t.Run("outside the sandbox is refused", func(t *testing.T) {
		sb, root, _, _ := setup(t)
		other := filepath.Join(t.TempDir(), "x.evtx")
		if err := os.WriteFile(other, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		if pin, err := sb.OpenPinned(other, root); err == nil {
			pin.Close()
			t.Error("OpenPinned accepted a path outside AllowedPaths")
		}
	})
}

// Name is the real path of the pinned file: \\?\ form, links resolved. Through
// a root reached via a junction it names the junction's target, which is what
// callers must hand to APIs that re-resolve names.
func TestOpenPinnedName(t *testing.T) {
	lab := t.TempDir()
	leaf := filepath.Join(lab, "real", "root", "log.evtx")
	if err := os.MkdirAll(filepath.Dir(leaf), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(leaf, []byte("fixture"), 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(lab, "J")
	if out, err := exec.Command("cmd.exe", "/c", "mklink", "/J", link, filepath.Join(lab, "real")).CombinedOutput(); err != nil {
		t.Fatalf("mklink /J: %v: %s", err, out)
	}
	t.Cleanup(func() { _ = os.Remove(link) })

	for _, root := range []string{filepath.Join(lab, "real", "root"), filepath.Join(link, "root")} {
		sb, _, err := New([]string{root})
		if err != nil {
			t.Fatal(err)
		}
		pin, err := sb.OpenPinned(filepath.Join(root, "log.evtx"), root)
		if err != nil {
			sb.Close()
			t.Fatalf("OpenPinned under %s: %v", root, err)
		}
		name := pin.Name()
		if !strings.HasPrefix(name, `\\?\`) {
			t.Errorf("Name() = %q, want the \\\\?\\ form", name)
		}
		got, err := os.Stat(name)
		if err != nil {
			t.Errorf("Name() %q does not open: %v", name, err)
		} else if want, _ := os.Stat(leaf); !os.SameFile(got, want) {
			t.Errorf("Name() %q is not the pinned file", name)
		}
		if strings.Contains(name, `\J\`) {
			t.Errorf("Name() %q goes through the junction", name)
		}
		pin.Close()
		sb.Close()
	}
}
