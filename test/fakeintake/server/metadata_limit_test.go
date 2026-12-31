// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package server

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/test/fakeintake/api"
)

func TestMetadataLimitSetDuringCheckResetsStats(t *testing.T) {
	m := newMetadataLimits()
	limit := api.MetadataLimit{Endpoint: "/intake/", Uncompressed: 1 << 20, Mode: api.MetadataLimitModeEnforce}
	m.set(limit)
	// The same limit is set again while a payload is being checked: its stats start fresh, and
	// the payload checked against the previous one doesn't count.
	m.afterDecode = func() { m.set(limit) }

	_, rejected, err := m.check("/intake/", []byte(`{}`), "")
	require.NoError(t, err)
	assert.False(t, rejected)
	stats, ok := m.get("/intake/")
	require.True(t, ok)
	assert.Equal(t, api.MetadataLimitStats{Endpoint: "/intake/"}, stats)
}
