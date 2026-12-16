// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package api

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	ipcmock "github.com/DataDog/datadog-agent/comp/core/ipc/mock"
	"github.com/DataDog/datadog-agent/pkg/api/util"
	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
)

func TestValidateTokenMiddleware(t *testing.T) {
	mockConfig := configmock.New(t)
	mockConfig.SetInTest("cluster_agent.auth_token", "abc123")
	util.InitDCAAuthToken(mockConfig)
	ipcComp := ipcmock.New(t)
	ipcToken := ipcComp.GetAuthToken()

	tests := []struct {
		path, authToken    string
		expectedStatusCode int
	}{
		{
			"/api/v1/metadata",
			"abc123",
			http.StatusForbidden,
		},
		{
			"/api/v1/metadata/node/namespace/pod",
			"abc123",
			http.StatusOK,
		},
		{
			"/api/v1/metadata/node/namespace/pod",
			"imposter",
			http.StatusForbidden,
		},
		{
			"/version",
			"abc123",
			http.StatusOK,
		},
		{
			"/api/v1/cluster/id",
			"abc123",
			http.StatusOK,
		},
		{
			"/api/v1/cluster/eks-identity",
			"abc123",
			http.StatusOK,
		},
		{
			// node agents read the conditions and cordon state of their node with the cluster agent token
			"/api/v1/info/node/node-1/status",
			"abc123",
			http.StatusOK,
		},
		{
			"/api/v1/info/node/node-1/status",
			"imposter",
			http.StatusForbidden,
		},
		{
			// node agents read the system info of their node with the cluster agent token
			"/api/v1/info/node/node-1",
			"abc123",
			http.StatusOK,
		},
		{
			"/api/v1/info/node/node-1?filter=kubeletVersion&filter=kernelVersion",
			"abc123",
			http.StatusOK,
		},
		{
			"/api/v1/info/node/node-1",
			"imposter",
			http.StatusForbidden,
		},
		{
			"/api/v1/info/node/",
			"abc123",
			http.StatusForbidden,
		},
		{
			"/api/v1/info/node/node-1/other",
			"abc123",
			http.StatusForbidden,
		},
		{
			"/api/v1/info/node/node-1?x=/status",
			"abc123",
			http.StatusOK,
		},
		{
			"/api/v1/info/node/node-1/status?x=1",
			"abc123",
			http.StatusOK,
		},
		{
			"/api/v1/info/node//status",
			"abc123",
			http.StatusForbidden,
		},
		{
			"/version",
			"bandit!",
			http.StatusForbidden,
		},
		{
			"/stop",
			ipcToken,
			http.StatusOK,
		},
		{
			"/stop",
			"abc123",
			http.StatusForbidden,
		},
		{
			"/api/v1/clusterchecks/rebalance",
			ipcToken,
			http.StatusOK,
		},
		{
			"/api/v1/clusterchecks/rebalance",
			"abc123",
			http.StatusForbidden,
		},
		{
			"/version",
			ipcToken,
			http.StatusForbidden,
		},
		{
			"/version?x=1",
			"abc123",
			http.StatusOK,
		},
		{
			"/version?x=1",
			ipcToken,
			http.StatusForbidden,
		},
		{
			"/stop?x=/version",
			"abc123",
			http.StatusForbidden,
		},
	}

	for i, tt := range tests {
		t.Run(fmt.Sprintf("#%d", i), func(t *testing.T) {
			req, err := http.NewRequest("GET", tt.path, nil)
			require.NoError(t, err)

			req.Header.Add("Authorization", "Bearer "+tt.authToken)

			rr := httptest.NewRecorder()

			handlerCalled := false
			nopHandler := func(w http.ResponseWriter, _ *http.Request) {
				handlerCalled = true
				w.WriteHeader(http.StatusOK)
			}

			handler := validateToken(ipcComp)(http.HandlerFunc(nopHandler))

			handler.ServeHTTP(rr, req)

			assert.Equal(t, tt.expectedStatusCode, rr.Code)
			assert.Equal(t, tt.expectedStatusCode == http.StatusOK, handlerCalled)
		})
	}
}
