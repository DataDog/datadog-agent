// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && nvml

package platformtest

import (
	"fmt"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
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
	for _, p := range t.Paths() {
		e := t.entries[p]
		full := filepath.Join(dir, filepath.FromSlash(p))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			return err
		}
		var err error
		if e.Link != "" {
			err = os.Symlink(e.Link, full)
		} else {
			err = os.WriteFile(full, e.Data, 0o644)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func cleanTreePath(name string) (string, error) {
	clean := path.Clean(name)
	if clean == "." || path.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, "../") {
		return "", fmt.Errorf("tree path %q is not relative to the tree's root", name)
	}
	return clean, nil
}
