// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build test

package ec2internal

import (
	"context"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestMetadataOfflineInBubble guards the offline IMDS endpoints: requests to
// MetadataURL, TokenURL and InstanceIdentityURL must fail before dialing, so
// a synctest bubble that triggers one still finishes.
func TestMetadataOfflineInBubble(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, err := GetMetadataItemWithMaxLength(context.Background(), "/iam/security-credentials/", UseIMDSv2(), true)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unsupported protocol scheme",
			"a routable URL would park connection goroutines inside the bubble")

		_, _, err = GetToken(context.Background())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unsupported protocol scheme")

		_, err = GetInstanceIdentity(context.Background())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unsupported protocol scheme")
	})
}
