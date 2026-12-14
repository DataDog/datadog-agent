// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package com_datadoghq_remoteaction

import (
	"context"
	"fmt"

	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/adapters/config"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/adapters/parversion"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/libs/privateconnection"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/types"
	"github.com/DataDog/datadog-agent/pkg/util/flavor"
)

type TestConnectionHandler struct {
	config config.Config
}

func NewTestConnectionHandler(cfg config.Config) *TestConnectionHandler {
	return &TestConnectionHandler{config: cfg}
}

type TestConnectionInputs struct {
	// No inputs required for this test action
}

type TestConnectionOutputs struct {
	Success   bool      `json:"success"`
	AgentInfo AgentInfo `json:"agentInfo"`
}

type AgentInfo struct {
	Version  string `json:"version"`
	Flavor   string `json:"flavor"`
	RunnerID string `json:"runnerId"`
}

func (h *TestConnectionHandler) Run(
	ctx context.Context,
	task *types.Task,
	credentials *privateconnection.PrivateCredentials,
) (any, error) {
	runnerID, err := h.config.RunnerID()
	if err != nil {
		return nil, fmt.Errorf("could not resolve runner ID: %w", err)
	}
	return &TestConnectionOutputs{
		Success: true,
		AgentInfo: AgentInfo{
			Version:  parversion.RunnerVersion,
			Flavor:   flavor.GetFlavor(),
			RunnerID: runnerID,
		},
	}, nil
}
