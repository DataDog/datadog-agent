// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package installer contains code for the E2E tests for the Datadog installer/Fleet Automation/Remote Upgrades on Windows.
//
// This package provides utilities and test suites to validate the installation, uninstallation,
// and upgrade processes of the Datadog Agent and related components on Windows systems.
//
// # Quick Start with setup-env Helper
//
//	Configure environment variables for local testing with the setup-env helper:
//
// PowerShell:
//
//	dda inv new-e2e-tests.setup-env --build local --fmt powershell | Invoke-Expression
//
// Bash/WSL:
//
//	eval "$(dda inv new-e2e-tests.setup-env --build local)"
//
// This automatically detects local MSI/OCI builds in omnibus/pkg/ and sets the appropriate environment variables.
//
// ## Using Pipeline Artifacts
//
// To use artifacts from a CI pipeline (requires GITLAB_TOKEN environment variable):
//
// PowerShell:
//
//	$env:GITLAB_TOKEN="your-token"
//	dda inv new-e2e-tests.setup-env --build pipeline --fmt powershell | Invoke-Expression
//
// Bash/WSL:
//
//	export GITLAB_TOKEN="your-token"
//	eval "$(dda inv new-e2e-tests.setup-env --build pipeline)"
//
// This auto-detects the most recent successful pipeline on your current branch and sets E2E_PIPELINE_ID
// along with the version variables.
//
// To use a specific pipeline:
//
//	dda inv new-e2e-tests.setup-env --build pipeline --pipeline-id 40537701 --fmt powershell | Invoke-Expression
//
// Options:
//   - --build local: Use local builds from omnibus/pkg/
//   - --build pipeline: Use CI pipeline artifacts (requires GITLAB_TOKEN)
//   - --fmt bash|powershell|json: Output format (default: bash)
//   - --pkg <name>: Specify a particular Local MSI package to use for --build local
//   - --pipeline-id <id>: Override pipeline ID for --build pipeline
//
// # Running Tests with Pipeline Artifacts
//
// To run the tests using artifacts from a specific pipeline, set the following environment variables:
//
//	E2E_PIPELINE_ID=<pipeline_id>
//	CURRENT_AGENT_ASSERT_VERSION=<agent_version>
//	CURRENT_AGENT_ASSERT_PACKAGE_VERSION=<package_version>
//	CURRENT_AGENT_PIPELINE=<pipeline_id>
//
// Example:
//
//	E2E_PIPELINE_ID="40537701"
//	CURRENT_AGENT_ASSERT_VERSION="7.66.0-devel+git.53.db3f37e"
//	CURRENT_AGENT_ASSERT_PACKAGE_VERSION="7.66.0-devel.git.53.db3f37e.pipeline.40537701-1"
//	CURRENT_AGENT_PIPELINE="40537701"
//	STABLE_AGENT_ASSERT_VERSION="7.65.0"
//	STABLE_AGENT_ASSERT_PACKAGE_VERSION="7.65.0-1"
//	STABLE_AGENT_SOURCE_VERSION="7.65.0-1"
//
// _ASSERT_VERSION is the agent display version, used for comparing with the output of the
// `agent version` subcommand.
//
// _ASSERT_PACKAGE_VERSION is the url-safe package version, used for Fleet status assertions.
// This assertion is currently a "contains" check, so it can be shortened for convenience.
//
// _PIPELINE and _SOURCE_VERSION are resolution variables that tell the artifact overrides how to
// find the package. They are mutually exclusive. _PIPELINE resolves from S3/pipeline OCI registry,
// _SOURCE_VERSION resolves from installers_v2.json/stable OCI registry.
//
// # Stable Agent ("last stable") Configuration
//
// The stable agent version used in upgrade tests is configured via STABLE_AGENT_* environment
// variables. There is no default: suites that don't pin their own stable version fail when
// STABLE_AGENT_ASSERT_VERSION is unset.
//
// Resolution variables (mutually exclusive, auto-resolve both MSI and OCI):
//
//	STABLE_AGENT_SOURCE_VERSION   - Package version (e.g. "7.75.0-1"), resolves MSI URL and OCI registry
//	STABLE_AGENT_PIPELINE         - Pipeline ID, resolves MSI from S3 and OCI from pipeline registry
//
// Assertion variables (for test checks only, do not affect resolution):
//
//	STABLE_AGENT_ASSERT_VERSION          - Agent version (e.g. "7.75.0") for version command assertions
//	STABLE_AGENT_ASSERT_PACKAGE_VERSION  - Package version (e.g. "7.75.0-1") for Fleet status assertions
//
// MSI-specific overrides (see common/agent WithArtifactOverrides):
//
//	STABLE_AGENT_MSI_URL, STABLE_AGENT_MSI_PIPELINE, STABLE_AGENT_MSI_VERSION,
//	STABLE_AGENT_MSI_CHANNEL, STABLE_AGENT_MSI_FLAVOR, STABLE_AGENT_MSI_PRODUCT, STABLE_AGENT_MSI_ARCH
//
// OCI-specific overrides (see packages.Package.ApplyEnvOverrides in fleet/framework/packages):
//
//	STABLE_AGENT_OCI_URL, STABLE_AGENT_OCI_PIPELINE, STABLE_AGENT_OCI_VERSION,
//	STABLE_AGENT_OCI_REGISTRY
//
// # Building Local Artifacts
//
// To build the MSI installer locally:
//
//	dda inv msi.build
//
// This creates an MSI in omnibus/pkg/ (e.g., datadog-agent-7.77.0-devel.git.32.ce3a7fe-1-x86_64.msi).
//
// To build an OCI package from the MSI (required for Fleet/Remote Upgrade tests):
//
//	dda inv msi.package-oci
//
// This creates an OCI tar file in omnibus/pkg/ (e.g., datadog-agent-7.77.0-devel.git.32.ce3a7fe-1-windows-amd64.oci.tar).
//
// Note: The OCI packaging requires the `datadog-package` tool. Install it with:
//
//	go install github.com/DataDog/datadog-package@latest
//
// You can also specify a specific MSI to package:
//
//	dda inv msi.package-oci --msi-path=omnibus/pkg/datadog-agent-7.77.0-devel.git.32.ce3a7fe-1-x86_64.msi
//
// To include the DDOT extension layer in the OCI package:
//
//	dda inv msi.package-oci --ddot
//
// # Using a Local OCI Registry for Testing
//
// For tests that need to pull OCI packages (e.g. extension restore during
// upgrade/experiment), you can run a local Docker registry and use an SSH
// reverse tunnel to make it accessible from the remote test VM.
//
// 1. Start a local registry (HTTP, no TLS):
//
//	docker run -d -p 5000:5000 --name registry registry:latest
//
// 2. Push the OCI package to the local registry using datadog-package:
//
//	datadog-package push 192.168.61.1:5000/agent-package:7.77.0-devel.git.648.368d6af.pipeline.1234-1 .\omnibus\pkg\datadog-agent-7.77.0-devel.git.648.368d6af.pipeline.1234-1-windows-amd64.oci.tar
//
// 3. Set up a reverse SSH tunnel so the test VM can reach your local registry:
//
//	ssh -R 5000:localhost:5000 user@test-vm
//
// 4. Configure the installer to use the tunnel endpoint. For now, set the
// registry URL override globally on the test VM:
//
// PowerShell:
//
//	[System.Environment]::SetEnvironmentVariable("DD_INSTALLER_REGISTRY_URL", "localhost:5000", [System.EnvironmentVariableTarget]::Machine)
//
// Or in datadog.yaml:
//
//	installer:
//	  registry:
//	    url: 'localhost:5000'
//
// # Running Tests with Local Artifacts
//
// To run the tests using local artifacts, set one or more the following environment variables:
//
//	CURRENT_AGENT_MSI_URL="file:///path/to/agent.msi"
//	STABLE_AGENT_OCI_URL="file:///path/to/oci/package.tar"
//
// See `ApplyEnvOverrides()` / `ApplyDevEnvOverrides()` in fleet/framework/packages for more OCI
// options and `WithArtifactOverrides()` / `WithDevEnvOverrides()` in `common/agent/` for more MSI options.
//
// The artifact overrides always apply (for CI flows); the dev-env overrides are skipped when CI is
// set (for pinned-version tests).
//
// # Contents Overview
//
// Files Overview:
//   - install_script.go: Contains the `DatadogInstallExe` struct and methods to run the Datadog Installer exe on a remote Windows host.
//   - installer.go: Contains the `DatadogInstaller` struct and methods to manage the Datadog Installer executable on a remote Windows host, including installation, uninstallation, and package management.
//
// Test Suites Overview:
//
// @team/windows-products
//   - suites/installer-package: (deprecated) Old test suite for the Installer MSI. Contents should be eventually be moved to the Agent MSI tests.
//   - suites/agent-package Tests remote upgrade and MSI operations of the Datadog Agent package using the Datadog installer.
//
// APM and @team/windows-products
//   - suites/apm-library-dotnet-package: Tests the .NET APM Library for IIS package through remote upgrades and the Agent MSI
package installer
