// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

package netns

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/security/utils"
)

// A namespace can be flushed again through a pointer resolved before its first flush, which must not close it twice
func TestClosedNetworkNamespaceHasNoHandle(t *testing.T) {
	nsPath := utils.NewNSPathFromPath("/proc/self/ns/net", utils.NetNsType)
	nsID, err := nsPath.GetNSID()
	require.NoError(t, err)

	netns, err := NewNetworkNamespaceWithPath(nsID, nsPath)
	require.NoError(t, err)

	require.NoError(t, netns.close())
	assert.False(t, netns.hasValidHandle())
}
