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
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	"github.com/DataDog/datadog-agent/pkg/config/model"
	par "github.com/DataDog/datadog-agent/pkg/privateactionrunner"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/libs/encryptioncontext"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/libs/privateconnection"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/types"
	privateactionspb "github.com/DataDog/datadog-agent/pkg/proto/pbgo/privateactionrunner/privateactions"
)

func TestResolveConnectionTokensV2FromConfig(t *testing.T) {
	config := configmock.New(t)
	config.Set(par.CredentialsValues, map[string]any{"api_token": map[string]any{"value": "secret-value"}}, model.SourceFile)
	resolver, err := NewPrivateCredentialResolver(config, nil)
	require.NoError(t, err)
	conn := &privateactionspb.ConnectionInfo{
		CredentialsType: privateactionspb.CredentialsType_CONNECTION_TOKENS_V2,
		TokensV2: []*privateactionspb.ConnectionTokenV2{{
			NameSegments: []string{"root_tokens", "token"},
			Source: &privateactionspb.ConnectionTokenV2_RunnerCredential_{
				RunnerCredential: &privateactionspb.ConnectionTokenV2_RunnerCredential{Key: "api_token"},
			},
		}},
	}

	credentials, err := resolver.ResolveCredentials(context.Background(), credentialTask(conn, types.Attributes{}))
	require.NoError(t, err)
	require.Len(t, credentials.Tokens, 1)
	assert.Equal(t, "token", credentials.Tokens[0].Name)
	assert.Equal(t, "secret-value", credentials.Tokens[0].Value)

	// Secret refresh replaces the compound setting through configAssignAtPath.
	config.Set(par.CredentialsValues, map[string]any{"api_token": map[string]any{"value": "rotated-value"}}, model.SourceSecret)
	credentials, err = resolver.ResolveCredentials(context.Background(), credentialTask(conn, types.Attributes{}))
	require.NoError(t, err)
	require.Len(t, credentials.Tokens, 1)
	assert.Equal(t, "rotated-value", credentials.Tokens[0].Value)

	// Invalid updates must fail instead of falling back to stale credentials.
	config.Set(par.CredentialsValues, map[string]any{"api_token": "invalid-secret-value"}, model.SourceSecret)
	credentials, err = resolver.ResolveCredentials(context.Background(), credentialTask(conn, types.Attributes{}))
	require.Error(t, err)
	assert.Nil(t, credentials)
	assert.NotContains(t, err.Error(), "invalid-secret-value")

	config.Set(par.CredentialsValues, map[string]any{}, model.SourceSecret)
	credentials, err = resolver.ResolveCredentials(context.Background(), credentialTask(conn, types.Attributes{}))
	require.ErrorContains(t, err, "requested runner credential is not available")
	assert.Nil(t, credentials)
}

func TestResolveConnectionTokensV2FromPlainText(t *testing.T) {
	resolver, err := NewPrivateCredentialResolver(nil, nil)
	require.NoError(t, err)
	conn := &privateactionspb.ConnectionInfo{
		CredentialsType: privateactionspb.CredentialsType_CONNECTION_TOKENS_V2,
		TokensV2: []*privateactionspb.ConnectionTokenV2{{
			NameSegments: []string{"root_tokens", "token"},
			Source: &privateactionspb.ConnectionTokenV2_PlainText_{
				PlainText: &privateactionspb.ConnectionTokenV2_PlainText{Value: "plain-value"},
			},
		}},
	}

	credentials, err := resolver.ResolveCredentials(context.Background(), credentialTask(conn, types.Attributes{}))
	require.NoError(t, err)
	require.Len(t, credentials.Tokens, 1)
	assert.Equal(t, "token", credentials.Tokens[0].Name)
	assert.Equal(t, "plain-value", credentials.Tokens[0].Value)
}

// refreshOnReadConfig simulates a secret refresh immediately after a config read.
type refreshOnReadConfig struct {
	model.Reader
	refresh func()
}

func (c *refreshOnReadConfig) Get(key string) any {
	value := c.Reader.Get(key)
	if key == par.CredentialsValues && c.refresh != nil {
		c.refresh()
		c.refresh = nil
	}
	return value
}

