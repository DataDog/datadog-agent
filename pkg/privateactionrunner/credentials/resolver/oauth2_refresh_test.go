// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package resolver

import (
	"context"
	"crypto/ecdh"
	"crypto/hpke"
	"encoding/base64"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/libs/encryptioncontext"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/libs/privateconnection"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/libs/runnerkey"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/types"
	privateactionspb "github.com/DataDog/datadog-agent/pkg/proto/pbgo/privateactionrunner/privateactions"
)

const (
	testRefreshToken = "rt-secret-value"
	testClientSecret = "cs-secret-value"
)

func plainV2(value string, segments ...string) *privateactionspb.ConnectionTokenV2 {
	return &privateactionspb.ConnectionTokenV2{
		NameSegments: segments,
		Source: &privateactionspb.ConnectionTokenV2_PlainText_{
			PlainText: &privateactionspb.ConnectionTokenV2_PlainText{Value: value},
		},
	}
}

func sealedV2(t *testing.T, key *runnerkey.Key, value string, segments ...string) *privateactionspb.ConnectionTokenV2 {
	t.Helper()
	return &privateactionspb.ConnectionTokenV2{
		NameSegments: segments,
		Source: &privateactionspb.ConnectionTokenV2_Sealed_{Sealed: &privateactionspb.ConnectionTokenV2_Sealed{
			EncryptedValue: sealToRunnerKey(t, key, value),
			KeyId:          key.ID(),
			KeyType:        privateactionspb.ConnectionTokenV2_Sealed_RUNNER_ENCRYPTION_KEY,
		}},
	}
}

// refreshGroup returns a valid oauth2_refresh group keyed by its name after the group.
func refreshGroup(t *testing.T, key *runnerkey.Key, notAfter time.Time) (map[string]*privateactionspb.ConnectionTokenV2, encryptioncontext.ResponseKey) {
	t.Helper()
	resultKey, err := hpke.DHKEM(ecdh.P256()).GenerateKey()
	require.NoError(t, err)
	publicKey := base64.StdEncoding.EncodeToString(resultKey.PublicKey().Bytes())
	return map[string]*privateactionspb.ConnectionTokenV2{
		"version":               plainV2("1", "oauth2_refresh", "version"),
		"token_url":             plainV2("https://idp.example.com/token", "oauth2_refresh", "token_url"),
		"client_id":             plainV2("client-1", "oauth2_refresh", "client_id"),
		"scope":                 plainV2("read write", "oauth2_refresh", "scope"),
		"resource":              plainV2("https://mcp.example.com/mcp", "oauth2_refresh", "resource"),
		"client_auth":           plainV2("client_secret_post", "oauth2_refresh", "client_auth"),
		"client_secret":         sealedV2(t, key, testClientSecret, "oauth2_refresh", "client_secret"),
		"refresh_token":         sealedV2(t, key, testRefreshToken, "oauth2_refresh", "refresh_token"),
		"not_after":             plainV2(notAfter.UTC().Format(time.RFC3339), "oauth2_refresh", "not_after"),
		"access_token_field":    plainV2("token", "oauth2_refresh", "access_token_field"),
		"result_key.key_type":   plainV2(encryptioncontext.KeyTypeHPKE, "oauth2_refresh", "result_key", "key_type"),
		"result_key.public_key": plainV2(publicKey, "oauth2_refresh", "result_key", "public_key"),
	}, encryptioncontext.ResponseKey{KeyType: encryptioncontext.KeyTypeHPKE, PublicKey: publicKey}
}

