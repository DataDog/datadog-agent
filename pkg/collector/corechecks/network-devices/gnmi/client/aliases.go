// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package client

import (
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/network-devices/gnmi/model"
)

// These types live in the model package so that the component interface does
// not depend on the client; the aliases keep client users unchanged.
type (
	// CacheKey identifies a cached value by normalized path and gNMI path keys.
	CacheKey = model.CacheKey
	// CacheEntry holds the latest decoded value for a subscribed path.
	CacheEntry = model.CacheEntry
	// CachedValue pairs a cache key with its latest entry.
	CachedValue = model.CachedValue
	// StreamState describes the current gNMI subscribe stream lifecycle.
	StreamState = model.StreamState
	// CredentialProvider supplies the username and password sent with each gNMI request.
	CredentialProvider = model.CredentialProvider
	// InlineCredentials is a CredentialProvider returning fixed values.
	InlineCredentials = model.InlineCredentials
)

const (
	// StreamStateNotReady means the client has not yet established a subscribe stream.
	StreamStateNotReady = model.StreamStateNotReady
	// StreamStateConnected means the client is actively receiving updates.
	StreamStateConnected = model.StreamStateConnected
	// StreamStateReconnecting means the client lost its stream and is reconnecting.
	StreamStateReconnecting = model.StreamStateReconnecting
)

func formatKeys(keys map[string]string) string       { return model.FormatKeys(keys) }
func formatQuotedKeys(keys map[string]string) string { return model.FormatQuotedKeys(keys) }
