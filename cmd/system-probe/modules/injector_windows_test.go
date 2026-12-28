// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build windows

package modules

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	telemetry "github.com/DataDog/datadog-agent/comp/core/telemetry/def"
	telemetrymock "github.com/DataDog/datadog-agent/comp/core/telemetry/mock"
)

var exitClasses = []string{"loader_error", "access_denied", "terminated", "other"}

func newTestInjectorModule(t *testing.T) (*injectorModule, telemetry.Mock) {
	tel := telemetrymock.New(t)
	m := &injectorModule{telemetry: tel}
	m.initializeMetrics()
	return m, tel
}

// seriesByVersion returns the exit_class values of the series of an injector gauge, by driver version.
func seriesByVersion(t *testing.T, tel telemetry.Mock, name string) map[string][]string {
	metrics, err := tel.GetGaugeMetric("injector", name)
	require.NoError(t, err)
	series := map[string][]string{}
	for _, metric := range metrics {
		tags := metric.Tags()
		series[tags["ddinjector_version"]] = append(series[tags["ddinjector_version"]], tags["exit_class"])
	}
	return series
}

func TestInjectorCrashesDuringInjectionSeries(t *testing.T) {
	_, tel := newTestInjectorModule(t)

	series := seriesByVersion(t, tel, "crashes_during_injection")
	assert.Equal(t, map[string][]string{unknownDriverVersion: {""}}, series)

	series = seriesByVersion(t, tel, "crashes_during_injection_by_exit_class")
	assert.Len(t, series, 1)
	assert.ElementsMatch(t, exitClasses, series[unknownDriverVersion])
}

func TestInjectorDriverVersionChangeDeletesOldSeries(t *testing.T) {
	m, tel := newTestInjectorModule(t)

	m.setDriverVersion("1.0.0.0")
	m.counters.CrashesDuringInjection.Set(5)
	m.counters.CrashesDuringInjectionOther.Set(3)
	m.setDriverVersion("1.1.0.0")

	series := seriesByVersion(t, tel, "crashes_during_injection")
	assert.Equal(t, map[string][]string{"1.1.0.0": {""}}, series)

	series = seriesByVersion(t, tel, "crashes_during_injection_by_exit_class")
	assert.Len(t, series, 1)
	assert.ElementsMatch(t, exitClasses, series["1.1.0.0"])
}

func TestInjectorStatsCrashesDuringInjection(t *testing.T) {
	m, _ := newTestInjectorModule(t)

	m.counters.CrashesDuringInjection.Set(15)
	m.counters.CrashesDuringInjectionLoaderError.Set(1)
	m.counters.CrashesDuringInjectionAccessDenied.Set(2)
	m.counters.CrashesDuringInjectionTerminated.Set(3)
	m.counters.CrashesDuringInjectionOther.Set(9)

	stats := m.GetStats()
	assert.Equal(t, float64(15), stats["crashes_during_injection"])
	assert.Equal(t, float64(1), stats["crashes_during_injection_loader_error"])
	assert.Equal(t, float64(2), stats["crashes_during_injection_access_denied"])
	assert.Equal(t, float64(3), stats["crashes_during_injection_terminated"])
	assert.Equal(t, float64(9), stats["crashes_during_injection_other"])
}
