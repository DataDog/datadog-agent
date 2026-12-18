// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package rcx509clientimpl

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	logmock "github.com/DataDog/datadog-agent/comp/core/log/mock"
	remoteconfigv1 "github.com/DataDog/libdd-rc/ffi-hosts/go/rcproto/magic_tunnel/remote_config"
	rcsecretsv1 "github.com/DataDog/libdd-rc/ffi-hosts/go/rcproto/magic_tunnel/remote_config/rc_secrets"
)

func debugDeliveryRequest(secrets []*rcsecretsv1.DeliveredSecret) *remoteconfigv1.DeliverSecretsRequest {
	return &remoteconfigv1.DeliverSecretsRequest{
		Secrets: &rcsecretsv1.SecretsEnvelope{Secrets: secrets},
		Reason:  "e2e",
	}
}

func TestSecretDebugHandler(t *testing.T) {
	request := debugDeliveryRequest([]*rcsecretsv1.DeliveredSecret{
		{SecretId: "secret-one", Payload: []byte("debug-secret-one")},
		{SecretId: "secret-two", Payload: []byte("debug-secret-two")},
	})
	request.ConnectionId = "connection-123"
	payload, err := proto.Marshal(request)
	require.NoError(t, err)

	responsePayload, err := NewSecretDebugHandler(logmock.New(t))(context.Background(), 42, payload)
	require.NoError(t, err)

	var response remoteconfigv1.DeliverSecretsResponse
	require.NoError(t, proto.Unmarshal(responsePayload, &response))
	require.Len(t, response.GetReceived(), 2)
	// SHA-256 prefixes of the payload literals, so a change in fingerprinting fails here.
	require.Equal(t, &remoteconfigv1.ReceivedSecret{SecretId: "secret-one", Fingerprint: "78f222e57152"}, response.GetReceived()[0])
	require.Equal(t, &remoteconfigv1.ReceivedSecret{SecretId: "secret-two", Fingerprint: "f0a2a68e7b45"}, response.GetReceived()[1])
	require.NotNil(t, response.GetDeliveredAt())
	require.NoError(t, response.GetDeliveredAt().CheckValid())
}

func TestSecretDebugHandlerRejectsMalformedPayload(t *testing.T) {
	_, err := NewSecretDebugHandler(logmock.New(t))(context.Background(), 42, []byte("not protobuf"))
	require.ErrorContains(t, err, "decode rc-secrets debug delivery request")
}

func TestSecretDebugHandlerRejectsOversizedRequest(t *testing.T) {
	_, err := NewSecretDebugHandler(logmock.New(t))(context.Background(), 42, make([]byte, maxDeliverRequestSize+1))
	require.ErrorContains(t, err, "too large")
}

func TestBuildDebugDeliveryResponseValidation(t *testing.T) {
	manySecrets := make([]*rcsecretsv1.DeliveredSecret, maxDeliverySecrets+1)
	for i := range manySecrets {
		manySecrets[i] = &rcsecretsv1.DeliveredSecret{SecretId: "id", Payload: []byte("x")}
	}

	for name, tc := range map[string]struct {
		request *remoteconfigv1.DeliverSecretsRequest
	}{
		"missing connection id": {debugDeliveryRequest(nil)},
		"missing reason":        {&remoteconfigv1.DeliverSecretsRequest{ConnectionId: "c"}},
		"reason too long":       {&remoteconfigv1.DeliverSecretsRequest{ConnectionId: "c", Reason: strings.Repeat("r", maxDeliveryReasonLength+1)}},
		"context id too long":   {&remoteconfigv1.DeliverSecretsRequest{ConnectionId: "c", Reason: "e2e", Secrets: &rcsecretsv1.SecretsEnvelope{EncryptionContextId: strings.Repeat("x", maxDeliveryContextIDLen+1)}}},
		"no secrets":            {debugDeliveryRequest(nil)},
		"too many secrets":      {debugDeliveryRequest(manySecrets)},
		"empty secret id":       {debugDeliveryRequest([]*rcsecretsv1.DeliveredSecret{{Payload: []byte("x")}})},
		"secret id too long":    {debugDeliveryRequest([]*rcsecretsv1.DeliveredSecret{{SecretId: strings.Repeat("i", maxDeliverySecretIDLength+1), Payload: []byte("x")}})},
		"empty payload":         {debugDeliveryRequest([]*rcsecretsv1.DeliveredSecret{{SecretId: "id"}})},
		"payload too large":     {debugDeliveryRequest([]*rcsecretsv1.DeliveredSecret{{SecretId: "id", Payload: make([]byte, maxDeliveryPayloadBytes+1)}})},
	} {
		t.Run(name, func(t *testing.T) {
			// Wire the connection id unless the case is specifically about it.
			if tc.request.GetConnectionId() == "" && name != "missing connection id" {
				tc.request.ConnectionId = "connection-123"
			}
			_, err := buildDebugDeliveryResponse(tc.request)
			require.Error(t, err, name)
		})
	}
}
