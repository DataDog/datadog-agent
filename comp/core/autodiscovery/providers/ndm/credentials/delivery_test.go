// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package credentials

import (
	"os"
	"path/filepath"
	"runtime"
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

	creds, err := DecodeDelivery(payload, nil)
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

func TestDecodeDeliveryKeepsTheHeldSecretOfACredentialDeliveredEarlier(t *testing.T) {
	// The second request of a split delivery: every credential, the secret of one.
	payload := deliveryPayload(t,
		map[string]string{"id-new": `{"community":"new-community"}`},
		&ndmsecretsv1.SnmpCredential{Id: "id-held", Name: "held", SnmpVersion: "2c"},
		&ndmsecretsv1.SnmpCredential{Id: "id-new", Name: "new", SnmpVersion: "2c"},
		&ndmsecretsv1.SnmpCredential{Id: "id-pending", Name: "pending", SnmpVersion: "2c"},
	)
	held := map[string]Credential{
		"id-held":    {ID: "id-held", Name: "held", SNMPVersion: "2c", CommunityString: "held-community"},
		"id-deleted": {ID: "id-deleted", Name: "deleted", SNMPVersion: "2c", CommunityString: "gone"},
	}

	creds, err := DecodeDelivery(payload, held)
	require.NoError(t, err)
	assert.Equal(t, []Credential{
		{ID: "id-held", Name: "held", SNMPVersion: "2c", CommunityString: "held-community"},
		{ID: "id-new", Name: "new", SNMPVersion: "2c", CommunityString: "new-community"},
	}, creds, "a credential the request no longer lists is removed, one without any secret yet waits")
}

func TestDecodeDeliveryKeepsSecretsOutOfErrors(t *testing.T) {
	payload := deliveryPayload(t,
		map[string]string{"id-v2c": `{"community": not-json-s3cr3t`},
		&ndmsecretsv1.SnmpCredential{Id: "id-v2c", Name: "v2c-public", SnmpVersion: "2c"},
	)

	_, err := DecodeDelivery(payload, nil)
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "s3cr3t")
}

func TestDecodeDeliveryRejectsMalformedPayload(t *testing.T) {
	_, err := DecodeDelivery([]byte("not protobuf"), nil)
	assert.Error(t, err)
}

func TestSaveReplacesTheCredentialFile(t *testing.T) {
	store := NewStore(newTestConfig(t, map[string]string{Filename: credentialsYAML}))
	delivered := []Credential{{ID: "id-new", Name: "new", SNMPVersion: "2c", CommunityString: "private"}}

	require.NoError(t, store.Save(delivered))

	creds, err := store.Load()
	require.NoError(t, err)
	assert.Equal(t, map[string]Credential{"id-new": delivered[0]}, creds)

	if runtime.GOOS == "windows" {
		// Windows has no Unix permission bits; Go reports 0666 for any writable file.
		return
	}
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
