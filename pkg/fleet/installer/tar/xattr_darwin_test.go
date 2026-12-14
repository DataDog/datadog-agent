// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build darwin

package tar

import (
	"archive/tar"
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// signedScript writes a shell script and signs it ad hoc, which stores its
// signature in com.apple.cs.* extended attributes.
func signedScript(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("codesign"); err != nil {
		t.Skip("codesign is not available")
	}
	path := filepath.Join(t.TempDir(), "script.sh")
	require.NoError(t, os.WriteFile(path, []byte("#!/bin/sh\necho hello\n"), 0755))
	out, err := exec.Command("codesign", "-s", "-", path).CombinedOutput()
	require.NoError(t, err, string(out))
	return path
}

func listXattrs(t *testing.T, path string) map[string][]byte {
	t.Helper()
	size, err := unix.Listxattr(path, nil)
	require.NoError(t, err)
	attrs := map[string][]byte{}
	if size == 0 {
		return attrs
	}
	buf := make([]byte, size)
	size, err = unix.Listxattr(path, buf)
	require.NoError(t, err)
	for _, name := range strings.Split(strings.TrimRight(string(buf[:size]), "\x00"), "\x00") {
		vsize, err := unix.Getxattr(path, name, nil)
		require.NoError(t, err)
		value := make([]byte, vsize)
		_, err = unix.Getxattr(path, name, value)
		require.NoError(t, err)
		attrs[name] = value
	}
	return attrs
}

// archiveFile builds a tar archive holding a single file, with its extended
// attributes stored as pax records when withXattrs is set.
func archiveFile(t *testing.T, path string, withXattrs bool) *bytes.Buffer {
	t.Helper()
	content, err := os.ReadFile(path)
	require.NoError(t, err)
	hdr := &tar.Header{
		Typeflag: tar.TypeReg,
		Name:     "bin/script.sh",
		Mode:     0755,
		Size:     int64(len(content)),
	}
	if withXattrs {
		hdr.Format = tar.FormatPAX
		hdr.PAXRecords = map[string]string{}
		for name, value := range listXattrs(t, path) {
			hdr.PAXRecords[paxXattrPrefix+name] = string(value)
		}
	}
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	require.NoError(t, tw.WriteHeader(hdr))
	_, err = tw.Write(content)
	require.NoError(t, err)
	require.NoError(t, tw.Close())
	return &buf
}

func codesignVerify(path string) error {
	out, err := exec.Command("codesign", "--verify", "--strict", path).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%w: %s", err, out)
	}
	return nil
}

func TestExtractRestoresCodeSignatureXattrs(t *testing.T) {
	src := signedScript(t)
	srcAttrs := listXattrs(t, src)
	require.Contains(t, srcAttrs, "com.apple.cs.CodeDirectory")
	require.NoError(t, codesignVerify(src))

	dst := t.TempDir()
	require.NoError(t, Extract(archiveFile(t, src, true), dst, 1<<20))

	extracted := filepath.Join(dst, "bin", "script.sh")
	gotAttrs := listXattrs(t, extracted)
	for name, value := range srcAttrs {
		assert.Equal(t, value, gotAttrs[name], "extended attribute %s", name)
	}
	assert.NoError(t, codesignVerify(extracted))
}

func TestExtractWithoutXattrRecordsLosesSignature(t *testing.T) {
	src := signedScript(t)

	dst := t.TempDir()
	require.NoError(t, Extract(archiveFile(t, src, false), dst, 1<<20))

	extracted := filepath.Join(dst, "bin", "script.sh")
	assert.NotContains(t, listXattrs(t, extracted), "com.apple.cs.CodeDirectory")
	assert.Error(t, codesignVerify(extracted))
}
