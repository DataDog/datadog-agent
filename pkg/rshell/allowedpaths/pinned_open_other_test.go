// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build !windows

package allowedpaths

import (
	"errors"
	"testing"
)

// OpenPinned must refuse before opening anything: a path that does not exist
// still reports ErrUnsupported, not a not-found error from an open attempt.
func TestOpenPinnedUnsupportedBeforeOpen(t *testing.T) {
	root := t.TempDir()
	sb, _, err := New([]string{root})
	if err != nil {
		t.Fatal(err)
	}
	defer sb.Close()
	pin, err := sb.OpenPinned(root+"/does-not-exist.evtx", root)
	if pin != nil {
		t.Fatal("OpenPinned returned a handle on a non-Windows platform")
	}
	if !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("OpenPinned error = %v, want ErrUnsupported", err)
	}
}
