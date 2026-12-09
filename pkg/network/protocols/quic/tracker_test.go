// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build test

package quic

import (
	"bytes"
	gotls "crypto/tls"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/network/protocols/tls"
)

type flowKey struct{ a, b string }

func TestTrackerHandshake(t *testing.T) {
	dcid := []byte{1, 2, 3, 4, 5, 6, 7, 8}
	scid := []byte{9, 9, 9, 9}
	tests := []struct {
		name         string
		version      uint32
		clientCurves []gotls.CurveID
		serverCurves []gotls.CurveID
		wantGroup    gotls.CurveID
	}{
		{"v1 x25519", versionV1, []gotls.CurveID{gotls.X25519}, nil, gotls.X25519},
		{"v1 post-quantum", versionV1, []gotls.CurveID{gotls.X25519MLKEM768, gotls.X25519}, []gotls.CurveID{gotls.X25519MLKEM768}, gotls.X25519MLKEM768},
		{"v2 post-quantum", versionV2, []gotls.CurveID{gotls.X25519MLKEM768, gotls.X25519}, []gotls.CurveID{gotls.X25519MLKEM768}, gotls.X25519MLKEM768},
		{"hello retry request", versionV1, []gotls.CurveID{gotls.X25519, gotls.CurveP256}, []gotls.CurveID{gotls.CurveP256}, gotls.CurveP256},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ch, sh := handshakeInitials(t, tt.clientCurves, tt.serverCurves)
			require.Equal(t, tt.name == "hello retry request", bytes.Contains(sh, hrrRandom))
			ck, sk, err := deriveInitialKeys(tt.version, dcid)
			require.NoError(t, err)

			tr := NewTracker[flowKey](16, time.Minute)
			key := flowKey{"client", "server"}
			now := time.Now()
			var res Result
			for _, d := range initials(t, tt.version, ck, dcid, scid, ch, 1100, minClientInitial) {
				res = tr.Datagram(key, true, d, now)
			}
			require.True(t, res.Updated)
			require.Equal(t, tls.OfferedTLSVersion13, res.Tags.OfferedVersions)
			require.False(t, res.Done)

			for _, d := range initials(t, tt.version, sk, scid, dcid, sh, 1100, 0) {
				res = tr.Datagram(key, false, d, now)
			}
			require.True(t, res.Done)
			require.Equal(t, uint16(gotls.VersionTLS13), res.Tags.ChosenVersion)
			require.Equal(t, uint16(gotls.TLS_AES_128_GCM_SHA256), res.Tags.CipherSuite)
			require.Equal(t, uint16(tt.wantGroup), res.Tags.KeyExchangeGroup)
			require.Zero(t, tr.Len())
		})
	}
}

// A GSO batch reaches the socket filter as one buffer holding several full-size datagrams back to back.
func TestTrackerMergedDatagrams(t *testing.T) {
	dcid := []byte{1, 2, 3, 4, 5, 6, 7, 8}
	ch, sh := handshakeInitials(t, []gotls.CurveID{gotls.X25519MLKEM768}, []gotls.CurveID{gotls.X25519MLKEM768})
	ck, sk, err := deriveInitialKeys(versionV1, dcid)
	require.NoError(t, err)
	cd := initials(t, versionV1, ck, dcid, nil, ch, 1100, minClientInitial)
	require.Greater(t, len(cd), 1, "a post-quantum ClientHello should span several Initials")

	tr := NewTracker[flowKey](16, time.Minute)
	key := flowKey{"client", "server"}
	res := tr.Datagram(key, true, bytes.Join(cd, nil), time.Now())
	require.True(t, res.Updated)
	res = tr.Datagram(key, false, bytes.Join(initials(t, versionV1, sk, nil, dcid, sh, 1100, 0), nil), time.Now())
	require.True(t, res.Done)
	require.Equal(t, uint16(gotls.X25519MLKEM768), res.Tags.KeyExchangeGroup)
}

func TestTrackerIgnoresNonInitialStart(t *testing.T) {
	dcid := []byte{1, 2, 3, 4}
	ck, _, err := deriveInitialKeys(versionV1, dcid)
	require.NoError(t, err)
	tr := NewTracker[flowKey](1, time.Minute)

	// too short to be a client's first datagram
	small := sealInitial(t, versionV1, ck, dcid, nil, 0, 0, []byte{handshakeClientHello, 0, 0, 0}, 0)
	require.False(t, tr.Datagram(flowKey{"a", "b"}, true, small, time.Now()).Updated)
	require.Zero(t, tr.Len())

	// past the flow limit
	big := sealInitial(t, versionV1, ck, dcid, nil, 0, 0, []byte{handshakeClientHello, 0, 0, 0}, minClientInitial)
	tr.Datagram(flowKey{"a", "b"}, true, big, time.Now())
	tr.Datagram(flowKey{"c", "d"}, true, big, time.Now())
	require.Equal(t, 1, tr.Len())

	tr.Expire(time.Now().Add(2 * time.Minute))
	require.Zero(t, tr.Len())
}
