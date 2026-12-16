// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build test && (linux || darwin)

package resolver

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/fx"

	"github.com/DataDog/datadog-agent/comp/core/config"
	delegatedauthnoop "github.com/DataDog/datadog-agent/comp/core/delegatedauth/fx-noop"
	schemanoop "github.com/DataDog/datadog-agent/comp/core/schema/fx-noop"
	secrets "github.com/DataDog/datadog-agent/comp/core/secrets/def"
	secretsfx "github.com/DataDog/datadog-agent/comp/core/secrets/fx"
	telemetrymock "github.com/DataDog/datadog-agent/comp/core/telemetry/mock"
	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/types"
	privateactionspb "github.com/DataDog/datadog-agent/pkg/proto/pbgo/privateactionrunner/privateactions"
	"github.com/DataDog/datadog-agent/pkg/util/fxutil"
)

// Keep the real secret resolver, config loader and credential resolver wired
// together. The shell backend serves a test-owned response file so rotation is
// synchronous and does not require an external secret store.
func TestRunnerCredentialSecretRefresh(t *testing.T) {
	for _, env := range os.Environ() {
		key, _, _ := strings.Cut(env, "=")
		if strings.HasPrefix(key, "DD_") {
			t.Setenv(key, "")
			require.NoError(t, os.Unsetenv(key))
		}
	}
	configmock.InitAgentConfigs(t)
	dir := t.TempDir()
	backend := filepath.Join(dir, "backend.sh")
	responseFile := filepath.Join(dir, "response.json")
	require.NoError(t, os.WriteFile(backend, []byte("#!/bin/sh\nexec cat \"$1\"\n"), 0o700))
	writeResponse := func(value string) {
		t.Helper()
		response := fmt.Sprintf(`{"token":{"value":%q}}`, value)
		require.NoError(t, os.WriteFile(responseFile, []byte(response), 0o600))
	}
	writeResponse("original")
	conf := fmt.Sprintf(`secret_backend_command: %q
secret_backend_arguments: [%q]
run_path: %q
private_action_runner:
  credentials:
    values:
      token:
        value: ENC[token]
        allowed_actions: [com.datadoghq.http.request]
        allowed_http_domains: [api.example.com]
`, backend, responseFile, dir)
	params := config.NewParams("", config.WithFleetPoliciesDirPath(filepath.Join(dir, "fleet")))
	params.ConfFilePath = filepath.Join(dir, "datadog.yaml")
	require.NoError(t, os.WriteFile(params.ConfFilePath, []byte(conf), 0o600))
	deps := fxutil.Test[struct {
		fx.In
		Config  config.Component
		Secrets secrets.Component
	}](t,
		config.Module(),
		fx.Supply(params),
		secretsfx.Module(),
		// Schema validation, delegated auth and telemetry are outside the
		// secret-refresh boundary.
		schemanoop.Module(),
		delegatedauthnoop.Module(),
		telemetrymock.Module(),
	)
	resolver, err := NewPrivateCredentialResolver(deps.Config, nil)
	require.NoError(t, err)
	conn := &privateactionspb.ConnectionInfo{
		CredentialsType: privateactionspb.CredentialsType_CONNECTION_TOKENS_V2,
		TokensV2: []*privateactionspb.ConnectionTokenV2{{
			NameSegments: []string{"root_tokens", "token"},
			Source: &privateactionspb.ConnectionTokenV2_RunnerCredential_{
				RunnerCredential: &privateactionspb.ConnectionTokenV2_RunnerCredential{Key: "token"},
			},
		}},
	}
	task := credentialTask(conn, types.Attributes{
		BundleID: "com.datadoghq.http",
		Name:     "request",
		Inputs:   map[string]interface{}{"url": "https://api.example.com/resource"},
	})
	assertValue := func(expected string) {
		t.Helper()
		credentials, err := resolver.ResolveCredentials(context.Background(), task)
		require.NoError(t, err)
		require.Len(t, credentials.Tokens, 1)
		require.Equal(t, expected, credentials.Tokens[0].Value)
	}
	assertValue("original")
	writeResponse("rotated")
	_, err = deps.Secrets.RefreshNow()
	require.NoError(t, err)
	assertValue("rotated")

	// Access restrictions still apply after rotation.
	task.Data.Attributes.Inputs["url"] = "https://other.example.com/resource"
	credentials, err := resolver.ResolveCredentials(context.Background(), task)
	require.ErrorContains(t, err, "request domain is not allowed")
	require.Nil(t, credentials)
}
