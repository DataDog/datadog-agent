// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package sbom

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	sbompb "github.com/DataDog/datadog-agent/pkg/proto/pbgo/sbom"
	"github.com/DataDog/datadog-agent/pkg/sbom/usage"
)

func imageReport(image string, keys ...uint64) *usage.Report {
	r := &usage.Report{KeyKind: usage.KeyImage, ImageID: image, ContainerIDs: []string{"c1"}}
	for _, key := range keys {
		r.Keys = append(r.Keys, key)
		r.LastSeen = append(r.LastSeen, 10)
		r.Flags = append(r.Flags, 0)
	}
	return r
}

// TestUsageStreamReports checks that the stream keeps the latest report of
// each workload, wakes once for a burst, and hands each changed key once.
func TestUsageStreamReports(t *testing.T) {
	var s UsageStream
	changed := s.Changed()

	first := imageReport("sha256:a", 1)
	s.Set(first)
	s.Set(imageReport("sha256:b", 2))
	latest := imageReport("sha256:a", 1, 3)
	s.Set(latest)

	select {
	case <-changed:
	default:
		t.Fatal("Set left Changed empty")
	}
	select {
	case <-changed:
		t.Fatal("a burst of reports woke the receiver twice")
	default:
	}

	assert.ElementsMatch(t, []UsageKey{{Kind: usage.KeyImage, ID: "sha256:a"}, {Kind: usage.KeyImage, ID: "sha256:b"}}, s.TakeChanged())
	assert.Empty(t, s.TakeChanged())
	assert.Same(t, latest, s.Report(UsageKey{Kind: usage.KeyImage, ID: "sha256:a"}))

	s.Forget(UsageKey{Kind: usage.KeyImage, ID: "sha256:a"})
	assert.Nil(t, s.Report(UsageKey{Kind: usage.KeyImage, ID: "sha256:a"}))
	assert.NotNil(t, s.Report(UsageKey{Kind: usage.KeyImage, ID: "sha256:b"}))

	var empty UsageStream
	assert.Nil(t, empty.Report(UsageKey{}))
	empty.Forget(UsageKey{})
}

func TestUsageKeyOf(t *testing.T) {
	assert.Equal(t, UsageKey{Kind: usage.KeyHost}, UsageKeyOf(&usage.Report{KeyKind: usage.KeyHost}))
	assert.Equal(t, UsageKey{Kind: usage.KeyImage, ID: "sha256:a"}, UsageKeyOf(imageReport("sha256:a")))
	assert.Equal(t, UsageKey{Kind: usage.KeyContainer, ID: "c1"}, UsageKeyOf(&usage.Report{KeyKind: usage.KeyContainer, ContainerIDs: []string{"c1"}}))
}

func TestUsageProtoRoundTrip(t *testing.T) {
	host := &usage.Report{
		Keys:          []uint64{1, 2},
		LastSeen:      []int64{10, 20},
		Flags:         []uint8{usage.FlagSetuid, usage.FlagRoot},
		ObservedSince: 5,
		Truncated:     true,
		KeyKind:       usage.KeyHost,
		Replaced:      []usage.Replaced{{Key: 1, ReplacedAt: 8, LastSeen: 7, Flags: usage.FlagRoot, StillRunning: true}},
	}
	for _, r := range []*usage.Report{host, imageReport("sha256:a", 1, 2)} {
		wire, err := proto.Marshal(UsageToProto(r))
		require.NoError(t, err)
		var m sbompb.SBOMUsage
		require.NoError(t, proto.Unmarshal(wire, &m))
		got, err := UsageFromProto(&m)
		require.NoError(t, err)
		assert.Equal(t, r, got)
	}
}

func TestUsageFromProtoRejects(t *testing.T) {
	for name, m := range map[string]*sbompb.SBOMUsage{
		"another version": {Version: usage.Version + 1},
		"large key kind":  {Version: usage.Version, KeyKind: 256},
		"invalid report":  {Version: usage.Version, Keys: []uint64{1}},
		"replaced flags":  {Version: usage.Version, Replaced: []*sbompb.SBOMReplacedBuild{{Key: 1, ReplacedAt: 1, LastSeen: 1, Flags: 256}}},
	} {
		_, err := UsageFromProto(m)
		assert.Error(t, err, name)
	}
}

// TestUsageFlareContent checks that the flare file of a report holds its flags
// as numbers, on one line.
func TestUsageFlareContent(t *testing.T) {
	content, err := usageFlareContent(&usage.Report{
		Keys:     []uint64{1, 2},
		LastSeen: []int64{10, 20},
		Flags:    []uint8{0, usage.FlagRoot | usage.FlagSetuid},
		KeyKind:  usage.KeyHost,
	})
	require.NoError(t, err)
	assert.Contains(t, string(content), `"Keys":[1,2],"LastSeen":[10,20]`)
	assert.Contains(t, string(content), fmt.Sprintf(`"Flags":[0,%d]`, usage.FlagRoot|usage.FlagSetuid))
	assert.NotContains(t, string(content), "\n")
}

