// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && nvml

package resources

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/DataDog/datadog-agent/pkg/gpu/safenvml"
	"github.com/DataDog/datadog-agent/pkg/util/hostname"
)

// DeviceProvider collects physical GPU device and peering snapshots and
// publishes them one resource per Publish call.
type DeviceProvider struct {
	deviceCache    safenvml.DeviceCache
	peeringScanner *PeeringScanner
	publisher      *TypePublisher
	hostnameFn     func(context.Context) (string, error)
	prepared       bool
	lastPrepared   time.Time
}

// NewDeviceProvider creates a ResourceProvider for gpu_device resources.
func NewDeviceProvider(deviceCache safenvml.DeviceCache, options Options) (*DeviceProvider, error) {
	if deviceCache == nil {
		return nil, errors.New("GPU device cache is nil")
	}
	tp, err := NewTypePublisher(TypeGPUDevice, options)
	if err != nil {
		return nil, err
	}
	return &DeviceProvider{
		deviceCache: deviceCache,
		// Peering is static: rescan it once per resource refresh, so a refreshed resource carries a
		// fresh scan without running O(GPUs²) NVML calls on every collection.
		peeringScanner: NewPeeringScanner(tp.options.RefreshInterval),
		publisher:      tp,
		hostnameFn:     hostname.Get,
	}, nil
}

// Publish emits at most one gpu_device resource per call, refreshing the
// snapshot once per distinct timestamp.
func (p *DeviceProvider) Publish(now time.Time, sender Submitter) (bool, error) {
	var prepErr error
	if !p.prepared || !now.Equal(p.lastPrepared) {
		p.lastPrepared = now
		p.prepared = true
		prepErr = p.refresh(now)
	}
	sent, pubErr := p.publisher.PublishNext(now, sender)
	return sent, errors.Join(prepErr, pubErr)
}

func (p *DeviceProvider) refresh(now time.Time) error {
	host, err := p.hostnameFn(context.Background())
	if err != nil {
		_ = p.publisher.Submit(nil, false)
		return fmt.Errorf("GPU resource hostname resolution failed: %w", err)
	}
	if strings.TrimSpace(host) == "" {
		_ = p.publisher.Submit(nil, false)
		return errors.New("canonical Agent hostname is empty")
	}
	devices, err := p.deviceCache.AllPhysicalDevices()
	if err != nil {
		_ = p.publisher.Submit(nil, false)
		return fmt.Errorf("GPU resource enumeration failed: %w", err)
	}
	peering := p.peeringScanner.Scan(now, devices)
	return SubmitTyped(p.publisher, snapshot(host, devices, peering), true)
}
