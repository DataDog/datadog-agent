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
	GetCounters(deviceUUID string, port, group int) (map[string]uint64, error)
}

// The PRM PPCNT recovery counters (group 0x1a) report time since the last
// recovery in seconds and the gap between the last two recoveries in
// milliseconds. Each value maps to its divisor for conversion to seconds.
var nvlinkRecoveryMetrics = map[string]float64{
	prm.RecoveryTimeSinceLastMetric:      1,
	prm.RecoveryTimeBetweenLastTwoMetric: 1000,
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
			Group:      prm.PPCNTGroupRecovery,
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
			multiErr = append(multiErr, err)
		}
	}
	return allSamples, errors.Join(multiErr...)
}

func (c *nvlinkPLRCollector) getPortMetrics(port int) ([]Sample, error) {
	var samples []Sample
	var multiErr []error
	deviceUUID := c.device.GetDeviceInfo().UUID
	tags := []string{nvlinkPortTag(port)}

	counters, err := c.prmCache.GetCounters(deviceUUID, port, prm.PPCNTGroupPLR)
	if err != nil {
		multiErr = append(multiErr, fmt.Errorf("get PLR counters for port %d: %w", port, err))
	} else {
		for _, field := range prm.PLRCounterFields {
			value, found := counters[field]
			if !found {
				multiErr = append(multiErr, fmt.Errorf("missing PLR counter %q for port %d", field, port))
				continue
			}

			samples = append(samples, &Metric{
				baseSample: baseSample{priority: Medium, tags: tags},
				Name:       field,
				Value:      float64(value),
				Type:       metrics.GaugeType,
			})
		}
	}

	counters, err = c.prmCache.GetCounters(deviceUUID, port, prm.PPCNTGroupRecovery)
	if err != nil {
		return samples, errors.Join(append(multiErr, fmt.Errorf("get recovery counters for port %d: %w", port, err))...)
	}
	for name, divisorToSeconds := range nvlinkRecoveryMetrics {
		value, found := counters[name]
		if !found {
			continue
		}
		samples = append(samples, &Metric{
			baseSample: baseSample{priority: Medium, tags: tags},
			Name:       name,
			Value:      float64(value) / divisorToSeconds,
			Type:       metrics.GaugeType,
		})
	}
	return samples, errors.Join(multiErr...)
}
