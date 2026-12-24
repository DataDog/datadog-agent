// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package installer

import (
	"cmp"
	"maps"
	"strings"

	e2eos "github.com/DataDog/datadog-agent/test/e2e-framework/components/os"
	"github.com/DataDog/datadog-agent/test/new-e2e/tests/fleet/framework/install"
	"github.com/DataDog/datadog-agent/test/new-e2e/tests/fleet/framework/packages"

	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/components"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/utils/optional"
	"github.com/DataDog/datadog-agent/test/new-e2e/tests/windows/common/pipeline"
)

// baseInstaller represents common functionality for Datadog installers.
// It provides shared methods for handling installer URLs, environment variables,
// and file operations that are common across different installer types.
type baseInstaller struct {
	host   *components.RemoteHost
	params Params
}

// newBaseInstaller creates a new base installer with common initialization.
// It sets up the default parameters and applies any provided options.
// Panics if any option application fails, as this is a programming error.
func newBaseInstaller(host *components.RemoteHost, opts ...Option) baseInstaller {
	params := Params{
		extraEnvVars: make(map[string]string),
	}
	err := optional.ApplyOptions(&params, opts)
	if err != nil {
		panic(err)
	}
	return baseInstaller{
		host:   host,
		params: params,
	}
}

// getInstallerURL gets the installer URL, either from params or by fetching from pipeline.
// If no URL is provided in params, it attempts to fetch the latest installer from the pipeline.
// Returns an error if the URL cannot be determined or if the pipeline fetch fails.
func (b *baseInstaller) getInstallerURL(params Params) (string, error) {
	if params.installerURL != "" {
		return params.installerURL, nil
	}

	artifactURL, err := pipeline.GetPipelineArtifact(cmp.Or(params.pipelineID, packages.PipelineID()), pipeline.AgentS3BucketTesting, pipeline.DefaultMajorVersion, func(artifact string) bool {
		return strings.Contains(artifact, "datadog-installer") && strings.HasSuffix(artifact, ".exe")
	})
	if err != nil {
		return "", err
	}
	return artifactURL, nil
}

// getBaseEnvVars returns the common environment variables for installation.
// It combines the default environment variables with any extra variables provided in params.
// DD_REMOTE_UPDATES defaults to true so remote updates are enabled unless the extra variables override it.
func (b *baseInstaller) getBaseEnvVars() map[string]string {
	envVars := packages.Env()
	maps.Copy(envVars, packages.PipelineEnv(packages.PipelineID(), e2eos.AMD64Arch))
	envVars["DD_REMOTE_UPDATES"] = "true"
	// Skip the version-handoff in `setup` by default so each test exercises the
	// locally-uploaded installer.exe rather than re-execing into the OCI-
	// published one (which would otherwise fire because PipelineEnv pins
	// DD_INSTALLER_DEFAULT_PKG_VERSION_DATADOG_AGENT to pipeline-<id>). Tests
	// that specifically want to exercise the handoff override this to "" via
	// extraEnvVars (see TestSetupHandoff).
	envVars["DD_INSTALLER_FROM_VERSION_HANDOFF"] = "true"
	maps.Copy(envVars, b.params.extraEnvVars)
	return envVars
}

// prepareEnvVars prepares the environment variables for the installation.
// It combines the base environment variables with any extra variables provided in params.
// This is the base implementation that can be extended by specific installer types.
func (b *baseInstaller) prepareEnvVars(params Params) map[string]string {
	envVars := b.getBaseEnvVars()
	maps.Copy(envVars, params.extraEnvVars)
	return envVars
}

// InstallScriptRunner represents an interface for installing Datadog on Windows.
type InstallScriptRunner interface {
	Run(opts ...Option) (string, error)
}

// DatadogInstallExe represents an interface to the Datadog Installer exe on the remote host.
// It handles the installation process using a direct executable approach.
type DatadogInstallExe struct {
	baseInstaller
}

// NewDatadogInstallExe instantiates a new instance of the Datadog Installer exe running on
// a remote Windows host. It initializes the base installer with the provided options.
func NewDatadogInstallExe(host *components.RemoteHost, opts ...Option) *DatadogInstallExe {
	return &DatadogInstallExe{
		baseInstaller: newBaseInstaller(host, opts...),
	}
}

// Run runs the Datadog Installer exe on the remote host.
func (d *DatadogInstallExe) Run(opts ...Option) (string, error) {
	// Start with a copy of the base params
	params := d.params
	params.extraEnvVars = make(map[string]string)
	maps.Copy(params.extraEnvVars, d.params.extraEnvVars)

	// Apply method-specific options
	err := optional.ApplyOptions(&params, opts)
	if err != nil {
		return "", err
	}

	installerURL, err := d.getInstallerURL(params)
	if err != nil {
		return "", err
	}

	// Prepare environment variables
	envVars := d.baseInstaller.prepareEnvVars(params)
	// TODO: exe explicitly fails when this env var is set, but it doesn't appear used anywhere
	delete(envVars, "DD_INSTALLER")

	return install.SetupExe(d.host, installerURL, envVars)
}
