// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package marshal

import (
	"runtime"
	"testing"
	"unique"

	model "github.com/DataDog/agent-payload/v5/process"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go4.org/intern"

	"github.com/DataDog/datadog-agent/pkg/network"
	"github.com/DataDog/datadog-agent/pkg/network/indexedset"
)

func TestFormatRouteIdx(t *testing.T) {

	tests := []struct {
		desc                string
		via                 *network.Via
		routesIn, routesOut map[network.Via]RouteIdx
		idx                 int32
	}{
		{
			desc: "nil via",
			via:  nil,
			idx:  -1,
		},
		{
			desc: "empty via",
			via:  &network.Via{},
			idx:  -1,
		},
		{
			desc:     "empty routes, non-nil via",
			via:      &network.Via{Subnet: network.Subnet{Alias: "foo"}},
			idx:      0,
			routesIn: map[network.Via]RouteIdx{},
			routesOut: map[network.Via]RouteIdx{
				{Subnet: network.Subnet{Alias: "foo"}}: {Idx: 0, Route: model.Route{Subnet: &model.Subnet{Alias: "foo"}}},
			},
		},
		{
			desc: "non-empty routes, non-nil via with existing alias",
			via:  &network.Via{Subnet: network.Subnet{Alias: "foo"}},
			idx:  0,
			routesIn: map[network.Via]RouteIdx{
				{Subnet: network.Subnet{Alias: "foo"}}: {Idx: 0, Route: model.Route{Subnet: &model.Subnet{Alias: "foo"}}},
			},
			routesOut: map[network.Via]RouteIdx{
				{Subnet: network.Subnet{Alias: "foo"}}: {Idx: 0, Route: model.Route{Subnet: &model.Subnet{Alias: "foo"}}},
			},
		},
		{
			desc: "non-empty routes, non-nil via with non-existing alias",
			via:  &network.Via{Subnet: network.Subnet{Alias: "bar"}},
			idx:  1,
			routesIn: map[network.Via]RouteIdx{
				{Subnet: network.Subnet{Alias: "foo"}}: {Idx: 0, Route: model.Route{Subnet: &model.Subnet{Alias: "foo"}}},
			},
			routesOut: map[network.Via]RouteIdx{
				{Subnet: network.Subnet{Alias: "foo"}}: {Idx: 0, Route: model.Route{Subnet: &model.Subnet{Alias: "foo"}}},
				{Subnet: network.Subnet{Alias: "bar"}}: {Idx: 1, Route: model.Route{Subnet: &model.Subnet{Alias: "bar"}}},
			},
		},
		{
			desc:     "with interface mac address",
			via:      &network.Via{Interface: network.Interface{HardwareAddr: "ab:cd:ef:00:11:22"}},
			idx:      0,
			routesIn: map[network.Via]RouteIdx{},
			routesOut: map[network.Via]RouteIdx{
				{Interface: network.Interface{HardwareAddr: "ab:cd:ef:00:11:22"}}: {Idx: 0, Route: model.Route{Interface: &model.Interface{HardwareAddr: "ab:cd:ef:00:11:22"}}},
			},
		},
	}

	for _, te := range tests {
		t.Run(te.desc, func(t *testing.T) {
			idx := formatRouteIdx(te.via, te.routesIn)
			require.Equal(t, te.idx, idx)
			require.Len(t, te.routesIn, len(te.routesIn), "routes in and out are not equal, expected: %v, actual: %v", te.routesOut, te.routesIn)
			for k, v := range te.routesOut {
				otherv, ok := te.routesIn[k]
				require.True(t, ok, "routes in and out are not equal, expected: %v, actual: %v", te.routesOut, te.routesIn)
				require.Equal(t, v, otherv, "routes in and out are not equal, expected: %v, actual: %v", te.routesOut, te.routesIn)
			}
		})
	}
}

func BenchmarkConnectionReset(b *testing.B) {
	c := new(model.Connection)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		c.Reset()
	}
	runtime.KeepAlive(c)
}

