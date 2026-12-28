// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build windows

package modules

import (
	"context"
	"net/http"
	"sync"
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
	windowsFn    func() ([]vdimodel.WindowsSession, error)
	now          func() time.Time
	dcv          dcv.Runner
	dcvMu        sync.Mutex
	dcvPending   chan struct{}
	dcvCached    vdimodel.InventoryResponse
	dcvRefreshAt time.Time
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
		router.HandleFunc("GET "+vdimodel.DCVInventoryEndpoint, func(w http.ResponseWriter, req *http.Request) {
			if req.Method != http.MethodGet {
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			response, err := m.getDCVInventory(req.Context())
			if err == nil {
				utils.WriteAsJSON(req, w, response, utils.CompactOutput)
			}
		})
	}
	return nil
}

// getDCVInventory shares one in-flight collection and keeps its original
// collection timestamp when serving other check instances.
func (m *vdiModule) getDCVInventory(ctx context.Context) (vdimodel.InventoryResponse, error) {
	m.dcvMu.Lock()
	if pending := m.dcvPending; pending != nil {
		m.dcvMu.Unlock()
		select {
		case <-ctx.Done():
			return vdimodel.InventoryResponse{}, ctx.Err()
		case <-pending:
		}
		m.dcvMu.Lock()
		cached := m.dcvCached
		m.dcvMu.Unlock()
		return m.revalidateDCVInventory(cached), nil
	}
	now := m.now()
	if now.Before(m.dcvRefreshAt) {
		cached := m.dcvCached
		m.dcvMu.Unlock()
		return m.revalidateDCVInventory(cached), nil
	}
	m.dcvPending = make(chan struct{})
	m.dcvRefreshAt = now.Add(10 * time.Second)
	m.dcvMu.Unlock()

	// Collection enforces its own command deadline. A client disconnect must
	// not cancel a collection also serving another instance.
	response := m.dcvInventory(context.WithoutCancel(ctx))

	m.dcvMu.Lock()
	defer m.dcvMu.Unlock()
	m.dcvCached = response
	close(m.dcvPending)
	m.dcvPending = nil
	return response, nil
}

func (m *vdiModule) revalidateDCVInventory(cached vdimodel.InventoryResponse) vdimodel.InventoryResponse {
	provider := cached.Providers[vdimodel.ProviderAWSWorkSpaces]
	if provider.Status != vdimodel.StatusOK {
		return cached
	}
	// A shared snapshot without a Windows logon is valid only while the console
	// stays empty.
	windows := m.readWindows()
	if len(provider.Sessions) == 0 && dcv.HasNoConsoleUser(windows) ||
		len(provider.Sessions) > 0 && dcv.MatchesWindowsConsole(provider.Sessions[0], windows) {
		return cached
	}
	return vdimodel.InventoryResponse{
		CollectedAt: cached.CollectedAt,
		Providers: map[string]vdimodel.ProviderInventory{
			vdimodel.ProviderAWSWorkSpaces: {
				SourceStatus: vdimodel.SourceStatus{Status: vdimodel.StatusPartial, Error: "Windows console changed or could not be verified since DCV collection"},
			},
		},
	}
}

func (m *vdiModule) dcvInventory(ctx context.Context) vdimodel.InventoryResponse {
	provider := dcv.Collect(ctx, m.dcv, m.readWindows)
	return vdimodel.InventoryResponse{
		CollectedAt: m.now().UTC(),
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