func TestResolveConnectionTokensV2UsesOneSnapshot(t *testing.T) {
	config := configmock.New(t)
	config.Set(par.CredentialsValues, map[string]any{"api_token": map[string]any{"value": "original"}}, model.SourceFile)
	liveConfig := &refreshOnReadConfig{Reader: config}
	resolver, err := NewPrivateCredentialResolver(liveConfig, nil)
	require.NoError(t, err)
	conn := &privateactionspb.ConnectionInfo{CredentialsType: privateactionspb.CredentialsType_CONNECTION_TOKENS_V2}
	for _, name := range []string{"first", "second"} {
		conn.TokensV2 = append(conn.TokensV2, &privateactionspb.ConnectionTokenV2{
			NameSegments: []string{"root_tokens", name},
			Source: &privateactionspb.ConnectionTokenV2_RunnerCredential_{
				RunnerCredential: &privateactionspb.ConnectionTokenV2_RunnerCredential{Key: "api_token"},
			},
		})
	}
	liveConfig.refresh = func() {
		config.Set(par.CredentialsValues, map[string]any{"api_token": map[string]any{"value": "rotated"}}, model.SourceSecret)
	}

	for _, expected := range []string{"original", "rotated"} {
		credentials, err := resolver.ResolveCredentials(context.Background(), credentialTask(conn, types.Attributes{}))
		require.NoError(t, err)
		require.Len(t, credentials.Tokens, 2)
		for _, token := range credentials.Tokens {
			assert.Equal(t, expected, token.Value)
		}
	}
}

func TestNewPrivateCredentialResolverFromYAML(t *testing.T) {
	yaml := `
private_action_runner:
  credentials:
    values:
      api_token:
        value: resolved-value
`
	mockConfig := configmock.NewFromYAML(t, yaml)

	resolver, err := NewPrivateCredentialResolver(mockConfig, nil)
	require.NoError(t, err)
	conn := &privateactionspb.ConnectionInfo{
		CredentialsType: privateactionspb.CredentialsType_CONNECTION_TOKENS_V2,
		TokensV2: []*privateactionspb.ConnectionTokenV2{{
			NameSegments: []string{"root_tokens", "token"},
			Source: &privateactionspb.ConnectionTokenV2_RunnerCredential_{
				RunnerCredential: &privateactionspb.ConnectionTokenV2_RunnerCredential{Key: "api_token"},
			},
		}},
	}
	credentials, err := resolver.ResolveCredentials(context.Background(), credentialTask(conn, types.Attributes{}))
	require.NoError(t, err)
	require.Len(t, credentials.Tokens, 1)
	assert.Equal(t, "resolved-value", credentials.Tokens[0].Value)

	mockConfig.Set(par.CredentialsValues, map[string]any{"api_token": map[string]any{"value": "rotated-value"}}, model.SourceSecret)
	credentials, err = resolver.ResolveCredentials(context.Background(), credentialTask(conn, types.Attributes{}))
	require.NoError(t, err)
	require.Len(t, credentials.Tokens, 1)
	assert.Equal(t, "rotated-value", credentials.Tokens[0].Value)
}

func TestNewPrivateCredentialResolverInvalidCredentials(t *testing.T) {
	for _, test := range []struct {
		name string
		yaml string
	}{
		{
			name: "scalar credential",
			yaml: `private_action_runner:
  credentials:
    values:
      api_token: secret-value
`,
		},
		{
			name: "unsupported restriction",
			yaml: `private_action_runner:
  credentials:
    values:
      api_token:
        value: secret-value
        allowed_actions: [some-action]
`,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			resolver, err := NewPrivateCredentialResolver(configmock.NewFromYAML(t, test.yaml), nil)
			require.Error(t, err)
			assert.Nil(t, resolver)
			assert.Contains(t, err.Error(), par.CredentialsValues)
			assert.NotContains(t, err.Error(), "secret-value")
		})
	}
}

