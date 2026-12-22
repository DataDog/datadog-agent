// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package credentials

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/providers/ndm/credentials/ndmsecretsv1"
	rcsecretsv1 "github.com/DataDog/libdd-rc/ffi-hosts/go/rcproto/magic_tunnel/remote_config/rc_secrets"
)

func deliveryPayload(t *testing.T, secrets map[string]string, creds ...*ndmsecretsv1.SnmpCredential) []byte {
	t.Helper()
	envelope := &rcsecretsv1.SecretsEnvelope{}
	for id, payload := range secrets {
		envelope.Secrets = append(envelope.Secrets, &rcsecretsv1.DeliveredSecret{SecretId: id, Payload: []byte(payload)})
	}
	payload, err := proto.Marshal(&ndmsecretsv1.DeliverSnmpCredentialsRequest{
		Secrets:      envelope,
		ConnectionId: "connection-1",
		Credentials:  creds,
	})
	require.NoError(t, err)
	return payload
}

func TestDecodeDeliveryJoinsSettingsAndSecrets(t *testing.T) {
	payload := deliveryPayload(t,
		map[string]string{
			"id-v2c": `{"community":"public"}`,
			"id-v3":  `{"authKey":"test-auth-key","privKey":"test-priv-key"}`,
		},
		&ndmsecretsv1.SnmpCredential{Id: "id-v2c", Name: "v2c-public", SnmpVersion: "2c"},
		&ndmsecretsv1.SnmpCredential{
			Id: "id-v3", Name: "v3-full", SnmpVersion: "3", User: "test-user",
			AuthProtocol: "SHA", PrivProtocol: "AES", ContextName: "test-context", ContextEngineId: "test-engine-id",
		},
	)

	creds, err := DecodeDelivery(payload)
	require.NoError(t, err)
	assert.Equal(t, []Credential{
		{ID: "id-v2c", Name: "v2c-public", SNMPVersion: "2c", CommunityString: "public"},
		{
			ID: "id-v3", Name: "v3-full", SNMPVersion: "3", User: "test-user",
			AuthProtocol: "SHA", AuthKey: "test-auth-key", PrivProtocol: "AES", PrivKey: "test-priv-key",
			ContextName: "test-context", ContextEngineID: "test-engine-id",
		},
	}, creds)
}

func TestDecodeDeliveryRejectsACredentialWithoutSecret(t *testing.T) {
	payload := deliveryPayload(t, nil, &ndmsecretsv1.SnmpCredential{Id: "id-v2c", Name: "v2c-public", SnmpVersion: "2c"})

	_, err := DecodeDelivery(payload)
	assert.ErrorContains(t, err, `credential "v2c-public" of the delivery has no secret`)
}

func TestDecodeDeliveryKeepsSecretsOutOfErrors(t *testing.T) {
	payload := deliveryPayload(t,
		map[string]string{"id-v2c": `{"community": not-json-s3cr3t`},
		&ndmsecretsv1.SnmpCredential{Id: "id-v2c", Name: "v2c-public", SnmpVersion: "2c"},
	)

	_, err := DecodeDelivery(payload)
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "s3cr3t")
}

func TestDecodeDeliveryRejectsMalformedPayload(t *testing.T) {
	_, err := DecodeDelivery([]byte("not protobuf"))
	assert.Error(t, err)
}

func TestSaveReplacesTheCredentialFile(t *testing.T) {
	store := NewStore(newTestConfig(t, map[string]string{Filename: credentialsYAML}))
	delivered := []Credential{{ID: "id-new", Name: "new", SNMPVersion: "2c", CommunityString: "private"}}

	require.NoError(t, store.Save(delivered))

	creds, err := store.Load()
	require.NoError(t, err)
	assert.Equal(t, map[string]Credential{"id-new": delivered[0]}, creds)

	info, err := os.Stat(store.Path())
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
}

func TestSaveCreatesTheCredentialDirectory(t *testing.T) {
	store := NewStore(newTestConfig(t, nil))
	require.NoError(t, os.RemoveAll(filepath.Dir(store.Path())))

	require.NoError(t, store.Save([]Credential{{ID: "id", Name: "n", SNMPVersion: "1", CommunityString: "c"}}))

	creds, err := store.Load()
	require.NoError(t, err)
	assert.Len(t, creds, 1)
}

func TestEncodeDeliveryResponseListsTheIDs(t *testing.T) {
	body, err := EncodeDeliveryResponse([]Credential{{ID: "a"}, {ID: "b"}})
	require.NoError(t, err)

	var response ndmsecretsv1.DeliverSnmpCredentialsResponse
	require.NoError(t, proto.Unmarshal(body, &response))
	assert.Equal(t, []string{"a", "b"}, response.GetCredentialIds())
}
