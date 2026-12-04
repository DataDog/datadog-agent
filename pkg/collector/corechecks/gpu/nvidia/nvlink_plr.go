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

type prmMetricsSource interface {
	RegisterRequest(model.PRMRequest)
	GetCounters(deviceUUID string, port int) (map[string]uint64, error)
	GetTypedCounters(deviceUUID string, port int, counterIDs []int) (map[string]uint64, error)
}

const (
	// mlxlink displays the saturated 16-bit recovery gap as "More than 1 min".
	recoveryGapSaturated = 65535

	nvlinkRecoveryTimeSinceLastMetricName  = "nvlink.recovery.time_since_last"
	nvlinkRecoveryTimeBetweenLastTwoMetric = "nvlink.recovery.time_between_last_two"
)

var nvlinkRecoveryMetrics = []struct {
	counterID      int
	name           string
	unitsPerSecond float64
}{
	{prm.CounterIDTimeSinceLastRecovery, nvlinkRecoveryTimeSinceLastMetricName, 1},
	{prm.CounterIDTimeBetweenLastTwoRecoveries, nvlinkRecoveryTimeBetweenLastTwoMetric, 1000},
}

type nvlinkPLRCollector struct {
	device   ddnvml.Device
	ports    []int
	prmCache prmMetricsSource
}

func newNVLinkPLRCollector(device ddnvml.Device, deps *CollectorDependencies) (Collector, error) {
	if deps.PRMCache == nil {
		return nil, errors.New("PRM cache is required for NVLink PLR collector")
	}

	c := &nvlinkPLRCollector{
		device:   device,
		prmCache: deps.PRMCache,
	}

	if device.GetDeviceInfo().Architecture < nvml.DEVICE_ARCH_BLACKWELL {
		return nil, fmt.Errorf("%w: NVLink PLR PRM metrics require Blackwell or newer architecture", errUnsupportedDevice)
	}

	var err error
	c.ports, err = getSupportedNvlinkPorts(device, portIsAlwaysSupported)
	if err != nil {
		return nil, fmt.Errorf("get supported NVLink ports: %w", err)
	}

	for _, port := range c.ports {
		c.prmCache.RegisterRequest(model.PRMRequest{
			DeviceUUID: device.GetDeviceInfo().UUID,
			Port:       port,
			Group:      prm.PPCNTGroupPLR,
		})
		c.prmCache.RegisterRequest(model.PRMRequest{
			DeviceUUID: device.GetDeviceInfo().UUID,
			Port:       port,
			CounterIDs: prm.RecoveryCounterIDs,
		})
	}

	return c, nil
}

// Device returns the device this collector monitors.
func (c *nvlinkPLRCollector) Device() ddnvml.Device {
	return c.device
}

func (c *nvlinkPLRCollector) Name() CollectorName {
	return nvlinkPLR
}

func (c *nvlinkPLRCollector) Collect() ([]Sample, error) {
	var (
		allSamples []Sample
		multiErr   []error
	)

	for _, port := range c.ports {
		samples, err := c.getPortMetrics(port)
		allSamples = append(allSamples, samples...)
		if err != nil {
			multiErr = append(multiErr, fmt.Errorf("get PLR counters for port %d: %w", port, err))
		}

		counters, err := c.prmCache.GetTypedCounters(c.device.GetDeviceInfo().UUID, port, prm.RecoveryCounterIDs)
		if err != nil {
			multiErr = append(multiErr, fmt.Errorf("get recovery counters for port %d: %w", port, err))
			continue
		}
		allSamples = append(allSamples, recoverySamples(port, counters)...)
	}
	return allSamples, errors.Join(multiErr...)
}

func (c *nvlinkPLRCollector) getPortMetrics(port int) ([]Sample, error) {
	var samples []Sample

	counters, err := c.prmCache.GetCounters(c.Device().GetDeviceInfo().UUID, port)
	if err != nil {
		return nil, fmt.Errorf("get port metrics for port %d: %w", port, err)
	}

	var multiErr []error

	for _, field := range prm.PLRCounterFields {
		value, found := counters[field]
		if !found {
			multiErr = append(multiErr, fmt.Errorf("missing PLR counter %q for port %d", field, port))
			continue
		}

		samples = append(samples, &Metric{
			baseSample: baseSample{priority: Medium, tags: []string{nvlinkPortTag(port)}},
			Name:       field,
			Value:      float64(value),
			Type:       metrics.GaugeType,
		})
	}

	return samples, errors.Join(multiErr...)
}

// DCGM publishes typed PRM counter 102 directly as seconds and converts
// counter 103 from milliseconds to seconds.
func recoverySamples(port int, counters map[string]uint64) []Sample {
	var samples []Sample
	for _, m := range nvlinkRecoveryMetrics {
		value, found := counters[prm.CounterKey(m.counterID)]
		if !found || (m.counterID == prm.CounterIDTimeBetweenLastTwoRecoveries && value == recoveryGapSaturated) {
			continue
		}
		samples = append(samples, &Metric{
			baseSample: baseSample{priority: Medium, tags: []string{nvlinkPortTag(port)}},
			Name:       m.name,
			Value:      float64(value) / m.unitsPerSecond,
			Type:       metrics.GaugeType,
		})
	}
	return samples
}
