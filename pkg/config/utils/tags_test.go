// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package utils

import (
	"testing"

	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	"github.com/stretchr/testify/assert"
)

func TestGetConfiguredaTags(t *testing.T) {
	mockConfig := configmock.New(t)

	set1 := []string{"1", "2", "3"}

	mockConfig.SetInTest("tags", set1)
	assert.Equal(t, set1, GetConfiguredTags(mockConfig, false))
}

func TestGetConfiguredaTagsExtraTags(t *testing.T) {
	mockConfig := configmock.New(t)

	set1 := []string{"1", "2", "3"}

	mockConfig.SetInTest("extra_tags", set1)
	assert.Equal(t, set1, GetConfiguredTags(mockConfig, false))
}

func TestGetConfiguredaTagsDSD(t *testing.T) {
	mockConfig := configmock.New(t)

	set1 := []string{"1", "2", "3"}

	mockConfig.SetInTest("dogstatsd_tags", set1)
	assert.Equal(t, []string{}, GetConfiguredTags(mockConfig, false))
	assert.Equal(t, set1, GetConfiguredTags(mockConfig, true))
}

func TestGetConfiguredaTagsCombined(t *testing.T) {
	mockConfig := configmock.New(t)

	set1 := []string{"1", "2", "3"}
	set2 := []string{"4", "5", "6"}
	set3 := []string{"7", "8", "9"}

	mockConfig.SetInTest("tags", set1)
	mockConfig.SetInTest("extra_tags", set2)
	mockConfig.SetInTest("dogstatsd_tags", set3)

	expected := append(set1, set2...)
	assert.Equal(t, expected, GetConfiguredTags(mockConfig, false))

	expected = append(expected, set3...)
	assert.Equal(t, expected, GetConfiguredTags(mockConfig, true))
}

func TestGetConfiguredTagsEnvVarsSplitOnCommas(t *testing.T) {
	t.Setenv("DD_TAGS_USE_COMMA_SEPARATOR", "true")
	t.Setenv("DD_TAGS", "env:prod,team:infra region:us")
	t.Setenv("DD_EXTRA_TAGS", "a:1, b:2")
	t.Setenv("DD_DOGSTATSD_TAGS", "c:3,d:4")

	mockConfig := configmock.New(t)

	assert.Equal(t, []string{"env:prod", "team:infra", "region:us", "a:1", "b:2"}, GetConfiguredTags(mockConfig, false))
	assert.Equal(t, []string{"env:prod", "team:infra", "region:us", "a:1", "b:2", "c:3", "d:4"}, GetConfiguredTags(mockConfig, true))
}

func TestGetConfiguredTagsYAMLKeepsCommas(t *testing.T) {
	mockConfig := configmock.NewFromYAML(t, `
tags:
  - company:contoso, inc
  - company:contoso inc
extra_tags:
  - a:1,b:2
dogstatsd_tags:
  - c:3,d:4
`)

	// A comma inside a YAML list item stays part of the tag, as before.
	assert.Equal(t, []string{"company:contoso, inc", "company:contoso inc", "a:1,b:2", "c:3,d:4"}, GetConfiguredTags(mockConfig, true))
}

func TestGetConfiguredTagsEnvVarOverridesYAML(t *testing.T) {
	t.Setenv("DD_TAGS_USE_COMMA_SEPARATOR", "true")
	t.Setenv("DD_TAGS", "env:prod,team:infra")
	mockConfig := configmock.NewFromYAML(t, `
tags:
  - company:contoso, inc
`)

	assert.Equal(t, []string{"env:prod", "team:infra"}, GetConfiguredTags(mockConfig, false))
}

func TestGetConfiguredTagsRuntimeValueKeepsCommas(t *testing.T) {
	mockConfig := configmock.New(t)
	mockConfig.SetInTest("dogstatsd_tags", []string{"version:build,42"})

	assert.Equal(t, []string{"version:build,42"}, GetTagsSetting(mockConfig, "dogstatsd_tags"))
}

func TestSplitCommaSeparatedTags(t *testing.T) {
	assert.Equal(t, []string{}, splitCommaSeparatedTags(nil))
	assert.Equal(t, []string{"a:1", "b:2", "c"}, splitCommaSeparatedTags([]string{"a:1,b:2", "c"}))
	assert.Equal(t, []string{"a:1", "b:2"}, splitCommaSeparatedTags([]string{",a:1 ,, b:2 ", " "}))
}

func TestGetConfiguredTagsMixedSeparators(t *testing.T) {
	t.Run("comma and space", func(t *testing.T) {
		t.Setenv("DD_TAGS_USE_COMMA_SEPARATOR", "true")
		t.Setenv("DD_TAGS", "env:prod, team:infra, foo:bar")
		mockConfig := configmock.New(t)

		assert.Equal(t, []string{"env:prod", "team:infra", "foo:bar"}, GetConfiguredTags(mockConfig, false))
	})

	t.Run("commas and spaces combined", func(t *testing.T) {
		t.Setenv("DD_TAGS_USE_COMMA_SEPARATOR", "true")
		t.Setenv("DD_TAGS", "env:prod,team:infra, foo:bar baz:quz")
		mockConfig := configmock.New(t)

		assert.Equal(t, []string{"env:prod", "team:infra", "foo:bar", "baz:quz"}, GetConfiguredTags(mockConfig, false))
	})
}

func TestGetConfiguredTagsEnvVarsKeepCommasByDefault(t *testing.T) {
	t.Setenv("DD_TAGS", "env:prod,team:infra region:us")
	t.Setenv("DD_DOGSTATSD_TAGS", "c:3,d:4")

	mockConfig := configmock.New(t)

	assert.Equal(t, []string{"env:prod,team:infra", "region:us", "c:3,d:4"}, GetConfiguredTags(mockConfig, true))
}

func TestGetConfiguredTagsCommaSeparatorFromYAML(t *testing.T) {
	t.Setenv("DD_TAGS", "env:prod,team:infra")
	mockConfig := configmock.NewFromYAML(t, `
tags_use_comma_separator: true
`)

	assert.Equal(t, []string{"env:prod", "team:infra"}, GetConfiguredTags(mockConfig, false))
}

func TestGetConfiguredTagsEnvVarJSONArray(t *testing.T) {
	for _, enabled := range []string{"false", "true"} {
		t.Run("tags_use_comma_separator="+enabled, func(t *testing.T) {
			t.Setenv("DD_TAGS_USE_COMMA_SEPARATOR", enabled)
			t.Setenv("DD_TAGS", `["env:prod","team:infra"]`)
			mockConfig := configmock.New(t)

			// A JSON array is decoded into separate tags before any comma splitting.
			assert.Equal(t, []string{"env:prod", "team:infra"}, GetConfiguredTags(mockConfig, false))
		})
	}
}
