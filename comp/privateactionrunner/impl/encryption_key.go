// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package privateactionrunnerimpl

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/cenkalti/backoff/v7"

	parconfig "github.com/DataDog/datadog-agent/pkg/privateactionrunner/adapters/config"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/libs/runnerkey"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/opms"
)

// encryptionKeyRegistrationTimeout bounds the background registration retries.
const encryptionKeyRegistrationTimeout = 5 * time.Minute

// setupEncryptionKeyring loads the runner's encryption key, generating and persisting
// one for identities stored before the key existed. storedKey is the encoded key from
// the persisted identity, possibly empty. Failures leave the runner without a key:
// everything but secret inputs sealed to the runner key keeps working.
func (p *PrivateActionRunner) setupEncryptionKeyring(ctx context.Context, cfg *parconfig.Config, storedKey string) {
	urn := cfg.Urn
	reload := func(ctx context.Context) (*runnerkey.Key, error) {
		return p.identityStorage.LoadEncryptionKey(ctx, urn)
	}

	var key *runnerkey.Key
	if storedKey != "" {
		var err error
		if key, err = runnerkey.Decode(storedKey); err != nil {
			p.logger.Warnf("Private action runner encryption key is invalid, secret inputs are unavailable: %v", err)
			cfg.EncryptionKeyring = runnerkey.NewKeyring(nil, nil)
			return
		}
	} else {
		key = p.backfillEncryptionKey(ctx, urn, reload)
	}
	cfg.EncryptionKeyring = runnerkey.NewKeyring(key, reload)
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

// registerEncryptionKey registers the runner's encryption public key with Datadog in
// the background, retrying with backoff until ctx ends. Registration is idempotent,
// so every start and every Cluster Agent replica registers the key it holds.
func (p *PrivateActionRunner) registerEncryptionKey(ctx context.Context, cfg *parconfig.Config) {
	if cfg.EncryptionKeyring == nil {
		return
	}
	key := cfg.EncryptionKeyring.Current()
	if key == nil {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(ctx, encryptionKeyRegistrationTimeout)
		defer cancel()
		_, err := backoff.Retry(ctx, func() (struct{}, error) {
			err := opms.RegisterEncryptionKey(ctx, p.coreConfig, cfg, key)
			var httpErr *opms.HTTPError
			if errors.As(err, &httpErr) && httpErr.StatusCode >= 400 && httpErr.StatusCode < 500 {
				return struct{}{}, backoff.Permanent(err)
			}
			return struct{}{}, err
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
