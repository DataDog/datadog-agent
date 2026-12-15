// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package fixtures

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDecodeDefaults(t *testing.T) {
	for _, section := range []string{"", "# only a comment\n"} {
		cfg, err := Decode([]byte(section), "environment")
		require.NoError(t, err, "section %q", section)
		assert.True(t, cfg.FakeIntake, "fakeintake defaults to true (section %q)", section)
	}
}

func TestDecodeExplicit(t *testing.T) {
	cfg, err := Decode([]byte("fakeintake: false\n"), "environment")
	require.NoError(t, err)
	assert.False(t, cfg.FakeIntake)
}

func TestDecodeRejectsUnknownFields(t *testing.T) {
	_, err := Decode([]byte("fakeintake: true\nnonsense: x\n"), "environment")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "environment")
	assert.Contains(t, err.Error(), "nonsense")
}
