// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build windows

package modules

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/system-probe/api/module"
	"github.com/DataDog/datadog-agent/pkg/vdi/model"
)

func TestVDIInventoryTimestampFollowsEnumeration(t *testing.T) {
	now := time.Date(2026, time.November, 24, 12, 0, 0, 0, time.UTC)
	lastInput := now.Add(time.Second)
	module := newVDIModule(func() ([]model.WindowsSession, error) {
		now = lastInput
		return []model.WindowsSession{{WindowsSessionID: 4, Protocol: model.ProtocolRDP, State: "active", LastInputAt: &lastInput}}, nil
	})
	module.now = func() time.Time { return now }
	result := module.inventory()

	require.Equal(t, lastInput, result.CollectedAt)
	require.Len(t, result.Providers[model.ProviderAzureVirtualDesktop].Sessions, 1)
	require.Equal(t, &lastInput, result.Providers[model.ProviderAzureVirtualDesktop].Sessions[0].LastInputAt)
}

func TestVDIInventoryIncludesRDPSessions(t *testing.T) {
	module := newVDIModule(func() ([]model.WindowsSession, error) {
		return []model.WindowsSession{{WindowsSessionID: 4, Protocol: model.ProtocolRDP, User: "alice", State: "active"}}, nil
	})
	result := module.inventory()
	require.Equal(t, model.StatusOK, result.Windows.Status)
	require.Len(t, result.Providers[model.ProviderAzureVirtualDesktop].Sessions, 1)
	require.Equal(t, "4", result.Providers[model.ProviderAzureVirtualDesktop].Sessions[0].ID)
}

func TestVDIInventoryReportsWTSFailure(t *testing.T) {
	module := newVDIModule(func() ([]model.WindowsSession, error) { return nil, errors.New("WTS unavailable") })
	result := module.inventory()
	require.Equal(t, model.StatusError, result.Windows.Status)
	require.Equal(t, "WTS unavailable", result.Windows.Error)
	require.Equal(t, model.StatusError, result.Providers[model.ProviderAzureVirtualDesktop].Status)
	require.Empty(t, result.Providers[model.ProviderAzureVirtualDesktop].Sessions)
}

type countingDCVRunner struct {
	calls            int
	sessionOutput    []byte
	connectionOutput []byte
}

func (r *countingDCVRunner) Run(_ context.Context, args ...string) ([]byte, error) {
	r.calls++
	if args[0] == "list-sessions" {
		return r.sessionOutput, nil
	}
	if r.connectionOutput != nil {
		return r.connectionOutput, nil
	}
	return []byte(`[]`), nil
}

func TestVDIDCVEndpointRequiresOptIn(t *testing.T) {
	m := newVDIModule(func() ([]model.WindowsSession, error) { return nil, nil })
	mux := http.NewServeMux()
	require.NoError(t, m.Register(module.NewRouter("vdi", mux)))
	response := httptest.NewRecorder()
	mux.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/vdi"+model.DCVInventoryEndpoint, nil))
	require.Equal(t, http.StatusNotFound, response.Code)
}

func TestVDIDCVEndpointIsSeparateAndSharesRecentInventory(t *testing.T) {
	m := newVDIModule(func() ([]model.WindowsSession, error) { return nil, nil })
	runner := &countingDCVRunner{}
	m.dcv = runner
	now := time.Date(2026, time.December, 17, 12, 0, 0, 0, time.UTC)
	m.now = func() time.Time { return now }
	mux := http.NewServeMux()
	require.NoError(t, m.Register(module.NewRouter("vdi", mux)))

	mux.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/vdi/check", nil))
	require.Zero(t, runner.calls)
	response := httptest.NewRecorder()
	mux.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/vdi"+model.DCVInventoryEndpoint, nil))
	require.Equal(t, http.StatusMethodNotAllowed, response.Code)
	require.Zero(t, runner.calls)

	response = httptest.NewRecorder()
	mux.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/vdi"+model.DCVInventoryEndpoint, nil))
	require.Equal(t, http.StatusOK, response.Code)
	require.Equal(t, 1, runner.calls)

	first := response.Body.String()
	now = now.Add(time.Second)
	response = httptest.NewRecorder()
	mux.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/vdi"+model.DCVInventoryEndpoint, nil))
	require.Equal(t, http.StatusOK, response.Code)
	require.JSONEq(t, first, response.Body.String())
	require.Equal(t, 1, runner.calls)

	now = now.Add(10 * time.Second)
	response = httptest.NewRecorder()
	mux.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/vdi"+model.DCVInventoryEndpoint, nil))
	require.Equal(t, http.StatusOK, response.Code)
	require.Equal(t, 2, runner.calls)
}

