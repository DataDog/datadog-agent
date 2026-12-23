// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package privateactionrunnerimpl

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/cenkalti/backoff/v7"

	"github.com/DataDog/datadog-agent/comp/core/delegatedauth/common"

	parconfig "github.com/DataDog/datadog-agent/pkg/privateactionrunner/adapters/config"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/libs/runnerkey"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/opms"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/util"
)

// encryptionKeyRegistrationTimeout bounds the background registration retries.
const encryptionKeyRegistrationTimeout = 5 * time.Minute

// workloadEnrollmentGrant is the WIF grant that authorizes runner enrollment. Key
// registration is part of setting up the runner, so it uses the same grant.
const workloadEnrollmentGrant = "par_enrollment"

// encryptionKeyRetryInterval spaces attempts to obtain a key the runner started without.
const encryptionKeyRetryInterval = 30 * time.Second

// setupEncryptionKeyring loads the runner's encryption key, generating and persisting
// one for identities stored before the key existed. storedKey is the encoded key from
// the persisted identity, possibly empty. Failures leave the runner without a key:
// everything but secret inputs sealed to the runner key keeps working.
func (p *PrivateActionRunner) setupEncryptionKeyring(ctx context.Context, identity *runnerIdentity, storedKey string) {
	urn := identity.urn
	reload := func(ctx context.Context) (*runnerkey.Key, error) {
		return p.identityStorage.LoadEncryptionKey(ctx, urn)
	}

	var key *runnerkey.Key
	if storedKey != "" {
		var err error
		if key, err = runnerkey.Decode(storedKey); err != nil {
			// No keyring: retrying would load the same invalid key.
			p.logger.Warnf("Private action runner encryption key is invalid, secret inputs are unavailable: %v", err)
			return
		}
	} else {
		key = p.backfillEncryptionKey(ctx, urn, reload)
	}
	identity.encryptionKeyring = runnerkey.NewKeyring(key, reload)
}

// backfillEncryptionKey adds an encryption key to an identity persisted without one.
// A Cluster Agent follower leaves the write to the leader and returns whatever key
// the Secret holds, possibly none yet.
func (p *PrivateActionRunner) backfillEncryptionKey(ctx context.Context, urn string, reload runnerkey.ReloadFunc) *runnerkey.Key {
	key, err := runnerkey.Generate()
	if err != nil {
		p.logger.Warnf("Failed to generate private action runner encryption key: %v", err)
		return nil
	}
	written, err := p.identityStorage.PersistEncryptionKey(ctx, urn, key)
	if err != nil {
		p.logger.Warnf("Failed to persist private action runner encryption key, secret inputs are unavailable: %v", err)
		return nil
	}
	if written {
		return key
	}
	stored, err := reload(ctx)
	if err != nil {
		p.logger.Warnf("Failed to load private action runner encryption key: %v", err)
		return nil
	}
	return stored
}

// awaitEncryptionKey retries obtaining a key for a runner that started without one, until
// it succeeds or ctx ends. On the Cluster Agent no replica may be leader when the runner
// starts (during a rolling restart the old leader still holds the lease), so the replica
// that becomes leader adds the key and the others then load it from the Secret.
func (p *PrivateActionRunner) awaitEncryptionKey(ctx context.Context, identity *runnerIdentity) *runnerkey.Key {
	reload := func(ctx context.Context) (*runnerkey.Key, error) {
		return p.identityStorage.LoadEncryptionKey(ctx, identity.urn)
	}
	ticker := time.NewTicker(encryptionKeyRetryInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
		if key := p.backfillEncryptionKey(ctx, identity.urn, reload); key != nil {
			return identity.encryptionKeyring.SetIfEmpty(key)
		}
	}
}

// registerEncryptionKey registers the runner's encryption public key with Datadog in
// the background, retrying with backoff until ctx ends. Registration is idempotent,
// so every start and every Cluster Agent replica registers the key it holds. A runner
// without a key first waits for one (see awaitEncryptionKey).
func (p *PrivateActionRunner) registerEncryptionKey(ctx context.Context, identity *runnerIdentity) {
	if identity.encryptionKeyring == nil {
		return
	}
	if !p.wifEnrollmentEnabled() || p.delegatedAuth == nil {
		// Datadog accepts the key only with a WIF workload token.
		p.logger.Debug("Private action runner encryption key is not registered: registration requires workload identity federation")
		return
	}
	go func() {
		key := identity.encryptionKeyring.Current()
		if key == nil {
			if key = p.awaitEncryptionKey(ctx, identity); key == nil {
				return
			}
		}
		ctx, cancel := context.WithTimeout(ctx, encryptionKeyRegistrationTimeout)
		defer cancel()
		_, err := backoff.Retry(ctx, func() (struct{}, error) {
			return struct{}{}, stopRetryingRegistration(p.registerEncryptionKeyOnce(ctx, identity, key))
		}, backoff.WithMaxElapsedTime(encryptionKeyRegistrationTimeout))
		var httpErr *opms.HTTPError
		switch {
		case err == nil:
			p.logger.Infof("Private action runner encryption key %s registered", key.ID())
		case errors.As(err, &httpErr) && httpErr.StatusCode == http.StatusNotFound:
			// The Datadog side may not serve the endpoint yet.
			p.logger.Debugf("Private action runner encryption key registration is not available: %v", err)
		default:
			p.logger.Warnf("Failed to register private action runner encryption key %s: %v", key.ID(), err)
		}
	}()
}

// registerEncryptionKeyOnce makes one registration attempt, authenticated by a WIF
// workload token bound to the encryption key ID. The request also carries a proof signed
// with the identity key, which the token alone cannot provide.
func (p *PrivateActionRunner) registerEncryptionKeyOnce(ctx context.Context, identity *runnerIdentity, key *runnerkey.Key) error {
	if identity.privateKey == nil {
		return backoff.Permanent(errors.New("runner has no identity key"))
	}
	// The key ID is the SHA-256 digest of the public key, base64url like a JWK thumbprint.
	token, err := p.delegatedAuth.GetWorkloadToken(ctx, "api_key", common.WorkloadTokenRequest{
		Grants:        []string{workloadEnrollmentGrant},
		JWKThumbprint: key.ID(),
	})
	if err != nil {
		return fmt.Errorf("request encryption key registration workload token: %w", err)
	}
	return opms.RegisterEncryptionKey(ctx, p.coreConfig, parconfig.New(p.coreConfig), identity.orgID, identity.runnerID, identity.privateKey, key, token)
}

// stopRetryingRegistration marks a registration error as permanent when resending the
// request cannot succeed. Throttling and other transient 4xx responses keep retrying.
func stopRetryingRegistration(err error) error {
	var httpErr *opms.HTTPError
	if errors.As(err, &httpErr) && !util.IsRetryableHTTPStatus(httpErr.StatusCode) {
		return backoff.Permanent(err)
	}
	return err
}
