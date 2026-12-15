// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package ndm

import (
	"context"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/integration"
	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/providers/ndm/handler"
	ndmsnmp "github.com/DataDog/datadog-agent/comp/core/autodiscovery/providers/ndm/snmp"
	logmock "github.com/DataDog/datadog-agent/comp/core/log/mock"
	"github.com/DataDog/datadog-agent/pkg/remoteconfig/state"
)

const managedPath = "datadog/2/NDM_CONFIG/ndm-1/config"

// notAnRCConfig is the digest of a config the provider did not render.
const notAnRCConfig uint64 = 0

func newSNMPProvider(t *testing.T) *Provider {
	t.Helper()
	logComp := logmock.New(t)
	p, err := NewProvider(logComp, []handler.Handler{ndmsnmp.NewHandler(newTestConfig(t), logComp)})
	require.NoError(t, err)
	consumeChanges(t, p)
	return p
}

// consumeChanges consumes the provider's config changes until the test ends.
func consumeChanges(t *testing.T, p *Provider) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	ch := p.Stream(ctx)
	go func() {
		for range ch {
		}
	}()
}

func TestIsManagedIsFalseBeforeAnyUpdate(t *testing.T) {
	assert.False(t, newSNMPProvider(t).IsManaged("prod", "10.0.0.1", notAnRCConfig))
}

func TestIsManagedReportsEveryScheduledDevice(t *testing.T) {
	p := newSNMPProvider(t)

	p.Update(map[string]state.RawConfig{managedPath: rawConfig(backendDocument)}, newRecorder().callback)

	assert.True(t, p.IsManaged("prod", "10.0.0.1", notAnRCConfig))
	assert.True(t, p.IsManaged("prod", "10.0.0.2", notAnRCConfig))
	assert.False(t, p.IsManaged("prod", "10.0.0.3", notAnRCConfig))
}

func TestIsManagedIgnoresADeviceThatCouldNotBeScheduled(t *testing.T) {
	p := newSNMPProvider(t)

	p.Update(map[string]state.RawConfig{managedPath: rawConfig(`{"snmp":{"instances":[
		{"ip_address":"10.0.0.1","cred_id":"id-abc"},
		{"ip_address":"10.0.0.2","cred_id":"id-not-delivered-yet"}
	]}}`)}, newRecorder().callback)

	assert.True(t, p.IsManaged("default", "10.0.0.1", notAnRCConfig))
	assert.False(t, p.IsManaged("default", "10.0.0.2", notAnRCConfig))
}

func TestIsManagedDropsADeviceRemovedFromTheDocument(t *testing.T) {
	p := newSNMPProvider(t)
	rec := newRecorder()
	p.Update(map[string]state.RawConfig{managedPath: rawConfig(backendDocument)}, rec.callback)

	p.Update(map[string]state.RawConfig{managedPath: rawConfig(`{"snmp":{"instances":[
		{"ip_address":"10.0.0.2","cred_id":"id-abc"}
	]}}`)}, rec.callback)

	assert.False(t, p.IsManaged("prod", "10.0.0.1", notAnRCConfig))
	assert.True(t, p.IsManaged("default", "10.0.0.2", notAnRCConfig))
}

func TestIsManagedDropsEveryDeviceOnceTheDocumentIsGone(t *testing.T) {
	p := newSNMPProvider(t)
	rec := newRecorder()
	p.Update(map[string]state.RawConfig{managedPath: rawConfig(backendDocument)}, rec.callback)

	p.Update(map[string]state.RawConfig{}, rec.callback)

	assert.False(t, p.IsManaged("prod", "10.0.0.1", notAnRCConfig))
	assert.False(t, p.IsManaged("prod", "10.0.0.2", notAnRCConfig))
}

func TestIsManagedKeepsTheDevicesOfAMalformedReplacement(t *testing.T) {
	p := newSNMPProvider(t)
	rec := newRecorder()
	p.Update(map[string]state.RawConfig{managedPath: rawConfig(backendDocument)}, rec.callback)

	p.Update(map[string]state.RawConfig{managedPath: rawConfig(`{not json`)}, rec.callback)

	assert.True(t, p.IsManaged("prod", "10.0.0.1", notAnRCConfig))
}

func TestIsManagedMatchesOnlyTheNamespaceTheDeviceIsPolledIn(t *testing.T) {
	p := newSNMPProvider(t)

	p.Update(map[string]state.RawConfig{managedPath: rawConfig(backendDocument)}, newRecorder().callback)

	assert.True(t, p.IsManaged("prod", "10.0.0.1", notAnRCConfig))
	assert.False(t, p.IsManaged("default", "10.0.0.1", notAnRCConfig))
	assert.False(t, p.IsManaged("lab", "10.0.0.1", notAnRCConfig))
}

