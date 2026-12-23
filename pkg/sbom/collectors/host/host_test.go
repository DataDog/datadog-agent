// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build trivy && linux

package host

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/DataDog/agent-payload/v5/cyclonedx_v1_4"
	ftypes "github.com/aquasecurity/trivy/pkg/fanal/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/sbom"
	"github.com/DataDog/datadog-agent/pkg/util/pointer"
	"github.com/DataDog/datadog-agent/pkg/util/trivy"
)

// root describes a scan root: files by path and content, directories, FIFOs,
// and links by path and target.
type root struct {
	files map[string]string
	dirs  []string
	fifos []string
	links map[string]string
}

// write makes r under a new directory and returns it.
func (r root) write(t *testing.T) string {
	dir := t.TempDir()
	for name, data := range r.files {
		path := filepath.Join(dir, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(data), 0o644))
	}
	for _, name := range r.dirs {
		require.NoError(t, os.MkdirAll(filepath.Join(dir, name), 0o755))
	}
	for _, name := range r.fifos {
		path := filepath.Join(dir, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, syscall.Mkfifo(path, 0o644))
	}
	for name, target := range r.links {
		path := filepath.Join(dir, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.Symlink(target, path))
	}
	return dir
}

// TestScanNothingFound checks that a host scan that finds no OS package fails
// under a root without a readable os-release file and for a distribution that
// keeps its packages in a dpkg, rpm or apk database, and succeeds for the
// others.
func TestScanNothingFound(t *testing.T) {
	const (
		alpine    = "ID=alpine\nVERSION_ID=3.20.0\n"
		installed = "P:musl\nV:1.2.5-r0\nA:x86_64\no:musl\n\n"
		ubuntu    = "ID=ubuntu\nID_LIKE=debian\nVERSION_ID=\"24.04\"\n"
		lsb       = "DISTRIB_ID=Ubuntu\nDISTRIB_RELEASE=24.04\n"
		status    = "Package: base-files\nStatus: install ok installed\nVersion: 13ubuntu10\nArchitecture: amd64\n\n"
		cos       = "ID=cos\nVERSION_ID=121\n"
	)
	tests := []struct {
		name     string
		root     root
		timedOut bool
		want     string // a part of the error, empty for a scan that succeeds
	}{
		{name: "empty", want: "holds no os-release file"},
		{name: "empty after a timeout", timedOut: true, want: "holds no os-release file"},
		{name: "alpine without packages", root: root{files: map[string]string{"etc/os-release": alpine}}, want: "found no OS package of alpine"},
		{name: "rhel os-release alone", root: root{files: map[string]string{"etc/os-release": "ID=rhel\nVERSION_ID=9.4\n"}}, want: "of redhat"},
		{name: "ubuntu os-release alone", root: root{files: map[string]string{"etc/os-release": ubuntu}}, want: "of ubuntu"},
		{name: "ubuntu os-release in single quotes", root: root{files: map[string]string{"etc/os-release": "ID='ubuntu'\n"}}, want: "of ubuntu"},
		{name: "debian os-release alone", root: root{files: map[string]string{"usr/lib/os-release": "ID=debian\nVERSION_ID=\"12\"\n"}}, want: "of debian"},
		{name: "Linux Mint os-release alone", root: root{files: map[string]string{"etc/os-release": "ID=linuxmint\nID_LIKE=\"ubuntu debian\"\nVERSION_ID=\"22\"\n"}}, want: "of ubuntu"},
		{name: "amzn os-release alone", root: root{files: map[string]string{"etc/os-release": "ID=\"amzn\"\nID_LIKE=\"fedora\"\nVERSION_ID=\"2023\"\n"}}, want: "of amzn"},
		{name: "RHCOS os-release alone", root: root{files: map[string]string{"etc/os-release": "ID=\"rhcos\"\nID_LIKE=\"rhel fedora\"\nVERSION_ID=\"4.16\"\n"}}, want: "of rhel"},
		{name: "MicroOS os-release alone", root: root{files: map[string]string{"etc/os-release": "ID=\"opensuse-microos\"\nID_LIKE=\"suse opensuse opensuse-microos microos\"\n"}}, want: "of suse"},
		{name: "ubuntu with a language package alone", root: root{files: map[string]string{
			"etc/os-release":  ubuntu,
			"etc/lsb-release": lsb,
			"usr/lib/python3/dist-packages/six-1.16.0.dist-info/METADATA": "Metadata-Version: 2.1\nName: six\nVersion: 1.16.0\n",
		}}, want: "of ubuntu"},
		{name: "ubuntu with dpkg packages", root: root{files: map[string]string{"etc/os-release": ubuntu, "etc/lsb-release": lsb, "var/lib/dpkg/status": status}}},
		{name: "debian with dpkg packages of an OS Trivy cannot name", root: root{files: map[string]string{"etc/os-release": "ID=debian\nVERSION_ID=\"12\"\n", "var/lib/dpkg/status": status}}},
		{name: "os-release a directory", root: root{dirs: []string{"etc/os-release"}}, want: "not a regular file"},
		{name: "os-release a FIFO", root: root{fifos: []string{"etc/os-release"}}, want: "not a regular file"},
		{name: "usr/lib/os-release a directory", root: root{dirs: []string{"usr/lib/os-release"}}, want: "not a regular file"},
		{name: "etc a file", root: root{files: map[string]string{"etc": ""}}, want: "not a directory"},
		{name: "Bottlerocket without packages", root: root{files: map[string]string{"etc/os-release": "ID=bottlerocket\nVERSION_ID=1.19.2\n"}}},
		{name: "Container-Optimized OS", root: root{files: map[string]string{"etc/os-release": cos}}},
		{name: "Container-Optimized OS under usr/lib", root: root{files: map[string]string{"usr/lib/os-release": cos, "etc": ""}}},
		{name: "Container-Optimized OS under usr/lib, etc/os-release a directory", root: root{files: map[string]string{"usr/lib/os-release": cos}, dirs: []string{"etc/os-release"}}},
		{name: "etc/os-release before usr/lib", root: root{files: map[string]string{"etc/os-release": cos, "usr/lib/os-release": ubuntu}}},
		{name: "Flatcar", root: root{files: map[string]string{"etc/os-release": "ID=flatcar\nID_LIKE=coreos\nVERSION_ID=4152.2.0\n"}}},
		{name: "NixOS", root: root{
			files: map[string]string{"etc/static/os-release": "ID=nixos\nVERSION_ID=\"25.05\"\n"},
			links: map[string]string{"etc/os-release": "/etc/static/os-release"},
		}},
		{name: "packages without os-release", root: root{files: map[string]string{"lib/apk/db/installed": installed}}},
		{name: "alpine with packages", root: root{files: map[string]string{"etc/os-release": alpine, "lib/apk/db/installed": installed}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := tt.root.write(t)
			c := &Collector{trivyCollector: trivy.NewCollectorForCLI()}

			result := c.Scan(t.Context(), NewScanRequest(dir), sbom.ScanOptions{
				Analyzers:    []string{trivy.OSAnalyzers, trivy.LanguagesAnalyzers},
				AfterTimeout: tt.timedOut,
			})
			assert.Equal(t, tt.timedOut, sbom.IsOSFallbackAfterTimeout(result.Report))
			if tt.want == "" {
				assert.NoError(t, result.Error)
				return
			}
			assert.ErrorIs(t, result.Error, ErrNothingFound)
			assert.ErrorIs(t, result.Error, sbom.ErrScanNotSupported)
			assert.ErrorContains(t, result.Error, tt.want)
			assert.ErrorContains(t, result.Error, dir)
		})
	}
}