func runnerCredentialConnection(keys ...string) *privateactionspb.ConnectionInfo {
	conn := &privateactionspb.ConnectionInfo{CredentialsType: privateactionspb.CredentialsType_CONNECTION_TOKENS_V2}
	for _, key := range keys {
		conn.TokensV2 = append(conn.TokensV2, &privateactionspb.ConnectionTokenV2{
			NameSegments: []string{"root_tokens", key},
			Source: &privateactionspb.ConnectionTokenV2_RunnerCredential_{
				RunnerCredential: &privateactionspb.ConnectionTokenV2_RunnerCredential{Key: key},
			},
		})
	}
	return conn
}

func TestRunnerCredentialAllowedActions(t *testing.T) {
	for _, test := range []struct {
		name, policy, bundle, action string
		allowed                      bool
	}{
		{name: "omitted", bundle: "com.datadoghq.http", action: "sendRequest", allowed: true},
		{name: "empty", policy: "[]", bundle: "com.datadoghq.mongodb", action: "find"},
		{name: "integration wildcard", policy: "[com.datadoghq.mongodb.*]", bundle: "com.datadoghq.mongodb", action: "find", allowed: true},
		{name: "connection test", policy: "[com.datadoghq.mongodb.*]", bundle: "com.datadoghq.mongodb", action: "testConnection", allowed: true},
		{name: "other integration", policy: "[com.datadoghq.mongodb.*]", bundle: "com.datadoghq.http", action: "sendRequest"},
		{name: "bundle boundary", policy: "[com.datadoghq.mongodb.*]", bundle: "com.datadoghq.mongodbother", action: "find"},
		{name: "sub bundle", policy: "[com.datadoghq.gitlab.*]", bundle: "com.datadoghq.gitlab.issues", action: "getIssue", allowed: true},
		{name: "sub bundle wildcard", policy: "[com.datadoghq.gitlab.issues.*]", bundle: "com.datadoghq.gitlab.issues", action: "getIssue", allowed: true},
		{name: "sibling bundle", policy: "[com.datadoghq.gitlab.issues.*]", bundle: "com.datadoghq.gitlab.users", action: "getUser"},
		{name: "exact", policy: "[com.datadoghq.mongodb.find]", bundle: "com.datadoghq.mongodb", action: "find", allowed: true},
		{name: "multiple", policy: "[com.datadoghq.mongodb.find, com.datadoghq.mongodb.countDocuments]", bundle: "com.datadoghq.mongodb", action: "countDocuments", allowed: true},
		{name: "exact denies write", policy: "[com.datadoghq.mongodb.find]", bundle: "com.datadoghq.mongodb", action: "insertOne"},
		{name: "implicit connection test", policy: "[com.datadoghq.mongodb.find]", bundle: "com.datadoghq.mongodb", action: "testConnection", allowed: true},
		{name: "similar integration denies connection test", policy: "[com.datadoghq.mongodbother.find]", bundle: "com.datadoghq.mongodb", action: "testConnection"},
		{name: "similar integration wildcard denies connection test", policy: "[com.datadoghq.mongodbother.*]", bundle: "com.datadoghq.mongodb", action: "testConnection"},
		{name: "similar integration sub bundle denies connection test", policy: "[com.datadoghq.gitlabother.issues.getIssue]", bundle: "com.datadoghq.gitlab.users", action: "testConnection"},
		{name: "implicit sibling connection test", policy: "[com.datadoghq.gitlab.issues.getIssue]", bundle: "com.datadoghq.gitlab.users", action: "testConnection", allowed: true},
		{name: "implicit wildcard sibling connection test", policy: "[com.datadoghq.gitlab.issues.*]", bundle: "com.datadoghq.gitlab.users", action: "testConnection", allowed: true},
		{name: "implicit kubernetes connection test", policy: "[com.datadoghq.kubernetes.apps.listDeployment]", bundle: "com.datadoghq.kubernetes.core", action: "testConnection", allowed: true},
		{name: "implicit HTTP connection test", policy: "[com.datadoghq.http.sendRequest]", bundle: "com.datadoghq.http", action: "testConnection", allowed: true},
		{name: "implicit script connection test", policy: "[com.datadoghq.script.run]", bundle: "com.datadoghq.script", action: "testConnection", allowed: true},
		{name: "implicit script enrichment", policy: "[com.datadoghq.script.run]", bundle: "com.datadoghq.script", action: "enrichScript", allowed: true},
		{name: "implicit remote action connection test", policy: "[com.datadoghq.remoteaction.datadogagent.getStatus]", bundle: "com.datadoghq.remoteaction", action: "testConnection", allowed: true},
		{name: "implicit encryption preparation", policy: "[com.datadoghq.remoteaction.datadogagent.getStatus]", bundle: "com.datadoghq.remoteaction.internal", action: "prepareEncryption", allowed: true},
		{name: "empty denies connection test", policy: "[]", bundle: "com.datadoghq.mongodb", action: "testConnection"},
		{name: "unrelated connection test", policy: "[com.datadoghq.mongodb.find]", bundle: "com.datadoghq.gitlab.users", action: "testConnection"},
		{name: "case sensitive", policy: "[com.datadoghq.mongodb.find]", bundle: "com.datadoghq.mongodb", action: "Find"},
		{name: "missing context", policy: "[com.datadoghq.mongodb.*]"},
		{name: "missing action", policy: "[com.datadoghq.mongodb.*]", bundle: "com.datadoghq.mongodb"},
		{name: "wildcard action", policy: "[com.datadoghq.mongodb.*]", bundle: "com.datadoghq.mongodb", action: "*"},
		{name: "malformed bundle", policy: "[com.datadoghq.mongodb.*]", bundle: "com.datadoghq.mongodb..nested", action: "find"},
	} {
		t.Run(test.name, func(t *testing.T) {
			yaml := "private_action_runner:\n  credentials:\n    values:\n      password:\n        value: secret-value\n"
			if test.policy != "" {
				yaml += "        allowed_actions: " + test.policy + "\n"
			}
			resolver, err := NewPrivateCredentialResolver(configmock.NewFromYAML(t, yaml), nil)
			require.NoError(t, err)
			credentials, err := resolver.ResolveCredentials(context.Background(), credentialTask(runnerCredentialConnection("password"), types.Attributes{BundleID: test.bundle, Name: test.action}))
			if test.allowed {
				require.NoError(t, err)
				require.Len(t, credentials.Tokens, 1)
				assert.Equal(t, "secret-value", credentials.Tokens[0].Value)
			} else {
				require.ErrorContains(t, err, "not allowed for action")
				assert.Contains(t, err.Error(), "password")
				assert.NotContains(t, err.Error(), "secret-value")
				assert.Nil(t, credentials)
			}
		})
	}
}