func TestIsManagedPrefersTheInstanceNamespace(t *testing.T) {
	p := newSNMPProvider(t)

	p.Update(map[string]state.RawConfig{managedPath: rawConfig(`{"snmp":{"init_config":{"namespace":"prod"},"instances":[
		{"ip_address":"10.0.0.1","cred_id":"id-abc","namespace":"lab"}
	]}}`)}, newRecorder().callback)

	assert.True(t, p.IsManaged("lab", "10.0.0.1", notAnRCConfig))
	assert.False(t, p.IsManaged("prod", "10.0.0.1", notAnRCConfig))
}

func TestIsManagedFallsBackToTheAgentNamespace(t *testing.T) {
	cfg := newTestConfig(t)
	cfg.SetInTest("network_devices.namespace", "site-a")
	logComp := logmock.New(t)
	p, err := NewProvider(logComp, []handler.Handler{ndmsnmp.NewHandler(cfg, logComp)})
	require.NoError(t, err)
	consumeChanges(t, p)

	p.Update(map[string]state.RawConfig{managedPath: rawConfig(`{"snmp":{"instances":[
		{"ip_address":"10.0.0.1","cred_id":"id-abc"}
	]}}`)}, newRecorder().callback)

	assert.True(t, p.IsManaged("site-a", "10.0.0.1", notAnRCConfig))
	assert.False(t, p.IsManaged("default", "10.0.0.1", notAnRCConfig))
}

func TestIsManagedIgnoresTheCallersOwnConfig(t *testing.T) {
	p := newSNMPProvider(t)

	p.Update(map[string]state.RawConfig{managedPath: rawConfig(`{"snmp":{"instances":[
		{"ip_address":"10.0.0.1","cred_id":"id-abc"}
	]}}`)}, newRecorder().callback)

	p.stateMutex.RLock()
	configs := p.activeByPath[managedPath]["snmp"]
	p.stateMutex.RUnlock()
	require.Len(t, configs, 1)
	// Autodiscovery schedules a YAML config with the same digest once, as one check.
	assert.False(t, p.IsManaged("default", "10.0.0.1", configs[0].IntDigest()))
	assert.True(t, p.IsManaged("default", "10.0.0.1", configs[0].IntDigest()+1))
}

func TestIsManagedTellsApartNamespacesAndIPv6AddressesThatJoinAlike(t *testing.T) {
	p := newSNMPProvider(t)

	p.Update(map[string]state.RawConfig{managedPath: rawConfig(`{"snmp":{"instances":[
		{"ip_address":"2001:db8::1","cred_id":"id-abc","namespace":"prod"}
	]}}`)}, newRecorder().callback)

	assert.True(t, p.IsManaged("prod", "2001:db8::1", notAnRCConfig))
	assert.False(t, p.IsManaged("prod:2001", "db8::1", notAnRCConfig))
}

func TestIsManagedMatchesEquivalentAddressForms(t *testing.T) {
	p := newSNMPProvider(t)

	p.Update(map[string]state.RawConfig{managedPath: rawConfig(backendDocument)}, newRecorder().callback)

	assert.True(t, p.IsManaged("prod", " 10.0.0.1 ", notAnRCConfig))
	assert.True(t, p.IsManaged("prod", "::ffff:10.0.0.1", notAnRCConfig))
}

func TestIsManagedIgnoresConfigsOfAHandlerThatReportsNoDevice(t *testing.T) {
	p := newTestProvider(t, &fakeHandler{key: "snmp", configs: map[string][]integration.Config{managedPath: {{
		Name:      "snmp",
		Instances: []integration.Data{integration.Data("ip_address: 10.0.0.1")},
	}}}})

	p.Update(map[string]state.RawConfig{managedPath: rawConfig(`{"snmp":{}}`)}, newRecorder().callback)

	assert.False(t, p.IsManaged("default", "10.0.0.1", notAnRCConfig))
}

func TestIsManagedIsSafeToCallDuringUpdates(t *testing.T) {
	p := newSNMPProvider(t)
	rec := newRecorder()

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for range 100 {
			p.IsManaged("prod", "10.0.0.1", notAnRCConfig)
		}
	}()
	for i := range 20 {
		if i%2 == 0 {
			p.Update(map[string]state.RawConfig{managedPath: rawConfig(backendDocument)}, rec.callback)
		} else {
			p.Update(map[string]state.RawConfig{}, rec.callback)
		}
	}
	wg.Wait()
}
