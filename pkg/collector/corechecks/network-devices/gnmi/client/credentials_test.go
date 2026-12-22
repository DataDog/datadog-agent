// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package client

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPassCredMetadata(t *testing.T) {
	cred := newPassCred(InlineCredentials{Username: "admin", Password: "admin123"}, false)
	md, err := cred.GetRequestMetadata(context.Background())
	require.NoError(t, err)

	assert.Equal(t, "admin", md["username"])
	assert.Equal(t, "admin123", md["password"])
	_, hasAuthorization := md["authorization"]
	assert.False(t, hasAuthorization, "credentials are sent only as gNMI metadata")
	assert.False(t, cred.RequireTransportSecurity())
}

func TestInlineCredentialsRedactPassword(t *testing.T) {
	cred := InlineCredentials{Username: "admin", Password: "admin123"}
	assert.NotContains(t, cred.String(), "admin123")
	assert.NotContains(t, fmt.Sprintf("%v %+v %#v", cred, cred, cred), "admin123")
}

type failingCredentials struct{}

func (failingCredentials) Credentials(context.Context) (string, string, error) {
	return "", "", errors.New("vault unavailable")
}

func TestPassCredPropagatesProviderError(t *testing.T) {
	_, err := newPassCred(failingCredentials{}, true).GetRequestMetadata(context.Background())
	require.ErrorContains(t, err, "vault unavailable")
}

func TestTransportConfig(t *testing.T) {
	assert.Equal(t, TransportInsecure, TransportConfig{}.mode())
	assert.Equal(t, TransportTLS, TransportConfig{UseTLS: true}.mode())
}