func TestRunnerCredentialInvalidPolicies(t *testing.T) {
	for _, policy := range []string{
		"null", "~", "", "com.datadoghq.mongodb.find", "42", "{}", "[null]", "[true]", "[42]",
		"['']", "['*']", "[com.datadoghq.*]", "[com.datadoghq.mongodb.find*]",
		"[com.datadoghq.mongodb.*.find]", "[com.datadoghq..find]", "[' com.datadoghq.mongodb.find']",
	} {
		t.Run(policy, func(t *testing.T) {
			config := configmock.NewFromYAML(t, "private_action_runner:\n  credentials:\n    values:\n      password:\n        value: secret-value\n        allowed_actions: "+policy+"\n")
			resolver, err := NewPrivateCredentialResolver(config, nil)
			require.Error(t, err)
			assert.Nil(t, resolver)
			assert.NotContains(t, err.Error(), "secret-value")
		})
	}
}

func TestRunnerCredentialPolicyRefreshAndAllOrNothing(t *testing.T) {
	config := configmock.New(t)
	setPolicy := func(policy any) {
		config.Set(par.CredentialsValues, map[string]any{
			"username": map[string]any{"value": "user-value"},
			"password": map[string]any{"value": "secret-value", "allowed_actions": policy},
		}, model.SourceSecret)
	}
	setPolicy([]string{"com.datadoghq.mongodb.*"})
	resolver, err := NewPrivateCredentialResolver(config, nil)
	require.NoError(t, err)
	conn := runnerCredentialConnection("username", "password")
	action := types.Attributes{BundleID: "com.datadoghq.mongodb", Name: "find"}
	credentials, err := resolver.ResolveCredentials(context.Background(), credentialTask(conn, action))
	require.NoError(t, err)
	require.Len(t, credentials.Tokens, 2)

	for _, policy := range []any{[]string{}, []string{"com.datadoghq.http.*"}, nil, "invalid-secret-policy"} {
		setPolicy(policy)
		credentials, err = resolver.ResolveCredentials(context.Background(), credentialTask(conn, action))
		require.Error(t, err)
		assert.Nil(t, credentials) // Even the unrestricted username must not escape.
		assert.NotContains(t, err.Error(), "secret-value")
		assert.NotContains(t, err.Error(), "invalid-secret-policy")
	}
}

