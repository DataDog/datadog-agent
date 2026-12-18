// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

//go:build !windows

package com_datadoghq_script

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/adapters/tmpl"
	workflowjsonschema "github.com/DataDog/datadog-agent/pkg/privateactionrunner/adapters/workflowjsonschema"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/bundle-support/scriptprocess"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/libs/privateconnection"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/types"
)

type RunPredefinedScriptHandler struct {
}

func NewRunPredefinedScriptHandler() *RunPredefinedScriptHandler {
	return &RunPredefinedScriptHandler{}
}

type RunPredefinedScriptInputs struct {
	ScriptName             string      `json:"scriptName"`
	Parameters             interface{} `json:"parameters"`
	Timeout                int         `json:"timeout"`
	NoFailOnError          bool        `json:"noFailOnError"`
	NoStripTrailingNewline bool        `json:"noStripTrailingNewline"`
}

type RunPredefinedScriptOutputs struct {
	ExecutedCommand string `json:"executedCommand"`
	ExitCode        int    `json:"exitCode"`
	Stdout          string `json:"stdout"`
	Stderr          string `json:"stderr"`
	DurationMillis  int    `json:"durationMillis"`
}

func (h *RunPredefinedScriptHandler) Run(
	ctx context.Context,
	task *types.Task,
	credentials *privateconnection.PrivateCredentials,
) (interface{}, error) {
	inputs, err := types.ExtractInputs[RunPredefinedScriptInputs](task)
	if err != nil {
		return nil, err
	}

	scriptConfig, err := parseCredentials(credentials)
	if err != nil {
		return nil, err
	}

	script, ok := scriptConfig.RunPredefinedScript[inputs.ScriptName]
	if !ok {
		return nil, fmt.Errorf("script %s not found", inputs.ScriptName)
	}

	evaluatedCommand, evaluatedEnv, err := evaluateScriptWithParameters(script, inputs.Parameters)
	if err != nil {
		return nil, fmt.Errorf("failed to evaluate command templates: %w", err)
	}

	timeout := time.Duration(inputs.Timeout) * time.Second
	if inputs.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}

	cmd, err := NewPredefinedScriptCommand(ctx, evaluatedCommand, script.AllowedEnvVars, evaluatedEnv)
	if err != nil {
		return nil, fmt.Errorf("invalid command arguments: %w", err)
	}
	result, err := scriptprocess.Run(ctx, cmd, defaultMaxOutputSize)
	if errors.Is(err, scriptprocess.ErrOutputLimitExceeded) {
		return nil, newOutputLimitError(defaultMaxOutputSize)
	}

	if err != nil && !inputs.NoFailOnError {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, fmt.Errorf("script execution timed out after %d seconds", inputs.Timeout)
		}
		return nil, fmt.Errorf("failed to execute command: %w, stderr %s", err, result.Stderr)
	}

	return &RunPredefinedScriptOutputs{
		ExecutedCommand: cmd.String(),
		ExitCode:        result.ExitCode,
		Stdout:          formatOutput(result.Stdout, inputs.NoStripTrailingNewline),
		Stderr:          formatOutput(result.Stderr, inputs.NoStripTrailingNewline),
		DurationMillis:  int(result.Duration.Milliseconds()),
	}, nil
}

// evaluateScriptWithParameters renders the command and env templates and
// returns the argument vector and NAME=value environment entries.
func evaluateScriptWithParameters(scriptConfig RunPredefinedScriptConfig, parameters interface{}) ([]string, []string, error) {
	if parameters == nil {
		parameters = map[string]interface{}{}
	}
	if scriptConfig.ParameterSchema != nil {
		if err := workflowjsonschema.ValidateParameters(scriptConfig.ParameterSchema, parameters); err != nil {
			return nil, nil, err
		}
	}
	templateContext := map[string]interface{}{"parameters": parameters}
	evaluatedCommand := make([]string, len(scriptConfig.Command))
	for i, arg := range scriptConfig.Command {
		template, err := tmpl.Parse(arg)
		if err != nil {
			return nil, nil, fmt.Errorf("failed to parse template '%s': %w", arg, err)
		}

		rendered, err := template.Render(templateContext)
		if err != nil {
			return nil, nil, fmt.Errorf("failed to render template '%s': %w", arg, err)
		}

		evaluatedCommand[i] = rendered
	}

	evaluatedEnv := make([]string, 0, len(scriptConfig.Env))
	for _, name := range slices.Sorted(maps.Keys(scriptConfig.Env)) {
		if name == "" || strings.Contains(name, "=") {
			return nil, nil, fmt.Errorf("invalid env variable name '%s'", name)
		}
		value, err := tmpl.ParseAndRender(scriptConfig.Env[name], templateContext)
		if err != nil {
			return nil, nil, fmt.Errorf("failed to render env variable '%s': %w", name, err)
		}
		evaluatedEnv = append(evaluatedEnv, name+"="+value)
	}

	return evaluatedCommand, evaluatedEnv, nil
}

func formatOutput(output string, noStripTrailingNewline bool) string {
	if noStripTrailingNewline {
		return output
	}
	return strings.TrimSuffix(output, "\n")
}