func TestUsageFlareFile(t *testing.T) {
	assert.Equal(t, "sbom-usage/host.json", usageFlareFile(UsageKey{Kind: usage.KeyHost}))
	assert.Equal(t, "sbom-usage/image-sha256_abc.json", usageFlareFile(UsageKey{Kind: usage.KeyImage, ID: "sha256:abc"}))
	assert.Equal(t, "sbom-usage/container-docker.io_foo_bar.json", usageFlareFile(UsageKey{Kind: usage.KeyContainer, ID: "docker.io/foo/bar"}))
}

func TestUsageStreamReportsSnapshot(t *testing.T) {
	var s UsageStream
	assert.Empty(t, s.Reports())
	r := imageReport("sha256:a", 1)
	s.Set(r)
	assert.Equal(t, map[UsageKey]*usage.Report{{Kind: usage.KeyImage, ID: "sha256:a"}: r}, s.Reports())
}

// TestUsageStreamBounds checks that the stream lets the reports set least
// recently go once their keys pass the bound, with the changes of the reports
// that go.
func TestUsageStreamBounds(t *testing.T) {
	var s UsageStream
	keys := func(n int) []uint64 {
		k := make([]uint64, n)
		for i := range k {
			k[i] = uint64(i + 1)
		}
		return k
	}
	s.Set(imageReport("sha256:a", keys(maxUsageKeys/2)...))
	s.Set(imageReport("sha256:b", keys(maxUsageKeys/2)...))
	s.Set(imageReport("sha256:c", 1))

	assert.Nil(t, s.Report(UsageKey{Kind: usage.KeyImage, ID: "sha256:a"}), "the oldest report stayed past the bound")
	assert.NotNil(t, s.Report(UsageKey{Kind: usage.KeyImage, ID: "sha256:b"}))
	assert.NotNil(t, s.Report(UsageKey{Kind: usage.KeyImage, ID: "sha256:c"}))
	assert.ElementsMatch(t, []UsageKey{{Kind: usage.KeyImage, ID: "sha256:b"}, {Kind: usage.KeyImage, ID: "sha256:c"}}, s.TakeChanged())
	assert.Equal(t, maxUsageKeys/2+1, s.keys)

	s.Set(imageReport("sha256:b", 1))
	s.Forget(UsageKey{Kind: usage.KeyImage, ID: "sha256:c"})
	assert.Equal(t, 1, s.keys, "a report that replaces or leaves keeps the count of keys")
}

// TestUsageStreamChangeAll checks that ChangeAll hands every report kept to
// the next TakeChanged, for a check that starts after reports arrived.
func TestUsageStreamChangeAll(t *testing.T) {
	var s UsageStream
	s.Set(imageReport("sha256:a", 1))
	s.Set(imageReport("sha256:b", 2))
	s.TakeChanged()
	<-s.Changed()

	s.ChangeAll()
	select {
	case <-s.Changed():
	default:
		t.Fatal("ChangeAll left Changed empty")
	}
	assert.ElementsMatch(t, []UsageKey{{Kind: usage.KeyImage, ID: "sha256:a"}, {Kind: usage.KeyImage, ID: "sha256:b"}}, s.TakeChanged())
}

// FuzzUsageFromProto checks that any usage message decodes to a valid report
// or to an error, and that a report it gives joins an index.
func FuzzUsageFromProto(f *testing.F) {
	seed, err := proto.Marshal(UsageToProto(imageReport("sha256:a", 1, 2)))
	if err != nil {
		f.Fatal(err)
	}
	f.Add(seed)
	f.Add([]byte{})

	var b usage.Builder
	b.Add(usage.Component{BOMRef: "bash", Class: usage.ClassOS}, "/usr/bin/bash")
	x := b.Build("", time.Time{}, time.Time{})

	f.Fuzz(func(t *testing.T, data []byte) {
		var m sbompb.SBOMUsage
		if proto.Unmarshal(data, &m) != nil {
			return
		}
		r, err := UsageFromProto(&m)
		if err != nil {
			return
		}
		if err := r.Validate(); err != nil {
			t.Fatalf("UsageFromProto gave an invalid report: %v", err)
		}
		if n := len(usage.Join(x, r)); n != x.Len() {
			t.Fatalf("Join = %d usages, want %d", n, x.Len())
		}
	})
}
