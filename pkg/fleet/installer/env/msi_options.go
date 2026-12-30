// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package env

import (
	"slices"
	"strings"
)

// MSIOption describes an environment variable accepted as a direct MSI property.
// Ignored options are catalogued so the MSI can warn and omit them from installer handoffs.
type MSIOption struct {
	Name    string
	Secret  bool
	Ignored bool `json:"Ignored,omitempty"`
}

// InstallerMSIOptions are installer-executable environment options exposed as
// direct MSI properties, plus selectors the MSI must recognize and ignore. Dynamic
// package override families are expanded against the installed package inventory by
// ExpandMSIOptions; MSI property lists cannot express wildcards.
var InstallerMSIOptions = []MSIOption{
	{Name: envAPIKey, Secret: true},
	{Name: envSite},
	{Name: envURL},
	{Name: envRemoteUpdates},
	{Name: envOTelCollectorEnabled},
	{Name: EnvProcessManagerEnabled},
	{Name: envProcessConfigProcessCollectionEnabled},
	{Name: envProcessAgentProcessCollectionEnabled},
	{Name: envProcessConfigContainerCollectionEnabled},
	{Name: envProcessAgentContainerCollectionEnabled},
	{Name: envProcessConfigProcessDiscoveryEnabled},
	{Name: envProcessAgentProcessDiscoveryEnabled},
	{Name: envMirror, Secret: true},
	{Name: envRegistryURL},
	// Selects the auth method (docker, gcr, password); credentials are separate options.
	{Name: envRegistryAuth},
	{Name: envRegistryUsername, Secret: true},
	{Name: envRegistryPassword, Secret: true},
	{Name: envDefaultPackageVersion},
	{Name: envDefaultPackageInstall},
	{Name: envApmLibraries},
	{Name: envApmLibrariesLegacy},
	{Name: envAgentFlavor, Ignored: true},
	{Name: envAgentMajorVersion, Ignored: true},
	{Name: envAgentMinorVersion, Ignored: true},
	{Name: envAgentDistChannel, Ignored: true},
	{Name: envAgentPipelineID, Ignored: true},
	{Name: envApmLanguages},
	{Name: envTags},
	{Name: envExtraTags},
	{Name: envHostTags},
	{Name: envHostname},
	{Name: envDDHTTPProxy, Secret: true},
	{Name: envDDHTTPSProxy, Secret: true},
	{Name: envDDNoProxy},
	{Name: envIsFromDaemon, Ignored: true},
	{Name: envFIPSMode, Ignored: true},
	{Name: envApmInstrumentationEnabled},
	{Name: envRuntimeMetricsEnabled},
	{Name: envLogsInjection},
	{Name: envAPMTracingEnabled},
	{Name: envProfilingEnabled},
	{Name: envDataStreamsEnabled},
	{Name: envAppsecEnabled},
	{Name: envIastEnabled},
	{Name: envDataJobsEnabled},
	{Name: envAppsecScaEnabled},
	{Name: envInfrastructureMode},
	{Name: envLogLevel},
	{Name: envLogsEnabled},
	{Name: envDDEnv},
	{Name: envSystemProbeNetworkEnabled},
	{Name: envSystemProbeEnsureConfig},
	{Name: envRuntimeSecurityConfigEnabled},
	{Name: envComplianceConfigEnabled},
	{Name: envSbomContainerImageEnabled},
	{Name: envSbomHostEnabled},
	{Name: envPrivateActionRunnerSplit},
	{Name: envAppKey, Secret: true},
	{Name: envPAREnabled},
	{Name: envPARActionsAllowlist},
	{Name: envTracerLogsCollectionEnabled},
	{Name: envRumEnabled},
	{Name: envRumApplicationID},
	{Name: envRumClientToken, Secret: true},
	{Name: envRumRemoteConfigurationID},
	{Name: envRumSite},
	{Name: envAPMEnabled},
	{Name: envAPMDDURL},
	{Name: envLogsDDURL},
	{Name: envProcessDDURL},
	{Name: envCmdPort},
	{Name: envHostnameFQDN},
	{Name: envEC2UseWindowsPrefixDetection},
}

// MSIParamsOptions are the Windows MSI-specific environment options represented
// by env.MsiParamsEnv. Keep this separate from general installer-executable
// settings so the MSI-specific surface is visible in the catalog.
var MSIParamsOptions = []MSIOption{
	{Name: envAgentUserName},
	{Name: envAgentUserPassword, Secret: true},
	{Name: envProjectLocation},
	{Name: envApplicationDataDirectory},
	// Truthy values preserve custom SeDeny*LogonRight assignments during upgrades;
	// SeServiceLogonRight is still granted because the Agent service requires it.
	{Name: envAgentUserKeepRights},
}

// AllMSIOptions returns the direct-property catalog in executable-options then
// MSI-parameter order. The generator sorts names before producing C# output.
func AllMSIOptions() []MSIOption {
	options := append([]MSIOption(nil), InstallerMSIOptions...)
	return append(options, MSIParamsOptions...)
}

// MSIOptionFamilies identifies the package- and image-scoped option prefixes parsed by setup.
var MSIOptionFamilies = []string{
	envRegistryURL,
	envRegistryAuth,
	envRegistryUsername,
	envRegistryPassword,
	envDefaultPackageInstall,
	envDefaultPackageVersion,
}

// MSIOptionImageFamilies are keyed by OCI image name rather than installer package name.
var MSIOptionImageFamilies = []string{
	envRegistryURL,
	envRegistryAuth,
	envRegistryUsername,
	envRegistryPassword,
}

// ExpandMSIOptions expands per-package settings from package names and per-image
// registry settings from OCI image names. The returned options are sorted and de-duplicated.
func ExpandMSIOptions(packageNames, imageNames []string) []MSIOption {
	options := AllMSIOptions()
	for _, family := range MSIOptionFamilies {
		var secret bool
		for _, option := range options {
			if option.Name == family {
				secret = option.Secret
				break
			}
		}
		suffixes := packageNames
		if slices.Contains(MSIOptionImageFamilies, family) {
			suffixes = imageNames
		}
		for _, suffix := range suffixes {
			suffix = strings.ToUpper(strings.ReplaceAll(suffix, "-", "_"))
			ignored := suffix == "DATADOG_AGENT" &&
				(family == envDefaultPackageInstall || family == envDefaultPackageVersion)
			options = append(options, MSIOption{Name: family + "_" + suffix, Secret: secret, Ignored: ignored})
		}
	}
	slices.SortFunc(options, func(a, b MSIOption) int { return strings.Compare(a.Name, b.Name) })
	unique := options[:0]
	for _, option := range options {
		if len(unique) == 0 || unique[len(unique)-1].Name != option.Name {
			unique = append(unique, option)
		}
	}
	return unique
}
