// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package marshal

import (
	"runtime"

	"github.com/DataDog/datadog-agent/pkg/network"
	"github.com/DataDog/datadog-agent/pkg/network/protocols"
	"github.com/DataDog/datadog-agent/pkg/network/protocols/tls"
)

// IsPreexistingTLS reports whether conn is a TLS connection that was already established when
// the tracer first saw it, and therefore has no handshake tags. staticTags must include the tags
// added by the USM encoders. The result depends only on per-connection state that does not change
// for the life of the connection, so it is stable across intervals, and it turns false as soon as
// handshake tags are present. A version read from a record header does not count as a handshake tag.
func IsPreexistingTLS(conn *network.ConnectionStats, staticTags uint64) bool {
	// On Windows TCPEstablished reflects the current flow status, not whether the
	// handshake was observed, so it cannot identify pre-existing connections
	if runtime.GOOS == "windows" {
		return false
	}
	if conn.Type != network.TCP || conn.Monotonic.TCPEstablished != 0 || conn.TLSTags.HasHandshakeTags() {
		return false
	}
	return tls.IsTLSTag(staticTags) || conn.ProtocolStack.Encryption == protocols.TLS
}
