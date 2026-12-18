// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package rcx509clientimpl

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"

	log "github.com/DataDog/datadog-agent/comp/core/log/def"
	remoteconfigv1 "github.com/DataDog/libdd-rc/ffi-hosts/go/rcproto/magic_tunnel/remote_config"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// Limits mirror the rc-x509-api policy for RCSecretsDebugService/DeliverSecrets.
// The request cap is a local sanity bound: a policy-valid request stays below
// 10 secrets of 64 KiB plus identifiers.
const (
	maxDeliverRequestSize     = 1 << 20
	maxDeliveryReasonLength   = 256
	maxDeliveryContextIDLen   = 128
	maxDeliverySecrets        = 10
	maxDeliverySecretIDLength = 128
	maxDeliveryPayloadBytes   = 65536

	fingerprintHexChars = 12
)

// NewSecretDebugHandler returns the handler for the staging-only
// RCSecretsDebugService/DeliverSecrets RPC: it proves the client received the
// secrets by echoing non-sensitive summaries (secret id + SHA-256 prefix).
func NewSecretDebugHandler(logger log.Component) func(context.Context, uint64, []byte) ([]byte, error) {
	return func(_ context.Context, correlationID uint64, payload []byte) ([]byte, error) {
		if len(payload) > maxDeliverRequestSize {
			return nil, errors.New("rc-secrets debug delivery request too large")
		}

		var request remoteconfigv1.DeliverSecretsRequest
		if err := proto.Unmarshal(payload, &request); err != nil {
			return nil, fmt.Errorf("decode rc-secrets debug delivery request: %w", err)
		}

		response, err := buildDebugDeliveryResponse(&request)
		if err != nil {
			return nil, err
		}

		encoded, err := proto.Marshal(response)
		if err != nil {
			return nil, fmt.Errorf("encode rc-secrets debug delivery response: %w", err)
		}

		// Never log secret payloads or fingerprints: the correlation ID and the
		// connection ID are enough to correlate with the backend caller.
		logger.Infof("remote config x509 secrets debug delivery handled (correlation_id=%d, connection_id=%s, secrets=%d)",
			correlationID, request.GetConnectionId(), len(response.GetReceived()))
		return encoded, nil
	}
}

func buildDebugDeliveryResponse(request *remoteconfigv1.DeliverSecretsRequest) (*remoteconfigv1.DeliverSecretsResponse, error) {
	if request.GetConnectionId() == "" {
		return nil, errors.New("rc-secrets debug delivery request has no connection id")
	}
	if reason := request.GetReason(); len(reason) == 0 || len(reason) > maxDeliveryReasonLength {
		return nil, errors.New("invalid rc-secrets debug delivery reason")
	}

	envelope := request.GetSecrets()
	if contextID := envelope.GetEncryptionContextId(); contextID != "" && len(contextID) > maxDeliveryContextIDLen {
		return nil, errors.New("invalid rc-secrets debug delivery encryption context id")
	}

	secrets := envelope.GetSecrets()
	if len(secrets) == 0 || len(secrets) > maxDeliverySecrets {
		return nil, errors.New("invalid rc-secrets debug delivery secret count")
	}

	received := make([]*remoteconfigv1.ReceivedSecret, 0, len(secrets))
	for _, secret := range secrets {
		id := secret.GetSecretId()
		payload := secret.GetPayload()
		if len(id) == 0 || len(id) > maxDeliverySecretIDLength ||
			len(payload) == 0 || len(payload) > maxDeliveryPayloadBytes {
			return nil, errors.New("invalid rc-secrets debug delivery secret")
		}
		digest := sha256.Sum256(payload)
		received = append(received, &remoteconfigv1.ReceivedSecret{
			SecretId:    id,
			Fingerprint: hex.EncodeToString(digest[:fingerprintHexChars/2]),
		})
	}

	return &remoteconfigv1.DeliverSecretsResponse{
		Received:    received,
		DeliveredAt: timestamppb.Now(),
	}, nil
}
