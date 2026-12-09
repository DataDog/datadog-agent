// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package packages resolves the API key, the pipeline and the packages the fleet and installer e2e tests install.
package packages

import (
	"os"

	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/runner"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/runner/parameters"
)

const pipelineIDEnvVar = "E2E_PIPELINE_ID"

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