func TestRunnerCredentialHTTPDomains(t *testing.T) {
	for _, test := range []struct {
		name, domains, bundle, action, target, testPath string
		allowed                                         bool
	}{
		{name: "allowed", domains: "[api.example.com]", bundle: "com.datadoghq.http", action: "request", target: "https://api.example.com/path", allowed: true},
		{name: "other domain", domains: "[api.example.com]", bundle: "com.datadoghq.http", action: "request", target: "https://other.example.com"},
		{name: "unicode host dialed as another domain", domains: "[api.example.com]", bundle: "com.datadoghq.http", action: "request", target: "https://ap\u0130.example.com"},
		{name: "wildcard", domains: "['*.example.com']", bundle: "com.datadoghq.http", action: "request", target: "https://api.example.com", allowed: true},
		{name: "empty denies", domains: "[]", bundle: "com.datadoghq.http", action: "request", target: "https://api.example.com"},
		{name: "non http denied", domains: "[api.example.com]", bundle: "com.datadoghq.mongodb", action: "find", target: "https://api.example.com"},
		{name: "unknown http action", domains: "[api.example.com]", bundle: "com.datadoghq.http", action: "unknown", target: "https://api.example.com"},
		{name: "missing url", domains: "[api.example.com]", bundle: "com.datadoghq.http", action: "request"},
		{name: "invalid url", domains: "[api.example.com]", bundle: "com.datadoghq.http", action: "request", target: "https://api.example.com/%invalid-secret"},
		{name: "checksum", domains: "[api.example.com]", bundle: "com.datadoghq.http", action: "getChecksumFromURL", target: "https://api.example.com", allowed: true},
		{name: "test connection", domains: "[api.example.com]", bundle: "com.datadoghq.http", action: "testConnection", target: "https://ignored.example.net", testPath: "/health", allowed: true},
		{name: "absolute test path denied", domains: "[api.example.com]", bundle: "com.datadoghq.http", action: "testConnection", testPath: "https://evil.test/secret-value"},
		{name: "scheme relative test path denied", domains: "[api.example.com]", bundle: "com.datadoghq.http", action: "testConnection", testPath: "//evil.test/secret-value"},
	} {
		t.Run(test.name, func(t *testing.T) {
			config := configmock.NewFromYAML(t, "private_action_runner:\n  credentials:\n    values:\n      password:\n        value: secret-value\n        allowed_http_domains: "+test.domains+"\n")
			resolver, err := NewPrivateCredentialResolver(config, nil)
			require.NoError(t, err)
			conn := runnerCredentialConnection("password")
			if test.testPath != "" {
				for _, token := range []struct {
					segments []string
					value    string
				}{
					{[]string{"base_url"}, "https://api.example.com"},
					{[]string{"testing", "path"}, test.testPath},
				} {
					conn.TokensV2 = append(conn.TokensV2, &privateactionspb.ConnectionTokenV2{
						NameSegments: token.segments,
						Source:       &privateactionspb.ConnectionTokenV2_PlainText_{PlainText: &privateactionspb.ConnectionTokenV2_PlainText{Value: token.value}},
					})
				}
			}
			credentials, err := resolver.ResolveCredentials(context.Background(), credentialTask(conn, types.Attributes{BundleID: test.bundle, Name: test.action, Inputs: map[string]interface{}{"url": test.target}}))
			if test.allowed {
				require.NoError(t, err)
				require.Len(t, credentials.Tokens, 1)
				assert.Equal(t, "secret-value", credentials.Tokens[0].Value)
			} else {
				require.Error(t, err)
				assert.Nil(t, credentials)
				assert.NotContains(t, err.Error(), "secret-value")
				assert.NotContains(t, err.Error(), "invalid-secret")
			}
		})
	}
}

