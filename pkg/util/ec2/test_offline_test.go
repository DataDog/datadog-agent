// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build test

package ec2

import (
	"context"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestMetadataOfflineInBubble guards the offline IMDS endpoints: metadata
// requests must fail before dialing, so a synctest bubble that triggers one
// still finishes. resetPackageVars clears the fetcher caches other tests may
// have populated.
func TestMetadataOfflineInBubble(t *testing.T) {
	resetPackageVars()
	defer resetPackageVars()

	synctest.Test(t, func(t *testing.T) {
		_, err := GetHostname(context.Background())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unsupported protocol scheme",
			"a routable URL would park connection goroutines inside the bubble")
	})
}
