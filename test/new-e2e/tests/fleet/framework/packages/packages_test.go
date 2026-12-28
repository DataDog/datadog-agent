// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package packages

import (
	"testing"

	e2eos "github.com/DataDog/datadog-agent/test/e2e-framework/components/os"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPipelineEnvPinsInstallerAgentAndDDOT(t *testing.T) {
	env := PipelineEnv("12345", e2eos.AMD64Arch)

	for _, name := range []string{"INSTALLER", "AGENT", "DDOT"} {
		assert.Equal(t, "installtesting.datad0g.com", env["DD_INSTALLER_REGISTRY_URL_"+name+"_PACKAGE"])
		assert.Equal(t, "pipeline-12345", env["DD_INSTALLER_DEFAULT_PKG_VERSION_DATADOG_"+name])
	}
	assert.NotContains(t, env, "DD_SITE", "the pipeline must not override the site of the API key")
	assert.NotContains(t, env, "DD_INSTALLER_REGISTRY_URL")
}

func TestReleasedPackageURL(t *testing.T) {
	assert.Equal(t, "oci://dd-agent.s3.amazonaws.com/agent-package:7.75.0-1", ReleasedPackage(AgentImage, "7.75.0-1").URL())
	assert.Equal(t, "oci://install.datad0g.com/agent-package:7.76.0-rc.2-1", ReleasedPackage(AgentImage, "7.76.0-rc.2-1").URL())
	assert.Equal(t, "oci://installtesting.datad0g.com/agent-package:pipeline-12345", PipelinePackage(AgentImage, "12345").URL())
	assert.Equal(t, "file:///local/package.tar", Package{Image: AgentImage, Version: "7.75.0-1", Registry: StableRegistry, LocalURL: "file:///local/package.tar"}.URL())
}

func TestApplyEnvOverrides(t *testing.T) {
	tests := []struct {
		name    string
		pkg     Package
		env     map[string]string
		want    Package
		wantErr string
	}{
		{
			name: "no env vars keep the package",
			pkg:  ReleasedPackage(AgentImage, "7.75.0-1"),
			want: ReleasedPackage(AgentImage, "7.75.0-1"),
		},
		{
			name: "SOURCE_VERSION replaces a pipeline and infers the registry",
			pkg:  PipelinePackage(AgentImage, "99999"),
			env:  map[string]string{"TEST_SOURCE_VERSION": "7.75.0-1"},
			want: Package{Image: AgentImage, Version: "7.75.0-1", Registry: StableRegistry},
		},
		{
			name: "SOURCE_VERSION of a release candidate uses the beta registry",
			pkg:  Package{Image: AgentImage},
			env:  map[string]string{"TEST_SOURCE_VERSION": "7.76.0-rc.2-1"},
			want: Package{Image: AgentImage, Version: "7.76.0-rc.2-1", Registry: BetaRegistry},
		},
		{
			name: "PIPELINE replaces a release",
			pkg:  ReleasedPackage(AgentImage, "7.75.0-1"),
			env:  map[string]string{"TEST_PIPELINE": "55555"},
			want: Package{Image: AgentImage, Version: "pipeline-55555", Registry: PipelineRegistry},
		},
		{
			name: "OCI overrides take priority",
			pkg:  Package{Image: AgentImage},
			env: map[string]string{
				"TEST_OCI_URL":      "file:///override/package.tar",
				"TEST_OCI_PIPELINE": "99999",
				"TEST_OCI_VERSION":  "custom-tag",
				"TEST_OCI_REGISTRY": "custom-registry.example.com",
			},
			want: Package{Image: AgentImage, Version: "custom-tag", Registry: "custom-registry.example.com", LocalURL: "file:///override/package.tar"},
		},
		{
			name: "overrides apply in CI",
			pkg:  Package{Image: AgentImage},
			env:  map[string]string{"CI": "true", "TEST_SOURCE_VERSION": "7.75.0-1"},
			want: Package{Image: AgentImage, Version: "7.75.0-1", Registry: StableRegistry},
		},
		{
			name:    "SOURCE_VERSION and PIPELINE are mutually exclusive",
			pkg:     Package{Image: AgentImage},
			env:     map[string]string{"TEST_SOURCE_VERSION": "7.75.0-1", "TEST_PIPELINE": "12345"},
			wantErr: "mutually exclusive",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			err := tc.pkg.ApplyEnvOverrides("TEST")
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, tc.pkg)
		})
	}
}

func TestApplyDevEnvOverrides(t *testing.T) {
	t.Run("applies overrides when not in CI", func(t *testing.T) {
		t.Setenv("CI", "")
		t.Setenv("DEV_SOURCE_VERSION", "7.75.0-1")

		pkg := Package{Image: AgentImage}
		require.NoError(t, pkg.ApplyDevEnvOverrides("DEV"))
		assert.Equal(t, "7.75.0-1", pkg.Version)
	})

	t.Run("skips overrides in CI", func(t *testing.T) {
		t.Setenv("CI", "true")
		t.Setenv("DEV_SOURCE_VERSION", "7.75.0-1")
		t.Setenv("DEV_OCI_URL", "file:///local/package.tar")

		pkg := PipelinePackage(AgentImage, "99999")
		require.NoError(t, pkg.ApplyDevEnvOverrides("DEV"))
		assert.Equal(t, PipelinePackage(AgentImage, "99999"), pkg)
	})
}
