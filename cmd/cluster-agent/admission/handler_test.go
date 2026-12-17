// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build kubeapiserver

package admission_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admiv1 "k8s.io/api/admission/v1"

	"github.com/DataDog/datadog-agent/cmd/cluster-agent/admission"
	admicommon "github.com/DataDog/datadog-agent/pkg/clusteragent/admission/common"
)

// TestHandlerServesRegisteredWebhooks checks that a test can call the webhooks through the handler of the server,
// without the listener and TLS of Run.
func TestHandlerServesRegisteredWebhooks(t *testing.T) {
	s := admission.NewServer(nil)
	s.Register("/injectconfig", "test", admicommon.MutatingWebhook, func(request *admission.Request) *admiv1.AdmissionResponse {
		return &admiv1.AdmissionResponse{UID: request.UID, Allowed: true}
	}, nil, nil)

	body := `{"apiVersion":"admission.k8s.io/v1","kind":"AdmissionReview","request":{"uid":"test-uid"}}`
	request := httptest.NewRequest(http.MethodPost, "/injectconfig", strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()

	s.Handler().ServeHTTP(response, request)

	require.Equal(t, http.StatusOK, response.Code)
	var review admiv1.AdmissionReview
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &review))
	require.NotNil(t, review.Response)
	assert.True(t, review.Response.Allowed)
	assert.Equal(t, "test-uid", string(review.Response.UID))

	// The handler serves the registered webhooks only.
	other := httptest.NewRecorder()
	s.Handler().ServeHTTP(other, httptest.NewRequest(http.MethodPost, "/unknown", strings.NewReader(body)))
	assert.Equal(t, http.StatusNotFound, other.Code)
}
