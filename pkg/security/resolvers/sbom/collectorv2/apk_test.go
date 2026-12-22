// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

package collectorv2

import (
	"bufio"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const sampleAPKDatabase = `C:Q1r0+sample==
P:musl
V:1.2.3-r4
A:x86_64
S:1234
I:5678
T:the musl c library
U:https://musl.libc.org/
L:MIT
o:musl
m:Maintainer
t:1234567890
c:abcdef
D:so:libc.musl-x86_64.so.1
F:lib
R:ld-musl-x86_64.so.1
a:0:0:0755
Z:Q1abc
R:libc.musl-x86_64.so.1
a:0:0:0777
Z:Q1def
F:usr/lib
R:libc.musl-x86_64.so.1
a:0:0:0777
Z:Q1ghi

C:Q2r0+sample==
P:zlib
V:1.3.0-r0
A:x86_64
S:100
I:200
T:compression library
U:https://zlib.net/
L:zlib
o:zlib
F:lib
R:libz.so.1
a:0:0:0755
Z:Q1zzz
R:libz.so.1.3.0
a:0:0:0755
Z:Q1yyy

`

func TestParseAPKDatabase(t *testing.T) {
	pkgs := parseAPKDatabase(strings.NewReader(sampleAPKDatabase), newBudget())
	require.Len(t, pkgs, 2)

	musl := pkgs[0]
	assert.Equal(t, "musl", musl.Name)
	assert.Equal(t, "1.2.3", musl.Version)
	assert.Equal(t, 0, musl.Epoch)
	assert.Equal(t, "r4", musl.Release)
	assert.Equal(t, "1.2.3", musl.SrcVersion)
	assert.Equal(t, 0, musl.SrcEpoch)
	assert.Equal(t, "r4", musl.SrcRelease)
	assert.Equal(t, []string{
		"/lib/ld-musl-x86_64.so.1",
		"/lib/libc.musl-x86_64.so.1",
		"/usr/lib/libc.musl-x86_64.so.1",
	}, musl.InstalledFiles)

	zlib := pkgs[1]
	assert.Equal(t, "zlib", zlib.Name)
	assert.Equal(t, "1.3.0", zlib.Version)
	assert.Equal(t, 0, zlib.Epoch)
	assert.Equal(t, "r0", zlib.Release)
	assert.Equal(t, []string{
		"/lib/libz.so.1",
		"/lib/libz.so.1.3.0",
	}, zlib.InstalledFiles)
}

func TestParseAPKDatabaseNoTrailingNewline(t *testing.T) {
	// File that doesn't end with an empty line — last package must still be captured
	db := strings.TrimRight(sampleAPKDatabase, "\n")
	pkgs := parseAPKDatabase(strings.NewReader(db), newBudget())
	assert.Len(t, pkgs, 2)
}

func TestParseAPKDatabaseScanError(t *testing.T) {
	db := sampleAPKDatabase + "\nP:huge\nT:" + strings.Repeat("x", bufio.MaxScanTokenSize) + "\n"
	pkgs := parseAPKDatabase(strings.NewReader(db), newBudget())
	assert.Len(t, pkgs, 2)
}

// TestParseAPKDatabaseBudget checks that each file costs the length of its
// directory, that a doc costs nothing, and that the packages and files that fit
// are listed.
func TestParseAPKDatabaseBudget(t *testing.T) {
	dir := strings.Repeat("d", 10*pkgCost)
	db := "P:a\nV:1\nF:usr/share/man\nR:0\nF:" + dir + "\nR:1\nR:2\nR:3\n\nP:b\nV:1-r22\n\nP:c\nV:1\n\n"
	b := &budget{left: 2*(fileCost+len(dir)+1) + 2*(pkgCost+2) + len("r22")}

	pkgs := parseAPKDatabase(strings.NewReader(db), b)
	require.Len(t, pkgs, 2)
	assert.Equal(t, []string{"/" + dir + "/1", "/" + dir + "/2"}, pkgs[0].InstalledFiles)
	assert.Equal(t, "b", pkgs[1].Name)
	assert.Equal(t, &budget{refused: 2}, b)

	b = &budget{left: 2 * (fileCost + len(dir) + 1)}
	pkgs = parseAPKDatabase(strings.NewReader(db), b)
	require.Len(t, pkgs, 1, "the files of a package leave no room for it")
	assert.Len(t, pkgs[0].InstalledFiles, 2)
	assert.Equal(t, &budget{refused: 3}, b)
}

// TestParseAPKDatabaseRootFile checks a file that its package lists before any
// directory, after a package whose last directory holds docs.
func TestParseAPKDatabaseRootFile(t *testing.T) {
	db := "P:a\nV:1\nF:usr/share/man\nR:a\n\nP:b\nV:1\nR:b\n"
	pkgs := parseAPKDatabase(strings.NewReader(db), newBudget())
	require.Len(t, pkgs, 2)
	assert.Empty(t, pkgs[0].InstalledFiles)
	assert.Equal(t, []string{"/b"}, pkgs[1].InstalledFiles)
}

// TestParseAPKDatabaseAllocs checks that a file over the budget costs an
// allocation, for its line, whatever the length of the path of its directory.
func TestParseAPKDatabaseAllocs(t *testing.T) {
	const files = 1000
	db := "P:a\nV:1\nF:" + strings.Repeat("d", 60_000) + "\n" + strings.Repeat("R:a\n", files)
	allocs := testing.AllocsPerRun(10, func() { parseAPKDatabase(strings.NewReader(db), &budget{}) })
	assert.Less(t, allocs, 1.5*files)
}

func TestParseAPKDatabaseEmpty(t *testing.T) {
	pkgs := parseAPKDatabase(strings.NewReader(""), newBudget())
	assert.Empty(t, pkgs)
}

func TestParseAPKVersion(t *testing.T) {
	tests := []struct {
		input           string
		expectedEpoch   int
		expectedVersion string
		expectedRelease string
	}{
		{"1.2.3-r4", 0, "1.2.3", "r4"},
		{"1.3.0-r0", 0, "1.3.0", "r0"},
		{"2:1.2.3-r4", 2, "1.2.3", "r4"},
		{"1.2.3", 0, "1.2.3", ""},
		{"1.2.3_alpha1-r0", 0, "1.2.3_alpha1", "r0"},
		{"20230101-r0", 0, "20230101", "r0"},
	}

	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			epoch, version, release := parseAPKVersion(tt.input)
			assert.Equal(t, tt.expectedEpoch, epoch)
			assert.Equal(t, tt.expectedVersion, version)
			assert.Equal(t, tt.expectedRelease, release)
		})
	}
}
