// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package client

import (
	"context"
	"fmt"

	"google.golang.org/grpc/credentials"
)

// passCred implements gNMI username/password authentication via gRPC metadata,
// as the gNMI specification and the OpenConfig reference client do.
type passCred struct {
	provider CredentialProvider
	secure   bool
}

func newPassCred(provider CredentialProvider, secure bool) credentials.PerRPCCredentials {
	return &passCred{
		provider: provider,
		secure:   secure,
	}
}

func (pc *passCred) GetRequestMetadata(ctx context.Context, _ ...string) (map[string]string, error) {
	username, password, err := pc.provider.Credentials(ctx)
	if err != nil {
		return nil, fmt.Errorf("resolve gNMI credentials: %w", err)
	}
	return map[string]string{
		"username": username,
		"password": password,
	}, nil
}

func (pc *passCred) RequireTransportSecurity() bool {
	return pc.secure
}
