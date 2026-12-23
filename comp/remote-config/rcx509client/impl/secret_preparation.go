// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package rcx509clientimpl

import (
	"context"
	"errors"

	log "github.com/DataDog/datadog-agent/comp/core/log/def"
	rcsecrets "github.com/DataDog/datadog-agent/comp/remote-config/rcsecrets/def"
	rcsecretsv1 "github.com/DataDog/libdd-rc/ffi-hosts/go/rcproto/magic_tunnel/remote_config/rc_secrets"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
)

const (
	// Limits match what the backend policy enforces for these fields.
	maxPrepareRequestSize = 8192
	maxContextIDLength    = 128
	maxProductLength      = 64
)

// workloadTokenSource returns a workload identity token granting rc_secrets.
type workloadTokenSource func(ctx context.Context) (string, error)

// secretPreparer handles the SecretsService/PrepareSecretDelivery RPC: it proves
// the Agent's identity with a workload token and offers an encryption key.
type secretPreparer struct {
	products map[string]struct{}
	token    workloadTokenSource
	keys     rcsecrets.Component
	logger   log.Component
}

func newSecretPreparer(products []string, token workloadTokenSource, keys rcsecrets.Component, logger log.Component) *secretPreparer {
	allowed := make(map[string]struct{}, len(products))
	for _, product := range products {
		if product != "" {
			allowed[product] = struct{}{}
		}
	}
	return &secretPreparer{products: allowed, token: token, keys: keys, logger: logger}
}

func (p *secretPreparer) prepare(ctx context.Context, correlationID uint64, payload []byte) ([]byte, error) {
	var request rcsecretsv1.PrepareSecretDeliveryRequest
	if len(payload) > maxPrepareRequestSize || proto.Unmarshal(payload, &request) != nil ||
		request.GetEncryptionContextId() == "" || len(request.GetEncryptionContextId()) > maxContextIDLength ||
		request.GetProduct() == "" || len(request.GetProduct()) > maxProductLength {
		return nil, errors.New("invalid secret preparation request")
	}

	response, err := p.build(ctx, request.GetProduct(), request.GetEncryptionContextId())
	if err != nil {
		return nil, err
	}
	// Never log the token, the key, or request fields other than the product.
	p.logger.Infof("remote config x509 secret preparation handled (correlation_id=%d, product=%s, status=%s)",
		correlationID, request.GetProduct(), response.GetStatus())
	return proto.Marshal(response)
}

func (p *secretPreparer) build(ctx context.Context, product, contextID string) (*rcsecretsv1.PrepareSecretDeliveryResponse, error) {
	if _, ok := p.products[product]; !ok {
		return statusResponse(rcsecretsv1.PrepareSecretDeliveryStatus_PREPARE_SECRET_DELIVERY_STATUS_PRODUCT_UNKNOWN), nil
	}

	token, err := p.token(ctx)
	if err != nil || token == "" || ctx.Err() != nil {
		if err != nil {
			p.logger.Warnf("remote config x509 secret preparation could not get a workload token: %v", err)
		}
		return statusResponse(rcsecretsv1.PrepareSecretDeliveryStatus_PREPARE_SECRET_DELIVERY_STATUS_IDENTITY_UNAVAILABLE), nil
	}

	key, err := p.keys.NewEncryptionKey(product, contextID)
	if err != nil {
		p.logger.Warnf("remote config x509 secret preparation could not create an encryption key: %v", err)
		return nil, errors.New("secret encryption key unavailable")
	}
	return &rcsecretsv1.PrepareSecretDeliveryResponse{
		Status:      rcsecretsv1.PrepareSecretDeliveryStatus_PREPARE_SECRET_DELIVERY_STATUS_OK,
		Token:       token,
		PublicKey:   key.PublicKey,
		KeyType:     key.Type,
		KeyValidity: durationpb.New(key.Validity),
	}, nil
}

func statusResponse(status rcsecretsv1.PrepareSecretDeliveryStatus) *rcsecretsv1.PrepareSecretDeliveryResponse {
	return &rcsecretsv1.PrepareSecretDeliveryResponse{Status: status}
}
