// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package common

import (
	"testing"

	"github.com/stretchr/testify/assert"

	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
)

const (
	testEnvAPIKey        = "0123456789abcdef0123456789abcdef"
	testEnvSessionCookie = "c0ffee-cafe-1234-abcd-0123456789"
)

func TestFilterEnvironment(t *testing.T) {
	cfg := configmock.New(t)

	env := map[string]string{
		// Bound to a setting of the configuration
		"DD_SITE":     "datadoghq.eu",
		"DD_HOSTNAME": "my-host",
		// Not bound to a setting, but kept
		"HTTPS_PROXY": "http://proxy:3128",
		"https_proxy": "http://proxy:3128",
		"GOMEMLIMIT":  "400MiB",
		// Kept by name: the proxy, the path of the auth token, which the _AUTH_TOKEN rule would drop, and the pod
		"DD_PROXY_HTTP":           "http://proxy:3128",
		"DD_PROXY_HTTPS":          "http://proxy:3128",
		"DD_PROXY_NO_PROXY":       "localhost",
		"DD_AUTH_TOKEN_FILE_PATH": "/etc/datadog-agent/auth_token",
		"HOSTNAME":                "my-pod",
		// Only those names: a longer one with _AUTH_TOKEN is dropped
		"MY_AUTH_TOKEN_FILE_PATH": "/etc/token",
		// Bound to a sensitive setting of the schema, without _KEY nor _AUTH_TOKEN in the name
		"DD_APM_ADDITIONAL_ENDPOINTS": `{"https://example.com": ["` + testEnvAPIKey + `"]}`,
		// Credentials by their name
		"DD_API_KEY":                  testEnvAPIKey,
		"DD_CLUSTER_AGENT_AUTH_TOKEN": "token",
		// Unknown: it could hold anything
		"SESSION_COOKIE": testEnvSessionCookie,
		"MY_DB_PASSWORD": "hunter2",
		"PATH":           "/usr/bin",
	}

	assert.Equal(t, map[string]string{
		"DD_SITE":                 "datadoghq.eu",
		"DD_HOSTNAME":             "my-host",
		"HTTPS_PROXY":             "http://proxy:3128",
		"https_proxy":             "http://proxy:3128",
		"GOMEMLIMIT":              "400MiB",
		"DD_PROXY_HTTP":           "http://proxy:3128",
		"DD_PROXY_HTTPS":          "http://proxy:3128",
		"DD_PROXY_NO_PROXY":       "localhost",
		"DD_AUTH_TOKEN_FILE_PATH": "/etc/datadog-agent/auth_token",
		"HOSTNAME":                "my-pod",
	}, FilterEnvironment(env, cfg))
}