func TestVDIDCVSharedInventoryRejectsChangedConsoleLogon(t *testing.T) {
	now := time.Date(2026, time.December, 17, 12, 0, 0, 0, time.UTC)
	logon := now.Add(-time.Minute)
	m := newVDIModule(func() ([]model.WindowsSession, error) {
		collectedLogon := logon
		return []model.WindowsSession{
			{WindowsSessionID: 2, Name: "Console", Protocol: "console", User: "test-user", LogonAt: &collectedLogon},
		}, nil
	})
	runner := &countingDCVRunner{sessionOutput: []byte("Session: 'console:1' (owner:SYSTEM type:console)\n")}
	m.dcv = runner
	m.now = func() time.Time { return now }

	ctx := context.Background()
	inventory, err := m.getDCVInventory(ctx)
	require.NoError(t, err)
	require.Equal(t, model.StatusOK, inventory.Providers[model.ProviderAWSWorkSpaces].Status)
	require.Equal(t, 2, runner.calls)

	logon = logon.Add(time.Second)
	inventory, err = m.getDCVInventory(ctx)
	require.NoError(t, err)
	provider := inventory.Providers[model.ProviderAWSWorkSpaces]
	require.Equal(t, model.StatusPartial, provider.Status)
	require.Empty(t, provider.Sessions)
	require.Equal(t, 2, runner.calls)
}

func TestVDIDCVSharedEmptyInventoryNeedsAnEmptyConsole(t *testing.T) {
	now := time.Date(2026, time.December, 17, 12, 0, 0, 0, time.UTC)
	logon := now.Add(-time.Minute)
	var windows []model.WindowsSession
	var windowsErr error
	m := newVDIModule(func() ([]model.WindowsSession, error) { return windows, windowsErr })
	runner := &countingDCVRunner{}
	m.dcv = runner
	m.now = func() time.Time { return now }

	ctx := context.Background()
	inventory, err := m.getDCVInventory(ctx)
	require.NoError(t, err)
	require.Equal(t, model.StatusOK, inventory.Providers[model.ProviderAWSWorkSpaces].Status)
	require.Equal(t, 1, runner.calls)

	inventory, err = m.getDCVInventory(ctx)
	require.NoError(t, err)
	require.Equal(t, model.StatusOK, inventory.Providers[model.ProviderAWSWorkSpaces].Status)

	windows = []model.WindowsSession{{WindowsSessionID: 2, Name: "Console", Protocol: "console", User: "test-user", LogonAt: &logon}}
	inventory, err = m.getDCVInventory(ctx)
	require.NoError(t, err)
	require.Equal(t, model.StatusPartial, inventory.Providers[model.ProviderAWSWorkSpaces].Status)

	// WTS keeps a session whose protocol query failed, with no protocol.
	windows = []model.WindowsSession{{WindowsSessionID: 2, Name: "Console", User: "test-user", LogonAt: &logon}}
	inventory, err = m.getDCVInventory(ctx)
	require.NoError(t, err)
	require.Equal(t, model.StatusPartial, inventory.Providers[model.ProviderAWSWorkSpaces].Status)

	windows, windowsErr = nil, errors.New("WTS unavailable")
	inventory, err = m.getDCVInventory(ctx)
	require.NoError(t, err)
	require.Equal(t, model.StatusPartial, inventory.Providers[model.ProviderAWSWorkSpaces].Status)
	require.Equal(t, 1, runner.calls)
}

func TestVDIDCVSharedSignedOutConnectionNeedsAnEmptyConsole(t *testing.T) {
	now := time.Date(2026, time.December, 17, 12, 0, 0, 0, time.UTC)
	logon := now.Add(-time.Minute)
	var windows []model.WindowsSession
	m := newVDIModule(func() ([]model.WindowsSession, error) { return windows, nil })
	runner := &countingDCVRunner{
		sessionOutput:    []byte("Session: 'console' (owner:SYSTEM type:console)\n"),
		connectionOutput: []byte(`[{"id":7,"username":"dcv-user"}]`),
	}
	m.dcv = runner
	m.now = func() time.Time { return now }

	// A client connected at the Windows sign-in screen.
	ctx := context.Background()
	inventory, err := m.getDCVInventory(ctx)
	require.NoError(t, err)
	provider := inventory.Providers[model.ProviderAWSWorkSpaces]
	require.Equal(t, model.StatusOK, provider.Status)
	require.Len(t, provider.Sessions, 1)
	require.Nil(t, provider.Sessions[0].WindowsSessionID)
	require.Len(t, provider.Sessions[0].Connections, 1)
	require.Equal(t, 2, runner.calls)

	// The shared snapshot stays valid while nobody is signed in.
	inventory, err = m.getDCVInventory(ctx)
	require.NoError(t, err)
	provider = inventory.Providers[model.ProviderAWSWorkSpaces]
	require.Equal(t, model.StatusOK, provider.Status)
	require.Len(t, provider.Sessions[0].Connections, 1)

	// After a sign-in, the shared snapshot is partial until the next collection.
	windows = []model.WindowsSession{{WindowsSessionID: 2, Name: "Console", Protocol: "console", User: "test-user", LogonAt: &logon}}
	inventory, err = m.getDCVInventory(ctx)
	require.NoError(t, err)
	provider = inventory.Providers[model.ProviderAWSWorkSpaces]
	require.Equal(t, model.StatusPartial, provider.Status)
	require.Empty(t, provider.Sessions)
	require.Equal(t, 2, runner.calls)
}
