// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build test

// Package mock provides a mock rcsecrets component for consumer tests.
package mock

import (
	"testing"
	"time"

	rcsecrets "github.com/DataDog/datadog-agent/comp/remote-config/rcsecrets/def"
	rcsecretsv1 "github.com/DataDog/libdd-rc/ffi-hosts/go/rcproto/magic_tunnel/remote_config/rc_secrets"
)

// PublicKey is the public key returned when NewEncryptionKeyFunc is not set.
var PublicKey = []byte("mock-public-key")

// Mock is a mock implementation of rcsecrets.Component.
type Mock struct {
	NewEncryptionKeyFunc func(product, contextID string) (rcsecrets.EncryptionKey, error)
}

var _ rcsecrets.Component = (*Mock)(nil)

// Provides exposes the mock through the rcsecrets interface.
type Provides struct {
	Comp rcsecrets.Component
}

// New returns a mock that hands out a fixed key.
func New(*testing.T) Provides {
	return Provides{Comp: &Mock{}}
}

// NewEncryptionKey calls NewEncryptionKeyFunc if set, otherwise it returns a
// copy of PublicKey, valid for a minute.
func (m *Mock) NewEncryptionKey(product, contextID string) (rcsecrets.EncryptionKey, error) {
	if m.NewEncryptionKeyFunc != nil {
		return m.NewEncryptionKeyFunc(product, contextID)
	}
	return rcsecrets.EncryptionKey{
		PublicKey: append([]byte(nil), PublicKey...),
		Type:      rcsecretsv1.KeyType_KEY_TYPE_MLKEM768_AES256_GCM,
		Validity:  time.Minute,
	}, nil
}
