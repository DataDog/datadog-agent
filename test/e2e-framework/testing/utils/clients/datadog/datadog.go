// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package datadog provides a Datadog API client helper for e2e tests.
package datadog

import (
	"gopkg.in/zorkian/go-datadog-api.v2"

	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/runner"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/runner/parameters"
)

// NewClient returns a Datadog client configured from the active e2e runner's
// secret store to send telemetry info to dddev during e2e tests.
func NewClient() (*datadog.Client, error) {
	apiKey, err := runner.GetProfile().SecretStore().Get(parameters.APIKey)
	if err != nil {
		return nil, err
	}
	appKey, err := runner.GetProfile().SecretStore().Get(parameters.APPKey)
	if err != nil {
		return nil, err
	}
	return datadog.NewClient(apiKey, appKey), nil
}
