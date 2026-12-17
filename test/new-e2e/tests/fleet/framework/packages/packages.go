// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package packages resolves the API key, the pipeline and the packages the fleet and installer e2e tests install.
package packages

import (
	"fmt"
	"os"
	"strings"

	e2eos "github.com/DataDog/datadog-agent/test/e2e-framework/components/os"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/runner"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/runner/parameters"
)

const (
	pipelineIDEnvVar = "E2E_PIPELINE_ID"

	// Site is the Datadog site of the e2e API key.
	Site = "datadoghq.com"

	// AgentImage is the image name of the datadog-agent package in every registry.
	AgentImage = "agent-package"

	// PipelineRegistry is the OCI registry CI pipelines publish their packages to.
	PipelineRegistry = "installtesting.datad0g.com"
	// BetaRegistry is the OCI registry release candidates and beta builds are published to.
	BetaRegistry = "install.datad0g.com"
	// StableRegistry is the OCI registry released packages are downloaded from. The release tags
	// are listed on install.datadoghq.com, but downloads use the S3 domain to avoid NAT gateway costs.
	StableRegistry = "dd-agent.s3.amazonaws.com"
)

// APIKey returns the API key from the runner config, or a default value if not set
//
// Set the key in ~/.test_infra_config.yaml or use the E2E_API_KEY env var
//
// Do not use the DD_API_KEY env var, the CI uses it to report results to org2, the tests
// should use a different key.
func APIKey() string {
	apiKey, err := runner.GetProfile().SecretStore().Get(parameters.APIKey)
	if apiKey == "" || err != nil {
		apiKey = "deadbeefdeadbeefdeadbeefdeadbeef"
	}
	return apiKey
}

// PipelineID returns the ID of the pipeline whose packages the tests install, from the runner
// profile, or from the E2E_PIPELINE_ID env var when the profile has none.
func PipelineID() string {
	pipelineID, err := runner.GetProfile().ParamStore().GetWithDefault(parameters.PipelineID, "")
	if err != nil || pipelineID == "" {
		return os.Getenv(pipelineIDEnvVar)
	}
	return pipelineID
}

// Env returns the API key and site that every install and installer command needs.
func Env() map[string]string {
	return map[string]string{
		"DD_API_KEY": APIKey(),
		"DD_SITE":    Site,
	}
}

// PipelineEnv returns the variables that install the build of pipelineID: the Linux testing
// repositories, and the installer, Agent and DDOT OCI packages.
func PipelineEnv(pipelineID string, arch e2eos.Architecture) map[string]string {
	env := map[string]string{
		"TESTING_KEYS_URL":                   "apttesting.datad0g.com/test-keys",
		"TESTING_APT_URL":                    fmt.Sprintf("s3.amazonaws.com/apttesting.datad0g.com/datadog-agent/pipeline-%s-a7", pipelineID),
		"TESTING_APT_REPO_VERSION":           fmt.Sprintf("stable-%s 7", arch),
		"TESTING_YUM_URL":                    "s3.amazonaws.com/yumtesting.datad0g.com",
		"TESTING_YUM_VERSION_PATH":           fmt.Sprintf("testing/pipeline-%s-a7/7", pipelineID),
		"DD_APM_INSTRUMENTATION_PIPELINE_ID": pipelineID,
	}
	for _, name := range []string{"INSTALLER", "AGENT", "DDOT"} {
		env["DD_INSTALLER_REGISTRY_URL_"+name+"_PACKAGE"] = PipelineRegistry
		env["DD_INSTALLER_DEFAULT_PKG_VERSION_DATADOG_"+name] = "pipeline-" + pipelineID
	}
	return env
}

// Package is a version of an OCI package in a registry.
type Package struct {
	Image    string
	Version  string
	Registry string
	// LocalURL replaces the URL built from the other fields, e.g. with the file:// path of a local package.
	LocalURL string
}

// ReleasedPackage returns a released version of image: release candidates come from the beta
// registry, every other version from the stable one.
func ReleasedPackage(image, version string) Package {
	registry := StableRegistry
	if strings.Contains(strings.ToLower(version), "-rc.") {
		registry = BetaRegistry
	}
	return Package{Image: image, Version: version, Registry: registry}
}

// PipelinePackage returns the build of image from the pipeline pipelineID.
func PipelinePackage(image, pipelineID string) Package {
	return Package{Image: image, Version: "pipeline-" + pipelineID, Registry: PipelineRegistry}
}

// URL returns the URL the installer downloads the package from.
func (p Package) URL() string {
	if p.LocalURL != "" {
		return p.LocalURL
	}
	return fmt.Sprintf("oci://%s/%s:%s", p.Registry, p.Image, p.Version)
}

// ApplyEnvOverrides replaces the package with the one the environment variables starting with
// prefix name:
//
//	{PREFIX}_SOURCE_VERSION - a released version, e.g. "7.75.0-1"
//	{PREFIX}_PIPELINE       - a pipeline ID, exclusive with _SOURCE_VERSION
//	{PREFIX}_OCI_PIPELINE   - a pipeline ID, overriding the two above
//	{PREFIX}_OCI_VERSION    - the version tag
//	{PREFIX}_OCI_REGISTRY   - the registry
//	{PREFIX}_OCI_URL        - the whole URL, e.g. file:///path/to/package.tar
func (p *Package) ApplyEnvOverrides(prefix string) error {
	sourceVersion, hasSourceVersion := os.LookupEnv(prefix + "_SOURCE_VERSION")
	pipelineID, hasPipeline := os.LookupEnv(prefix + "_PIPELINE")
	if hasSourceVersion && hasPipeline {
		return fmt.Errorf("%s_SOURCE_VERSION and %s_PIPELINE are mutually exclusive", prefix, prefix)
	}
	if hasSourceVersion {
		*p = ReleasedPackage(p.Image, sourceVersion)
	}
	if hasPipeline {
		*p = PipelinePackage(p.Image, pipelineID)
	}
	if pipelineID, ok := os.LookupEnv(prefix + "_OCI_PIPELINE"); ok {
		*p = PipelinePackage(p.Image, pipelineID)
	}
	if version, ok := os.LookupEnv(prefix + "_OCI_VERSION"); ok {
		p.Version = version
	}
	if registry, ok := os.LookupEnv(prefix + "_OCI_REGISTRY"); ok {
		p.Registry = registry
	}
	if url, ok := os.LookupEnv(prefix + "_OCI_URL"); ok {
		p.LocalURL = url
	}
	return nil
}

// ApplyDevEnvOverrides applies ApplyEnvOverrides outside CI only, so CI always installs the
// version the test pins.
func (p *Package) ApplyDevEnvOverrides(prefix string) error {
	if os.Getenv("CI") != "" {
		return nil
	}
	return p.ApplyEnvOverrides(prefix)
}
