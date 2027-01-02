// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

package securityprofile

import (
	"bytes"
	"encoding/json"
	"testing"
	"time"

	adproto "github.com/DataDog/agent-payload/v5/cws/dumpsv1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/security/config"
	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
	"github.com/DataDog/datadog-agent/pkg/security/security_profile/profile"
)

// wpEncodingProfile returns a workload profile of the current format, with every kind of node and two image tags.
// Times are seconds after base:
//
//	security profile of the image
//	├─ header 7.2   first seen 0s   last seen 7s   syscalls openat
//	├─ header 7.4   first seen 1s   last seen 9s   syscalls read
//	└─ tree
//	   ├─ * /usr/bin/proc                 7.2 7.4
//	   │  ├─ / tmp
//	   │  │  ├─ / shared                   7.2[0s-0s] 7.4[1s-1s]
//	   │  │  └─ / only-7.4                 7.4[2s-2s]
//	   │  ├─ ? replica.redis.local
//	   │  │  ├─ A                          7.2[3s-3s]
//	   │  │  └─ AAAA                       7.4[4s-4s]
//	   │  ├─ # openat                      7.2[5s-5s]
//	   │  ├─ # read                        7.4[6s-6s]
//	   │  └─ & AF_INET
//	   │     ├─ > 0.0.0.0:6379             7.2[7s-7s]
//	   │     └─ < 10.0.1.8:6379            7.4[8s-8s]
//	   ├─ ~ /data                          7.2
//	   └─ ~ /cache                         7.4
func wpEncodingProfile(t testing.TB) (*profile.Profile, time.Time) {
	t.Helper()
	model.SECLConstants() // the names of the address families of the socket nodes
	m, _ := newWPManager(t)
	base := time.Now().Add(-time.Minute)
	at := func(s int) time.Time { return base.Add(time.Duration(s) * time.Second) }
	events := []*model.Event{
		wpOpen(wpTag1, at(0), "/tmp/shared"),
		wpOpen(wpTag2, at(1), "/tmp/shared"),
		wpOpen(wpTag2, at(2), "/tmp/only-7.4"),
		wpDNS(wpTag1, at(3), "replica.redis.local", 1),
		wpDNS(wpTag2, at(4), "replica.redis.local", 28),
		wpSyscalls(wpTag1, at(5), model.SysOpenat),
		wpSyscalls(wpTag2, at(6), model.SysRead),
		wpBind(wpTag1, at(7), "0.0.0.0", 6379),
		wpConnect(wpTag2, at(8), "10.0.1.8", 6379),
		wpMount(wpTag1, at(0), "/data"),
		wpMount(wpTag2, at(1), "/cache"),
	}
	var p *profile.Profile
	for _, event := range events {
		p = wpInsert(t, m, event)
	}
	return p, base
}

// wpNewLoadedProfile returns an empty profile with the options of a profile loaded from the local storage.
func wpNewLoadedProfile() *profile.Profile {
	return profile.New()
}

// wpRenderImageTagDumps renders the activity dump of each image tag of a profile.
func wpRenderImageTagDumps(t *testing.T, p *profile.Profile, base time.Time) map[string]string {
	t.Helper()
	dumps, err := p.EncodeImageTagDumps(config.Protobuf, false)
	require.NoError(t, err)
	out := make(map[string]string, len(dumps))
	for _, d := range dumps {
		dump := &adproto.SecDump{}
		require.NoError(t, dump.UnmarshalVT(d.Data.Bytes()))
		out[d.ImageTag] = wpRenderDump(dump, base)
	}
	return out
}

// A workload profile persisted on the local storage is loaded back as it was: the same dump for each image tag,
// headers included, and the same encoding once encoded again.
func TestWorkloadProfile_LocalStorageRoundTrip(t *testing.T) {
	p, base := wpEncodingProfile(t)
	encoded, err := p.Encode(config.Profile)
	require.NoError(t, err)

	loaded := wpNewLoadedProfile()
	require.NoError(t, loaded.DecodeFromReader(bytes.NewReader(encoded.Bytes()), config.Profile))

	want := wpRenderImageTagDumps(t, p, base)
	require.Len(t, want, 2)
	assert.NotEmpty(t, want[wpTag1])
	assert.NotEmpty(t, want[wpTag2])
	assert.Equal(t, want, wpRenderImageTagDumps(t, loaded, base), "each image tag has the same dump once loaded")
	for _, tag := range []string{wpTag1, wpTag2} {
		want, got := wpHeader(t, p, tag), wpHeader(t, loaded, tag)
		assert.Equal(t, want.FirstSeenNano, got.FirstSeenNano, "the first seen of %s is loaded as it was", tag)
		assert.Equal(t, want.LastSeenNano, got.LastSeenNano, "the last seen of %s is loaded as it was", tag)
		assert.Equal(t, want.Syscalls, got.Syscalls, "the syscalls of %s are loaded as they were", tag)
		assert.ElementsMatch(t, want.Tags, got.Tags, "the tags of %s are loaded as they were", tag)
	}

	reencoded, err := loaded.Encode(config.Profile)
	require.NoError(t, err)
	assert.Equal(t, encoded.Len(), reencoded.Len(), "the loaded profile encodes to the same size")
}

