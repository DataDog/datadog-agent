// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package pipeline

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/comp/logs-library/metrics"
	"github.com/DataDog/datadog-agent/comp/logs/agent/config"
	"github.com/DataDog/datadog-agent/pkg/logs/message"
	"github.com/DataDog/datadog-agent/pkg/logs/sources"
)

// A log the processor could not encode is lost before any destination got it, so
// it counts against the main endpoint as encode_failed.
func TestRecordEncodeLoss(t *testing.T) {
	metrics.ResetDroppedLogsForTest()
	t.Cleanup(metrics.ResetDroppedLogsForTest)

	msg := message.NewMessage([]byte("hello"), message.NewOrigin(sources.NewLogSource("nginx", &config.LogsConfig{Source: "nginx", Service: "web"})), "info", 0)
	recordEncodeLoss(msg)

	got := metrics.DroppedLogsSnapshot()
	require.Len(t, got, 1)
	assert.Equal(t, metrics.DropReasonEncodeFailed, got[0].Reason)
	assert.Equal(t, metrics.DropTarget{Kind: metrics.EndpointBeforeSending}, got[0].Target)
	assert.Equal(t, "nginx", got[0].Source)
}
