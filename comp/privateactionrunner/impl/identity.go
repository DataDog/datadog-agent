// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package privateactionrunnerimpl

import (
	"crypto/ecdsa"
	"fmt"

	"github.com/DataDog/datadog-agent/pkg/config/model"
	par "github.com/DataDog/datadog-agent/pkg/privateactionrunner"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/libs/runnerkey"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/util"
)

type runnerIdentity struct {
	encryptionKeyring *runnerkey.Keyring
	privateKey        *ecdsa.PrivateKey
	urn               string
	orgID             int64
	runnerID          string
}

func readRunnerIdentity(reader model.Reader) (*runnerIdentity, error) {
	identity := &runnerIdentity{urn: reader.GetString(par.URN)}
	if encoded := reader.GetString(par.PrivateKey); encoded != "" {
		jwk, err := util.Base64ToJWK(encoded)
		if err != nil {
			return nil, fmt.Errorf("failed to decode %s: %w", par.PrivateKey, err)
		}
		key, ok := jwk.Key.(*ecdsa.PrivateKey)
		if !ok {
			return nil, fmt.Errorf("%s must contain an ECDSA private key", par.PrivateKey)
		}
		identity.privateKey = key
	}
	if identity.urn != "" {
		parts, err := util.ParseRunnerURN(identity.urn)
		if err != nil {
			return nil, fmt.Errorf("failed to parse URN: %w", err)
		}
		identity.orgID, identity.runnerID = parts.OrgID, parts.RunnerID
	}
	return identity, nil
}

func (i *runnerIdentity) incomplete() bool { return i.urn == "" || i.privateKey == nil }