func TestResolveOAuth2Refresh(t *testing.T) {
	key, err := runnerkey.Generate()
	require.NoError(t, err)
	notAfter := time.Now().Add(5 * time.Minute).Truncate(time.Second).UTC()
	refreshResolver, err := NewPrivateCredentialResolver(nil, runnerkey.NewKeyring(key, nil))
	require.NoError(t, err)

	for _, test := range []struct {
		name     string
		edit     func(group map[string]*privateactionspb.ConnectionTokenV2)
		extra    []*privateactionspb.ConnectionTokenV2
		credType privateactionspb.CredentialsType
		want     func(resultKey encryptioncontext.ResponseKey) *privateconnection.OAuth2Refresh
		invalid  bool
	}{
		{
			name: "complete group",
			want: func(resultKey encryptioncontext.ResponseKey) *privateconnection.OAuth2Refresh {
				return &privateconnection.OAuth2Refresh{
					TokenURL: "https://idp.example.com/token", ClientID: "client-1", Scope: "read write",
					Resource: "https://mcp.example.com/mcp", ClientSecret: testClientSecret, RefreshToken: testRefreshToken, NotAfter: notAfter,
					AccessTokenField: "token", ResultKey: resultKey,
				}
			},
		},
		{
			name: "optional values left out",
			edit: func(group map[string]*privateactionspb.ConnectionTokenV2) {
				for _, name := range []string{"scope", "resource", "client_auth", "client_secret", "access_token_field"} {
					delete(group, name)
				}
			},
			want: func(resultKey encryptioncontext.ResponseKey) *privateconnection.OAuth2Refresh {
				return &privateconnection.OAuth2Refresh{
					TokenURL: "https://idp.example.com/token", ClientID: "client-1", RefreshToken: testRefreshToken,
					NotAfter: notAfter, AccessTokenField: "access_token", ResultKey: resultKey,
				}
			},
		},
		{name: "plain text refresh token", edit: func(g map[string]*privateactionspb.ConnectionTokenV2) {
			g["refresh_token"] = plainV2(testRefreshToken, "oauth2_refresh", "refresh_token")
		}, invalid: true},
		{name: "plain text client secret", edit: func(g map[string]*privateactionspb.ConnectionTokenV2) {
			g["client_secret"] = plainV2(testClientSecret, "oauth2_refresh", "client_secret")
		}, invalid: true},
		{name: "sealed public value", edit: func(g map[string]*privateactionspb.ConnectionTokenV2) {
			g["client_id"] = sealedV2(t, key, "client-1", "oauth2_refresh", "client_id")
		}, invalid: true},
		{name: "runner credential source", edit: func(g map[string]*privateactionspb.ConnectionTokenV2) {
			g["refresh_token"] = &privateactionspb.ConnectionTokenV2{
				NameSegments: []string{"oauth2_refresh", "refresh_token"},
				Source: &privateactionspb.ConnectionTokenV2_RunnerCredential_{
					RunnerCredential: &privateactionspb.ConnectionTokenV2_RunnerCredential{Key: "rt"},
				},
			}
		}, invalid: true},
		{name: "unknown version", edit: func(g map[string]*privateactionspb.ConnectionTokenV2) {
			g["version"] = plainV2("2", "oauth2_refresh", "version")
		}, invalid: true},
		{name: "missing version", edit: func(g map[string]*privateactionspb.ConnectionTokenV2) { delete(g, "version") }, invalid: true},
		{name: "missing refresh token", edit: func(g map[string]*privateactionspb.ConnectionTokenV2) { delete(g, "refresh_token") }, invalid: true},
		{name: "missing client id", edit: func(g map[string]*privateactionspb.ConnectionTokenV2) { delete(g, "client_id") }, invalid: true},
		{name: "invalid not_after", edit: func(g map[string]*privateactionspb.ConnectionTokenV2) {
			g["not_after"] = plainV2("tomorrow", "oauth2_refresh", "not_after")
		}, invalid: true},
		{name: "invalid token url", edit: func(g map[string]*privateactionspb.ConnectionTokenV2) {
			g["token_url"] = plainV2("ftp://idp.example.com/token", "oauth2_refresh", "token_url")
		}, invalid: true},
		{name: "relative resource", edit: func(g map[string]*privateactionspb.ConnectionTokenV2) {
			g["resource"] = plainV2("/mcp", "oauth2_refresh", "resource")
		}, invalid: true},
		{name: "resource with a fragment", edit: func(g map[string]*privateactionspb.ConnectionTokenV2) {
			g["resource"] = plainV2("https://mcp.example.com/mcp#frag", "oauth2_refresh", "resource")
		}, invalid: true},
		{name: "sealed resource", edit: func(g map[string]*privateactionspb.ConnectionTokenV2) {
			g["resource"] = sealedV2(t, key, "https://mcp.example.com/mcp", "oauth2_refresh", "resource")
		}, invalid: true},
		{name: "unsupported client auth", edit: func(g map[string]*privateactionspb.ConnectionTokenV2) {
			g["client_auth"] = plainV2("client_secret_basic", "oauth2_refresh", "client_auth")
		}, invalid: true},
		{name: "invalid result key", edit: func(g map[string]*privateactionspb.ConnectionTokenV2) {
			g["result_key.public_key"] = plainV2("AA==", "oauth2_refresh", "result_key", "public_key")
		}, invalid: true},
		{name: "unknown value", extra: []*privateactionspb.ConnectionTokenV2{plainV2("x", "oauth2_refresh", "audience")}, invalid: true},
		{name: "duplicate value", extra: []*privateactionspb.ConnectionTokenV2{plainV2("client-2", "oauth2_refresh", "client_id")}, invalid: true},
		{name: "basic auth connection", credType: privateactionspb.CredentialsType_BASIC_AUTH, invalid: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			group, resultKey := refreshGroup(t, key, notAfter)
			if test.edit != nil {
				test.edit(group)
			}
			tokens := []*privateactionspb.ConnectionTokenV2{
				plainV2("https://api.example.com", "base_url"),
				plainV2("Bearer sealed-at", "headers", "Authorization"),
				plainV2("{{ refresh_token }}", "headers", "X-Probe"),
			}
			for _, token := range group {
				tokens = append(tokens, token)
			}
			tokens = append(tokens, test.extra...)
			credType := test.credType
			if credType == privateactionspb.CredentialsType_UNSPECIFIED {
				credType = privateactionspb.CredentialsType_CONNECTION_TOKENS_V2
			}
			conn := &privateactionspb.ConnectionInfo{CredentialsType: credType, TokensV2: tokens}

			credentials, err := refreshResolver.ResolveCredentials(context.Background(), credentialTask(conn, types.Attributes{}))
			if test.invalid {
				require.ErrorIs(t, err, errInvalidOAuth2Refresh)
				assert.NotContains(t, err.Error(), testRefreshToken)
				assert.NotContains(t, err.Error(), testClientSecret)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, test.want(resultKey), credentials.OAuth2Refresh)
			assert.Empty(t, credentials.Tokens, "refresh values must not become template variables")
			assert.Equal(t, []privateconnection.PrivateCredentialsToken{
				{Name: "Authorization", Value: "Bearer sealed-at"},
				{Name: "X-Probe", Value: "{{ refresh_token }}"},
			}, credentials.HttpDetails.Headers)
		})
	}
}

func TestResolveCredentialsWithoutOAuth2Refresh(t *testing.T) {
	resolver, err := NewPrivateCredentialResolver(nil, nil)
	require.NoError(t, err)
	conn := &privateactionspb.ConnectionInfo{
		CredentialsType: privateactionspb.CredentialsType_CONNECTION_TOKENS_V2,
		TokensV2:        []*privateactionspb.ConnectionTokenV2{plainV2("value", "root_tokens", "token")},
	}
	credentials, err := resolver.ResolveCredentials(context.Background(), credentialTask(conn, types.Attributes{}))
	require.NoError(t, err)
	assert.Nil(t, credentials.OAuth2Refresh)
	assert.Equal(t, []privateconnection.PrivateCredentialsToken{{Name: "token", Value: "value"}}, credentials.Tokens)
}