// The activity dump of the whole tree, with every image tag, is decoded back as it was.
func TestWorkloadProfile_SecDumpRoundTrip(t *testing.T) {
	p, base := wpEncodingProfile(t)
	encoded, err := p.EncodeSecDumpProtobuf()
	require.NoError(t, err)
	dump := &adproto.SecDump{}
	require.NoError(t, dump.UnmarshalVT(encoded.Bytes()))
	rendered := wpRenderDump(dump, base)
	assert.Equal(t, `* proc 7.2[t0-t7] 7.4[t1-t8]
  / tmp 7.2[t0-t0] 7.4[t1-t2]
    / only-7.4 7.4[t2-t2]
    / shared 7.2[t0-t0] 7.4[t1-t1]
  ? replica.redis.local 7.2[t3-t3] 7.4[t4-t4]
    A 7.2[t3-t3]
    AAAA 7.4[t4-t4]
  & AF_INET 7.2[t7-t7] 7.4[t8-t8]
    > 0.0.0.0:6379 7.2[t7-t7]
    < 10.0.1.8:6379 7.4[t8-t8]
  # openat 7.2[t5-t5]
  # read 7.4[t6-t6]
~ /cache 7.4[t1-t1]
~ /data 7.2[t0-t0]
`, rendered, "the activity dump of the whole tree holds every node with every image tag")

	decoded := profile.New()
	require.NoError(t, decoded.DecodeSecDumpProtobuf(bytes.NewReader(encoded.Bytes())))
	require.NotNil(t, decoded.GetWorkloadSelector())
	assert.Equal(t, testImageName, decoded.GetWorkloadSelector().Image)
	assert.Equal(t, "*", decoded.GetWorkloadSelector().Tag, "multi-version SecDump decode should use wildcard selector tag")
	reencoded, err := decoded.EncodeSecDumpProtobuf()
	require.NoError(t, err)
	again := &adproto.SecDump{}
	require.NoError(t, again.UnmarshalVT(reencoded.Bytes()))
	assert.Equal(t, rendered, wpRenderDump(again, base), "the decoded activity dump encodes the same tree")

	profileEncoded, err := decoded.Encode(config.Profile)
	require.NoError(t, err)
	reloadedProfile := wpNewLoadedProfile()
	require.NoError(t, reloadedProfile.DecodeFromReader(bytes.NewReader(profileEncoded.Bytes()), config.Profile))
	assert.ElementsMatch(t, []string{wpTag1, wpTag2}, reloadedProfile.GetVersions())
	assert.Contains(t, wpHeader(t, reloadedProfile, wpTag1).Tags, "image_name:"+testImageName)
	assert.Contains(t, wpHeader(t, reloadedProfile, wpTag1).Tags, "image_tag:"+wpTag1)
	assert.NotContains(t, wpHeader(t, reloadedProfile, wpTag1).Tags, "image_tag:"+wpTag2, "multi-version SecDump decode must not mix version tags")
	assert.Contains(t, wpHeader(t, reloadedProfile, wpTag2).Tags, "image_tag:"+wpTag2)
	assert.NotContains(t, wpHeader(t, reloadedProfile, wpTag2).Tags, "image_tag:"+wpTag1)
	assert.Equal(t, wpHeader(t, p, wpTag1).Syscalls, wpHeader(t, reloadedProfile, wpTag1).Syscalls, "version 1 syscalls stay isolated")
	assert.Equal(t, wpHeader(t, p, wpTag2).Syscalls, wpHeader(t, reloadedProfile, wpTag2).Syscalls, "version 2 syscalls stay isolated")
}

