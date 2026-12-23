// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package message

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/DataDog/datadog-agent/comp/logs/agent/config"
	"github.com/DataDog/datadog-agent/pkg/logs/sources"
)

type fakeTagFilter struct {
	drop map[string]bool
}

func (f *fakeTagFilter) Keep(tags []string) []string {
	out := make([]string, 0, len(tags))
	for _, tag := range tags {
		key, _, _ := strings.Cut(tag, ":")
		if !f.drop[key] {
			out = append(out, tag)
		}
	}
	return out
}

func (f *fakeTagFilter) RetainsTag(key, _ string) bool {
	return !f.drop[key]
}

func TestTransportTagsFiltersWithoutChangingStoredTags(t *testing.T) {
	cfg := &config.LogsConfig{
		SourceCategory: "cat",
		Tags:           []string{"cfg:tag", "e"},
	}
	source := sources.NewLogSource("", cfg)
	origin := NewOrigin(source)
	origin.SetTags([]string{"foo:bar", "baz"})
	source.SetTagFilterIfUnset(&fakeTagFilter{drop: map[string]bool{"foo": true}})

	filtered := origin.TransportTags()

	assert.Equal(t, []string{"baz", "sourcecategory:cat", "cfg:tag", "e"}, filtered)
	assert.Equal(t, []string{"foo:bar", "baz", "sourcecategory:cat", "cfg:tag", "e"}, origin.Tags())
}

func TestTransportTagsLen(t *testing.T) {
	joinedLen := func(o *Origin) int { return len(strings.Join(o.TransportTags(), ",")) }
	cfg := &config.LogsConfig{SourceCategory: "cat", Tags: []string{"cfg:tag", "foo:cfg"}}
	source := sources.NewLogSource("", cfg)
	var snapshots TagSnapshotter
	shared := []string{"foo:bar", "baz:qux"}
	newOrigin := func(messageTags ...string) *Origin {
		o := NewOrigin(source)
		o.SetTagsWithSnapshot(append(append([]string(nil), shared...), messageTags...), snapshots.Get(source, nil, shared), messageTags)
		return o
	}
	plain := NewOrigin(source)
	plain.SetTags([]string{"foo:bar", "baz"})

	assert.Equal(t, joinedLen(plain), plain.TransportTagsLen(func(s string) int { return len(s) }))
	assert.Equal(t, joinedLen(newOrigin("multiline:x")), newOrigin("multiline:x").TransportTagsLen(func(s string) int { return len(s) }))
	assert.Nil(t, snapshots.last.transportLen.Load(), "cached before the tag filter is resolved")

	source.SetTagFilterIfUnset(&fakeTagFilter{drop: map[string]bool{"foo": true, "sourcecategory": true}})
	for _, o := range []*Origin{plain, newOrigin(), newOrigin("foo:msg", "truncated:y"), newOrigin("multiline:x")} {
		assert.Equal(t, joinedLen(o), o.TransportTagsLen(func(s string) int { return len(s) }))
	}
	assert.NotNil(t, snapshots.last.transportLen.Load())

	withConfigTags := NewOrigin(source)
	ownTags := []string{"evt:1", "cfg:tag", "foo:cfg"}
	withConfigTags.SetTagsWithSnapshot(ownTags, snapshots.Get(source, nil, nil), ownTags)
	assert.Equal(t, joinedLen(withConfigTags), withConfigTags.TransportTagsLen(func(s string) int { return len(s) }))
	assert.Zero(t, (*Origin)(nil).TransportTagsLen(func(s string) int { return len(s) }))
}
