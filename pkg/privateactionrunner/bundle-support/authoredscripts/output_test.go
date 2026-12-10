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

// restartServiceSchema mirrors the shape of the restart-service package schema:
// an object whose properties reference $defs.
var restartServiceSchema = map[string]any{
	"$schema": "https://json-schema.org/draft/2020-12/schema",
	"type":    "object",
	"properties": map[string]any{
		"service": map[string]any{"type": "string"},
		"before":  map[string]any{"$ref": "#/$defs/serviceState"},
		"after":   map[string]any{"$ref": "#/$defs/serviceState"},
		"pid":     map[string]any{"type": "integer"},
	},
	"required":             []any{"service", "after"},
	"additionalProperties": false,
	"$defs": map[string]any{
		"serviceState": map[string]any{
			"type":       "object",
			"properties": map[string]any{"active": map[string]any{"enum": []any{"active", "inactive", "failed"}}},
			"required":   []any{"active"},
		},
	},
}

func compileTestSchema(t *testing.T, schema map[string]any) *OutputSchema {
	t.Helper()
	compiled, err := CompileOutputSchema(schema)
	require.NoError(t, err)
	return compiled
}

func TestParseOutput_Valid(t *testing.T) {
	schema := compileTestSchema(t, restartServiceSchema)

	result, err := ParseOutput(schema, 0, `{"service":"nginx","before":{"active":"failed"},"after":{"active":"active"}}`+"\n")

	require.NoError(t, err)
	assert.Equal(t, map[string]any{
		"service": "nginx",
		"before":  map[string]any{"active": "failed"},
		"after":   map[string]any{"active": "active"},
	}, result)
}

func TestParseOutput_NonZeroExitIgnoresStdout(t *testing.T) {
	schema := compileTestSchema(t, restartServiceSchema)

	result, err := ParseOutput(schema, 3, "not json at all")

	require.NoError(t, err)
	assert.Nil(t, result)
}

func TestParseOutput_KeepsLargeIntegerPrecision(t *testing.T) {
	schema := compileTestSchema(t, restartServiceSchema)

	result, err := ParseOutput(schema, 0, `{"service":"x","after":{"active":"active"},"pid":9007199254740993}`)

	require.NoError(t, err)
	assert.Equal(t, json.Number("9007199254740993"), result.(map[string]any)["pid"])
	encoded, err := json.Marshal(result)
	require.NoError(t, err)
	assert.Contains(t, string(encoded), `"pid":9007199254740993`)
}

func TestParseOutput_Errors(t *testing.T) {
	schema := compileTestSchema(t, restartServiceSchema)
	tests := []struct {
		name      string
		stdout    string
		errSubstr string
	}{
		{name: "empty", stdout: "  \n", errSubstr: "output is empty"},
		{name: "not JSON", stdout: outputSecret, errSubstr: "not valid JSON: syntax error at byte offset"},
		{name: "truncated", stdout: `{"service":"` + outputSecret, errSubstr: "unexpected end of output"},
		{name: "trailing data", stdout: `{"service":"x","after":{"active":"active"}} ` + outputSecret, errSubstr: "exactly one JSON document"},
		{name: "second document", stdout: `{"service":"x","after":{"active":"active"}}{"service":"` + outputSecret + `"}`, errSubstr: "exactly one JSON document"},
		{name: "type mismatch", stdout: `{"service":"x","after":{"active":"active"},"pid":"` + outputSecret + `"}`, errSubstr: ".pid: got string, want integer"},
		{name: "enum mismatch in $defs", stdout: `{"service":"x","after":{"active":"` + outputSecret + `"}}`, errSubstr: ".after.active: value must be one of"},
		{name: "missing required", stdout: `{"service":"` + outputSecret + `"}`, errSubstr: "missing property 'after'"},
		{name: "unexpected property value", stdout: `{"service":"x","after":{"active":"active"},"extra":"` + outputSecret + `"}`, errSubstr: `additional properties "extra" not allowed`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := ParseOutput(schema, 0, tt.stdout)

			require.Error(t, err)
			assert.Nil(t, result)
			assert.Contains(t, err.Error(), tt.errSubstr)
			assert.NotContains(t, err.Error(), outputSecret)
		})
	}
}

func TestCompileOutputSchema_Invalid(t *testing.T) {
	_, err := CompileOutputSchema(map[string]any{"$ref": "#/$defs/missing"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid authored-script output schema")
}

func TestOutputSchemaCache_CompilesOncePerDigest(t *testing.T) {
	var cache OutputSchemaCache

	first, err := cache.Get("sha256:a", restartServiceSchema)
	require.NoError(t, err)
	// The digest identifies the package contents, so a hit never recompiles.
	second, err := cache.Get("sha256:a", map[string]any{"type": "string"})
	require.NoError(t, err)
	assert.Same(t, first, second)

	other, err := cache.Get("sha256:b", restartServiceSchema)
	require.NoError(t, err)
	assert.NotSame(t, first, other)

	_, err = cache.Get("sha256:c", map[string]any{"$ref": "#/$defs/missing"})
	require.Error(t, err)
	assert.NotContains(t, cache.entries, "sha256:c")
}

func TestOutputSchemaCache_ResetsWhenFull(t *testing.T) {
	var cache OutputSchemaCache
	for i := range maxCachedOutputSchemas {
		_, err := cache.Get(string(rune('a'+i%26))+string(rune(i)), restartServiceSchema)
		require.NoError(t, err)
	}
	require.Len(t, cache.entries, maxCachedOutputSchemas)

	_, err := cache.Get("overflow", restartServiceSchema)
	require.NoError(t, err)
	assert.Len(t, cache.entries, 1)
}
