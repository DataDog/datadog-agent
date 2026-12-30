// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package defaultscript contains default standard installation logic
package defaultscript

import (
	"fmt"
	"os"
	"regexp"
	"runtime"
	"strconv"
	"strings"

	"github.com/DataDog/datadog-agent/pkg/fleet/installer/env"
	"github.com/DataDog/datadog-agent/pkg/fleet/installer/setup/common"
	"github.com/DataDog/datadog-agent/pkg/fleet/installer/setup/config"
	"github.com/DataDog/datadog-agent/pkg/version"
)

const (
	defaultInjectorVersion = "0"
)

var (
	// We use major version tagging
	defaultLibraryVersions = map[string]string{
		common.DatadogAPMLibraryJavaPackage:   "1",
		common.DatadogAPMLibraryRubyPackage:   "2",
		common.DatadogAPMLibraryJSPackage:     "6",
		common.DatadogAPMLibraryDotNetPackage: "3",
		common.DatadogAPMLibraryPythonPackage: "3",
		common.DatadogAPMLibraryPHPPackage:    "1",
		common.DatadogAPMLibraryNginxPackage:  "1",
		common.DatadogAPMLibraryHttpdPackage:  "1",
		common.DatadogAPMLibraryIISRumPackage: "1",
	}

	fullSemverRe = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+`)

	// unsupportedEnvVars are the environment variables that are not supported by the default script
	unsupportedEnvVars = []string{
		"DD_INSTALLER",
		"DD_AGENT_FLAVOR",
		"DD_UPGRADE",
		"DD_FIPS_MODE",
	}

	// supportedEnvVars are the environment variables that are supported by the default script to be reported
	// in the span
	supportedEnvVars = []string{
		"DD_ENV",
		"DD_SITE",
		"DD_LOG_LEVEL",
		"DD_TAGS",
		"DD_HOST_TAGS",
		"DD_URL",
		"DD_REMOTE_UPDATES",
		"DD_FIPS_MODE",
		"DD_SYSTEM_PROBE_ENSURE_CONFIG",
		"DD_RUNTIME_SECURITY_CONFIG_ENABLED",
		"DD_SYSTEM_PROBE_NETWORK_ENABLED",
		"DD_SBOM_CONTAINER_IMAGE_ENABLED",
		"DD_SBOM_HOST_ENABLED",
		"DD_COMPLIANCE_CONFIG_ENABLED",
		"DD_APM_INSTRUMENTATION_ENABLED",
		"DD_APM_LIBRARIES",
		"DD_NO_AGENT_INSTALL",
		"DD_INSTALLER_REGISTRY_URL",
		"DD_INSTALLER_REGISTRY_AUTH",
		"DD_HOSTNAME",
		"DD_PROXY_HTTP",
		"DD_PROXY_HTTPS",
		"DD_PROXY_NO_PROXY",
		"DD_INFRASTRUCTURE_MODE",
		"DD_LOGS_ENABLED",
		"DD_PRIVATE_ACTION_RUNNER_ENABLED",
		"DD_PRIVATE_ACTION_RUNNER_ACTIONS_ALLOWLIST",
		"DD_PROCESS_CONFIG_PROCESS_COLLECTION_ENABLED",
		"DD_PROCESS_AGENT_PROCESS_COLLECTION_ENABLED",
		"DD_PROCESS_CONFIG_CONTAINER_COLLECTION_ENABLED",
		"DD_PROCESS_AGENT_CONTAINER_COLLECTION_ENABLED",
		"DD_PROCESS_CONFIG_PROCESS_DISCOVERY_ENABLED",
		"DD_PROCESS_AGENT_PROCESS_DISCOVERY_ENABLED",
		"DD_APM_ENABLED",
		"DD_APM_DD_URL",
		"DD_LOGS_CONFIG_LOGS_DD_URL",
		"DD_PROCESS_CONFIG_PROCESS_DD_URL",
		"DD_CMD_PORT",
		"DD_HOSTNAME_FQDN",
		"DD_EC2_USE_WINDOWS_PREFIX_DETECTION",
	}
)

// SetupDefaultScript sets up the default installation
func SetupDefaultScript(s *common.Setup) error {
	// Telemetry
	telemetrySupportedEnvVars(s, supportedEnvVars...)
	if err := exitOnUnsupportedEnvVars(unsupportedEnvVarsForPlatform()...); err != nil {
		return err
	}

	// Installer management
	setConfigInstallerDaemon(s)
	setConfigInstallerRegistries(s)

	// Config management
	setConfigTags(s)
	setConfigSecurityProducts(s)
	if err := setConfigNetworkMonitoring(s); err != nil {
		return err
	}
	if err := setConfigProcessAgent(s); err != nil {
		return err
	}
	if err := setConfigAgentOptions(s); err != nil {
		return err
	}

	if url, ok := os.LookupEnv("DD_URL"); ok {
		s.Config.DatadogYAML.DDURL = url
	}

	// Install agent package
	installAgentPackage(s)

	// DDOT is now delivered as an agent extension and installed via
	// postInstallDatadogAgent when DD_OTELCOLLECTOR_ENABLED=true.
	// keep this for reference until code is fully cleaned up
	// installDDOTPackage(s)

	// Optionally setup SSI
	err := SetupAPMSSIScript(s)
	if err != nil {
		return fmt.Errorf("failed to setup APM SSI script: %w", err)
	}

	s.NoConfig = false
	return nil
}

// setConfigSecurityProducts sets the configuration for the security products
func setConfigSecurityProducts(s *common.Setup) {
	runtimeSecurityConfigEnabled, runtimeSecurityConfigEnabledOk := os.LookupEnv("DD_RUNTIME_SECURITY_CONFIG_ENABLED")
	complianceConfigEnabled, complianceConfigEnabledOk := os.LookupEnv("DD_COMPLIANCE_CONFIG_ENABLED")
	sbomContainerImageEnabled, sbomContainerImageEnabledOk := os.LookupEnv("DD_SBOM_CONTAINER_IMAGE_ENABLED")
	sbomHostEnabled, sbomHostEnabledOk := os.LookupEnv("DD_SBOM_HOST_ENABLED")
	if runtimeSecurityConfigEnabledOk || complianceConfigEnabledOk || sbomContainerImageEnabledOk || sbomHostEnabledOk {
		s.Config.SecurityAgentYAML = &config.SecurityAgentConfig{}
		s.Config.SystemProbeYAML = &config.SystemProbeConfig{}
	}

	if complianceConfigEnabledOk && strings.ToLower(complianceConfigEnabled) != "false" {
		s.Config.SecurityAgentYAML.ComplianceConfig.Enabled = config.BoolToPtr(true)
	}
	if runtimeSecurityConfigEnabledOk && strings.ToLower(runtimeSecurityConfigEnabled) != "false" {
		s.Config.SecurityAgentYAML.RuntimeSecurityConfig.Enabled = config.BoolToPtr(true)
		s.Config.SystemProbeYAML.RuntimeSecurityConfig.Enabled = config.BoolToPtr(true)
	}
	if sbomContainerImageEnabledOk && strings.ToLower(sbomContainerImageEnabled) != "false" {
		s.Config.DatadogYAML.SBOM.Enabled = config.BoolToPtr(true)
		s.Config.DatadogYAML.SBOM.ContainerImage.Enabled = config.BoolToPtr(true)
		s.Config.SecurityAgentYAML.RuntimeSecurityConfig.SBOM.Enabled = config.BoolToPtr(true)
		s.Config.SecurityAgentYAML.RuntimeSecurityConfig.SBOM.ContainerImage.Enabled = config.BoolToPtr(true)
		s.Config.SystemProbeYAML.RuntimeSecurityConfig.SBOM.Enabled = config.BoolToPtr(true)
		s.Config.SystemProbeYAML.RuntimeSecurityConfig.SBOM.ContainerImage.Enabled = config.BoolToPtr(true)
	}
	if sbomHostEnabledOk && strings.ToLower(sbomHostEnabled) != "false" {
		s.Config.DatadogYAML.SBOM.Enabled = config.BoolToPtr(true)
		s.Config.DatadogYAML.SBOM.Host.Enabled = config.BoolToPtr(true)
		s.Config.SecurityAgentYAML.RuntimeSecurityConfig.SBOM.Enabled = config.BoolToPtr(true)
		s.Config.SecurityAgentYAML.RuntimeSecurityConfig.SBOM.Host.Enabled = config.BoolToPtr(true)
		s.Config.SystemProbeYAML.RuntimeSecurityConfig.SBOM.Enabled = config.BoolToPtr(true)
		s.Config.SystemProbeYAML.RuntimeSecurityConfig.SBOM.Host.Enabled = config.BoolToPtr(true)
	}
}

// setConfigNetworkMonitoring sets network_config.enabled in system-probe.yaml from
// DD_SYSTEM_PROBE_NETWORK_ENABLED, to enable Cloud Network Monitoring. It must run after
// setConfigSecurityProducts, which replaces SystemProbeYAML.
func setConfigNetworkMonitoring(s *common.Setup) error {
	val, ok := os.LookupEnv("DD_SYSTEM_PROBE_NETWORK_ENABLED")
	if !ok {
		return nil
	}
	enabled, err := strconv.ParseBool(val)
	if err != nil {
		return fmt.Errorf("invalid boolean value %q for DD_SYSTEM_PROBE_NETWORK_ENABLED: %w", val, err)
	}
	if s.Config.SystemProbeYAML == nil {
		s.Config.SystemProbeYAML = &config.SystemProbeConfig{}
	}
	s.Config.SystemProbeYAML.NetworkConfig.Enabled = config.BoolToPtr(enabled)
	return nil
}

// setConfigProcessAgent sets the process_config collection toggles from environment variables.
// Each toggle honors both the canonical DD_PROCESS_CONFIG_* name and the historical
// DD_PROCESS_AGENT_* alias the agent itself accepts (see pkg/config/setup/process.go).
// Values are parsed as explicit booleans (not presence-only) because container_collection
// and process_discovery default to true at runtime, so a presence-only var could not disable them.
func setConfigProcessAgent(s *common.Setup) error {
	var err error
	if s.Config.DatadogYAML.ProcessConfig.ProcessCollection.Enabled, err = processToggle("DD_PROCESS_CONFIG_PROCESS_COLLECTION_ENABLED", "DD_PROCESS_AGENT_PROCESS_COLLECTION_ENABLED"); err != nil {
		return err
	}
	if s.Config.DatadogYAML.ProcessConfig.ContainerCollection.Enabled, err = processToggle("DD_PROCESS_CONFIG_CONTAINER_COLLECTION_ENABLED", "DD_PROCESS_AGENT_CONTAINER_COLLECTION_ENABLED"); err != nil {
		return err
	}
	if s.Config.DatadogYAML.ProcessConfig.ProcessDiscovery.Enabled, err = processToggle("DD_PROCESS_CONFIG_PROCESS_DISCOVERY_ENABLED", "DD_PROCESS_AGENT_PROCESS_DISCOVERY_ENABLED"); err != nil {
		return err
	}
	return nil
}

// processToggle reads the first set environment variable in names and coerces it to a
// boolean using strconv.ParseBool, so the same truthy/falsy values the agent accepts
// (e.g. "1"/"0", "true"/"false") are honored. It returns nil when none are set, and an
// error when the value is not a valid boolean rather than silently treating it as false.
func processToggle(names ...string) (*bool, error) {
	val, ok := lookupEnvAny(names...)
	if !ok {
		return nil, nil
	}
	enabled, err := strconv.ParseBool(val)
	if err != nil {
		return nil, fmt.Errorf("invalid boolean value %q for %s: %w", val, names[0], err)
	}
	return config.BoolToPtr(enabled), nil
}

// setConfigAgentOptions persists Agent settings that installs (notably the Windows MSI) can
// pass to setup. Empty values are treated as unset so they never clear an existing setting.
func setConfigAgentOptions(s *common.Setup) error {
	cfg := &s.Config.DatadogYAML
	var err error
	if cfg.APMConfig.Enabled, err = nonEmptyBoolEnv("DD_APM_ENABLED"); err != nil {
		return err
	}
	if cfg.HostnameFQDN, err = nonEmptyBoolEnv("DD_HOSTNAME_FQDN"); err != nil {
		return err
	}
	if cfg.EC2UseWindowsPrefix, err = nonEmptyBoolEnv("DD_EC2_USE_WINDOWS_PREFIX_DETECTION"); err != nil {
		return err
	}
	if v := os.Getenv("DD_APM_DD_URL"); v != "" {
		cfg.APMConfig.APMDDURL = v
	}
	if v := os.Getenv("DD_LOGS_CONFIG_LOGS_DD_URL"); v != "" {
		cfg.LogsConfig.LogsDDURL = v
	}
	if v := os.Getenv("DD_PROCESS_CONFIG_PROCESS_DD_URL"); v != "" {
		cfg.ProcessConfig.ProcessDDURL = v
	}
	if v := os.Getenv("DD_CMD_PORT"); v != "" {
		// Range is left to the Agent: values such as -1 have a meaning there.
		port, err := strconv.Atoi(v)
		if err != nil {
			return fmt.Errorf("invalid integer %q for DD_CMD_PORT: %w", v, err)
		}
		cfg.CmdPort = &port
	}
	return nil
}

// nonEmptyBoolEnv parses name as a boolean, returning nil when it is unset or empty.
func nonEmptyBoolEnv(name string) (*bool, error) {
	if os.Getenv(name) == "" {
		return nil, nil
	}
	return processToggle(name)
}

// lookupEnvAny returns the value of the first environment variable in names that is set.
// The canonical name should be listed first so it wins when multiple aliases are set.
func lookupEnvAny(names ...string) (string, bool) {
	for _, name := range names {
		if val, ok := os.LookupEnv(name); ok {
			return val, true
		}
	}
	return "", false
}

// setConfigInstallerDaemon sets the daemon in the configuration
func setConfigInstallerDaemon(s *common.Setup) {
	if val, ok := os.LookupEnv("DD_REMOTE_UPDATES"); ok {
		s.Config.DatadogYAML.RemoteUpdates = config.BoolToPtr(strings.ToLower(val) == "true")
	}
}

// setConfigInstallerRegistries sets the registries in the configuration
func setConfigInstallerRegistries(s *common.Setup) {
	registryURL, registryURLOk := os.LookupEnv("DD_INSTALLER_REGISTRY_URL")
	registryAuth, registryAuthOk := os.LookupEnv("DD_INSTALLER_REGISTRY_AUTH")
	registryUsername, registryUsernameOk := os.LookupEnv("DD_INSTALLER_REGISTRY_USERNAME")
	registryPassword, registryPasswordOk := os.LookupEnv("DD_INSTALLER_REGISTRY_PASSWORD")
	if registryURLOk || registryAuthOk || registryUsernameOk || registryPasswordOk {
		s.Config.DatadogYAML.Installer = config.DatadogConfigInstaller{
			Registry: config.DatadogConfigInstallerRegistry{
				URL:      registryURL,
				Auth:     registryAuth,
				Username: registryUsername,
				Password: registryPassword,
			},
		}
	}
}

// setConfigTags sets the tags in the configuration
func setConfigTags(s *common.Setup) {
	if tags, ok := os.LookupEnv("DD_TAGS"); ok {
		s.Config.DatadogYAML.Tags = strings.Split(tags, ",")
	} else {
		if tags, ok := os.LookupEnv("DD_HOST_TAGS"); ok {
			s.Config.DatadogYAML.Tags = strings.Split(tags, ",")
		}
	}
	if tags, ok := os.LookupEnv("DD_EXTRA_TAGS"); ok {
		s.Config.DatadogYAML.ExtraTags = strings.Split(tags, ",")
	}
}

// installAgentPackage installs the agent package
func installAgentPackage(s *common.Setup) {
	// Agent install
	if _, ok := os.LookupEnv("DD_NO_AGENT_INSTALL"); !ok {
		s.Packages.Install(common.DatadogAgentPackage, agentVersion())
	}
}

// installDDOTPackage is no longer used. DDOT is now delivered as an agent
// extension and installed via postInstallDatadogAgent when DD_OTELCOLLECTOR_ENABLED=true.
// Kept for reference until full cleanup.
// func installDDOTPackage(s *common.Setup) {
// 	if otelEnabled, ok := os.LookupEnv("DD_OTELCOLLECTOR_ENABLED"); ok && strings.ToLower(otelEnabled) == "true" {
// 		s.Packages.Install(common.DatadogAgentDDOTPackage, agentVersion())
// 	}
// }

// installAPMPackages installs the APM packages
func installAPMPackages(s *common.Setup) {
	// Injector install
	apmInstrumentationMethod, apmInstrumentationEnabled := os.LookupEnv("DD_APM_INSTRUMENTATION_ENABLED")
	if apmInstrumentationEnabled {
		if runtime.GOOS == "windows" {
			switch apmInstrumentationMethod {
			case env.APMInstrumentationEnabledHost:
				s.Packages.Install(common.DatadogAPMInjectPackage, defaultInjectorVersion)
			case env.APMInstrumentationEnabledIIS:
				// we don't need to install anything for IIS
			default:
				// we do nothing in unless it is host or IIS
			}
		} else {
			s.Packages.Install(common.DatadogAPMInjectPackage, defaultInjectorVersion)
		}
	}

	// Libraries install
	_, installAllAPMLibraries := s.Env.ApmLibraries["all"]
	for _, library := range common.ApmLibraries {
		lang := packageToLanguage(library)
		_, installLibrary := s.Env.ApmLibraries[lang]
		if (installAllAPMLibraries || len(s.Env.ApmLibraries) == 0 && apmInstrumentationEnabled) || installLibrary {
			s.Packages.Install(library, getLibraryVersion(s.Env, library))
		}
	}
	// Explicit-only libraries: install only when named in ApmLibraries; never
	// from "all" or the empty-libs fallback.
	for _, library := range common.ExplicitOnlyApmLibraries {
		if _, installLibrary := s.Env.ApmLibraries[packageToLanguage(library)]; installLibrary {
			s.Packages.Install(library, getLibraryVersion(s.Env, library))
		}
	}
}

// packageToLanguage returns the language of an APM package
func packageToLanguage(packageName string) env.ApmLibLanguage {
	lang, found := strings.CutPrefix(packageName, "datadog-apm-library-")
	if !found {
		return ""
	}
	return env.ApmLibLanguage(lang)
}

// getLibraryVersion returns the version of the library to install
// It uses the version from the environment if available, otherwise it uses the default version.
// Maybe we should only use the default version?
func getLibraryVersion(env *env.Env, library string) string {
	version := "latest"
	if defaultVersion, ok := defaultLibraryVersions[library]; ok {
		version = defaultVersion
	}

	apmLibVersion := env.ApmLibraries[packageToLanguage(library)]
	if apmLibVersion == "" {
		return version
	}

	versionTag, _ := strings.CutPrefix(string(apmLibVersion), "v")
	if fullSemverRe.MatchString(versionTag) {
		return versionTag + "-1"
	}
	return versionTag
}

// unsupportedEnvVarsForPlatform returns the environment variables rejected by the
// default script on the current platform. DD_INSTALL_ONLY is supported only by
// the Windows executable setup flow.
func unsupportedEnvVarsForPlatform() []string {
	if runtime.GOOS == "windows" {
		return unsupportedEnvVars
	}
	return append(unsupportedEnvVars, "DD_INSTALL_ONLY")
}

func exitOnUnsupportedEnvVars(envVars ...string) error {
	var unsupported []string
	for _, envVar := range envVars {
		if _, ok := os.LookupEnv(envVar); ok {
			unsupported = append(unsupported, envVar)
		}
	}
	if len(unsupported) > 0 {
		return fmt.Errorf("unsupported environment variables: %s, exiting setup", strings.Join(unsupported, ", "))
	}
	return nil
}

func telemetrySupportedEnvVars(s *common.Setup, envVars ...string) {
	for _, envVar := range envVars {
		s.Span.SetTag("env_var."+envVar, os.Getenv(envVar))
	}
}

func agentVersion() string {
	v := version.AgentVersion
	if !strings.HasSuffix(v, "-1") {
		v = v + "-1"
	}

	// Adapt version to OCI registry tags
	v = strings.ReplaceAll(v, "+", ".")
	v = strings.ReplaceAll(v, "~", "-")

	return v
}