func TestRunnerCredentialInvalidDomainPolicies(t *testing.T) {
	for _, policy := range []string{"null", "api.example.com", "{}", "[null]", "[42]", "['https://api.example.com']", "['api.example.com:443']", "['*']"} {
		t.Run(policy, func(t *testing.T) {
			config := configmock.NewFromYAML(t, "private_action_runner:\n  credentials:\n    values:\n      password:\n        value: secret-value\n        allowed_http_domains: "+policy+"\n")
			resolver, err := NewPrivateCredentialResolver(config, nil)
			require.Error(t, err)
			assert.Nil(t, resolver)
			assert.NotContains(t, err.Error(), "secret-value")
		})
	}
}

func TestRunnerCredentialHTTPDomainsRequireEveryCredential(t *testing.T) {
	config := configmock.New(t)
	config.Set(par.CredentialsValues, map[string]any{
		"username": map[string]any{"value": "user-value", "allowed_http_domains": []string{"*.example.com"}},
		"password": map[string]any{"value": "secret-value", "allowed_http_domains": []string{"api.example.com"}},
	}, model.SourceFile)
	resolver, err := NewPrivateCredentialResolver(config, nil)
	require.NoError(t, err)
	conn := runnerCredentialConnection("username", "password")
	action := types.Attributes{BundleID: "com.datadoghq.http", Name: "request", Inputs: map[string]interface{}{"url": "https://api.example.com"}}
	credentials, err := resolver.ResolveCredentials(context.Background(), credentialTask(conn, action))
	require.NoError(t, err)
	require.Len(t, credentials.Tokens, 2)

	// Matching one credential's domain list cannot authorize the other one.
	action.Inputs["url"] = "https://other.example.com"
	credentials, err = resolver.ResolveCredentials(context.Background(), credentialTask(conn, action))
	require.ErrorContains(t, err, "request domain is not allowed")
	assert.Nil(t, credentials)
	assert.NotContains(t, err.Error(), "secret-value")
}

func TestResolveCredentialsRejectsTokensWithoutName(t *testing.T) {
	named := &privateactionspb.ConnectionToken{
		NameSegments: []string{"root_tokens", "token"},
		TokenValue: &privateactionspb.ConnectionToken_PlainText_{
			PlainText: &privateactionspb.ConnectionToken_PlainText{Value: "plain-value"},
		},
	}
	unnamed := &privateactionspb.ConnectionToken{
		TokenValue: &privateactionspb.ConnectionToken_PlainText_{
			PlainText: &privateactionspb.ConnectionToken_PlainText{Value: "plain-value"},
		},
	}
	tokensV2 := []*privateactionspb.ConnectionTokenV2{{
		NameSegments: []string{"root_tokens", "token"},
		Source: &privateactionspb.ConnectionTokenV2_PlainText_{
			PlainText: &privateactionspb.ConnectionTokenV2_PlainText{Value: "plain-value"},
		},
	}}
	credentialTypes := []privateactionspb.CredentialsType{
		privateactionspb.CredentialsType_TOKEN_AUTH,
		privateactionspb.CredentialsType_BASIC_AUTH,
		privateactionspb.CredentialsType_CONNECTION_TOKENS_V2,
	}
	invalidTokens := map[string]*privateactionspb.ConnectionToken{
		"no name segments": unnamed,
		"nil token":        nil,
	}

	resolver, err := NewPrivateCredentialResolver(nil, nil)
	require.NoError(t, err)
	for _, credentialsType := range credentialTypes {
		for _, withV2 := range []bool{false, true} {
			for name, invalid := range invalidTokens {
				t.Run(fmt.Sprintf("%s/v2=%t/%s", credentialsType, withV2, name), func(t *testing.T) {
					conn := &privateactionspb.ConnectionInfo{
						CredentialsType: credentialsType,
						Tokens:          []*privateactionspb.ConnectionToken{named, invalid},
					}
					if withV2 {
						conn.TokensV2 = tokensV2
					}
					var credentials *privateconnection.PrivateCredentials
					var resolveErr error
					require.NotPanics(t, func() {
						credentials, resolveErr = resolver.ResolveCredentials(context.Background(), credentialTask(conn, types.Attributes{}))
					})
					require.ErrorContains(t, resolveErr, "connection token and its name must not be empty")
					assert.Nil(t, credentials)
				})
			}
		}
	}
}

