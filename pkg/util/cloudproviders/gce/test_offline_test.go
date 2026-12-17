// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build test

package gce

import (
	"context"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestGetHostnameOfflineInBubble guards the offline metadata endpoint: the
// hostname request must fail before dialing. The URL and fetcher cache are
// set/reset here because gce_test.go leaks fixture values.
func TestGetHostnameOfflineInBubble(t *testing.T) {
	metadataURL = offlineMetadataURL
	hostnameFetcher.Reset()

	synctest.Test(t, func(t *testing.T) {
		_, err := GetHostname(context.Background())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unsupported protocol scheme",
			"a routable URL would park connection goroutines inside the bubble")
	})
}
