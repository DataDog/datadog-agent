// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

// Package oidc provides the custom OIDC delegated auth provider.
package oidc

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"time"

	oidctoken "github.com/DataDog/datadog-api-client-go/v2/auth/oidc/token"

	cloudauthconfig "github.com/DataDog/datadog-agent/comp/core/delegatedauth/api/cloudauth/config"
	"github.com/DataDog/datadog-agent/comp/core/delegatedauth/common"
	pkgconfigmodel "github.com/DataDog/datadog-agent/pkg/config/model"
)

// OIDCAuth generates custom OIDC proofs from a Datadog-scoped workload token file.
type OIDCAuth struct {
	tokenFile string
	now       func() time.Time
}

var (
	_ common.Provider         = (*OIDCAuth)(nil)
	_ common.WorkloadProvider = (*OIDCAuth)(nil)
)

// NewOIDCAuth validates the configuration and returns a provider for it.
func NewOIDCAuth(config *cloudauthconfig.OIDCProviderConfig) (*OIDCAuth, error) {
	if config == nil || config.TokenFile == "" {
		return nil, errors.New("delegated_auth.oidc.token_file is required for the oidc provider")
	}
	if !filepath.IsAbs(config.TokenFile) {
		return nil, errors.New("delegated_auth.oidc.token_file must be an absolute path")
	}
	return &OIDCAuth{tokenFile: config.TokenFile, now: time.Now}, nil
}

// GenerateAuthProof re-reads the token file and refuses it, without any request, unless it is scoped to the org.
func (a *OIDCAuth) GenerateAuthProof(ctx context.Context, _ pkgconfigmodel.Reader, config *common.AuthConfig) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if config == nil {
		return "", errors.New("missing delegated auth configuration")
	}
	return proof(a.tokenFile, config.OrgUUID, a.now())
}

// GenerateWorkloadAuthProof validates the workload token request, then re-reads
// and scope-checks the token file for the workload-token exchange. Unlike AWS
// SigV4 proofs, an OIDC bearer JWT does not cryptographically sign the requested
// grants or key thumbprint; ETS authorizes the grants and, for par_enrollment,
// binds the issued workload token to the requested runner-key thumbprint. Other
// grants cannot pass a key thumbprint through an unattested bearer proof.
func (a *OIDCAuth) GenerateWorkloadAuthProof(ctx context.Context, cfg pkgconfigmodel.Reader, config *common.AuthConfig, request common.WorkloadTokenRequest) (string, error) {
	if err := request.Validate(); err != nil {
		return "", err
	}
	if request.JWKThumbprint != "" && !allowsBearerKeyThumbprint(request.Grants) {
		return "", errors.New("OIDC bearer proofs only support jwk_thumbprint for par_enrollment")
	}
	return a.GenerateAuthProof(ctx, cfg, config)
}

func allowsBearerKeyThumbprint(grants []string) bool {
	return len(grants) == 1 && grants[0] == "par_enrollment"
}

func proof(tokenFile, orgUUID string, now time.Time) (string, error) {
	if orgUUID == "" {
		return "", errors.New("missing org UUID in delegated token configuration")
	}
	content, err := oidctoken.ReadFile(tokenFile)
	if err != nil {
		// The path can contain the org UUID, which must stay out of logs and flares.
		var pathErr *fs.PathError
		if errors.As(err, &pathErr) {
			err = fmt.Errorf("reading the workload token file set by delegated_auth.oidc.token_file: %w", pathErr.Err)
		}
		return "", err
	}
	token, err := oidctoken.Normalize(string(content))
	if err != nil {
		return "", err
	}
	if err := oidctoken.CheckDatadogScoped(token, orgUUID, now); err != nil {
		return "", err
	}
	return common.OIDCProofPrefix + token, nil
}
