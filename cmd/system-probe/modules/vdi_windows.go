// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build windows

package modules

import (
	"context"
	"net/http"
	"time"

	"github.com/DataDog/datadog-agent/pkg/system-probe/api/module"
	sysconfigtypes "github.com/DataDog/datadog-agent/pkg/system-probe/config/types"
	"github.com/DataDog/datadog-agent/pkg/system-probe/utils"
	vdimodel "github.com/DataDog/datadog-agent/pkg/vdi/model"
	"github.com/DataDog/datadog-agent/pkg/vdi/provider/avd"
	"github.com/DataDog/datadog-agent/pkg/vdi/provider/dcv"
	windowsessions "github.com/DataDog/datadog-agent/pkg/vdi/session/windows"
)

func init() { registerModule(VDI) }

// VDI is the Windows virtual desktop inventory module factory.
var VDI = &module.Factory{
	Name: sysconfigtypes.VDIModule,
	Fn: func(_ *sysconfigtypes.Config, deps module.FactoryDependencies) (module.Module, error) {
		m := newVDIModule(windowsessions.EnumerateSessions)
		if deps.CoreConfig != nil && deps.CoreConfig.GetBool("vdi.dcv_enrichment_enabled") {
			m.dcv = dcv.CommandRunner{}
		}
		return m, nil
	},
}

type vdiModule struct {
	windowsFn func() ([]vdimodel.WindowsSession, error)
	now       func() time.Time
	dcv       dcv.Runner
}

func newVDIModule(windowsFn func() ([]vdimodel.WindowsSession, error)) *vdiModule {
	return &vdiModule{windowsFn: windowsFn, now: time.Now}
}

func (m *vdiModule) Register(router *module.Router) error {
	router.HandleFunc("/check", utils.WithConcurrencyLimit(1, func(w http.ResponseWriter, req *http.Request) {
		response := m.inventory()
		utils.WriteAsJSON(req, w, response, utils.CompactOutput)
	}))
	if m.dcv != nil {
		var nextCollection time.Time // Access is serialized by the request limiter.
		router.HandleFunc("GET "+vdimodel.DCVInventoryEndpoint, utils.WithConcurrencyLimit(1, func(w http.ResponseWriter, req *http.Request) {
			if req.Method != http.MethodGet {
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			now := m.now()
			if now.Before(nextCollection) {
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			nextCollection = now.Add(10 * time.Second)
			utils.WriteAsJSON(req, w, m.dcvInventory(req.Context()), utils.CompactOutput)
		}))
	}
	return nil
}

func (m *vdiModule) dcvInventory(ctx context.Context) vdimodel.InventoryResponse {
	collectedAt := m.now().UTC()
	provider := dcv.Collect(ctx, m.dcv, m.readWindows)
	return vdimodel.InventoryResponse{
		CollectedAt: collectedAt,
		Providers:   map[string]vdimodel.ProviderInventory{vdimodel.ProviderAWSWorkSpaces: provider},
	}
}

func (m *vdiModule) inventory() vdimodel.InventoryResponse {
	windowsInventory := m.readWindows()
	return vdimodel.InventoryResponse{
		// Session timestamps may advance while WTS enumerates the inventory.
		CollectedAt: m.now().UTC(),
		Windows:     windowsInventory,
		Providers: map[string]vdimodel.ProviderInventory{
			vdimodel.ProviderAzureVirtualDesktop: avd.FromWindowsInventory(windowsInventory),
		},
	}
}

func (m *vdiModule) readWindows() vdimodel.WindowsInventory {
	sessions, err := m.windowsFn()
	if err != nil {
		return vdimodel.WindowsInventory{SourceStatus: vdimodel.SourceStatus{Status: vdimodel.StatusError, Error: err.Error()}}
	}
	return vdimodel.WindowsInventory{SourceStatus: vdimodel.SourceStatus{Status: vdimodel.StatusOK}, Sessions: sessions}
}

func (m *vdiModule) GetStats() map[string]interface{} { return map[string]interface{}{} }

func (m *vdiModule) Close() {}
