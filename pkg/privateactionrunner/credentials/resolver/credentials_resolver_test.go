// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package resolver

import (
	"context"
	"crypto/hpke"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	"github.com/DataDog/datadog-agent/pkg/config/model"
	par "github.com/DataDog/datadog-agent/pkg/privateactionrunner"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/libs/privateconnection"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/libs/runnerkey"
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

func TestResolveCredentialsFromFiles(t *testing.T) {
	dir := t.TempDir()
	tokenFile := writeCredentialsFile(t, dir, "token.json", `{"auth_type":"Token Auth","credentials":[{"tokenName":"token","tokenValue":"token-from-file"}]}`)
	basicFile := writeCredentialsFile(t, dir, "basic.json", `{"auth_type":"Basic Auth","credentials":[{"username":"user-1","password":"password-from-file"}]}`)
	yamlFile := writeCredentialsFile(t, dir, "config.yaml", "key: yaml-from-file\n")
	resolver, err := NewPrivateCredentialResolver(nil, nil)
	require.NoError(t, err)

	credentials, err := resolver.ResolveCredentials(context.Background(), credentialTask(tokenAuthConnection(
		privateconnection.NewFileSecretToken([]string{"root_tokens", "token"}, tokenFile),
		privateconnection.NewYamlFileToken([]string{"root_tokens", "config"}, yamlFile),
	), types.Attributes{}))
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"token": "token-from-file", "config": "key: yaml-from-file\n"}, credentials.AsTokenMap())

	credentials, err = resolver.ResolveCredentials(context.Background(), credentialTask(basicAuthConnection(basicFile), types.Attributes{}))
	require.NoError(t, err)
	username, password, err := credentials.GetUsernamePasswordBasicAuth()
	require.NoError(t, err)
	assert.Equal(t, "user-1", username)
	assert.Equal(t, "password-from-file", password)
}

func TestResolveCredentialsFileErrorsDoNotDescribeFile(t *testing.T) {
	dir := t.TempDir()
	readFailures := map[string]string{
		"missing":   filepath.Join(dir, "missing.json"),
		"directory": t.TempDir(),
		"empty":     writeCredentialsFile(t, dir, "empty.json", ""),
		"too large": writeCredentialsFile(t, dir, "large.json", strings.Repeat("x", maxCredentialsFileSize+1)),
	}
	contentFailures := map[string]string{
		"not json":         writeCredentialsFile(t, dir, "plain.txt", "qfile-content-value"),
		"unknown type":     writeCredentialsFile(t, dir, "other.json", `{"auth_type":"file-content-value"}`),
		"missing type":     writeCredentialsFile(t, dir, "object.json", `{"name":"file-content-value"}`),
		"null":             writeCredentialsFile(t, dir, "null.json", "null"),
		"top-level string": writeCredentialsFile(t, dir, "string.json", `"file-content-value"`),
	}
	resolver, err := NewPrivateCredentialResolver(nil, nil)
	require.NoError(t, err)

	assertFileError := func(t *testing.T, path string, conn *privateactionspb.ConnectionInfo) {
		var credentials *privateconnection.PrivateCredentials
		var resolveErr error
		require.NotPanics(t, func() {
			credentials, resolveErr = resolver.ResolveCredentials(context.Background(), credentialTask(conn, types.Attributes{}))
		})
		assert.Nil(t, credentials)
		require.ErrorIs(t, resolveErr, errCredentialsFile)
		assert.Equal(t, errCredentialsFile.Error(), resolveErr.Error())
		assert.NotContains(t, resolveErr.Error(), path)
		assert.NotContains(t, resolveErr.Error(), "file-content-value")
	}

	fileSecretFailures := maps.Clone(readFailures)
	maps.Copy(fileSecretFailures, contentFailures)
	for name, path := range fileSecretFailures {
		t.Run("file secret "+name, func(t *testing.T) {
			assertFileError(t, path, tokenAuthConnection(privateconnection.NewFileSecretToken([]string{"root_tokens", "token"}, path)))
		})
		t.Run("basic auth "+name, func(t *testing.T) {
			assertFileError(t, path, basicAuthConnection(path))
		})
	}
	// YAML file tokens accept any non-empty content, so only read failures apply.
	for name, path := range readFailures {
		t.Run("yaml file "+name, func(t *testing.T) {
			assertFileError(t, path, tokenAuthConnection(privateconnection.NewYamlFileToken([]string{"root_tokens", "config"}, path)))
		})
	}
}

func writeCredentialsFile(t *testing.T, dir, name, content string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	return path
}

