// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package main

import (
	"strings"
	"testing"

	installer "github.com/DataDog/datadog-agent/pkg/fleet/installer"
	"github.com/DataDog/datadog-agent/pkg/fleet/installer/env"
	"github.com/DataDog/datadog-agent/pkg/fleet/installer/oci"
	"github.com/stretchr/testify/require"
)

func TestGenerateIsDeterministicAndCatalogComplete(t *testing.T) {
	options := optionsForPackages(installer.PackagesList)
	first := Generate(options)
	reversed := append([]env.MSIOption(nil), options...)
	for left, right := 0, len(reversed)-1; left < right; left, right = left+1, right-1 {
		reversed[left], reversed[right] = reversed[right], reversed[left]
	}
	require.Equal(t, first, Generate(reversed), "output must not depend on input ordering")

	generated := string(first)
	secretMetadata := strings.SplitN(generated, "Secrets = new string[] {", 2)[1]
	secretMetadata = strings.SplitN(secretMetadata, "};", 2)[0]
	ignoredMetadata := strings.SplitN(generated, "IgnoredNames = new string[] {", 2)[1]
	ignoredMetadata = strings.SplitN(ignoredMetadata, "};", 2)[0]
	for _, option := range options {
		require.Contains(t, generated, `"`+option.Name+`"`)
		if option.Secret {
			require.Contains(t, secretMetadata, `"`+option.Name+`"`, "secret %s must be in secret-only metadata", option.Name)
		} else {
			require.NotContains(t, secretMetadata, `"`+option.Name+`"`, "non-secret %s must not be in secret-only metadata", option.Name)
		}
		if option.Ignored {
			require.Contains(t, ignoredMetadata, `"`+option.Name+`"`, "ignored %s must be in ignored-option metadata", option.Name)
		} else {
			require.NotContains(t, ignoredMetadata, `"`+option.Name+`"`, "forwarded %s must not be in ignored-option metadata", option.Name)
		}
	}

	for _, pkg := range installer.PackagesList {
		packageSuffix := strings.ToUpper(strings.ReplaceAll(pkg.Name, "-", "_"))
		versionName := "DD_INSTALLER_DEFAULT_PKG_VERSION_" + packageSuffix
		require.Contains(t, generated, `"`+versionName+`"`, "package inventory entry %s must be expanded", pkg.Name)

		imageSuffix := strings.ToUpper(strings.ReplaceAll(oci.PackageImageName(pkg.Name), "-", "_"))
		registryName := "DD_INSTALLER_REGISTRY_URL_" + imageSuffix
		require.Contains(t, generated, `"`+registryName+`"`, "OCI image alias for %s must be expanded", pkg.Name)
	}
	require.NotContains(t, generated, `"DD_INSTALLER_REGISTRY_URL_DATADOG_AGENT"`, "registry overrides use OCI image aliases")

	manifest, err := GenerateManifest(options)
	require.NoError(t, err)
	require.Contains(t, string(manifest), `"Secret":true`)
	require.Contains(t, string(manifest), `"Name":"DD_SITE","Secret":false`)
	require.Contains(t, string(manifest), `"Ignored":true`)
}