func TestResolveCredentialsTokenAuthPlainText(t *testing.T) {
	resolver, err := NewPrivateCredentialResolver(nil, nil)
	require.NoError(t, err)
	conn := &privateactionspb.ConnectionInfo{
		CredentialsType: privateactionspb.CredentialsType_TOKEN_AUTH,
		Tokens: []*privateactionspb.ConnectionToken{
			privateconnection.NewPlainTextToken([]string{"root_tokens", "token"}, "plain-value"),
			privateconnection.NewPlainTextToken([]string{"headers", "X-Key"}, "header-value"),
		},
	}

	credentials, err := resolver.ResolveCredentials(context.Background(), credentialTask(conn, types.Attributes{}))
	require.NoError(t, err)
	require.Len(t, credentials.Tokens, 1)
	assert.Equal(t, "token", credentials.Tokens[0].Name)
	assert.Equal(t, "plain-value", credentials.Tokens[0].Value)
	require.Len(t, credentials.HttpDetails.Headers, 1)
	assert.Equal(t, "X-Key", credentials.HttpDetails.Headers[0].Name)
	assert.Equal(t, "header-value", credentials.HttpDetails.Headers[0].Value)
}

// sealAuthorization seals value as wf-actions-server does, to a key stored as
// prepareEncryption would.
func sealAuthorization(t *testing.T, store *encryptioncontext.Store, contextID, value string) *privateactionspb.ConnectionTokenV2_Sealed {
	t.Helper()
	privateKey, err := hpke.DHKEM(ecdh.P256()).GenerateKey()
	require.NoError(t, err)
	store.Set(contextID, privateKey)
	// Same info bytes as libs/encryptioncontext.
	sealed, err := hpke.Seal(privateKey.PublicKey(), hpke.HKDFSHA256(), hpke.AES256GCM(), []byte("dd-par-per-task-secret-input"), []byte(value))
	require.NoError(t, err)
	return &privateactionspb.ConnectionTokenV2_Sealed{
		EncryptedValue:      base64.StdEncoding.EncodeToString(sealed),
		EncryptionContextId: contextID,
		KeyType:             encryptioncontext.KeyTypeHPKE,
	}
}

func sealedToken(segments []string, sealed *privateactionspb.ConnectionTokenV2_Sealed) *privateactionspb.ConnectionTokenV2 {
	return &privateactionspb.ConnectionTokenV2{NameSegments: segments, Source: &privateactionspb.ConnectionTokenV2_Sealed_{Sealed: sealed}}
}

