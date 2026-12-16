// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package network

import (
	"runtime"

	"github.com/DataDog/datadog-agent/pkg/network/protocols"
	"github.com/DataDog/datadog-agent/pkg/network/protocols/tls"
)

// IsPreexistingTLS reports whether c is a TLS connection that was already established when the tracer
// first saw it, and therefore has no handshake tags. staticTags must include the tags added by the USM
// encoders. The result does not change for the life of the connection, also when its stats are evicted
// while idle and recreated, and it turns false as soon as handshake tags are present. A version read from
// a record header does not count as a handshake tag.
func (c *ConnectionStats) IsPreexistingTLS(staticTags uint64) bool {
	// On Windows TCPEstablished reflects the current flow status, not whether the
	// handshake was observed, so it cannot identify pre-existing connections
	if runtime.GOOS == "windows" {
		return false
	}
	if c.Type != TCP || c.Monotonic.TCPEstablished != 0 || c.HandshakeSeenBeforeEviction || c.TLSTags.HasHandshakeTags() {
		return false
	}
	return tls.IsTLSTag(staticTags) || c.ProtocolStack.Encryption == protocols.TLS
}