func TestFormatTagsIncludesTCPErrorsIncomplete(t *testing.T) {
	tagSet := indexedset.New[string](0)
	var conn network.ConnectionStats
	conn.AddTag(network.ConnTagTCPErrorsIncomplete)

	indexes, checksum := formatTags(&conn, conn.StaticTags, tagSet, nil)
	require.NotZero(t, checksum)
	require.Len(t, indexes, 1)
	require.Equal(t, []string{network.ConnTagTCPErrorsIncomplete}, tagSet.Subset([]int32{int32(indexes[0])}))
}

func BenchmarkFormatTags(b *testing.B) {
	tagSet := indexedset.New[string](0)
	var c network.ConnectionStats
	c.Tags = []*intern.Value{
		intern.GetByString("env:env"),
		intern.GetByString("version:version"),
		intern.GetByString("service:service"),
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		formatTags(&c, c.StaticTags, tagSet, nil)
	}
}

func TestFormatConnectionNetNSOriginalContainerID(t *testing.T) {
	tests := []struct {
		desc     string
		original *intern.Value
		want     string
	}{
		{desc: "reattributed", original: intern.GetByString("proxy-container"), want: "proxy-container"},
		{desc: "not reattributed", original: nil, want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.desc, func(t *testing.T) {
			conns := &network.Connections{}
			ipc := make(ipCache)
			var conn network.ConnectionStats
			conn.ContainerID.Source = intern.GetByString("app-container")
			conn.NetNSOriginalContainerID = tt.original

			streamer := NewProtoTestStreamer[*model.Connection]()
			builder := model.NewConnectionBuilder(streamer)
			FormatConnection(builder, &conn, nil, nil, newDNSFormatter(conns, ipc), ipc, newResolvConfFormatter(conns), indexedset.New[string](0), 0)
			got := streamer.Unwrap(t, &model.Connection{})

			require.Equal(t, "app-container", got.Laddr.ContainerId)
			require.Equal(t, tt.want, got.NetnsOriginalContainerId)
		})
	}
}

// TestFormatConnectionCertTags checks that a connection with both a local and a peer certificate
// gets the tags of both, under their own prefixes
func TestFormatConnectionCertTags(t *testing.T) {
	conns := &network.Connections{}
	ipc := make(ipCache)
	var conn network.ConnectionStats
	conn.CertInfo = unique.Make(network.CertInfo{
		Algorithms: network.CertAlgorithms{KeyAlgorithm: "rsa", KeySize: 2048, SignatureAlgorithm: "sha256-rsa"},
	})
	conn.PeerCertInfo = unique.Make(network.CertInfo{
		Algorithms: network.CertAlgorithms{KeyAlgorithm: "ecdsa", Curve: "p256", SignatureAlgorithm: "ecdsa-sha256"},
		IssuerAKI:  "0102",
	})

	tagsSet := indexedset.New[string](0)
	streamer := NewProtoTestStreamer[*model.Connection]()
	builder := model.NewConnectionBuilder(streamer)
	FormatConnection(builder, &conn, nil, nil, newDNSFormatter(conns, ipc), ipc, newResolvConfFormatter(conns), tagsSet, 0)
	got := streamer.Unwrap(t, &model.Connection{})

	idx := make([]int32, len(got.Tags))
	for i, tag := range got.Tags {
		idx[i] = int32(tag)
	}
	tags := tagsSet.Subset(idx)
	for _, want := range []string{
		"tls_cert_key_algorithm:rsa",
		"tls_cert_key_size:2048",
		"tls_cert_signature_algorithm:sha256-rsa",
		"tls_peer_cert_key_algorithm:ecdsa",
		"tls_peer_cert_curve:p256",
		"tls_peer_cert_signature_algorithm:ecdsa-sha256",
		"tls_peer_cert_issuer_aki:0102",
	} {
		assert.Contains(t, tags, want)
	}
	assert.NotZero(t, got.TagsChecksum)
}
