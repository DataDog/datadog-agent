// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

//go:build !windows

package com_datadoghq_script

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"

	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/libs/privateconnection"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/types"
)

const predefinedScriptConfig = `
schemaId: script-credentials-v1
runPredefinedScript:
  restart:
    command: ["systemctl", "restart", "{{ parameters.unit }}"]
    parameterSchema:
      properties:
        unit:
          type: string
      required: ["unit"]
      additionalProperties: false
      maxProperties: 1
      oneOf:
        - properties: {unit: {const: nginx}}
        - properties: {unit: {const: apache2}}
`

func loadPredefinedScript(t *testing.T, name string) RunPredefinedScriptConfig {
	t.Helper()
	config := &ScriptBundleConfig{}
	require.NoError(t, yaml.Unmarshal([]byte(predefinedScriptConfig), config))
	script, ok := config.RunPredefinedScript[name]
	require.True(t, ok)
	return script
}

func TestEvaluateScriptWithParametersAcceptsSchemaConformingInput(t *testing.T) {
	script := loadPredefinedScript(t, "restart")

	command, _, err := evaluateScriptWithParameters(script, map[string]interface{}{"unit": "nginx"})
	require.NoError(t, err)
	assert.Equal(t, []string{"systemctl", "restart", "nginx"}, command)
}

func TestEvaluateScriptWithParametersEnforcesRootSchemaKeywords(t *testing.T) {
	script := loadPredefinedScript(t, "restart")

	tests := []struct {
		name       string
		parameters map[string]interface{}
	}{
		{name: "additionalProperties", parameters: map[string]interface{}{"unit": "nginx", "extra": "x"}},
		{name: "oneOf", parameters: map[string]interface{}{"unit": "sshd"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			command, _, err := evaluateScriptWithParameters(script, tt.parameters)
			require.Error(t, err)
			assert.Nil(t, command)
		})
	}
}

const envScriptConfig = `
schemaId: script-credentials-v1
runPredefinedScript:
  env:
    command: ["/bin/sh", "-c", "printf %s \"$TOKEN\""]
    env:
      ZED: fixed
      TOKEN: "{{ parameters.token }}"
      ALPHA: "a-{{ parameters.token }}"
    parameterSchema:
      properties:
        token:
          type: string
      additionalProperties: false
`

func loadEnvScriptConfig(t *testing.T) *ScriptBundleConfig {
	t.Helper()
	config := &ScriptBundleConfig{}
	require.NoError(t, yaml.Unmarshal([]byte(envScriptConfig), config))
	return config
}

func TestEvaluateScriptWithParametersRendersEnv(t *testing.T) {
	script := loadEnvScriptConfig(t).RunPredefinedScript["env"]

	command, env, err := evaluateScriptWithParameters(script, map[string]interface{}{"token": "v-41"})
	require.NoError(t, err)
	assert.Equal(t, []string{"ALPHA=a-v-41", "TOKEN=v-41", "ZED=fixed"}, env)
	assert.Equal(t, []string{"/bin/sh", "-c", "printf %s \"$TOKEN\""}, command)
}

func TestEvaluateScriptWithParametersValidatesBeforeRenderingEnv(t *testing.T) {
	script := loadEnvScriptConfig(t).RunPredefinedScript["env"]

	command, env, err := evaluateScriptWithParameters(script, map[string]interface{}{"token": "v-41", "extra": "x"})
	require.Error(t, err)
	assert.Nil(t, command)
	assert.Nil(t, env)
}

func TestEvaluateScriptWithParametersRejectsInvalidEnvNames(t *testing.T) {
	for _, name := range []string{"", "A=B"} {
		t.Run(name, func(t *testing.T) {
			script := RunPredefinedScriptConfig{
				Command: []string{"true"},
				Env:     map[string]string{name: "{{ parameters.token }}"},
			}
			command, env, err := evaluateScriptWithParameters(script, map[string]interface{}{"token": "v-41"})
			require.ErrorContains(t, err, "invalid env variable name")
			assert.Nil(t, command)
			assert.Nil(t, env)
		})
	}
}

func TestRunPredefinedScriptPassesEnvToScript(t *testing.T) {
	credentials := &privateconnection.PrivateCredentials{Tokens: []privateconnection.PrivateCredentialsToken{
		{Name: "configFileLocation", Value: envScriptConfig},
	}}
	task := &types.Task{}
	task.Data.Attributes = &types.Attributes{Inputs: map[string]interface{}{
		"scriptName": "env",
		"parameters": map[string]interface{}{"token": "v-7c1e"},
	}}

	output, err := NewRunPredefinedScriptHandler().Run(context.Background(), task, credentials)
	require.NoError(t, err)
	outputs, ok := output.(*RunPredefinedScriptOutputs)
	require.True(t, ok)
	assert.Equal(t, "v-7c1e", outputs.Stdout)
	assert.NotContains(t, outputs.ExecutedCommand, "v-7c1e")
}

func TestTestConnectionReportsScriptEnvNamesOnly(t *testing.T) {
	credentials := &privateconnection.PrivateCredentials{Tokens: []privateconnection.PrivateCredentialsToken{
		{Name: "configFileLocation", Value: envScriptConfig},
	}}

	output, err := NewTestConnectionHandler().Run(context.Background(), &types.Task{}, credentials)
	require.NoError(t, err)
	outputs, ok := output.(*TestConnectionOutputs)
	require.True(t, ok)
	assert.Equal(t, []string{"ALPHA", "TOKEN", "ZED"}, outputs.AvailableScripts["env"].EnvNames)
	serialized, err := json.Marshal(outputs)
	require.NoError(t, err)
	assert.NotContains(t, string(serialized), "fixed")
}
