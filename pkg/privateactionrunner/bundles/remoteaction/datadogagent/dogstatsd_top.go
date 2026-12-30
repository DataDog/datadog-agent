// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package com_datadoghq_remoteaction_datadogagent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"

	ipc "github.com/DataDog/datadog-agent/comp/core/ipc/def"
	ipchttp "github.com/DataDog/datadog-agent/comp/core/ipc/httphelpers"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/libs/privateconnection"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/types"
)

// GetDogstatsdTopHandler implements the getDogstatsdTop action.
type GetDogstatsdTopHandler struct {
	ipcClient ipc.HTTPClient
}

// NewGetDogstatsdTopHandler creates a new GetDogstatsdTopHandler.
func NewGetDogstatsdTopHandler(client ipc.HTTPClient) *GetDogstatsdTopHandler {
	return &GetDogstatsdTopHandler{ipcClient: client}
}

// GetDogstatsdTopInputs defines the inputs for the getDogstatsdTop action.
type GetDogstatsdTopInputs struct {
	NumMetrics *int `json:"num_metrics,omitempty"`
	NumTags    *int `json:"num_tags,omitempty"`
}

// Run executes the getDogstatsdTop action.
func (h *GetDogstatsdTopHandler) Run(
	ctx context.Context,
	task *types.Task,
	_ *privateconnection.PrivateCredentials,
) (interface{}, error) {
	if h.ipcClient == nil {
		return nil, errors.New("getDogstatsdTop: IPC client is not available")
	}

	inputs, err := types.ExtractInputs[GetDogstatsdTopInputs](task)
	if err != nil {
		return nil, fmt.Errorf("getDogstatsdTop: failed to parse inputs: %w", err)
	}

	base, err := agentBaseURL()
	if err != nil {
		return nil, fmt.Errorf("getDogstatsdTop: %w", err)
	}

	query := url.Values{}
	if inputs.NumMetrics != nil {
		query.Set("num_metrics", strconv.Itoa(*inputs.NumMetrics))
	}
	if inputs.NumTags != nil {
		query.Set("num_tags", strconv.Itoa(*inputs.NumTags))
	}
	endpoint := base + "/agent/dogstatsd-contexts-top"
	if len(query) > 0 {
		endpoint += "?" + query.Encode()
	}

	resp, err := h.ipcClient.Post(endpoint, "application/json", nil, ipchttp.WithContext(ctx))
	if err != nil {
		msg := strings.TrimSpace(string(resp))
		if msg == "" {
			msg = err.Error()
		}
		return nil, fmt.Errorf("getDogstatsdTop: request to agent failed: %s", msg)
	}

	var out map[string]interface{}
	if err := json.Unmarshal(resp, &out); err != nil {
		return nil, fmt.Errorf("getDogstatsdTop: invalid response from agent: %w", err)
	}
	return out, nil
}
