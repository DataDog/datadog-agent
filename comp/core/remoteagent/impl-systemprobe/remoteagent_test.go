// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package systemprobeimpl

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	telemetrymock "github.com/DataDog/datadog-agent/comp/core/telemetry/mock"
	pbcore "github.com/DataDog/datadog-agent/pkg/proto/pbgo/core"
)

func TestGetTelemetryForwardsInjectorCrashMetrics(t *testing.T) {
	tel := telemetrymock.New(t)
	tel.NewGauge("injector", "crashes_during_injection", []string{"ddinjector_version"}, "").
		WithValues("1.0.0.0").Set(5)
	tel.NewGauge("injector", "crashes_during_injection_by_exit_class", []string{"ddinjector_version", "exit_class"}, "").
		WithValues("1.0.0.0", "other").Set(3)
	tel.NewGauge("injector", "not_forwarded", nil, "").WithValues().Set(1)
	r := &remoteagentImpl{telemetry: tel}

	resp, err := r.GetTelemetry(context.Background(), &pbcore.GetTelemetryRequest{})
	require.NoError(t, err)

	text := resp.GetPromText()
	assert.Contains(t, text, `injector__crashes_during_injection{ddinjector_version="1.0.0.0"} 5`)
	assert.Contains(t, text, `injector__crashes_during_injection_by_exit_class{ddinjector_version="1.0.0.0",exit_class="other"} 3`)
	assert.NotContains(t, text, "injector__not_forwarded")
}
