// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package datasecurity

import (
	_ "embed"
	"fmt"

	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/components"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/environments"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/utils/common"
)

//go:embed fixtures/datadog-agent.yaml
var agentConfig string

// scanEnv is a host Agent plus a Dockerized database on the same VM, for every engine.
type scanEnv struct {
	RemoteHost *components.RemoteHost
	Agent      *components.RemoteHostAgent
	FakeIntake *components.FakeIntake
	Docker     *components.RemoteHostDocker
}

var _ common.Diagnosable = (*scanEnv)(nil)

// Diagnose downloads an agent flare (agent.log, status, config-check) into outputDir when a test fails.
func (e *scanEnv) Diagnose(outputDir string) (string, error) {
	flarePath, err := environments.GenerateAndDownloadAgentFlare(e.Agent, e.RemoteHost, outputDir)
	if err != nil {
		return "", fmt.Errorf("failed to generate and download agent flare: %w", err)
	}
	return "Flare archive downloaded to " + flarePath, nil
}
