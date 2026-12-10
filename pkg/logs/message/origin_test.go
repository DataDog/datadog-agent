// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package message

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/DataDog/datadog-agent/comp/logs/agent/config"
	"github.com/DataDog/datadog-agent/pkg/logs/sources"
)

func TestSetTagsEmpty(t *testing.T) {
	cfg := &config.LogsConfig{}
	source := sources.NewLogSource("", cfg)
	origin := NewOrigin(source)
	origin.SetTags([]string{})
	assert.Equal(t, []string{}, origin.Tags())
	assert.Equal(t, "", origin.TagsToString())
	assert.Equal(t, []byte{}, origin.TagsPayload(nil))
}

func TestTagsWithConfigTagsOnly(t *testing.T) {
	cfg := &config.LogsConfig{
		Source:         "a",
		SourceCategory: "b",
		Tags:           []string{"c:d", "e"},
	}
	source := sources.NewLogSource("", cfg)
	origin := NewOrigin(source)
	assert.Equal(t, []string{"sourcecategory:b", "c:d", "e"}, origin.Tags())
	assert.Equal(t, "[dd ddsource=\"a\"][dd ddsourcecategory=\"b\"][dd ddtags=\"c:d,e\"]", string(origin.TagsPayload(nil)))
	assert.Equal(t, "sourcecategory:b,c:d,e", origin.TagsToString())
}

func TestHasTag(t *testing.T) {
	cfg := &config.LogsConfig{SourceCategory: "b", Tags: []string{"c:d"}}
	origin := NewOrigin(sources.NewLogSource("", cfg))
	origin.SetTags([]string{"foo:bar"})
	for _, tag := range origin.Tags() {
		assert.True(t, origin.HasTag(tag), tag)
	}
	assert.False(t, origin.HasTag("foo:baz"))
	assert.False(t, origin.HasTag("sourcecategory:"))
	assert.False(t, (*Origin)(nil).HasTag("foo:bar"))

	origin = NewOrigin(sources.NewLogSource("", &config.LogsConfig{}))
	assert.False(t, origin.HasTag("sourcecategory:"))
	assert.False(t, origin.HasTag("service:"))
	origin.SetService("journal")
	assert.True(t, origin.HasTag("service:journal"))
	assert.False(t, origin.HasTag("service:web"))

	origin = NewOrigin(sources.NewLogSource("", &config.LogsConfig{Service: "web"}))
	origin.SetService("ignored")
	assert.True(t, origin.HasTag("service:web"))
	assert.False(t, origin.HasTag("service:ignored"))

	cfg = &config.LogsConfig{Service: "MyService", SourceCategory: "Cat", Tags: []string{"Env:Prod"}}
	origin = NewOrigin(sources.NewLogSource("", cfg))
	origin.SetTags([]string{"Team:A"})
	for _, tag := range []string{"Env:Prod", "Team:A", "service:MyService", "sourcecategory:Cat"} {
		assert.True(t, origin.HasTag(tag), tag)
	}
	for _, tag := range []string{"env:prod", "team:a", "service:myservice", "sourcecategory:cat"} {
		assert.False(t, origin.HasTag(tag), tag)
	}
}

func TestSetTagsWithNoConfigTags(t *testing.T) {
	cfg := &config.LogsConfig{
		Source:         "a",
		SourceCategory: "b",
	}
	source := sources.NewLogSource("", cfg)
	origin := NewOrigin(source)
	origin.SetTags([]string{"foo:bar", "baz"})
	assert.Equal(t, []string{"foo:bar", "baz", "sourcecategory:b"}, origin.Tags())
	assert.Equal(t, "foo:bar,baz,sourcecategory:b", origin.TagsToString())
	assert.Equal(t, "[dd ddsource=\"a\"][dd ddsourcecategory=\"b\"][dd ddtags=\"foo:bar,baz\"]", string(origin.TagsPayload(nil)))
}

func TestSetTagsWithConfigTags(t *testing.T) {
	cfg := &config.LogsConfig{
		Source:         "a",
		SourceCategory: "b",
		Tags:           []string{"c:d", "e"},
	}
	source := sources.NewLogSource("", cfg)
	origin := NewOrigin(source)
	origin.SetTags([]string{"foo:bar", "baz"})
	assert.Equal(t, []string{"foo:bar", "baz", "sourcecategory:b", "c:d", "e"}, origin.Tags())
	assert.Equal(t, "foo:bar,baz,sourcecategory:b,c:d,e", origin.TagsToString())
	assert.Equal(t, "[dd ddsource=\"a\"][dd ddsourcecategory=\"b\"][dd ddtags=\"c:d,e,foo:bar,baz\"]", string(origin.TagsPayload(nil)))
}

