// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package k8smetadata

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/comp/core/tagger/taglist"
)

func TestMetadataAsTags(t *testing.T) {
	tests := []struct {
		name           string
		k              string
		v              string
		metadataAsTags map[string]string
		want           []string
		wantHigh       []string
		wantStandard   []string
	}{
		{
			name:           "nominal case",
			k:              "foo",
			v:              "bar",
			metadataAsTags: map[string]string{"foo": "foo"},
			want:           []string{"foo:bar"},
		},
		{
			name:           "label tpl var",
			k:              "foo",
			v:              "bar",
			metadataAsTags: map[string]string{"foo": "%%label%%"},
			want:           []string{"foo:bar"},
		},
		{
			name:           "annotation tpl var",
			k:              "foo",
			v:              "bar",
			metadataAsTags: map[string]string{"foo": "%%annotation%%"},
			want:           []string{"foo:bar"},
		},
		{
			name:           "env tpl var",
			k:              "foo",
			v:              "bar",
			metadataAsTags: map[string]string{"foo": "%%env%%"},
			want:           []string{"foo:bar"},
		},
		{
			name:           "label tpl var with prefix",
			k:              "foo",
			v:              "bar",
			metadataAsTags: map[string]string{"foo": "prefix_%%label%%"},
			want:           []string{"prefix_foo:bar"},
		},
		{
			name:           "annotation tpl var with suffix",
			k:              "foo",
			v:              "bar",
			metadataAsTags: map[string]string{"foo": "%%annotation%%_suffix"},
			want:           []string{"foo_suffix:bar"},
		},
		{
			name:           "env tpl var with suffix",
			k:              "foo",
			v:              "bar",
			metadataAsTags: map[string]string{"foo": "%%env%%_suffix"},
			want:           []string{"foo_suffix:bar"},
		},
		{
			name:           "with wildcard",
			k:              "foo",
			v:              "bar",
			metadataAsTags: map[string]string{"fo*": "baz"},
			want:           []string{"baz:bar"},
		},
		{
			name:           "match all labels",
			k:              "foo",
			v:              "bar",
			metadataAsTags: map[string]string{"*": "%%label%%"},
			want:           []string{"foo:bar"},
		},
		{
			name:           "match all annotations",
			k:              "foo",
			v:              "bar",
			metadataAsTags: map[string]string{"*": "%%annotation%%"},
			want:           []string{"foo:bar"},
		},
		{
			name:           "match all envs",
			k:              "foo",
			v:              "bar",
			metadataAsTags: map[string]string{"*": "%%env%%"},
			want:           []string{"foo:bar"},
		},
		{
			name:           "nominal split case",
			k:              "foo",
			v:              "bar",
			metadataAsTags: map[string]string{"foo": "foo, app_foo"},
			want:           []string{"foo:bar", "app_foo:bar"},
		},
		{
			name:           "label tpl var with normal label",
			k:              "foo",
			v:              "bar",
			metadataAsTags: map[string]string{"foo": "%%label%% , app_foo"},
			want:           []string{"foo:bar", "app_foo:bar"},
		},
		{
			name:           "normal label and annotation tpl var with suffix",
			k:              "foo",
			v:              "bar",
			metadataAsTags: map[string]string{"foo": "app_foo,%%annotation%%_suffix"},
			want:           []string{"app_foo:bar", "foo_suffix:bar"},
		},
		{
			name:           "service is also a standard tag",
			k:              "ns.nl/tags-service",
			v:              "bar",
			metadataAsTags: map[string]string{"ns.nl/tags-service": "service"},
			want:           []string{"service:bar"},
			wantStandard:   []string{"service:bar"},
		},
		{
			name:           "service through a template variable is also a standard tag",
			k:              "service",
			v:              "bar",
			metadataAsTags: map[string]string{"*": "%%annotation%%"},
			want:           []string{"service:bar"},
			wantStandard:   []string{"service:bar"},
		},
		{
			name:           "service in a split list is also a standard tag",
			k:              "foo",
			v:              "bar",
			metadataAsTags: map[string]string{"foo": "app_foo, service"},
			want:           []string{"app_foo:bar", "service:bar"},
			wantStandard:   []string{"service:bar"},
		},
		{
			name:           "env and version are also standard tags",
			k:              "foo",
			v:              "bar",
			metadataAsTags: map[string]string{"foo": "env,version"},
			want:           []string{"env:bar", "version:bar"},
			wantStandard:   []string{"env:bar", "version:bar"},
		},
		{
			name:           "high cardinality service is not a standard tag",
			k:              "foo",
			v:              "bar",
			metadataAsTags: map[string]string{"foo": "+service"},
			want:           nil,
			wantHigh:       []string{"service:bar"},
			wantStandard:   nil,
		},
		{
			name:           "legacy wildcard with overlapping prefix and suffix",
			k:              "example.com/app",
			v:              "frontend",
			metadataAsTags: map[string]string{"example.com/app*app": "application"},
			want:           []string{"application:frontend"},
		},
		{
			name:           "legacy wildcard with trailing backslash",
			k:              "app-name",
			v:              "frontend",
			metadataAsTags: map[string]string{`app*\`: "application"},
			want:           []string{"application:frontend"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tagList := taglist.NewTagList()
			m, g := InitMetadataAsTags(tt.metadataAsTags)
			AddMetadataAsTags(tt.k, tt.v, m, g, tagList)
			tags, _, high, standard := tagList.Compute()
			assert.ElementsMatch(t, tt.want, tags)
			assert.ElementsMatch(t, tt.wantHigh, high)
			assert.ElementsMatch(t, tt.wantStandard, standard)
		})
	}
}

func TestResolveTag(t *testing.T) {
	testCases := []struct {
		tmpl, label, expected string
	}{
		{
			"kube_%%label%%", "app", "kube_app",
		},
		{
			"foo_%%label%%_bar", "app", "foo_app_bar",
		},
		{
			"%%label%%%%label%%", "app", "appapp",
		},
		{
			"kube_%%annotation%%", "app", "kube_app",
		},
		{
			"foo_%%annotation%%_bar", "app", "foo_app_bar",
		},
		{
			"%%annotation%%%%annotation%%", "app", "appapp",
		},
		{
			"kube_", "app", "kube_", // no template variable
		},
		{
			"kube_%%foo%%", "app", "kube_", // unsupported template variable
		},
	}

	for i, testCase := range testCases {
		t.Run(fmt.Sprintf("#%d", i), func(t *testing.T) {
			tagName := resolveTag(testCase.tmpl, testCase.label)
			assert.Equal(t, testCase.expected, tagName)
		})
	}
}

// TestCompileGlob checks that patterns match the keys they matched with github.com/gobwas/glob v0.2.3,
// which the Agent used before v1.1.0. The legacy column was recorded with v0.2.3.
func TestCompileGlob(t *testing.T) {
	tests := []struct {
		pattern string
		key     string
		legacy  bool // result with gobwas/glob v0.2.3
		want    bool
	}{
		// Overlapping prefix and suffix: v1.1.0 alone doesn't match these.
		{"example.com/app*app", "example.com/app", true, true},
		{"team-*-owner", "team-owner", true, true},
		{"b*b", "b", true, true},
		{"a**a", "a", true, true},
		// Unchanged between versions.
		{"example.com/app*app", "example.com/app-frontend-app", true, true},
		{"example.com/app*app", "example.com/frontend", false, false},
		{"app.kubernetes.io/*", "app.kubernetes.io/name", true, true},
		{"app.kubernetes.io/*", "app.kubernetes.io", false, false},
		{"*-owner", "team-owner", true, true},
		{"*", "anything", true, true},
		{"a*b*a", "aba", true, true},
		{"a*b*a", "aa", false, false},
		// Trailing backslash: v0.2.3 ignored it, v1.1.0 fails to compile.
		{`app*\`, "app-name", true, true},
		{`app*\`, `app-name\`, true, true},
		// Known difference kept from v1.1.0: an empty alternative matches more keys (adds tags, never drops them).
		{"{,team-}*x", "x", false, true},
	}
	for _, tt := range tests {
		t.Run(tt.pattern+"~"+tt.key, func(t *testing.T) {
			g, err := compileGlob(tt.pattern)
			require.NoError(t, err)
			assert.Equal(t, tt.want, g.Match(tt.key))
		})
	}
}
