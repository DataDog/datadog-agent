// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && nvml

package gpu

import (
	"errors"
	"fmt"
	"math"
	"time"

	gpuresources "github.com/DataDog/datadog-agent/pkg/gpu/resources"
)

func (c *Check) configureResources() error {
	c.resourcePublisher = nil
	if !c.gpuConfig.Resources.Enabled {
		return nil
	}
	options := gpuresources.Options{
		TTL: c.gpuConfig.Resources.TTL,
	}
	if options.TTL <= 0 {
		return errors.New("gpu.resources.ttl must be positive")
	}
	if c.Interval() > time.Duration(math.MaxInt64/3) {
		return errors.New("GPU collection interval is too large for resource retention")
	}
	if minimumTTL := 3 * c.Interval(); options.TTL < minimumTTL {
		_ = c.Warnf("gpu.resources.ttl increased from %s to %s to cover three collection intervals", options.TTL, minimumTTL)
		options.TTL = minimumTTL
	}
	publisher, err := gpuresources.NewPublisher(options)
	if err != nil {
		return fmt.Errorf("create GPU resource publisher: %w", err)
	}
	fabricSwitchProvider, err := gpuresources.NewFabricSwitchProvider(options)
	if err != nil {
		return fmt.Errorf("create fabric switch resource provider: %w", err)
	}
	deviceProvider, err := gpuresources.NewDeviceProvider(c.deviceCache, options,
		gpuresources.WithSwitchLookup(fabricSwitchProvider.SwitchesByBDF))
	if err != nil {
		return fmt.Errorf("create GPU device resource provider: %w", err)
	}
	publisher.RegisterProvider(gpuresources.PriorityGPUDevice, deviceProvider)
	publisher.RegisterProvider(gpuresources.PriorityFabricSwitch, fabricSwitchProvider)
	c.resourcePublisher = publisher
	return nil
}
