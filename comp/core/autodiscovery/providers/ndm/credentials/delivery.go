// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package credentials

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"go.yaml.in/yaml/v2"
	"google.golang.org/protobuf/proto"

	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/providers/ndm/credentials/ndmsecretsv1"
)

// DeliveryURI is the RC Secrets Magic Tunnel RPC that delivers the SNMP
// credentials, as an alternative to Fleet Automation writing the file.
const DeliveryURI = "rc.x509.magic_tunnel.ndm.secrets.v1.NdmSecretsService/DeliverSnmpCredentials"

// maxDeliverySize bounds a delivery request: the backend policy allows 1000
// credentials of a few KiB each.
const maxDeliverySize = 8 << 20

// secretPayload is the secret part of a credential, as NDM stores it in Enclave.
type secretPayload struct {
	Community string `json:"community"`
	AuthKey   string `json:"authKey"`
	PrivKey   string `json:"privKey"`
}

// DecodeDelivery returns the credential set an RC Secrets delivery carries: the
// credentials of the request, each with its delivered secret, or else the one
// held holds for it. The backend splits a large set over several requests, all
// listing every credential but each with the secrets of only some, so a
// credential with neither secret is left out until its secret arrives. No
// secret value reaches the error.
func DecodeDelivery(payload []byte, held map[string]Credential) ([]Credential, error) {
	if len(payload) > maxDeliverySize {
		return nil, errors.New("snmp credentials delivery request too large")
	}
	var request ndmsecretsv1.DeliverSnmpCredentialsRequest
	if err := proto.Unmarshal(payload, &request); err != nil {
		return nil, errors.New("failed to decode the snmp credentials delivery request")
	}

	secrets := make(map[string][]byte, len(request.GetSecrets().GetSecrets()))
	for _, s := range request.GetSecrets().GetSecrets() {
		secrets[s.GetSecretId()] = s.GetPayload()
	}

	creds := make([]Credential, 0, len(request.GetCredentials()))
	for _, c := range request.GetCredentials() {
		if c.GetId() == "" {
			return nil, fmt.Errorf("credential %q of the delivery has no id", c.GetName())
		}
		var secret secretPayload
		if raw, delivered := secrets[c.GetId()]; delivered {
			if err := json.Unmarshal(raw, &secret); err != nil {
				// The parse error is dropped, not wrapped: it can quote the value.
				return nil, fmt.Errorf("credential %q of the delivery has a malformed secret", c.GetName())
			}
		} else if previous, found := held[c.GetId()]; found {
			// A credential's secret never changes, so the one held is still valid.
			secret = secretPayload{Community: previous.CommunityString, AuthKey: previous.AuthKey, PrivKey: previous.PrivKey}
		} else {
			continue
		}
		creds = append(creds, Credential{
			ID:              c.GetId(),
			Name:            c.GetName(),
			SNMPVersion:     c.GetSnmpVersion(),
			CommunityString: secret.Community,
			User:            c.GetUser(),
			AuthProtocol:    c.GetAuthProtocol(),
			AuthKey:         secret.AuthKey,
			PrivProtocol:    c.GetPrivProtocol(),
			PrivKey:         secret.PrivKey,
			ContextName:     c.GetContextName(),
			ContextEngineID: c.GetContextEngineId(),
		})
	}
	return creds, nil
}

// EncodeDeliveryResponse answers a delivery with the IDs of the credentials
// the Agent now holds.
func EncodeDeliveryResponse(creds []Credential) ([]byte, error) {
	ids := make([]string, 0, len(creds))
	for _, c := range creds {
		ids = append(ids, c.ID)
	}
	return proto.Marshal(&ndmsecretsv1.DeliverSnmpCredentialsResponse{CredentialIds: ids})
}

// Save replaces the credential file with creds. Readers see either the old or
// the new file, never a partial one.
func (s *Store) Save(creds []Credential) error {
	body, err := yaml.Marshal(credentialsDocument{Credentials: creds})
	if err != nil {
		return errors.New("failed to encode the credentials file")
	}

	path := s.Path()
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("failed to create the credentials directory: %w", err)
	}
	tmp, err := os.CreateTemp(dir, "."+Filename+".*")
	if err != nil {
		return fmt.Errorf("failed to write the credentials file: %w", err)
	}
	defer os.Remove(tmp.Name())

	_, writeErr := tmp.Write(body)
	syncErr := tmp.Sync()
	closeErr := tmp.Close()
	if err := errors.Join(writeErr, syncErr, closeErr); err != nil {
		return fmt.Errorf("failed to write the credentials file: %w", err)
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return fmt.Errorf("failed to replace the credentials file: %w", err)
	}
	return nil
}
