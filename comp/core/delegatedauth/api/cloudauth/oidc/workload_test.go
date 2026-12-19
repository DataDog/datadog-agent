// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package oidc

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	oidctoken "github.com/DataDog/datadog-api-client-go/v2/auth/oidc/token"

	cloudauthconfig "github.com/DataDog/datadog-agent/comp/core/delegatedauth/api/cloudauth/config"
	"github.com/DataDog/datadog-agent/comp/core/delegatedauth/common"
)

func TestGenerateWorkloadAuthProof(t *testing.T) {
	token := makeJWT(t, scopedClaims())
	auth, _ := newTestAuth(t, token)
	authConfig := &common.AuthConfig{OrgUUID: testOrgUUID}
	thumbprint := strings.Repeat("A", 43)

	for name, request := range map[string]common.WorkloadTokenRequest{
		"par_enrollment with thumbprint":    {Grants: []string{"par_enrollment"}, JWKThumbprint: thumbprint},
		"par_enrollment without thumbprint": {Grants: []string{"par_enrollment"}},
		"rc_secrets without thumbprint":     {Grants: []string{"rc_secrets"}},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := auth.GenerateWorkloadAuthProof(context.Background(), nil, authConfig, request)
			require.NoError(t, err)
			assert.Equal(t, "oidc-"+token, got, "proof must not carry an :<org_uuid> suffix")
		})
	}
}

func TestGenerateWorkloadAuthProofRereadsRotatedFile(t *testing.T) {
	first := makeJWT(t, scopedClaims())
	auth, path := newTestAuth(t, first)
	authConfig := &common.AuthConfig{OrgUUID: testOrgUUID}
	request := common.WorkloadTokenRequest{
		Grants:        []string{"par_enrollment"},
		JWKThumbprint: strings.Repeat("A", 43),
	}

	got, err := auth.GenerateWorkloadAuthProof(context.Background(), nil, authConfig, request)
	require.NoError(t, err)
	assert.Equal(t, "oidc-"+first, got)

	claims := scopedClaims()
	claims["jti"] = "rotated"
	second := makeJWT(t, claims)
	writeToken(t, path, second)

	got, err = auth.GenerateWorkloadAuthProof(context.Background(), nil, authConfig, request)
	require.NoError(t, err)
	assert.Equal(t, "oidc-"+second, got)
}

func TestGenerateWorkloadAuthProofValidatesRequestBeforeReadingFile(t *testing.T) {
	// Point at a missing file so any attempt to read disk fails with a file-open error instead of validation.
	auth, err := NewOIDCAuth(&cloudauthconfig.OIDCProviderConfig{TokenFile: filepath.Join(t.TempDir(), "absent")})
	require.NoError(t, err)
	authConfig := &common.AuthConfig{OrgUUID: testOrgUUID}
	thumbprint := strings.Repeat("A", 43)

	tests := map[string]struct {
		request common.WorkloadTokenRequest
		wantErr string
	}{
		"empty grants": {
			request: common.WorkloadTokenRequest{},
			wantErr: "expected 1 to 16 workload grants",
		},
		"duplicate grants": {
			request: common.WorkloadTokenRequest{Grants: []string{"par_enrollment", "par_enrollment"}},
			wantErr: "invalid or duplicate workload grant",
		},
		"invalid grant name": {
			request: common.WorkloadTokenRequest{Grants: []string{"PAR-ENROLLMENT"}},
			wantErr: "invalid or duplicate workload grant",
		},
		"invalid thumbprint": {
			request: common.WorkloadTokenRequest{Grants: []string{"par_enrollment"}, JWKThumbprint: "not-a-thumbprint"},
			wantErr: "invalid workload key thumbprint",
		},
		"thumbprint rejected for rc_secrets": {
			request: common.WorkloadTokenRequest{Grants: []string{"rc_secrets"}, JWKThumbprint: thumbprint},
			wantErr: "OIDC bearer proofs only support jwk_thumbprint for par_enrollment",
		},
		"thumbprint rejected for mixed grants": {
			request: common.WorkloadTokenRequest{Grants: []string{"par_enrollment", "rc_secrets"}, JWKThumbprint: thumbprint},
			wantErr: "OIDC bearer proofs only support jwk_thumbprint for par_enrollment",
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			got, err := auth.GenerateWorkloadAuthProof(context.Background(), nil, authConfig, tc.request)
			assert.Empty(t, got)
			assert.EqualError(t, err, tc.wantErr)
		})
	}
}

func TestGenerateWorkloadAuthProofRefusesUnscopedToken(t *testing.T) {
	request := common.WorkloadTokenRequest{
		Grants:        []string{"par_enrollment"},
		JWKThumbprint: strings.Repeat("A", 43),
	}
	authConfig := &common.AuthConfig{OrgUUID: testOrgUUID}

	cases := map[string]map[string]any{
		"non-Datadog audience": {"aud": "https://other.example", "exp": time.Now().Add(time.Hour).Unix()},
		"wrong org audience":   {"aud": "datadog/00000000-0000-0000-0000-000000000000", "exp": time.Now().Add(time.Hour).Unix()},
		"expired token":        {"aud": "datadog/" + testOrgUUID, "exp": time.Now().Add(-time.Minute).Unix()},
	}
	for name, claims := range cases {
		t.Run(name, func(t *testing.T) {
			token := makeJWT(t, claims)
			auth, _ := newTestAuth(t, token)

			got, err := auth.GenerateWorkloadAuthProof(context.Background(), nil, authConfig, request)
			assert.Empty(t, got)
			var scopeErr *oidctoken.TokenScopeError
			require.ErrorAs(t, err, &scopeErr)
			assert.NotContains(t, err.Error(), token)
		})
	}
}

func TestGenerateWorkloadAuthProofHonorsCanceledContextAndNilConfig(t *testing.T) {
	auth, _ := newTestAuth(t, makeJWT(t, scopedClaims()))
	request := common.WorkloadTokenRequest{
		Grants:        []string{"par_enrollment"},
		JWKThumbprint: strings.Repeat("A", 43),
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := auth.GenerateWorkloadAuthProof(ctx, nil, &common.AuthConfig{OrgUUID: testOrgUUID}, request)
	assert.ErrorIs(t, err, context.Canceled)

	_, err = auth.GenerateWorkloadAuthProof(context.Background(), nil, nil, request)
	assert.EqualError(t, err, "missing delegated auth configuration")
}
