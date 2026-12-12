// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build otlp

package ottl

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

// ParseFloat rounds 1.00000000000000001 to 1.0, so the two are equal as values
// while the tokens differ. set must still write its own token, or the extra
// digits would survive in the output.
func TestOTTLSetDoubleReplacesEquivalentToken(t *testing.T) {
	statement, err := compileOTTLMaskStatement(`set(attributes["x"], 1.0)`)
	require.NoError(t, err)
	c := AcquireOTTLContext([]byte(`{"x":1.00000000000000001,"y":"keep"}`))
	defer ReleaseOTTLContext(c)
	changed, err := c.ApplyMask(context.Background(), statement)
	require.NoError(t, err)
	require.True(t, changed)
	output := string(c.Content())
	require.NotContains(t, output, "00000000000000001")
	require.Equal(t, `{"x":1.0,"y":"keep"}`, output)
}

func TestOTTLSetDoubleWrites(t *testing.T) {
	for _, test := range []struct {
		name, input, pattern, output string
	}{
		{"nested field", `{"o":{"x":2.50000000000000001}}`, `set(attributes["o"]["x"], 2.5)`, `{"o":{"x":2.5}}`},
		{"array element", `{"a":[0.10000000000000000001]}`, `set(attributes["a"][0], 0.1)`, `{"a":[0.1]}`},
		{"integer token", `{"x":1}`, `set(attributes["x"], 1.0)`, `{"x":1.0}`},
		{"identical double", `{"x":1.5}`, `set(attributes["x"], 1.5)`, `{"x":1.5}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			statement, err := compileOTTLMaskStatement(test.pattern)
			require.NoError(t, err)
			c := AcquireOTTLContext([]byte(test.input))
			defer ReleaseOTTLContext(c)
			changed, err := c.ApplyMask(context.Background(), statement)
			require.NoError(t, err)
			require.True(t, changed, "a double is always installed")
			require.Equal(t, test.output, string(c.Content()))
		})
	}
}

// Every other scalar type compares exactly, so assigning the value a field
// already has is still a no-op that keeps the original bytes.
func TestOTTLSetEqualScalarKeepsOriginalBytes(t *testing.T) {
	for _, test := range []struct{ name, input, pattern string }{
		{"escaped string", ` { "x": "ab" } `, `set(attributes["x"], "ab")`},
		{"integer beyond double precision", ` { "x": 9007199254740993 } `, `set(attributes["x"], 9007199254740993)`},
		{"boolean", ` { "x": true } `, `set(attributes["x"], true)`},
		{"null", ` { "x": null } `, `set(attributes["x"], nil)`},
	} {
		t.Run(test.name, func(t *testing.T) {
			statement, err := compileOTTLMaskStatement(test.pattern)
			require.NoError(t, err)
			c := AcquireOTTLContext([]byte(test.input))
			defer ReleaseOTTLContext(c)
			changed, err := c.ApplyMask(context.Background(), statement)
			require.NoError(t, err)
			require.False(t, changed)
			require.Equal(t, test.input, string(c.Content()))
		})
	}
}
