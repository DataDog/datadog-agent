// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package com_datadoghq_script

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/libs/privateconnection"
)

func runTestConnection(t *testing.T, config string) *TestConnectionOutputs {
	t.Helper()
	credentials := &privateconnection.PrivateCredentials{
		Type:   privateconnection.TokenAuthType,
		Tokens: []privateconnection.PrivateCredentialsToken{{Name: "configFileLocation", Value: config}},
	}

	output, err := NewTestConnectionHandler().Run(context.Background(), nil, credentials)
	require.NoError(t, err)
	outputs, ok := output.(*TestConnectionOutputs)
	require.True(t, ok, "unexpected output type %T", output)
	return outputs
}

func TestTestConnectionListsPredefinedScripts(t *testing.T) {
	outputs := runTestConnection(t, `schemaId: script-credentials-v1
runPredefinedScript:
  hello:
    command: [echo, hello]
`)

	assert.True(t, outputs.ConfigurationValid)
	assert.Empty(t, outputs.Errors)
	assert.Equal(t, map[string]ScriptDetails{"hello": {Command: []string{"echo", "hello"}}}, outputs.AvailableScripts)
	assert.Empty(t, outputs.AvailablePowershellScripts)
}

// The script connection test must work for a PowerShell-only configuration
// such as the default C:\ProgramData\Datadog\private-action-runner\powershell-script-config.yaml.
func TestTestConnectionListsPowershellScripts(t *testing.T) {
	outputs := runTestConnection(t, `schemaId: script-credentials-v1
runPredefinedPowershellScript:
  inline:
    script: 'Write-Output "Hello {{ parameters.name }}"'
    parameterSchema:
      properties:
        name:
          type: string
  fromFile:
    file: C:\scripts\run.ps1
    arguments: [--verbose]
    allowedEnvVars: [MY_VAR]
`)

	assert.True(t, outputs.ConfigurationValid)
	assert.Empty(t, outputs.Errors)
	assert.Empty(t, outputs.AvailableScripts)
	assert.Equal(t, map[string]PowershellScriptDetails{
		"inline": {
			Script: `Write-Output "Hello {{ parameters.name }}"`,
			ParameterSchema: map[string]interface{}{
				"properties": map[string]interface{}{"name": map[string]interface{}{"type": "string"}},
			},
		},
		"fromFile": {
			File:           `C:\scripts\run.ps1`,
			Arguments:      []string{"--verbose"},
			AllowedEnvVars: []string{"MY_VAR"},
		},
	}, outputs.AvailablePowershellScripts)
}

func TestTestConnectionReportsInvalidPowershellScripts(t *testing.T) {
	outputs := runTestConnection(t, `schemaId: script-credentials-v1
runPredefinedPowershellScript:
  valid:
    script: Get-Date
  neither:
    arguments: [x]
  both:
    script: Get-Date
    file: C:\scripts\run.ps1
`)

	assert.False(t, outputs.ConfigurationValid)
	assert.ElementsMatch(t, []string{
		`powershell script "both": cannot specify both 'script' and 'file' - use one or the other`,
		`powershell script "neither": either 'script' or 'file' must be specified in the configuration`,
	}, outputs.Errors)
	assert.Equal(t, map[string]PowershellScriptDetails{"valid": {Script: "Get-Date"}}, outputs.AvailablePowershellScripts)
}

func TestTestConnectionReportsInvalidConfiguration(t *testing.T) {
	outputs := runTestConnection(t, "schemaId: wrong")

	assert.False(t, outputs.ConfigurationValid)
	assert.Equal(t, []string{`Failed to parse script configuration: invalid script configuration: schemaId must be "script-credentials-v1"`}, outputs.Errors)
	assert.Empty(t, outputs.AvailableScripts)
}
