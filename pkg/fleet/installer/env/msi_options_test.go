// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package env

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestMSIOptionSecretsAreClassified(t *testing.T) {
	options := AllMSIOptions()
	for _, name := range []string{
		envAPIKey, envAppKey, envAgentUserPassword, envRumClientToken,
		envRegistryUsername, envRegistryPassword,
		envMirror, envDDHTTPProxy, envDDHTTPSProxy,
	} {
		require.Contains(t, options, MSIOption{Name: name, Secret: true}, "%s must be marked secret", name)
	}
	// The registry auth option selects a method (docker, gcr, password); it is not a credential.
	require.Contains(t, ExpandMSIOptions(nil, []string{"agent-package"}), MSIOption{Name: envRegistryAuth + "_AGENT_PACKAGE"})
	require.Contains(t, options, MSIOption{Name: envRegistryAuth})
}

func TestMSIParamsOptionsStaySeparateFromInstallerOptions(t *testing.T) {
	msiParamsNames := make([]string, 0, len(MSIParamsOptions))
	for _, option := range MSIParamsOptions {
		msiParamsNames = append(msiParamsNames, option.Name)
	}
	slices.Sort(msiParamsNames)
	require.Equal(t, []string{
		envAgentUserKeepRights,
		envAgentUserName,
		envAgentUserPassword,
		envApplicationDataDirectory,
		envProjectLocation,
	}, msiParamsNames)
}

func TestMSIOptionsCoverDefaultSetupScriptInputs(t *testing.T) {
	options := AllMSIOptions()
	for _, name := range []string{
		envURL,
		envHostTags,
		envLogsEnabled,
		envSystemProbeEnsureConfig,
		envRuntimeSecurityConfigEnabled,
		envComplianceConfigEnabled,
		envSbomContainerImageEnabled,
		envSbomHostEnabled,
		envProcessConfigProcessCollectionEnabled,
		envProcessAgentProcessCollectionEnabled,
		envProcessConfigContainerCollectionEnabled,
		envProcessAgentContainerCollectionEnabled,
		envProcessConfigProcessDiscoveryEnabled,
		envProcessAgentProcessDiscoveryEnabled,
		envApmLibrariesLegacy,
		envAPMEnabled,
		envAPMDDURL,
		envLogsDDURL,
		envProcessDDURL,
		envCmdPort,
		envHostnameFQDN,
		envEC2UseWindowsPrefixDetection,
	} {
		require.Contains(t, options, MSIOption{Name: name}, "%s is read or reported by the default setup script", name)
	}
}

func TestAgentIdentityOptionsAreIgnored(t *testing.T) {
	options := ExpandMSIOptions([]string{"datadog-agent"}, []string{"agent-package"})
	for _, name := range []string{
		envAgentFlavor,
		envFIPSMode,
		envAgentMajorVersion,
		envAgentMinorVersion,
		envAgentDistChannel,
		envAgentPipelineID,
		envIsFromDaemon,
		envDefaultPackageVersion + "_DATADOG_AGENT",
		envDefaultPackageInstall + "_DATADOG_AGENT",
	} {
		require.Contains(t, options, MSIOption{Name: name, Ignored: true}, "%s must be marked ignored by the MSI", name)
	}
}

func TestExpandMSIOptionsExpandsPackageAndImageFamilies(t *testing.T) {
	options := ExpandMSIOptions(
		[]string{"datadog-agent", "datadog-apm-library-java"},
		[]string{"agent-package", "apm-library-java-package"},
	)
	for _, name := range []string{
		"DD_INSTALLER_DEFAULT_PKG_INSTALL_DATADOG_AGENT",
		"DD_INSTALLER_DEFAULT_PKG_INSTALL_DATADOG_APM_LIBRARY_JAVA",
		"DD_INSTALLER_DEFAULT_PKG_VERSION_DATADOG_AGENT",
		"DD_INSTALLER_REGISTRY_URL_AGENT_PACKAGE",
		"DD_INSTALLER_REGISTRY_AUTH_AGENT_PACKAGE",
		"DD_INSTALLER_REGISTRY_PASSWORD_AGENT_PACKAGE",
	} {
		require.True(t, slices.ContainsFunc(options, func(option MSIOption) bool { return option.Name == name }), "%s must be expanded from the package/image inventory", name)
	}
	require.False(t, slices.ContainsFunc(options, func(option MSIOption) bool { return option.Name == "DD_INSTALLER_REGISTRY_URL_DATADOG_AGENT" }), "registry override suffixes use OCI image aliases")
	require.Contains(t, options, MSIOption{Name: "DD_INSTALLER_REGISTRY_PASSWORD_AGENT_PACKAGE", Secret: true})
	require.False(t, slices.ContainsFunc(options, func(option MSIOption) bool { return option.Name == "DD_INSTALLER_DEFAULT_PKG_VERSION_AGENT_PACKAGE" }), "package version overrides use package names, not image aliases")
}