// TestScanFirstTimeout checks that the OS scan that follows a timeout fails
// when it finds no OS package, and keeps its report, which tells the timeout.
func TestScanFirstTimeout(t *testing.T) {
	dir := t.TempDir()
	big := filepath.Join(dir, "package.json")
	data := fmt.Sprintf(`{"name":"big","version":"1.0.0","description":%q}`, strings.Repeat("x", 1<<20))
	require.NoError(t, os.WriteFile(big, []byte(data), 0o644))
	for i := range 8192 {
		path := filepath.Join(dir, "opt", strconv.Itoa(i), "package.json")
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.Link(big, path))
	}
	require.NoError(t, os.Remove(big))

	c := &Collector{
		trivyCollector: trivy.NewCollectorForCLI(),
		opts:           sbom.ScanOptions{Analyzers: []string{trivy.OSAnalyzers, trivy.LanguagesAnalyzers}},
	}
	// The application scan of 8 GiB of package.json files runs out of its
	// half of the deadline, and the OS scan fits in the other half.
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	result := c.Scan(ctx, NewScanRequest(dir), c.opts)
	assert.ErrorIs(t, result.Error, ErrNothingFound)
	assert.True(t, sbom.IsOSFallbackAfterTimeout(result.Report), "the application scan ran in time")
}

