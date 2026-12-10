// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package gnmiimpl

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	secretsmock "github.com/DataDog/datadog-agent/comp/core/secrets/mock"
)

func TestSecretCredentials(t *testing.T) {
	resolver := secretsmock.New(t)
	resolver.SetSecrets(map[string]string{"router1_pw": "s3cret"})
	comp := &component{secrets: resolver}

	creds := comp.SecretCredentials("admin", "router1_pw")
	username, password, err := creds.Credentials(context.Background())
	require.NoError(t, err)
	assert.Equal(t, "admin", username)
	assert.Equal(t, "s3cret", password)

	// A refreshed secret is returned on the next call.
	resolver.SetSecrets(map[string]string{"router1_pw": "rotated"})
	_, password, err = creds.Credentials(context.Background())
	require.NoError(t, err)
	assert.Equal(t, "rotated", password)
}

func TestSecretCredentialsUnknownSecret(t *testing.T) {
	resolver := secretsmock.New(t)
	resolver.SetSecrets(map[string]string{})
	comp := &component{secrets: resolver}

	_, _, err := comp.SecretCredentials("admin", "missing").Credentials(context.Background())
	require.Error(t, err)
}

func TestSecretCredentialsNoComponent(t *testing.T) {
	comp := &component{}

	_, _, err := comp.SecretCredentials("admin", "x").Credentials(context.Background())
	require.Error(t, err)
}

func TestSecretCredentialsNeverFormatsPassword(t *testing.T) {
	resolver := secretsmock.New(t)
	resolver.SetSecrets(map[string]string{"pw": "s3cret"})
	comp := &component{secrets: resolver}

	creds := comp.SecretCredentials("admin", "pw")
	_, _, err := creds.Credentials(context.Background())
	require.NoError(t, err)

	assert.NotContains(t, fmt.Sprintf("%v %+v %#v", creds, creds, creds), "s3cret")
}
