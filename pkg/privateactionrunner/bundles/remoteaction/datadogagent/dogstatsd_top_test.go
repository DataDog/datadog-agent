// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package com_datadoghq_remoteaction_datadogagent

import (
	"errors"
	"io"
	"net/url"
	"testing"

	"github.com/stretchr/testify/require"

	ipc "github.com/DataDog/datadog-agent/comp/core/ipc/def"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/types"
)

func taskWithInputs(inputs map[string]interface{}) *types.Task {
	task := &types.Task{}
	task.Data.Attributes = &types.Attributes{Inputs: inputs}
	return task
}

func TestGetDogstatsdTopHandler(t *testing.T) {
	tests := []struct {
		name      string
		inputs    map[string]interface{}
		wantQuery url.Values
	}{
		{name: "defaults", inputs: map[string]interface{}{}, wantQuery: url.Values{}},
		{
			name:      "limits",
			inputs:    map[string]interface{}{"num_metrics": 20, "num_tags": 3},
			wantQuery: url.Values{"num_metrics": {"20"}, "num_tags": {"3"}},
		},
		{
			name:      "explicit zero is forwarded",
			inputs:    map[string]interface{}{"num_metrics": 0},
			wantQuery: url.Values{"num_metrics": {"0"}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := &fakeIPCClient{
				post: func(endpointURL, contentType string, body io.Reader, _ ...ipc.RequestOption) ([]byte, error) {
					u, err := url.Parse(endpointURL)
					require.NoError(t, err)
					require.Equal(t, "/agent/dogstatsd-contexts-top", u.Path)
					require.Equal(t, tt.wantQuery, u.Query())
					require.Equal(t, "application/json", contentType)
					require.Nil(t, body)
					return []byte(`{"captured_at":"2026-12-30T00:00:00Z","total_contexts":3,"metrics":[{"name":"req","contexts":3}]}`), nil
				},
			}

			result, err := NewGetDogstatsdTopHandler(client).Run(t.Context(), taskWithInputs(tt.inputs), nil)
			require.NoError(t, err)
			require.Equal(t, map[string]interface{}{
				"captured_at":    "2026-12-30T00:00:00Z",
				"total_contexts": 3.0,
				"metrics":        []interface{}{map[string]interface{}{"name": "req", "contexts": 3.0}},
			}, result)
		})
	}
}

func TestGetDogstatsdTopHandlerSurfacesAgentError(t *testing.T) {
	client := &fakeIPCClient{
		post: func(string, string, io.Reader, ...ipc.RequestOption) ([]byte, error) {
			return []byte(`{"error":"DogStatsD traffic is being served by the Agent Data Plane"}`), errors.New("status 404")
		},
	}

	_, err := NewGetDogstatsdTopHandler(client).Run(t.Context(), taskWithInputs(nil), nil)
	require.ErrorContains(t, err, "Agent Data Plane")
}
