// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

// Package rcx509client defines the Agent's Remote Config x509 client component.
package rcx509client

import (
	"context"
	"net/http"
)

// team: remote-config

// State describes the lifecycle state of the x509 client component.
type State string

const (
	// StateDisabled means the x509 client is disabled by configuration.
	StateDisabled State = "disabled"
	// StateInitialized means the component is configured but no client is
	// running: it has not started, or Remote Config is not enabled for the
	// organization and API key.
	StateInitialized State = "initialized"
	// StateRunning means a client's connection-management loop is running.
	StateRunning State = "running"
	// StateStopping means the client is shutting down.
	StateStopping State = "stopping"
	// StateStopped means the client shut down cleanly.
	StateStopped State = "stopped"
	// StateFailed means the component could not be set up, the client's
	// connection-management loop stopped unexpectedly, or the client did not
	// close cleanly on shutdown. A client that fails to start is retried at
	// the next org status check and leaves the state unchanged.
	StateFailed State = "failed"
)

// Component owns the lifecycle of the Agent's Remote Config x509 client.
type Component interface {
	State() State
}

// Client is the lifecycle surface required from the public rcx509 client.
type Client interface {
	Start() error
	Close() error
}

// ClientConfig contains the Agent-owned settings used to construct an x509
// client. APIKey must never be logged.
type ClientConfig struct {
	URL              string
	AppName          string
	Version          string
	APIKey           string
	HTTPClient       *http.Client
	DebugPingEnabled bool

	// PrepareSecretDelivery, when set, is registered as the handler for the RC
	// secrets SecretsService/PrepareSecretDelivery RPC.
	PrepareSecretDelivery func(ctx context.Context, correlationID uint64, payload []byte) ([]byte, error)

	// SecretsHandlers are registered with PrepareSecretDelivery.
	SecretsHandlers []SecretsHandler
}

// SecretsHandlerGroup is the Fx value group products provide their
// SecretsHandler in.
const SecretsHandlerGroup = `group:"rcx509SecretsHandler"`

// SecretsHandler is a product's handler for the Magic Tunnel RPC rc-secrets
// delivers its secrets to. A component provides it in SecretsHandlerGroup; a
// zero value registers nothing.
type SecretsHandler struct {
	// URI is the RPC, as <package>.<Service>/<Method>.
	URI string
	// Handle receives the RPC's request, whose field 1 holds the secrets.
	Handle func(ctx context.Context, correlationID uint64, payload []byte) ([]byte, error)
}

// ClientFactory constructs an x509 client.
type ClientFactory func(ClientConfig) (Client, error)