func tokenAuthConnection(tokens ...*privateactionspb.ConnectionToken) *privateactionspb.ConnectionInfo {
	return &privateactionspb.ConnectionInfo{CredentialsType: privateactionspb.CredentialsType_TOKEN_AUTH, Tokens: tokens}
}

func basicAuthConnection(passwordPath string) *privateactionspb.ConnectionInfo {
	return &privateactionspb.ConnectionInfo{
		CredentialsType: privateactionspb.CredentialsType_BASIC_AUTH,
		Tokens: []*privateactionspb.ConnectionToken{
			privateconnection.NewPlainTextToken([]string{"root_tokens", privateconnection.UsernameTokenName}, "user-1"),
			privateconnection.NewFileSecretToken([]string{"root_tokens", privateconnection.PasswordTokenName}, passwordPath),
		},
	}
}

func credentialTask(conn *privateactionspb.ConnectionInfo, attributes types.Attributes) *types.Task {
	attributes.ConnectionInfo = conn
	task := &types.Task{}
	task.Data.Attributes = &attributes
	return task
}

func sealedConnection(sealed *privateactionspb.ConnectionTokenV2_Sealed) *privateactionspb.ConnectionInfo {
	return &privateactionspb.ConnectionInfo{
		CredentialsType: privateactionspb.CredentialsType_CONNECTION_TOKENS_V2,
		TokensV2: []*privateactionspb.ConnectionTokenV2{{
			NameSegments: []string{"root_tokens", "access_token"},
			Source:       &privateactionspb.ConnectionTokenV2_Sealed_{Sealed: sealed},
		}},
	}
}

func sealToRunnerKey(t *testing.T, key *runnerkey.Key, plaintext string) []byte {
	t.Helper()
	sealed, err := hpke.Seal(key.HPKEPrivateKey().PublicKey(), hpke.HKDFSHA256(), hpke.AES256GCM(), runnerkey.HPKEInfo, []byte(plaintext))
	require.NoError(t, err)
	return sealed
}

func TestResolveConnectionTokensV2FromSealed(t *testing.T) {
	key, err := runnerkey.Generate()
	require.NoError(t, err)
	resolver, err := NewPrivateCredentialResolver(nil, runnerkey.NewKeyring(key, nil))
	require.NoError(t, err)
	conn := sealedConnection(&privateactionspb.ConnectionTokenV2_Sealed{
		EncryptedValue: sealToRunnerKey(t, key, "sealed-access-token"),
		KeyId:          key.ID(),
		KeyType:        privateactionspb.ConnectionTokenV2_Sealed_RUNNER_ENCRYPTION_KEY,
	})

	credentials, err := resolver.ResolveCredentials(context.Background(), credentialTask(conn, types.Attributes{}))
	require.NoError(t, err)
	require.Len(t, credentials.Tokens, 1)
	assert.Equal(t, "access_token", credentials.Tokens[0].Name)
	assert.Equal(t, "sealed-access-token", credentials.Tokens[0].Value)
}

func TestResolveConnectionTokensV2RejectsInvalidSealed(t *testing.T) {
	key, err := runnerkey.Generate()
	require.NoError(t, err)
	otherKey, err := runnerkey.Generate()
	require.NoError(t, err)
	keyring := runnerkey.NewKeyring(key, nil)
	ciphertext := sealToRunnerKey(t, key, "sealed-access-token")
	tampered := append([]byte(nil), ciphertext...)
	tampered[len(tampered)-1] ^= 0xff

	tests := []struct {
		name    string
		keyring *runnerkey.Keyring
		sealed  *privateactionspb.ConnectionTokenV2_Sealed
		err     string
	}{
		{
			name:    "unspecified key type",
			keyring: keyring,
			sealed: &privateactionspb.ConnectionTokenV2_Sealed{
				EncryptedValue: ciphertext,
				KeyId:          key.ID(),
			},
			err: "unsupported sealed key type",
		},
		{
			name:    "unknown key type",
			keyring: keyring,
			sealed: &privateactionspb.ConnectionTokenV2_Sealed{
				EncryptedValue: ciphertext,
				KeyId:          key.ID(),
				KeyType:        privateactionspb.ConnectionTokenV2_Sealed_KeyType(42),
			},
			err: "unsupported sealed key type",
		},
		{
			name:    "unknown key ID",
			keyring: keyring,
			sealed: &privateactionspb.ConnectionTokenV2_Sealed{
				EncryptedValue: sealToRunnerKey(t, otherKey, "sealed-access-token"),
				KeyId:          otherKey.ID(),
				KeyType:        privateactionspb.ConnectionTokenV2_Sealed_RUNNER_ENCRYPTION_KEY,
			},
			err: "but this runner holds key",
		},
		{
			name:    "nil keyring",
			keyring: nil,
			sealed: &privateactionspb.ConnectionTokenV2_Sealed{
				EncryptedValue: ciphertext,
				KeyId:          key.ID(),
				KeyType:        privateactionspb.ConnectionTokenV2_Sealed_RUNNER_ENCRYPTION_KEY,
			},
			err: "this runner has no encryption key",
		},
		{
			name:    "tampered ciphertext",
			keyring: keyring,
			sealed: &privateactionspb.ConnectionTokenV2_Sealed{
				EncryptedValue: tampered,
				KeyId:          key.ID(),
				KeyType:        privateactionspb.ConnectionTokenV2_Sealed_RUNNER_ENCRYPTION_KEY,
			},
			err: "failed to open secret",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			resolver, err := NewPrivateCredentialResolver(nil, test.keyring)
			require.NoError(t, err)

			credentials, err := resolver.ResolveCredentials(context.Background(), credentialTask(sealedConnection(test.sealed), types.Attributes{}))
			require.ErrorContains(t, err, test.err)
			assert.Contains(t, err.Error(), "access_token")
			assert.NotContains(t, err.Error(), "sealed-access-token")
			assert.Nil(t, credentials)
		})
	}
}

