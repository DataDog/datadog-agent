// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

// Package rcsecrets defines the component that manages the encryption keys
// Remote Config secrets are delivered with.
package rcsecrets

import (
	"time"

	rcsecretsv1 "github.com/DataDog/libdd-rc/ffi-hosts/go/rcproto/magic_tunnel/remote_config/rc_secrets"
)

// team: remote-config

// Component issues the keys the backend seals Remote Config secrets to.
type Component interface {
	// NewEncryptionKey generates a single-use key pair for one secrets delivery
	// and returns its public half.
	NewEncryptionKey(product, contextID string) (EncryptionKey, error)
}

// EncryptionKey is the public half of a delivery's key pair.
type EncryptionKey struct {
	PublicKey []byte
	Type      rcsecretsv1.KeyType
	Validity  time.Duration
}
