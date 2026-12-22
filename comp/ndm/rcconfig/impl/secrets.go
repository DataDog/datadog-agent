// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package rcconfigimpl

import (
	"context"

	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/providers/ndm/credentials"
	log "github.com/DataDog/datadog-agent/comp/core/log/def"
	rcx509client "github.com/DataDog/datadog-agent/comp/remote-config/rcx509client/def"
)

// refresher renders the NDM Remote Configuration again.
type refresher interface {
	Refresh()
}

// newSecretsHandler stores the SNMP credentials an RC secrets delivery carries,
// replacing the Agent's whole set, then renders the NDM configs again so the
// devices waiting for a credential start polling. It answers with the IDs of
// the credentials the Agent holds with their secret.
func newSecretsHandler(store *credentials.Store, configs refresher, logComp log.Component) rcx509client.SecretsHandler {
	return rcx509client.SecretsHandler{
		URI: credentials.DeliveryURI,
		Handle: func(_ context.Context, correlationID uint64, payload []byte) ([]byte, error) {
			held, err := store.Load()
			if err != nil {
				logComp.Warnf("ndm: ignoring the snmp credentials held before a delivery (correlation_id=%d): %v", correlationID, err)
			}
			creds, err := credentials.DecodeDelivery(payload, held)
			if err != nil {
				logComp.Warnf("ndm: rejected an snmp credentials delivery (correlation_id=%d): %v", correlationID, err)
				return nil, err
			}
			if err := store.Save(creds); err != nil {
				logComp.Errorf("ndm: could not store the delivered snmp credentials (correlation_id=%d): %v", correlationID, err)
				return nil, err
			}
			configs.Refresh()
			logComp.Infof("ndm: stored %d snmp credentials delivered through rc secrets (correlation_id=%d)", len(creds), correlationID)
			return credentials.EncodeDeliveryResponse(creds)
		},
	}
}
