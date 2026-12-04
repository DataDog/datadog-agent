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
	"strconv"
	"strings"

	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/gpu/model"
	sysprobeclient "github.com/DataDog/datadog-agent/pkg/system-probe/api/client"
	sysconfigtypes "github.com/DataDog/datadog-agent/pkg/system-probe/config/types"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

// prmCacheKey identifies a response. counterIDs is empty for raw group requests and a
// canonical comma-separated list for typed counter requests, so both kinds can share a port.
type prmCacheKey struct {
	deviceUUID string
	port       int
	counterIDs string
}

func counterIDsKey(ids []int) string {
	parts := make([]string, len(ids))
	for i, id := range ids {
		parts[i] = strconv.Itoa(id)
	}
	return strings.Join(parts, ",")
}

type prmCacheEntry struct {
	counters map[string]uint64
	err      error
}

// PRMCache manages the system-probe PRM metrics cache with fail-fast semantics.
type PRMCache struct {
	client    *sysprobeclient.CheckClient
	requests  []model.PRMRequest
	responses map[prmCacheKey]prmCacheEntry
}

// NewPRMCache creates a PRM cache that talks to system-probe.
func NewPRMCache(client *sysprobeclient.CheckClient) *PRMCache {
	return &PRMCache{
		client:    client,
		responses: map[prmCacheKey]prmCacheEntry{},
	}
}

// RegisterRequest records an additional request that should be refreshed on each run.
func (c *PRMCache) RegisterRequest(request model.PRMRequest) {
	if !slices.ContainsFunc(c.requests, func(r model.PRMRequest) bool {
		return r.DeviceUUID == request.DeviceUUID && r.Port == request.Port &&
			r.Group == request.Group && slices.Equal(r.CounterIDs, request.CounterIDs)
	}) {
		c.requests = append(c.requests, request)
	}
}

// Refresh fetches fresh PRM counters from system-probe.
func (c *PRMCache) Refresh() error {
	if c.client == nil {
		return errors.New("PRM cache client is nil")
	}
	if len(c.requests) == 0 {
		c.responses = map[prmCacheKey]prmCacheEntry{}
		return nil
	}

	responses, err := sysprobeclient.Post[[]model.PRMResponse](c.client, "/prm-metrics", c.requests, sysconfigtypes.GPUMonitoringModule)
	if err != nil {
		c.responses = map[prmCacheKey]prmCacheEntry{}
		if sysprobeclient.IgnoreStartupError(err) == nil {
			log.Debugf("System-probe GPU PRM endpoint not ready yet")
			return nil
		}
		return fmt.Errorf("failed to get PRM metrics from system-probe: %w", err)
	}

	cache := make(map[prmCacheKey]prmCacheEntry, len(responses))
	for _, response := range responses {
		key := prmCacheKey{deviceUUID: response.Request.DeviceUUID, port: response.Request.Port, counterIDs: counterIDsKey(response.Request.CounterIDs)}
		entry := prmCacheEntry{counters: response.Counters}
		if response.Error != "" {
			entry.err = errors.New(response.Error)
		}
		cache[key] = entry
	}

	c.responses = cache
	return nil
}

// GetCounters returns the cached counters for the device/port pair.
func (c *PRMCache) GetCounters(deviceUUID string, port int) (map[string]uint64, error) {
	entry, found := c.responses[prmCacheKey{deviceUUID: deviceUUID, port: port}]
	if !found {
		return nil, fmt.Errorf("missing PRM response for device %s port %d", deviceUUID, port)
	}
	if entry.err != nil {
		return nil, entry.err
	}
	return entry.counters, nil
}

// GetTypedCounters returns the cached typed counters, keyed by decimal counter ID, for the
// device/port/counter IDs request. Counters that failed individually are absent from the map.
func (c *PRMCache) GetTypedCounters(deviceUUID string, port int, counterIDs []int) (map[string]uint64, error) {
	entry, found := c.responses[prmCacheKey{deviceUUID: deviceUUID, port: port, counterIDs: counterIDsKey(counterIDs)}]
	if !found {
		return nil, fmt.Errorf("missing typed PRM response for device %s port %d", deviceUUID, port)
	}
	if entry.err != nil {
		return nil, entry.err
	}
	return entry.counters, nil
}
