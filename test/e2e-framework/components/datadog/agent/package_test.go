// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

package agent

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	tifos "github.com/DataDog/datadog-agent/test/e2e-framework/components/os"
)

func TestGetPackagePathArch(t *testing.T) {
	dir := t.TempDir()
	pkgDir := filepath.Join(dir, "pkg")
	require.NoError(t, os.MkdirAll(pkgDir, 0o755))
	for _, f := range []string{
		"datadog-agent_7.87.0-1_amd64.deb",
		"datadog-agent_7.87.0-1_arm64.deb",
		"datadog-agent-7.87.0-1.x86_64.rpm",
		"datadog-agent-7.87.0-1.aarch64.rpm",
	} {
		require.NoError(t, os.WriteFile(filepath.Join(pkgDir, f), nil, 0o644))
	}

	tests := []struct {
		flavor tifos.Flavor
		arch   tifos.Architecture
		want   string
	}{
		{flavor: tifos.Debian, arch: tifos.AMD64Arch, want: "datadog-agent_7.87.0-1_amd64.deb"},
		{flavor: tifos.Debian, arch: tifos.ARM64Arch, want: "datadog-agent_7.87.0-1_arm64.deb"},
		{flavor: tifos.RedHat, arch: tifos.AMD64Arch, want: "datadog-agent-7.87.0-1.x86_64.rpm"},
		{flavor: tifos.RedHat, arch: tifos.ARM64Arch, want: "datadog-agent-7.87.0-1.aarch64.rpm"},
	}
	for _, tt := range tests {
		t.Run(tt.flavor.String()+"-"+string(tt.arch), func(t *testing.T) {
			got, err := GetPackagePath(dir, tt.flavor, "", tt.arch, "")
			require.NoError(t, err)
			// GetPackagePath joins with "/" whatever the OS, so only compare the file name.
			assert.Equal(t, tt.want, filepath.Base(got))
		})
	}
}

func TestGetPackagePathWindows(t *testing.T) {
	dir := t.TempDir()
	pkgDir := filepath.Join(dir, "pkg")
	require.NoError(t, os.MkdirAll(pkgDir, 0o755))
	for _, f := range []string{
		"datadog-agent-7.87.0-1-x86_64.msi",
		"datadog-agent-upgrade-test-7.87.0-1-x86_64.msi",
		"datadog-agent-7.87.0-1-x86_64.deb",
	} {
		require.NoError(t, os.WriteFile(filepath.Join(pkgDir, f), nil, 0o644))
	}

	// Windows client installs the same MSI as Windows Server.
	for _, flavor := range []tifos.Flavor{tifos.WindowsServer, tifos.WindowsClient} {
		t.Run(flavor.String(), func(t *testing.T) {
			got, err := GetPackagePath(dir, flavor, "", tifos.AMD64Arch, "")
			require.NoError(t, err)
			assert.Equal(t, "datadog-agent-7.87.0-1-x86_64.msi", filepath.Base(got))
		})
	}
}