// TestScanMissingRoot checks that a host scan of a missing root fails as one
// of a root the Agent cannot read.
func TestScanMissingRoot(t *testing.T) {
	c := &Collector{
		trivyCollector: trivy.NewCollectorForCLI(),
		opts:           sbom.ScanOptions{Analyzers: []string{trivy.OSAnalyzers}},
	}
	result := c.Scan(t.Context(), NewScanRequest(filepath.Join(t.TempDir(), "missing")), c.opts)
	assert.ErrorIs(t, result.Error, trivy.ErrRootUnreadable)
	assert.NotErrorIs(t, result.Error, ErrNothingFound)
}

// TestNothingFoundOrder checks that nothingFound reads the components of an
// SBOM in any order.
func TestNothingFoundOrder(t *testing.T) {
	component := func(class cyclonedx_v1_4.Classification, name, purl string) *cyclonedx_v1_4.Component {
		c := &cyclonedx_v1_4.Component{Type: class, Name: name}
		if purl != "" {
			c.Purl = pointer.Ptr(purl)
		}
		return c
	}
	const library = cyclonedx_v1_4.Classification_CLASSIFICATION_LIBRARY
	const operatingSystem = cyclonedx_v1_4.Classification_CLASSIFICATION_OPERATING_SYSTEM
	alpine := component(operatingSystem, "alpine", "")
	musl := component(library, "musl", "pkg:apk/alpine/musl@1.2.5-r0")
	ubuntu := component(operatingSystem, "ubuntu", "")
	baseFiles := component(library, "base-files", "pkg:deb/ubuntu/base-files@13ubuntu10")
	redhat := component(operatingSystem, "redhat", "")
	bash := component(library, "bash", "pkg:rpm/redhat/bash@5.1.8")
	six := component(library, "six", "pkg:pypi/six@1.16.0")

	dir := t.TempDir()
	for _, components := range [][]*cyclonedx_v1_4.Component{
		{musl, alpine}, {alpine, musl}, {six, musl, alpine},
		{baseFiles, ubuntu}, {ubuntu, six, baseFiles}, {bash, redhat}, {redhat, bash},
	} {
		assert.NoError(t, nothingFound(dir, &cyclonedx_v1_4.Bom{Components: components}))
	}
	for _, components := range [][]*cyclonedx_v1_4.Component{{alpine, six}, {six, alpine}, {redhat}, {six, ubuntu}} {
		assert.ErrorIs(t, nothingFound(dir, &cyclonedx_v1_4.Bom{Components: components}), ErrNothingFound)
	}
}

// TestDatabaseFamilies checks that databaseFamilies takes a side on every OS
// family of Trivy, so that a family Trivy adds gets one.
func TestDatabaseFamilies(t *testing.T) {
	others := []ftypes.OSType{ftypes.ActiveState, ftypes.Bottlerocket, ftypes.CoreOS}
	for _, family := range ftypes.OSTypes {
		assert.Truef(t, slices.Contains(databaseFamilies, family) != slices.Contains(others, family), "OS family %s", family)
	}
}
