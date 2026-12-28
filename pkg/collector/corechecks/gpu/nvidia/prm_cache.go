// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && nvml

package nvidia

import (
	"errors"
	"fmt"
	"slices"

	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/gpu/model"
	sysprobeclient "github.com/DataDog/datadog-agent/pkg/system-probe/api/client"
	sysconfigtypes "github.com/DataDog/datadog-agent/pkg/system-probe/config/types"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

type prmCacheEntry struct {
	counters map[string]uint64
	err      error
}

// PRMCache manages the system-probe PRM metrics cache with fail-fast semantics.
type PRMCache struct {
	client    *sysprobeclient.CheckClient
	requests  []model.PRMRequest
	responses map[model.PRMRequest]prmCacheEntry
}

// NewPRMCache creates a PRM cache that talks to system-probe.
func NewPRMCache(client *sysprobeclient.CheckClient) *PRMCache {
	return &PRMCache{
		client:    client,
		responses: map[model.PRMRequest]prmCacheEntry{},
	}
}

// RegisterRequest records an additional request that should be refreshed on each run.
func (c *PRMCache) RegisterRequest(request model.PRMRequest) {
	if !slices.Contains(c.requests, request) {
		c.requests = append(c.requests, request)
	}
}

// Refresh fetches fresh PRM counters from system-probe.
func (c *PRMCache) Refresh() error {
	if c.client == nil {
		return errors.New("PRM cache client is nil")
	}
	if len(c.requests) == 0 {
		c.responses = map[model.PRMRequest]prmCacheEntry{}
		return nil
	}

	responses, err := sysprobeclient.Post[[]model.PRMResponse](c.client, "/prm-metrics", c.requests, sysconfigtypes.GPUMonitoringModule)
	if err != nil {
		c.responses = map[model.PRMRequest]prmCacheEntry{}
		if sysprobeclient.IgnoreStartupError(err) == nil {
			log.Debugf("System-probe GPU PRM endpoint not ready yet")
			return nil
		}
		return fmt.Errorf("failed to get PRM metrics from system-probe: %w", err)
	}

	cache := make(map[model.PRMRequest]prmCacheEntry, len(responses))
	for _, response := range responses {
		entry := prmCacheEntry{counters: response.Counters}
		if response.Error != "" {
			entry.err = errors.New(response.Error)
		}
		cache[response.Request] = entry
	}

	c.responses = cache
	return nil
}

// GetCounters returns the cached counters for the device, port, and group.
func (c *PRMCache) GetCounters(deviceUUID string, port, group int) (map[string]uint64, error) {
	entry, found := c.responses[model.PRMRequest{DeviceUUID: deviceUUID, Port: port, Group: group}]
	if !found {
		return nil, fmt.Errorf("missing PRM response for device %s port %d group 0x%x", deviceUUID, port, group)
	}
	if entry.err != nil {
		return nil, entry.err
	}
	return entry.counters, nil
}
