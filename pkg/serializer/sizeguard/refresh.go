// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package sizeguard

import (
	"sync"

	"github.com/DataDog/datadog-agent/pkg/serializer/marshaler"
)

// Refreshers maps a payload type to the function that asks its producer to build and send the
// payload again. When a payload rejected with HTTP 413 should be sent again (see
// Store.ShouldResend), the serializer calls the function registered for its type. It is safe for
// concurrent use.
type Refreshers struct {
	mu     sync.RWMutex
	byType map[marshaler.MetadataPayloadType]func()
}

// DefaultRefreshers is the registry used by the serializer. Producers of inventory payloads
// register their Refresh method in it.
var DefaultRefreshers = NewRefreshers()

// NewRefreshers returns an empty registry.
func NewRefreshers() *Refreshers {
	return &Refreshers{byType: map[marshaler.MetadataPayloadType]func(){}}
}

// Register sets the refresh function of a payload type, replacing any previous one. The function
// must not block, and must apply its own minimum interval between sends.
func (r *Refreshers) Register(t marshaler.MetadataPayloadType, refresh func()) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.byType[t] = refresh
}

// Request calls the refresh function of a payload type. It returns false when none is registered:
// the payload type is then sent again on its next scheduled send.
func (r *Refreshers) Request(t marshaler.MetadataPayloadType) bool {
	r.mu.RLock()
	refresh := r.byType[t]
	r.mu.RUnlock()
	if refresh == nil {
		return false
	}
	refresh()
	return true
}
