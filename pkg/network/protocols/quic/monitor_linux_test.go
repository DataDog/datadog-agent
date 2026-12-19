// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && bpf && test

package quic

import (
	"testing"

	"github.com/stretchr/testify/require"

	netebpf "github.com/DataDog/datadog-agent/pkg/network/ebpf"
	"github.com/DataDog/datadog-agent/pkg/network/protocols/tls"
)

func TestMergeTagsOffersPQGroupsOfBoth(t *testing.T) {
	existing := netebpf.TLSTags{Cipher_suite: 0x1301, Offered_pq_groups: tls.OfferedPQGroupX25519MLKEM768}
	info := netebpf.TLSTags{Cipher_suite: 0x1302, Offered_pq_groups: tls.OfferedPQGroupMLKEM768}
	mergeTags(&info, &existing)
	require.Equal(t, uint16(0x1301), info.Cipher_suite)
	require.Equal(t, tls.OfferedPQGroupX25519MLKEM768|tls.OfferedPQGroupMLKEM768, info.Offered_pq_groups)

	info = netebpf.TLSTags{Offered_pq_groups: tls.OfferedPQGroupMLKEM768}
	mergeTags(&info, &netebpf.TLSTags{})
	require.Equal(t, tls.OfferedPQGroupMLKEM768, info.Offered_pq_groups)
}
