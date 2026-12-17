// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && nvml

package nvidia

import (
	"errors"
	"fmt"

	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/gpu/model"
	sysprobeclient "github.com/DataDog/datadog-agent/pkg/system-probe/api/client"
	sysconfigtypes "github.com/DataDog/datadog-agent/pkg/system-probe/config/types"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

// NVSDMCache fetches and caches NVSwitch topology from system-probe.
// On any refresh failure, cached state is cleared so stale topology is never
// attributed to a fresh check run.
type NVSDMCache struct {
	client   *sysprobeclient.CheckClient
	topology *model.NVSDMSwitchTopologyResponse
}

// NewNVSDMCache creates an NVSDM topology cache that talks to system-probe.
func NewNVSDMCache(client *sysprobeclient.CheckClient) *NVSDMCache {
	return &NVSDMCache{client: client}
}

// Refresh fetches the latest cached NVSwitch topology from system-probe.
func (c *NVSDMCache) Refresh() error {
	if c.client == nil {
		c.topology = nil
		return errors.New("NVSDM cache client is nil")
	}

	resp, err := sysprobeclient.GetEndpoint[model.NVSDMSwitchTopologyResponse](c.client, "/nvlink-switch-topology", sysconfigtypes.GPUMonitoringModule)
	if err != nil {
		c.topology = nil
		if sysprobeclient.IgnoreStartupError(err) == nil {
			log.Debugf("System-probe GPU NVSDM topology endpoint not ready yet")
			return nil
		}
		return fmt.Errorf("failed to get NVSDM topology from system-probe: %w", err)
	}

	c.topology = &resp
	return nil
}

// Topology returns the cached NVSwitch topology, or nil if none is available.
func (c *NVSDMCache) Topology() *model.NVSDMSwitchTopologyResponse {
	return c.topology
}
