// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

package fakeintake

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFargateGoMemLimit(t *testing.T) {
	params, err := NewParams()
	require.NoError(t, err)
	assert.Equal(t, "512MiB", fargateGoMemLimit(params.Memory), "default task memory")
	assert.Equal(t, "2048MiB", fargateGoMemLimit(4096))
}
