// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"os"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDependents(t *testing.T) {
	var resources []map[string]any
	require.NoError(t, json.Unmarshal([]byte(`[
		{"urn": "vm"},
		{"urn": "kind-create", "dependencies": ["vm"]},
		{"urn": "kubeconfig", "dependencies": ["kind-create"]},
		{"urn": "k8s-provider", "propertyDependencies": {"kubeconfig": ["kubeconfig"]}},
		{"urn": "helm-release", "provider": "k8s-provider::1234"},
		{"urn": "helm-child", "parent": "helm-release"},
		{"urn": "fakeintake-service"}
	]`), &resources))

	dropped := dependents(resources, map[string]bool{"kind-create": true, "kubeconfig": true})

	// What ran in the kind cluster goes with the commands; the VM and fakeintake stay to be refreshed or updated.
	var urns []string
	for urn := range dropped {
		urns = append(urns, urn)
	}
	slices.Sort(urns)
	assert.Equal(t, []string{"helm-child", "helm-release", "k8s-provider", "kind-create", "kubeconfig"}, urns)
}

func TestIndexBeforeMain(t *testing.T) {
	for _, tc := range []struct {
		name        string
		order, want []string
		moved       bool
	}{
		{"missing from the order", []string{"a", "main", "b"}, []string{"a", "staging-lite", "main", "b"}, true},
		{"after main", []string{"main", "staging-lite"}, []string{"staging-lite", "main"}, true},
		{"already before main", []string{"staging-lite", "a", "main"}, []string{"staging-lite", "a", "main"}, false},
		{"no main", []string{"a"}, []string{"a"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, moved := indexBeforeMain(tc.order, "staging-lite")
			assert.Equal(t, tc.want, got)
			assert.Equal(t, tc.moved, moved)
		})
	}
}

func TestDecodeECRToken(t *testing.T) {
	user, password, err := decodeECRToken(base64.StdEncoding.EncodeToString([]byte("AWS:secret:with:colons")))
	require.NoError(t, err)
	assert.Equal(t, "AWS", user)
	assert.Equal(t, "secret:with:colons", password)

	_, _, err = decodeECRToken(base64.StdEncoding.EncodeToString([]byte("no-separator")))
	assert.Error(t, err)
	_, _, err = decodeECRToken("not base64!")
	assert.Error(t, err)
}

func TestSetImagePullCredentialsKeepsOtherRegistries(t *testing.T) {
	t.Setenv("E2E_IMAGE_PULL_REGISTRY", "example.com")
	t.Setenv("E2E_IMAGE_PULL_USERNAME", "me")
	t.Setenv("E2E_IMAGE_PULL_PASSWORD", "given")
	// No internal ECR image: no AWS call, and the given credential stays.
	require.NoError(t, setImagePullCredentials(context.Background(), "registry.datadoghq.com/agent:7.86.0"))
	assert.Equal(t, "given", os.Getenv("E2E_IMAGE_PULL_PASSWORD"))
}

func TestPullCredentialsFromEnv(t *testing.T) {
	t.Setenv("E2E_IMAGE_PULL_REGISTRY", "a.example,b.example")
	t.Setenv("E2E_IMAGE_PULL_USERNAME", "ua,ub")
	t.Setenv("E2E_IMAGE_PULL_PASSWORD", "pa,pb")
	assert.Equal(t, []pullCredential{{"a.example", "ua", "pa"}, {"b.example", "ub", "pb"}}, pullCredentialsFromEnv())
	// A credential of another registry doesn't count for the agent-sandbox ECR: it still needs a token.
	assert.True(t, usesRegistry([]string{agentSandboxECR + "/base:1"}, agentSandboxECR))
	assert.False(t, usesRegistry([]string{agentSandboxECR + "-other/base:1"}, agentSandboxECR))
}

func TestSetImagePullCredentialsPublicImages(t *testing.T) {
	t.Setenv("E2E_IMAGE_PULL_REGISTRY", "")
	t.Setenv("E2E_IMAGE_PULL_PASSWORD", "")
	// Public images need no token, and no AWS call.
	require.NoError(t, setImagePullCredentials(context.Background(), "registry.datadoghq.com/agent:7.86.0", ""))
	assert.Empty(t, os.Getenv("E2E_IMAGE_PULL_PASSWORD"))
}

func TestDashboardDefinition(t *testing.T) {
	b, err := json.Marshal(dashboardDefinition())
	require.NoError(t, err)
	var d struct {
		Title             string `json:"title"`
		TemplateVariables []struct {
			Name string `json:"name"`
		} `json:"template_variables"`
		Widgets []any `json:"widgets"`
	}
	require.NoError(t, json.Unmarshal(b, &d))
	assert.Equal(t, "Staging lite", d.Title)
	// The links filter on these variables (dddevLinks).
	assert.Len(t, d.TemplateVariables, 2)
	assert.Len(t, d.Widgets, 6)
}

func TestParseARN(t *testing.T) {
	assert.Equal(t, arnLocation{"376334461865", "us-east-1"}, parseARN("arn:aws:ec2:us-east-1:376334461865:instance/i-0abc"))
	assert.Equal(t, arnLocation{}, parseARN(""))
	assert.Equal(t, arnLocation{}, parseARN("i-0abc"))
}

func TestSingleLocation(t *testing.T) {
	sandbox := arnLocation{"376334461865", "us-east-1"}
	got, err := singleLocation(map[arnLocation]bool{sandbox: true})
	require.NoError(t, err)
	assert.Equal(t, sandbox, got)
	// Looking in the wrong account or region would see every instance as gone: never repair then.
	_, err = singleLocation(map[arnLocation]bool{sandbox: true, {"376334461865", "eu-west-1"}: true})
	assert.Error(t, err)
	// An instance without an ARN in the state can't be checked.
	_, err = singleLocation(map[arnLocation]bool{{}: true})
	assert.Error(t, err)
}
