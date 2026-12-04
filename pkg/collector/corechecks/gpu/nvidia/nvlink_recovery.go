// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && nvml

package nvidia

import (
	"errors"
	"fmt"

	"github.com/NVIDIA/go-nvml/pkg/nvml"

	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/gpu/model"
	"github.com/DataDog/datadog-agent/pkg/gpu/prm"
	ddnvml "github.com/DataDog/datadog-agent/pkg/gpu/safenvml"
	"github.com/DataDog/datadog-agent/pkg/metrics"
)

const (
	nvlinkRecoveryTimeSinceLastMetricName    = "nvlink.recovery.time_since_last"
	nvlinkRecoveryTimeBetweenLastTwoMetric   = "nvlink.recovery.time_between_last_two"
	recoveryTimeBetweenLastTwoUnitsPerSecond = 1000.0
)

// UNITS ASSUMPTION (not confirmed by NVML docs, which do not state units for these counters):
//   - TIME_SINCE_LAST_RECOVERY (102) is read as seconds (DCGM documents the equivalent field in seconds).
//   - TIME_BETWEEN_LAST_TWO_RECOVERIES (103) is read as milliseconds (DCGM documents the deprecated
//     equivalent in milliseconds) and divided by recoveryTimeBetweenLastTwoUnitsPerSecond.
//
// Both metrics are therefore reported in seconds. If hardware validation shows 103 is already in
// seconds, set recoveryTimeBetweenLastTwoUnitsPerSecond to 1.

// nvlinkRecoveryMetrics maps each typed counter to the metric it feeds and its divisor to seconds.
var nvlinkRecoveryMetrics = []struct {
	counterID int
	name      string
	divisor   float64
}{
	{prm.CounterIDTimeSinceLastRecovery, nvlinkRecoveryTimeSinceLastMetricName, 1},
	{prm.CounterIDTimeBetweenLastTwoRecoveries, nvlinkRecoveryTimeBetweenLastTwoMetric, recoveryTimeBetweenLastTwoUnitsPerSecond},
}

type nvlinkRecoveryCollector struct {
	device   ddnvml.Device
	ports    []int
	prmCache prmMetricsSource
}

func newNVLinkRecoveryCollector(device ddnvml.Device, deps *CollectorDependencies) (Collector, error) {
	if deps.PRMCache == nil {
		return nil, errors.New("PRM cache is required for NVLink recovery collector")
	}

	if device.GetDeviceInfo().Architecture < nvml.DEVICE_ARCH_BLACKWELL {
		return nil, fmt.Errorf("%w: NVLink recovery PRM metrics require Blackwell or newer architecture", errUnsupportedDevice)
	}

	ports, err := getSupportedNvlinkPorts(device, portIsAlwaysSupported)
	if err != nil {
		return nil, fmt.Errorf("get supported NVLink ports: %w", err)
	}

	c := &nvlinkRecoveryCollector{device: device, ports: ports, prmCache: deps.PRMCache}
	for _, port := range ports {
		c.prmCache.RegisterRequest(model.PRMRequest{
			DeviceUUID: device.GetDeviceInfo().UUID,
			Port:       port,
			CounterIDs: prm.RecoveryCounterIDs,
		})
	}
	return c, nil
}

// Device returns the device this collector monitors.
func (c *nvlinkRecoveryCollector) Device() ddnvml.Device {
	return c.device
}

func (c *nvlinkRecoveryCollector) Name() CollectorName {
	return nvlinkRecovery
}

func (c *nvlinkRecoveryCollector) Collect() ([]Sample, error) {
	var (
		allSamples []Sample
		multiErr   []error
	)

	for _, port := range c.ports {
		counters, err := c.prmCache.GetTypedCounters(c.device.GetDeviceInfo().UUID, port, prm.RecoveryCounterIDs)
		if err != nil {
			multiErr = append(multiErr, fmt.Errorf("get recovery counters for port %d: %w", port, err))
			continue
		}
		allSamples = append(allSamples, recoverySamples(port, counters)...)
	}

	if len(allSamples) == 0 && len(multiErr) > 0 {
		return nil, errors.Join(multiErr...)
	}
	return allSamples, errors.Join(multiErr...)
}

// recoverySamples builds the metrics for one port. A counter missing from the response (it failed
// individually, e.g. not supported on this driver) or reporting the saturated sentinel is skipped
// silently: the sentinel only means "more than the counter range", not a measurement.
func recoverySamples(port int, counters map[string]uint64) []Sample {
	var samples []Sample
	for _, m := range nvlinkRecoveryMetrics {
		value, found := counters[prm.CounterKey(m.counterID)]
		if !found || value == prm.RecoveryCounterSaturated {
			continue
		}
		samples = append(samples, &Metric{
			baseSample: baseSample{priority: Medium, tags: []string{nvlinkPortTag(port)}},
			Name:       m.name,
			Value:      float64(value) / m.divisor,
			Type:       metrics.GaugeType,
		})
	}
	return samples
}
