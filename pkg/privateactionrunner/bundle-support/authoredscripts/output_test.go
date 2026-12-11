// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package authoredscripts

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const outputSecret = "hunter2-SECRET"

func TestParseOutput_Valid(t *testing.T) {
	result, err := ParseOutput(`{"service":"nginx","before":{"active":"failed"},"after":{"active":"active"}}` + "\n")

	require.NoError(t, err)
	assert.Equal(t, map[string]any{
		"service": "nginx",
		"before":  map[string]any{"active": "failed"},
		"after":   map[string]any{"active": "active"},
	}, result)
}

func TestParseOutput_KeepsLargeIntegerPrecision(t *testing.T) {
	result, err := ParseOutput(`{"pid":9007199254740993}`)

	require.NoError(t, err)
	assert.Equal(t, json.Number("9007199254740993"), result["pid"])
	encoded, err := json.Marshal(result)
	require.NoError(t, err)
	assert.Contains(t, string(encoded), `"pid":9007199254740993`)
}

func TestParseOutput_Errors(t *testing.T) {
	tests := []struct {
		name      string
		stdout    string
		errSubstr string
	}{
		{name: "empty", stdout: "  \n", errSubstr: "output is empty"},
		{name: "not JSON", stdout: outputSecret, errSubstr: "invalid JSON at byte offset"},
		{name: "truncated", stdout: `{"service":"` + outputSecret, errSubstr: "invalid JSON"},
		{name: "trailing data", stdout: `{"service":"x"} ` + outputSecret, errSubstr: "found data after the JSON document"},
		{name: "second document", stdout: `{"service":"x"}{"service":"` + outputSecret + `"}`, errSubstr: "found data after the JSON document"},
		{name: "array", stdout: `["` + outputSecret + `"]`, errSubstr: "expected a JSON object"},
		{name: "string", stdout: `"` + outputSecret + `"`, errSubstr: "expected a JSON object"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := ParseOutput(tt.stdout)

			require.Error(t, err)
			assert.Nil(t, result)
			assert.Contains(t, err.Error(), "error parsing managed script output: "+tt.errSubstr)
			assert.NotContains(t, err.Error(), outputSecret)
		})
	}
}
