// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package backend

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/test/new-e2e/tests/fleet/framework/daemon"
)

func TestGetReleasedImageTags(t *testing.T) {
	registry := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v2/" {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"name":"agent-package","tags":["7.85.2-2","7","7.85","7.85.2-1","7.54.0-crash-1","7.86.0-rc.1-1"]}`))
	}))
	t.Cleanup(registry.Close)
	tags, err := getReleasedImageTags(strings.TrimPrefix(registry.URL, "http://") + "/agent-package")
	require.NoError(t, err)
	require.Equal(t, []string{"7.85.2-2", "7.85.2-1"}, tags)
}

func TestCatalogPreviousMinorVersions(t *testing.T) {
	var catalog Catalog
	for _, version := range []string{
		"7.86.2-2", "7.84.0-1", "7.86.0-1", "v7.86.2-1", "7.86.2-1", "7.86.1-01",
		"7.83.0-1", "v7.85.0-1", "7.90.0-1", "8.86.0-1",
		"7.86.3-rc.1-1", "7.86.3-devel.git.123-1",
	} {
		catalog.packages = append(catalog.packages, catalogEntry{PackageEntry: daemon.PackageEntry{Package: "datadog-agent", Version: version}, branch: BranchStable})
	}
	catalog.packages = append(catalog.packages,
		catalogEntry{PackageEntry: daemon.PackageEntry{Package: "other-package", Version: "7.86.4-1"}, branch: BranchStable},
		catalogEntry{PackageEntry: daemon.PackageEntry{Package: "datadog-agent", Version: "7.86.5-1"}, branch: BranchTesting},
	)
	for _, current := range []struct {
		name    string
		version string
	}{
		{"main", "7.87.0-devel.git.1099.0920558.pipeline.155663328-1"},
		{"release branch before final tag", "7.87.0-rc.5.git.3.abc1234.pipeline.163000000-1"},
		{"release branch after final tag", "7.87.0.git.46.bead97f.pipeline.164304073-1"},
		{"release branch after patch tag", "v7.87.1.git.3.a1631b3e.pipeline.163938682-1"},
	} {
		for _, tc := range []struct {
			name     string
			offset   int
			versions []string
		}{
			{"N-1", 1, []string{"7.86.2-2", "7.86.2-1", "7.86.1-01", "7.86.0-1"}},
			{"N-2", 2, []string{"v7.85.0-1"}},
			{"N-3", 3, []string{"7.84.0-1"}},
			{"N-4", 4, []string{"7.83.0-1"}},
		} {
			t.Run(current.name+"/"+tc.name, func(t *testing.T) {
				versions, err := catalog.PreviousMinorVersions(BranchStable, "datadog-agent", current.version, tc.offset)
				require.NoError(t, err)
				require.Equal(t, tc.versions, versions)
			})
		}
	}
}

func TestValidPackageVersion(t *testing.T) {
	for _, version := range []string{
		"7.86.2-1",
		"v7.86.2-1",
		"7.87.0-rc.5-1",
		"7.87.0-devel.git.1099.0920558.pipeline.155663328-1",
		"7.87.0-rc.5.git.3.abc1234.pipeline.163000000-1",
		"7.87.0.git.46.bead97f.pipeline.164304073-1",
		"v7.87.1.git.3.a1631b3e.pipeline.163938682-1",
	} {
		require.True(t, validPackageVersion(version), version)
	}
	for _, version := range []string{
		"",
		"latest",
		"unknown",
		"7.87.0.foo",
		"7.87.0.git",
		"7.87.0.git.",
		"7.87.git.46.bead97f-1",
	} {
		require.False(t, validPackageVersion(version), version)
	}
}

func TestParsePackageVersionPostTagPipeline(t *testing.T) {
	pipeline, err := parsePackageVersion("7.87.0.git.46.bead97f.pipeline.164304073-1")
	require.NoError(t, err)
	require.Equal(t, []int{7, 87, 0}, pipeline.Segments())
	require.Equal(t, "git.46.bead97f.pipeline.164304073-1", pipeline.Prerelease())
}

func TestCatalogPreviousMinorVersionsUnavailable(t *testing.T) {
	for _, tc := range []struct {
		name        string
		packages    []catalogEntry
		unavailable bool
	}{
		{
			name: "missing minor does not substitute an older release",
			packages: []catalogEntry{
				{PackageEntry: daemon.PackageEntry{Package: "datadog-agent", Version: "7.86.0-1"}, branch: BranchStable},
				{PackageEntry: daemon.PackageEntry{Package: "datadog-agent", Version: "7.84.0-1"}, branch: BranchStable},
			},
			unavailable: true,
		},
		{name: "empty catalog"},
		{
			name: "malformed catalog",
			packages: []catalogEntry{
				{PackageEntry: daemon.PackageEntry{Package: "datadog-agent", Version: "7.84.0-1"}, branch: BranchStable},
				{PackageEntry: daemon.PackageEntry{Package: "datadog-agent", Version: "unknown"}, branch: BranchStable},
			},
		},
		{
			name: "no stable releases",
			packages: []catalogEntry{
				{PackageEntry: daemon.PackageEntry{Package: "datadog-agent", Version: "7.85.0-rc.1-1"}, branch: BranchStable},
				{PackageEntry: daemon.PackageEntry{Package: "datadog-agent", Version: "7.85.0-1"}, branch: BranchTesting},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			catalog := Catalog{packages: tc.packages}
			_, err := catalog.PreviousMinorVersions(BranchStable, "datadog-agent", "7.87.0-1", 2)
			require.Error(t, err)
			if tc.unavailable {
				require.ErrorIs(t, err, ErrNoReleasedVersions)
			} else {
				require.NotErrorIs(t, err, ErrNoReleasedVersions)
			}
		})
	}
}