func TestWorkloadProfile_SecDumpDecodeTaglessNormalizesVersion(t *testing.T) {
	t.Run("empty tree normalizes to latest", func(t *testing.T) {
		dump := &adproto.SecDump{
			Metadata: &adproto.Metadata{Name: "tagless-dump"},
			Tags:     []string{"image_name:nginx", "env:prod"},
			Syscalls: []uint32{2},
		}
		raw, err := dump.MarshalVT()
		require.NoError(t, err)

		decoded := profile.New()
		require.NoError(t, decoded.DecodeSecDumpProtobuf(bytes.NewReader(raw)))
		assert.Equal(t, []string{"latest"}, decoded.GetVersions(), "tagless SecDump should normalize empty image_tag to latest instead of creating an empty key")
		assert.NotContains(t, decoded.GetVersions(), "")
		assert.Contains(t, wpHeader(t, decoded, "latest").Tags, "env:prod")
		assert.Equal(t, []uint32{2}, wpHeader(t, decoded, "latest").Syscalls)
	})

	t.Run("single tree version reuses tree tag", func(t *testing.T) {
		dump := &adproto.SecDump{
			Metadata: &adproto.Metadata{Name: "tagless-tree-dump"},
			Tags:     []string{"image_name:nginx", "env:staging"},
			Syscalls: []uint32{59},
			Mounts: []*adproto.MountNode{
				{
					MountPoint: "/data",
					NodeBase: &adproto.NodeBase{
						Seen: map[string]*adproto.ImageTagTimes{
							"v1": {FirstSeen: 1000, LastSeen: 2000},
						},
					},
				},
			},
		}
		raw, err := dump.MarshalVT()
		require.NoError(t, err)

		decoded := profile.New()
		require.NoError(t, decoded.DecodeSecDumpProtobuf(bytes.NewReader(raw)))
		assert.Equal(t, []string{"v1"}, decoded.GetVersions())
		assert.Contains(t, wpHeader(t, decoded, "v1").Tags, "env:staging")
		assert.Equal(t, []uint32{59}, wpHeader(t, decoded, "v1").Syscalls)
		require.NotNil(t, decoded.GetWorkloadSelector())
		assert.Equal(t, "v1", decoded.GetWorkloadSelector().Tag)
	})
}

func TestWorkloadProfile_DumpHeaderDNSNames(t *testing.T) {
	m, _ := newWPManager(t)
	now := time.Now()
	p := wpInsert(t, m, wpDNS(wpTag1, now, "v1.example.com", 1))
	wpInsert(t, m, wpDNS(wpTag1, now, "shared.example.com", 1))
	wpInsert(t, m, wpDNS(wpTag2, now, "shared.example.com", 28))
	wpInsert(t, m, wpDNS(wpTag2, now, "v2.example.com", 1))
	wpInsert(t, m, wpOpen("7.6", now, "/tmp/no-dns"))

	dumps, err := p.EncodeImageTagDumps(config.Protobuf, false)
	require.NoError(t, err)
	require.Len(t, dumps, 3)

	byTag := make(map[string]profile.ImageTagDump, len(dumps))
	for _, d := range dumps {
		byTag[d.ImageTag] = d
	}

	assert.ElementsMatch(t, []string{"v1.example.com", "shared.example.com"}, byTag[wpTag1].Header.DNSNames.Keys())
	assert.ElementsMatch(t, []string{"v2.example.com", "shared.example.com"}, byTag[wpTag2].Header.DNSNames.Keys())
	assert.Empty(t, byTag["7.6"].Header.DNSNames.Keys())

	rawHeader, err := json.Marshal(byTag["7.6"].Header)
	require.NoError(t, err)
	assert.Contains(t, string(rawHeader), `"dns_names":[]`)

	p.Lock()
	p.PopulateHeaderDNSNamesLocked()
	allDNS := p.Header.DNSNames.Keys()
	p.Unlock()
	assert.ElementsMatch(t, []string{"v1.example.com", "v2.example.com", "shared.example.com"}, allDNS)

	p.Lock()
	p.ActivityTree.EvictImageTag(wpTag1)
	p.PopulateHeaderDNSNamesLocked()
	afterEvictDNS := p.Header.DNSNames.Keys()
	p.Unlock()
	assert.ElementsMatch(t, []string{"v2.example.com", "shared.example.com"}, afterEvictDNS)

	dumps, err = p.EncodeImageTagDumps(config.Protobuf, false)
	require.NoError(t, err)
	for _, d := range dumps {
		switch d.ImageTag {
		case wpTag1:
			assert.Empty(t, d.Header.DNSNames.Keys())
		case wpTag2:
			assert.ElementsMatch(t, []string{"v2.example.com", "shared.example.com"}, d.Header.DNSNames.Keys())
		}
	}
}

func benchmarkWorkloadProfileEncoding(b *testing.B, encode func(p *profile.Profile) (*bytes.Buffer, error)) {
	p, _ := wpEncodingProfile(b)
	size := 0
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		raw, err := encode(p)
		if err != nil {
			b.Fatal(err)
		}
		size = raw.Len()
	}
	b.ReportMetric(float64(size), "output_size")
}

func BenchmarkWorkloadProfileProtobufEncoding(b *testing.B) {
	benchmarkWorkloadProfileEncoding(b, func(p *profile.Profile) (*bytes.Buffer, error) {
		return p.EncodeSecDumpProtobuf()
	})
}

func BenchmarkWorkloadProfileJSONEncoding(b *testing.B) {
	benchmarkWorkloadProfileEncoding(b, func(p *profile.Profile) (*bytes.Buffer, error) {
		return p.EncodeJSON("")
	})
}
