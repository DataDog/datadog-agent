// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && nvml

package platformtest

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
)

// Tree is a small file tree, such as the parts of /sys a reader looks at.
// Paths are slash-separated and relative to the tree's root. Directories are
// implied by the entries below them.
type Tree struct {
	entries map[string]Entry
}

// Entry is a regular file or a symbolic link.
type Entry struct {
	// Data is the content of a regular file.
	Data []byte
	// Link is the target of a symbolic link, exactly as readlink returns it.
	// It is empty for a regular file.
	Link string
}

// File adds a regular file, replacing any entry at that path.
func (t *Tree) File(name, data string) {
	t.put(name, Entry{Data: []byte(data)})
}

// Symlink adds a symbolic link, replacing any entry at that path.
func (t *Tree) Symlink(name, target string) {
	t.put(name, Entry{Link: target})
}

func (t *Tree) put(name string, e Entry) {
	clean, err := cleanTreePath(name)
	if err != nil {
		panic(err)
	}
	if t.entries == nil {
		t.entries = make(map[string]Entry)
	}
	t.entries[clean] = e
}

// Get returns the entry at name.
func (t *Tree) Get(name string) (Entry, bool) {
	e, ok := t.entries[path.Clean(name)]
	return e, ok
}

// Remove deletes the entry at name and everything below it.
func (t *Tree) Remove(name string) {
	name = path.Clean(name)
	for p := range t.entries {
		if p == name || strings.HasPrefix(p, name+"/") {
			delete(t.entries, p)
		}
	}
}

// Paths returns the paths of all entries, sorted.
func (t *Tree) Paths() []string {
	return slices.Sorted(maps.Keys(t.entries))
}

// Clone returns a deep copy.
func (t Tree) Clone() Tree {
	out := Tree{entries: make(map[string]Entry, len(t.entries))}
	for p, e := range t.entries {
		out.entries[p] = Entry{Data: slices.Clone(e.Data), Link: e.Link}
	}
	return out
}

// WriteTo creates the tree under dir, which must exist.
func (t *Tree) WriteTo(dir string) error {
	paths := t.Paths()
	for _, p := range paths {
		for anc := path.Dir(p); anc != "."; anc = path.Dir(anc) {
			if ae, ok := t.entries[anc]; ok {
				if ae.Link != "" {
					return fmt.Errorf("tree path %q has symlink ancestor %q", p, anc)
				}
				return fmt.Errorf("tree path %q has non-directory ancestor %q", p, anc)
			}
		}
	}

	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()

	for _, p := range paths {
		e := t.entries[p]
		if err := mkdirAllNoSymlink(root, path.Dir(p)); err != nil {
			return err
		}
		if e.Link != "" {
			if err := root.Symlink(e.Link, p); err != nil {
				return err
			}
		} else {
			if err := writeFileNoSymlink(root, p, e.Data, 0o644); err != nil {
				return err
			}
		}
	}
	return nil
}

func mkdirAllNoSymlink(root *os.Root, relDir string) error {
	if relDir == "." {
		return nil
	}
	var cur string
	for part := range strings.SplitSeq(relDir, "/") {
		if cur == "" {
			cur = part
		} else {
			cur += "/" + part
		}
		info, err := root.Lstat(cur)
		if errors.Is(err, os.ErrNotExist) {
			if err := root.Mkdir(cur, 0o755); err != nil {
				return err
			}
			continue
		}
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return fmt.Errorf("cannot create directory %q: existing entry is not a directory", cur)
		}
	}
	return nil
}

func writeFileNoSymlink(root *os.Root, relPath string, data []byte, perm os.FileMode) error {
	if info, err := root.Lstat(relPath); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("cannot write file %q: existing entry is a symlink", relPath)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	f, err := root.OpenFile(relPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC|syscall.O_NOFOLLOW, perm)
	if err != nil {
		return err
	}
	_, writeErr := f.Write(data)
	closeErr := f.Close()
	if writeErr != nil {
		return writeErr
	}
	return closeErr
}

// maxTreeFileSize bounds a file read into a tree. The files a capture records
// are kernel attributes of a few bytes to a few kilobytes; anything larger is
// not something a reader looks at.
const maxTreeFileSize = 1 << 20

// ReadTree reads the regular files and symbolic links under dir. A symbolic
// link is recorded, never followed, and must not point outside dir: the trees
// are replayed under a temporary root, where such a link would reach the test
// host instead.
func ReadTree(dir string) (Tree, error) {
	var t Tree
	err := filepath.WalkDir(dir, func(full string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, full)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		switch {
		case d.IsDir():
			return nil
		case d.Type()&fs.ModeSymlink != 0:
			target, err := os.Readlink(full)
			if err != nil {
				return err
			}
			if !linkStaysInside(rel, target) {
				return fmt.Errorf("%s: symbolic link to %q leaves the tree", rel, target)
			}
			t.Symlink(rel, target)
		case d.Type().IsRegular():
			info, err := d.Info()
			if err != nil {
				return err
			}
			if info.Size() > maxTreeFileSize {
				return fmt.Errorf("%s: %d bytes is more than any attribute a reader looks at", rel, info.Size())
			}
			data, err := os.ReadFile(full)
			if err != nil {
				return err
			}
			t.File(rel, string(data))
		default:
			return fmt.Errorf("%s: not a regular file, directory or symbolic link", rel)
		}
		return nil
	})
	if errors.Is(err, fs.ErrNotExist) {
		return Tree{}, nil
	}
	return t, err
}

func cleanTreePath(name string) (string, error) {
	clean := path.Clean(name)
	if clean == "." || path.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, "../") {
		return "", fmt.Errorf("tree path %q is not relative to the tree's root", name)
	}
	return clean, nil
}

// linkStaysInside reports whether a relative link target, resolved from the
// directory of the link at rel, stays within the tree.
func linkStaysInside(rel, target string) bool {
	if path.IsAbs(target) {
		return false
	}
	resolved := path.Join(path.Dir(rel), target)
	return resolved != ".." && !strings.HasPrefix(resolved, "../")
}
