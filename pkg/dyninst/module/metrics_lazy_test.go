// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && bpf

package module

import (
	"errors"
	"reflect"
	"testing"
	"time"

	ddgostatsd "github.com/DataDog/datadog-go/v5/statsd"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/dyninst/ir"
	"github.com/DataDog/datadog-agent/pkg/dyninst/loader"
)

type ownedMetricClient struct {
	ddgostatsd.ClientInterface
	metrics fakeMetricsClient
	closes  int
}

func (c *ownedMetricClient) Count(name string, value int64, tags []string, rate float64) error {
	return c.metrics.Count(name, value, tags, rate)
}
func (c *ownedMetricClient) Gauge(name string, value float64, tags []string, rate float64) error {
	return c.metrics.Gauge(name, value, tags, rate)
}
func (c *ownedMetricClient) Close() error { c.closes++; return nil }

func TestMetricsReporterLazyIdle(t *testing.T) {
	r := newMetricsReporter(nil, time.Hour, nil, nil)
	t.Cleanup(r.close)
	r.newClient = func() (ddgostatsd.ClientInterface, error) {
		t.Fatal("idle reporter must not construct a client")
		return nil, nil
	}
	r.register(1, &ir.Program{}, nil, procRuntimeID{}, nil)
	require.False(t, r.started, "programs without metric probes must not start a ticker")
	r.reportAll()
	r.close()
	r.close()
	r.register(2, &ir.Program{Probes: []*ir.Probe{metricProbe("calls", "COUNT", "calls", nil, reflect.Invalid)}}, nil, procRuntimeID{}, nil)
	require.False(t, r.started, "shutdown must prevent a late registration from starting a ticker")
}

func TestMetricsReporterLazyClientRetry(t *testing.T) {
	client := &ownedMetricClient{}
	r := newMetricsReporter(nil, time.Hour, nil, nil)
	defer r.close()
	attempts, reads := 0, 0
	r.newClient = func() (ddgostatsd.ClientInterface, error) {
		attempts++
		if attempts == 1 {
			return nil, errors.New("temporarily unavailable")
		}
		return client, nil
	}
	state := loader.MetricState{Sum: 7, Updates: 7}
	r.register(1, &ir.Program{Probes: []*ir.Probe{metricProbe("calls", "COUNT", "calls", nil, reflect.Invalid)}}, func() []loader.MetricState {
		reads++
		return []loader.MetricState{state}
	}, procRuntimeID{}, nil)
	require.True(t, r.started)
	require.Zero(t, attempts)
	r.reportAll()
	require.Zero(t, reads, "failed client creation must not consume accumulated probe state")
	r.reportAll()
	got := client.metrics.take()
	require.Len(t, got, 1)
	require.Equal(t, float64(7), got[0].value)
	// This is the same final-report path used when the actuator detaches a probe.
	state = loader.MetricState{Sum: 9, Updates: 9}
	r.report(1)
	got = client.metrics.take()
	require.Len(t, got, 1)
	require.Equal(t, float64(2), got[0].value)
	require.Equal(t, 2, attempts, "successful client must be reused")
	r.unregister(1)
	r.close()
	r.close()
	require.Equal(t, 1, client.closes)
}