func TestTagsPayloadWithConfigTagsAndExtraTags(t *testing.T) {
	cfg := &config.LogsConfig{
		Source:         "a",
		SourceCategory: "b",
		Tags:           []string{"c:d", "e"},
	}
	source := sources.NewLogSource("", cfg)
	origin := NewOrigin(source)
	origin.SetTags([]string{"foo:bar", "baz"})
	assert.Equal(t, "[dd ddsource=\"a\"][dd ddsourcecategory=\"b\"][dd ddtags=\"c:d,e,foo:bar,baz,processing:tag,second:tag\"]", string(origin.TagsPayload([]string{"processing:tag", "second:tag"})))
}

func TestTagMetadataBytes(t *testing.T) {
	tagGroups := [][]string{
		{"c:d", "e"},
		{"foo:bar", "baz"},
		{"processing:tag", "second:tag"},
	}

	assert.Equal(t, len("c:d,e,foo:bar,baz,processing:tag,second:tag"), TagMetadataBytes(tagGroups...))
	assert.Equal(t, 0, TagMetadataBytes())
}

func TestAppendTagMetadataBytes(t *testing.T) {
	base := TagMetadataBytes([]string{"c:d", "e"})

	assert.Equal(t, len("c:d,e,foo:bar,baz"), AppendTagMetadataBytes(base, []string{"foo:bar", "baz"}))
	assert.Equal(t, len("foo:bar,baz"), AppendTagMetadataBytes(0, []string{"foo:bar", "baz"}))
}

func TestDefaultSourceValueIsSourceFromConfig(t *testing.T) {
	var cfg *config.LogsConfig
	var source *sources.LogSource
	var origin *Origin

	cfg = &config.LogsConfig{Source: "foo"}
	source = sources.NewLogSource("", cfg)
	origin = NewOrigin(source)
	assert.Equal(t, "foo", origin.Source())

	origin.SetSource("bar")
	assert.Equal(t, "foo", origin.Source())

	cfg = &config.LogsConfig{}
	source = sources.NewLogSource("", cfg)
	origin = NewOrigin(source)
	assert.Equal(t, "", origin.Source())

	origin.SetSource("bar")
	assert.Equal(t, "bar", origin.Source())
}

func TestMappedSourceTakesPriority(t *testing.T) {
	t.Run("mapped overrides config source", func(t *testing.T) {
		cfg := &config.LogsConfig{Source: "config_source"}
		source := sources.NewLogSource("", cfg)
		origin := NewOrigin(source)
		origin.SetMappedSource("mapped_source")
		assert.Equal(t, "mapped_source", origin.Source())
	})

	t.Run("mapped overrides parser source", func(t *testing.T) {
		cfg := &config.LogsConfig{}
		source := sources.NewLogSource("", cfg)
		origin := NewOrigin(source)
		origin.SetSource("parser_source")
		origin.SetMappedSource("mapped_source")
		assert.Equal(t, "mapped_source", origin.Source())
	})

	t.Run("config source used when no mapped source", func(t *testing.T) {
		cfg := &config.LogsConfig{Source: "config_source"}
		source := sources.NewLogSource("", cfg)
		origin := NewOrigin(source)
		assert.Equal(t, "config_source", origin.Source())
	})

	t.Run("parser source used as final fallback", func(t *testing.T) {
		cfg := &config.LogsConfig{}
		source := sources.NewLogSource("", cfg)
		origin := NewOrigin(source)
		origin.SetSource("parser_source")
		assert.Equal(t, "parser_source", origin.Source())
	})
}

func TestDefaultServiceValueIsServiceFromConfig(t *testing.T) {
	var cfg *config.LogsConfig
	var source *sources.LogSource
	var origin *Origin

	cfg = &config.LogsConfig{Service: "foo"}
	source = sources.NewLogSource("", cfg)
	origin = NewOrigin(source)
	assert.Equal(t, "foo", origin.Service())

	origin.SetService("bar")
	assert.Equal(t, "foo", origin.Service())

	cfg = &config.LogsConfig{}
	source = sources.NewLogSource("", cfg)
	origin = NewOrigin(source)
	assert.Equal(t, "", origin.Service())

	origin.SetService("bar")
	assert.Equal(t, "bar", origin.Service())
}