func TestCredentialFileErrors(t *testing.T) {
	writeFile := func(t *testing.T, data []byte, mode os.FileMode) string {
		t.Helper()
		path := filepath.Join(t.TempDir(), "sensitive-name.json")
		require.NoError(t, os.WriteFile(path, data, 0o600))
		require.NoError(t, os.Chmod(path, mode))
		t.Cleanup(func() { _ = os.Chmod(path, 0o600) })
		return path
	}
	var skipPermission string
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		skipPermission = "file permissions are not enforced here"
	}

	tests := []struct {
		name string
		skip string
		path func(t *testing.T) string
	}{
		{name: "empty path", path: func(*testing.T) string { return "" }},
		{name: "not found", path: func(t *testing.T) string { return filepath.Join(t.TempDir(), "sensitive-name.json") }},
		{name: "permission denied", skip: skipPermission, path: func(t *testing.T) string { return writeFile(t, []byte("{}"), 0) }},
		{name: "empty file", path: func(t *testing.T) string { return writeFile(t, nil, 0o600) }},
		{name: "too large", path: func(t *testing.T) string { return writeFile(t, make([]byte, maxCredentialsFileSize+1), 0o600) }},
	}
	tokenKinds := []struct {
		name  string
		token func(path string) *privateactionspb.ConnectionToken
	}{
		{name: "file secret", token: func(path string) *privateactionspb.ConnectionToken {
			return privateconnection.NewFileSecretToken([]string{privateconnection.RootTokenGroupName, "token"}, path)
		}},
		{name: "yaml file", token: func(path string) *privateactionspb.ConnectionToken {
			return privateconnection.NewYamlFileToken([]string{privateconnection.RootTokenGroupName, "token"}, path)
		}},
	}

	resolver, err := NewPrivateCredentialResolver(nil, nil)
	require.NoError(t, err)
	for _, tt := range tests {
		for _, kind := range tokenKinds {
			t.Run(tt.name+"/"+kind.name, func(t *testing.T) {
				if tt.skip != "" {
					t.Skip(tt.skip)
				}
				_, err := resolver.ResolveCredentials(context.Background(), credentialTask(tokenAuthConnection(kind.token(tt.path(t))), types.Attributes{}))
				require.EqualError(t, err, errCredentialsFile.Error())
			})
		}
	}
}

func TestCredentialFileContentIsNotLeakedInErrors(t *testing.T) {
	const secret = "sensitive-marker"
	tests := []struct {
		name     string
		contents string
	}{
		{name: "invalid JSON", contents: secret},
		{name: "truncated JSON", contents: `{"auth_type":"Token Auth","credentials":["` + secret + `"`},
		{name: "unsupported auth_type", contents: `{"auth_type":"` + secret + `","credentials":[]}`},
	}

	resolver, err := NewPrivateCredentialResolver(nil, nil)
	require.NoError(t, err)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "credentials.json")
			require.NoError(t, os.WriteFile(path, []byte(tt.contents), 0o600))
			token := privateconnection.NewFileSecretToken([]string{privateconnection.RootTokenGroupName, "token"}, path)

			_, err := resolver.ResolveCredentials(context.Background(), credentialTask(tokenAuthConnection(token), types.Attributes{}))

			require.EqualError(t, err, errCredentialsFile.Error())
		})
	}
}
