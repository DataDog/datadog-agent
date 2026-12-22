// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package kind

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDecode(t *testing.T) {
	cfg, err := Decode(nil, "environment.kind")
	require.NoError(t, err)
	assert.Equal(t, Config{}, cfg)

	cfg, err = Decode([]byte("version: \"1.31.0\"\nnodes: 2\n"), "environment.kind")
	require.NoError(t, err)
	assert.Equal(t, Config{Version: "1.31.0", Nodes: 2}, cfg)
}

func TestDecodeRejectsBadVersion(t *testing.T) {
	for _, version := range []string{"1.31", "v1.31.0", "latest"} {
		_, err := Decode([]byte("version: "+version+"\n"), "environment.kind")
		require.Error(t, err, "version %q", version)
		assert.Contains(t, err.Error(), "environment.kind.version")
	}
}

func TestDecodeRejectsNegativeNodes(t *testing.T) {
	_, err := Decode([]byte("nodes: -1\n"), "environment.kind")
	require.ErrorContains(t, err, "environment.kind.nodes")
}

func TestDecodeRejectsUnknownFields(t *testing.T) {
	_, err := Decode([]byte("workers: 2\n"), "environment.kind")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "environment.kind")
	assert.Contains(t, err.Error(), "workers")
}
