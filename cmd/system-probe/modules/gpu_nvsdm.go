// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && bpf && nvml

package modules

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/gpu/model"
	ddnvml "github.com/DataDog/datadog-agent/pkg/gpu/safenvml"
	"github.com/DataDog/datadog-agent/pkg/gpu/safenvsdm"
	"github.com/DataDog/datadog-agent/pkg/gpu/topology/nvsdm"
	"github.com/DataDog/datadog-agent/pkg/system-probe/utils"
	"github.com/DataDog/datadog-agent/pkg/util/kernel"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

const defaultNVSDMRefreshInterval = 5 * time.Minute

var errNVSDMDiscoveryPending = errors.New("NVSDM topology discovery has not completed yet")

type nvsdmTopologyCache struct {
	mu        sync.RWMutex
	cached    *model.NVSDMSwitchTopologyResponse
	lastErr   error
	discover  func() (*nvsdm.Topology, error)
	interval  time.Duration
	refreshCh chan struct{}
	wg        sync.WaitGroup
}

func newNVSDMTopologyCache(discover func() (*nvsdm.Topology, error), interval time.Duration) *nvsdmTopologyCache {
	if interval <= 0 {
		interval = defaultNVSDMRefreshInterval
	}
	return &nvsdmTopologyCache{
		discover:  discover,
		interval:  interval,
		refreshCh: make(chan struct{}, 1),
	}
}

func defaultNVSDMDiscover() (*nvsdm.Topology, error) {
	lib, err := safenvsdm.NewLib()
	if err != nil {
		return nil, err
	}
	defer func() { _ = lib.Finalize() }()
	return nvsdm.Discover(lib, nvsdm.PreFlightConfig{
		SysRoot: kernel.SysFSRoot(),
	})
}

func (c *nvsdmTopologyCache) Start(ctx context.Context) {
	c.wg.Add(1)
	go func() {
		defer c.wg.Done()
		c.refreshOnce()

		ticker := time.NewTicker(c.interval)
		defer ticker.Stop()

		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				c.refreshOnce()
			case <-c.refreshCh:
				c.refreshOnce()
			}
		}
	}()
}

func (c *nvsdmTopologyCache) Wait() {
	c.wg.Wait()
}

func (c *nvsdmTopologyCache) TriggerRefresh() {
	select {
	case c.refreshCh <- struct{}{}:
	default:
	}
}

func (c *nvsdmTopologyCache) refreshOnce() {
	if ddnvml.IsNVMLReleased() {
		return
	}
	topo, err := c.discover()
	if err != nil {
		log.Debugf("NVSDM topology discovery failed: %v", err)
		c.mu.Lock()
		c.lastErr = err
		c.mu.Unlock()
		return
	}

	resp := mapTopologyToModel(topo)
	c.mu.Lock()
	c.cached = resp
	c.lastErr = nil
	c.mu.Unlock()
}

func (c *nvsdmTopologyCache) Get() (*model.NVSDMSwitchTopologyResponse, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.lastErr != nil {
		return nil, c.lastErr
	}
	if c.cached != nil {
		return c.cached, nil
	}
	return nil, errNVSDMDiscoveryPending
}

func mapTopologyToModel(topo *nvsdm.Topology) *model.NVSDMSwitchTopologyResponse {
	resp := &model.NVSDMSwitchTopologyResponse{}
	if topo == nil {
		return resp
	}
	resp.Switches = make([]model.NVSDMSwitch, 0, len(topo.Switches))
	for _, sw := range topo.Switches {
		msw := model.NVSDMSwitch{
			GUID:            sw.GUID,
			FirmwareVersion: sw.FirmwareVersion,
			PCIBusID:        sw.PCIBusID,
			Error:           sw.Error,
		}
		if len(sw.Links) > 0 {
			msw.Links = make([]model.NVSDMLink, 0, len(sw.Links))
			for _, l := range sw.Links {
				msw.Links = append(msw.Links, model.NVSDMLink{
					Port:             l.LocalPort,
					RemoteType:       l.RemoteType,
					RemoteDeviceGUID: l.RemoteDeviceGUID,
					RemotePort:       l.RemotePort,
				})
			}
		}
		resp.Switches = append(resp.Switches, msw)
	}
	return resp
}

func (t *GPUMonitoringModule) nvlinkSwitchTopologyHandler(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if t.cfg == nil || !t.cfg.NVSDMTopologyEnabled || t.nvsdmCache == nil {
		http.Error(w, "NVSDM topology endpoint is disabled", http.StatusNotImplemented)
		return
	}
	if ddnvml.IsNVMLReleased() {
		http.Error(w, "NVML unavailable (release window active)", http.StatusServiceUnavailable)
		return
	}
	resp, err := t.nvsdmCache.Get()
	if err != nil {
		http.Error(w, fmt.Sprintf("NVSDM topology unavailable: %v", err), http.StatusServiceUnavailable)
		return
	}
	utils.WriteAsJSON(req, w, resp, utils.CompactOutput)
}
