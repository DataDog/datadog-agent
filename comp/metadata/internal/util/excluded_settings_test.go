// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package util

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/comp/core/config"
)

func TestRemoveExcludedSettings(t *testing.T) {
	tests := []struct {
		name     string
		excluded []string
		expected map[string]interface{}
	}{
		{"nothing excluded", nil, map[string]interface{}{"a": map[string]interface{}{"b": 1, "c": 2}, "d": 3}},
		{"unknown settings", []string{"", "z", "a.z", "z.b", "d.b"}, map[string]interface{}{"a": map[string]interface{}{"b": 1, "c": 2}, "d": 3}},
		{"top level", []string{"d"}, map[string]interface{}{"a": map[string]interface{}{"b": 1, "c": 2}}},
		{"nested", []string{"a.b"}, map[string]interface{}{"a": map[string]interface{}{"c": 2}, "d": 3}},
		{"section", []string{"a"}, map[string]interface{}{"d": 3}},
		{"several, case and spaces ignored", []string{" A.b ", "D"}, map[string]interface{}{"a": map[string]interface{}{"c": 2}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			conf := config.NewMockWithOverrides(t, map[string]any{excludedSettingsKey: tt.excluded})
			settings := map[string]interface{}{"a": map[string]interface{}{"b": 1, "c": 2}, "d": 3}
			RemoveExcludedSettings(conf, settings)
			assert.Equal(t, tt.expected, settings)
		})
	}
}

func TestRemoveExcludedSettingsFromYAML(t *testing.T) {
	const input = "d:   3\na:\n  b: 1\n  c: 2\n"

	res, err := RemoveExcludedSettingsFromYAML(config.NewMock(t), input)
	require.NoError(t, err)
	assert.Equal(t, input, res)

	conf := config.NewMockWithOverrides(t, map[string]any{excludedSettingsKey: []string{"a.b"}})
	res, err = RemoveExcludedSettingsFromYAML(conf, input)
	require.NoError(t, err)
	assert.Equal(t, "a:\n    c: 2\nd: 3\n", res)

	_, err = RemoveExcludedSettingsFromYAML(conf, "a: [invalid")
	require.Error(t, err)
}