func TestResolveUserOAuth2TokenConnection(t *testing.T) {
	baseURL := []*privateactionspb.ConnectionToken{privateconnection.NewPlainTextToken([]string{"base_url"}, "https://mcp.internal")}
	authorization := []string{"headers", "Authorization"}

	for _, test := range []struct {
		name     string
		tokens   []*privateactionspb.ConnectionToken
		tokensV2 func(*encryptioncontext.Store) []*privateactionspb.ConnectionTokenV2
		noStore  bool
		want     string
	}{
		{
			name:   "opens the sealed Authorization header",
			tokens: baseURL,
			tokensV2: func(store *encryptioncontext.Store) []*privateactionspb.ConnectionTokenV2 {
				return []*privateactionspb.ConnectionTokenV2{sealedToken(authorization, sealAuthorization(t, store, "ctx-1", "Bearer user-token"))}
			},
		},
		{
			name: "needs a base URL",
			tokensV2: func(store *encryptioncontext.Store) []*privateactionspb.ConnectionTokenV2 {
				return []*privateactionspb.ConnectionTokenV2{sealedToken(authorization, sealAuthorization(t, store, "ctx-1", "Bearer user-token"))}
			},
			want: "requires a base URL",
		},
		{name: "needs the sealed token", tokens: baseURL, want: "exactly one sealed headers/Authorization token"},
		{
			name:   "refuses a plain Authorization",
			tokens: baseURL,
			tokensV2: func(*encryptioncontext.Store) []*privateactionspb.ConnectionTokenV2 {
				return []*privateactionspb.ConnectionTokenV2{{NameSegments: authorization, Source: &privateactionspb.ConnectionTokenV2_PlainText_{PlainText: &privateactionspb.ConnectionTokenV2_PlainText{Value: "Bearer plain"}}}}
			},
			want: "exactly one sealed headers/Authorization token",
		},
		{
			name:   "refuses a sealed token under another name",
			tokens: baseURL,
			tokensV2: func(store *encryptioncontext.Store) []*privateactionspb.ConnectionTokenV2 {
				return []*privateactionspb.ConnectionTokenV2{sealedToken([]string{"headers", "X-Token"}, sealAuthorization(t, store, "ctx-1", "Bearer user-token"))}
			},
			want: "exactly one sealed headers/Authorization token",
		},
		{
			name:   "refuses a wrong encryption context",
			tokens: baseURL,
			tokensV2: func(store *encryptioncontext.Store) []*privateactionspb.ConnectionTokenV2 {
				sealed := sealAuthorization(t, store, "ctx-1", "Bearer user-token")
				sealed.EncryptionContextId = "ctx-2"
				return []*privateactionspb.ConnectionTokenV2{sealedToken(authorization, sealed)}
			},
			want: "failed to open the sealed Authorization header",
		},
		{
			name:    "refuses without an encryption store",
			tokens:  baseURL,
			noStore: true,
			tokensV2: func(store *encryptioncontext.Store) []*privateactionspb.ConnectionTokenV2 {
				return []*privateactionspb.ConnectionTokenV2{sealedToken(authorization, sealAuthorization(t, store, "ctx-1", "Bearer user-token"))}
			},
			want: "not supported by this runner",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			store := encryptioncontext.NewStore()
			resolverStore := store
			if test.noStore {
				resolverStore = nil
			}
			resolver, err := NewPrivateCredentialResolver(nil, resolverStore)
			require.NoError(t, err)
			conn := &privateactionspb.ConnectionInfo{CredentialsType: privateactionspb.CredentialsType_OAUTH2_USER_TOKEN, Tokens: test.tokens}
			if test.tokensV2 != nil {
				conn.TokensV2 = test.tokensV2(store)
			}

			credentials, err := resolver.ResolveCredentials(context.Background(), credentialTask(conn, types.Attributes{}))
			if test.want != "" {
				require.ErrorContains(t, err, test.want)
				assert.Nil(t, credentials)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, privateconnection.UserOAuth2TokenAuthType, credentials.Type)
			assert.Equal(t, "Bearer user-token", credentials.Authorization)
			assert.Empty(t, credentials.Tokens, "the token must not be readable by templates")
			assert.Equal(t, "https://mcp.internal", credentials.HttpDetails.BaseURL)

			// The key is single use: the same task can't be resolved twice.
			_, err = resolver.ResolveCredentials(context.Background(), credentialTask(conn, types.Attributes{}))
			require.ErrorContains(t, err, "failed to open the sealed Authorization header")
		})
	}
}

func TestResolveSealedTokenOnlyForUserOAuth2(t *testing.T) {
	store := encryptioncontext.NewStore()
	resolver, err := NewPrivateCredentialResolver(nil, store)
	require.NoError(t, err)
	for _, credentialsType := range []privateactionspb.CredentialsType{privateactionspb.CredentialsType_CONNECTION_TOKENS_V2, privateactionspb.CredentialsType_BASIC_AUTH} {
		conn := &privateactionspb.ConnectionInfo{
			CredentialsType: credentialsType,
			TokensV2:        []*privateactionspb.ConnectionTokenV2{sealedToken([]string{"headers", "Authorization"}, sealAuthorization(t, store, "ctx-"+credentialsType.String(), "Bearer user-token"))},
		}
		_, err := resolver.ResolveCredentials(context.Background(), credentialTask(conn, types.Attributes{}))
		require.ErrorContains(t, err, "unsupported source", credentialsType.String())
	}
}

func credentialTask(conn *privateactionspb.ConnectionInfo, attributes types.Attributes) *types.Task {
	attributes.ConnectionInfo = conn
	task := &types.Task{}
	task.Data.Attributes = &attributes
	return task
}
