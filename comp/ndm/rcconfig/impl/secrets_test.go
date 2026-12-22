// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package rcconfigimpl

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/providers/ndm/credentials"
	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/providers/ndm/credentials/ndmsecretsv1"
	logmock "github.com/DataDog/datadog-agent/comp/core/log/mock"
	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	rcsecretsv1 "github.com/DataDog/libdd-rc/ffi-hosts/go/rcproto/magic_tunnel/remote_config/rc_secrets"
)

type countingRefresher struct{ refreshes int }

func (r *countingRefresher) Refresh() { r.refreshes++ }

func TestSecretsHandlerStoresTheCredentialsAndRefreshes(t *testing.T) {
	cfg := configmock.New(t)
	cfg.SetInTest("confd_path", t.TempDir())
	store := credentials.NewStore(cfg)
	configs := &countingRefresher{}
	handler := newSecretsHandler(store, configs, logmock.New(t))
	require.Equal(t, credentials.DeliveryURI, handler.URI)

	payload, err := proto.Marshal(&ndmsecretsv1.DeliverSnmpCredentialsRequest{
		Secrets: &rcsecretsv1.SecretsEnvelope{Secrets: []*rcsecretsv1.DeliveredSecret{
			{SecretId: "id-v2c", Payload: []byte(`{"community":"public"}`)},
		}},
		ConnectionId: "connection-1",
		Credentials:  []*ndmsecretsv1.SnmpCredential{{Id: "id-v2c", Name: "v2c", SnmpVersion: "2c"}},
	})
	require.NoError(t, err)

	body, err := handler.Handle(context.Background(), 1, payload)
	require.NoError(t, err)

	var response ndmsecretsv1.DeliverSnmpCredentialsResponse
	require.NoError(t, proto.Unmarshal(body, &response))
	assert.Equal(t, []string{"id-v2c"}, response.GetCredentialIds())
	assert.Equal(t, 1, configs.refreshes)

	creds, err := store.Load()
	require.NoError(t, err)
	assert.Equal(t, "public", creds["id-v2c"].CommunityString)
}

func TestSecretsHandlerRejectsAMalformedDeliveryWithoutTouchingTheFile(t *testing.T) {
	cfg := configmock.New(t)
	cfg.SetInTest("confd_path", t.TempDir())
	store := credentials.NewStore(cfg)
	configs := &countingRefresher{}

	_, err := newSecretsHandler(store, configs, logmock.New(t)).Handle(context.Background(), 1, []byte("not protobuf"))

	require.Error(t, err)
	assert.Zero(t, configs.refreshes)
	creds, err := store.Load()
	require.NoError(t, err)
	assert.Empty(t, creds)
}

func TestSecretsHandlerAssemblesASetSplitOverSeveralDeliveries(t *testing.T) {
	cfg := configmock.New(t)
	cfg.SetInTest("confd_path", t.TempDir())
	store := credentials.NewStore(cfg)
	handler := newSecretsHandler(store, &countingRefresher{}, logmock.New(t))

	both := []*ndmsecretsv1.SnmpCredential{{Id: "a", Name: "a", SnmpVersion: "2c"}, {Id: "b", Name: "b", SnmpVersion: "2c"}}
	deliver := func(id, community string) []string {
		payload, err := proto.Marshal(&ndmsecretsv1.DeliverSnmpCredentialsRequest{
			Secrets:     &rcsecretsv1.SecretsEnvelope{Secrets: []*rcsecretsv1.DeliveredSecret{{SecretId: id, Payload: []byte(`{"community":"` + community + `"}`)}}},
			Credentials: both,
		})
		require.NoError(t, err)
		body, err := handler.Handle(context.Background(), 1, payload)
		require.NoError(t, err)
		var response ndmsecretsv1.DeliverSnmpCredentialsResponse
		require.NoError(t, proto.Unmarshal(body, &response))
		return response.GetCredentialIds()
	}

	assert.Equal(t, []string{"a"}, deliver("a", "community-a"))
	assert.Equal(t, []string{"a", "b"}, deliver("b", "community-b"))

	creds, err := store.Load()
	require.NoError(t, err)
	assert.Equal(t, "community-a", creds["a"].CommunityString)
	assert.Equal(t, "community-b", creds["b"].CommunityString)
}
