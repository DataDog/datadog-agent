// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package registrationcheckimpl

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	config "github.com/DataDog/datadog-agent/comp/core/config"
	hostnamemock "github.com/DataDog/datadog-agent/comp/core/hostname/hostnameinterface/mock"
	logmock "github.com/DataDog/datadog-agent/comp/core/log/mock"
	remoteagentregistry "github.com/DataDog/datadog-agent/comp/core/remoteagentregistry/def"
	remoteagentregistrymock "github.com/DataDog/datadog-agent/comp/core/remoteagentregistry/mock"
	compdef "github.com/DataDog/datadog-agent/comp/def"
	"github.com/DataDog/datadog-agent/comp/healthplatform/issues/adpnotregistered"
	healthplatformmock "github.com/DataDog/datadog-agent/comp/healthplatform/store/mock"
)

const testHostname = "test-host"

// fakeRegistry is a remote agent registry whose registered agents tests set.
type fakeRegistry struct {
	remoteagentregistrymock.Registry
	mu      sync.Mutex
	agents  []remoteagentregistry.RegisteredAgent
	queried int
}

func (r *fakeRegistry) GetRegisteredAgents() []remoteagentregistry.RegisteredAgent {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.queried++
	return append([]remoteagentregistry.RegisteredAgent(nil), r.agents...)
}

func (r *fakeRegistry) setAgents(flavors ...string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.agents = nil
	for _, flavor := range flavors {
		r.agents = append(r.agents, remoteagentregistry.RegisteredAgent{Flavor: flavor})
	}
}

func (r *fakeRegistry) queries() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.queried
}

// recorder captures log lines by level.
type recorder struct {
	mu    sync.Mutex
	warns []string
	infos []string
}

func (r *recorder) warnf(format string, args ...interface{}) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.warns = append(r.warns, fmt.Sprintf(format, args...))
	return nil
}

func (r *recorder) infof(format string, args ...interface{}) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.infos = append(r.infos, fmt.Sprintf(format, args...))
}

func (r *recorder) counts() (warns, infos int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.warns), len(r.infos)
}

func (r *recorder) lastWarning() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.warns) == 0 {
		return ""
	}
	return r.warns[len(r.warns)-1]
}

type watcherHarness struct {
	registry *fakeRegistry
	store    *healthplatformmock.Mock
	logs     *recorder
	issueID  string
}

// startWatcher runs a watcher until the test ends. Call it inside a synctest bubble.
func startWatcher(t *testing.T, store *healthplatformmock.Mock) *watcherHarness {
	h := &watcherHarness{
		registry: &fakeRegistry{},
		store:    store,
		logs:     &recorder{},
		issueID:  adpnotregistered.InstanceIssueID(testHostname),
	}
	w := &watcher{
		registry: h.registry,
		store:    store,
		hostname: testHostname,
		issueID:  h.issueID,
		warnf:    h.logs.warnf,
		infof:    h.logs.infof,
		debugf:   func(string, ...interface{}) {},
	}
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Go(func() { w.run(ctx) })
	t.Cleanup(func() {
		cancel()
		wg.Wait()
	})
	return h
}

// testWatcher runs fn against a watcher in a synctest bubble. advance moves the
// bubble's clock forward and lets the watcher process every tick.
func testWatcher(t *testing.T, store *healthplatformmock.Mock, fn func(t *testing.T, h *watcherHarness, advance func(time.Duration))) {
	synctest.Test(t, func(t *testing.T) {
		advance := func(d time.Duration) {
			time.Sleep(d)
			synctest.Wait()
		}
		fn(t, startWatcher(t, store), advance)
	})
}

func TestWarnsAndReportsIssueAfterGracePeriodWithoutADP(t *testing.T) {
	testWatcher(t, healthplatformmock.New(t), func(t *testing.T, h *watcherHarness, advance func(time.Duration)) {
		// Other remote agents don't count.
		h.registry.setAgents("system_probe")

		advance(gracePeriod - checkInterval)
		warns, _ := h.logs.counts()
		assert.Zero(t, warns, "no warning within the grace period")
		assert.Nil(t, h.store.GetIssue(h.issueID))

		advance(checkInterval)
		warns, _ = h.logs.counts()
		require.Equal(t, 1, warns)
		assert.Contains(t, h.logs.lastWarning(), "DogStatsD is handled by the Agent Data Plane (data_plane.enabled is true), but the Agent Data Plane has not registered with the core Agent for 5m0s.")
		assert.Contains(t, h.logs.lastWarning(), "set data_plane.enabled: false to temporarily keep DogStatsD in the core Agent")
		issue := h.store.GetIssue(h.issueID)
		require.NotNil(t, issue)
		assert.Equal(t, adpnotregistered.IssueName, issue.IssueName)
		assert.Equal(t, adpnotregistered.IssueType, issue.IssueType)

		// The warning is not repeated on every check...
		advance(rewarnInterval - checkInterval)
		warns, _ = h.logs.counts()
		assert.Equal(t, 1, warns)

		// ...but periodically while ADP stays missing.
		advance(checkInterval)
		warns, _ = h.logs.counts()
		assert.Equal(t, 2, warns)
		assert.NotNil(t, h.store.GetIssue(h.issueID))
	})
}

func TestNoWarningWhenADPRegistersInTime(t *testing.T) {
	testWatcher(t, healthplatformmock.New(t), func(t *testing.T, h *watcherHarness, advance func(time.Duration)) {

		advance(time.Minute)
		h.registry.setAgents(remoteagentregistry.AgentDataPlaneFlavor)

		advance(2 * gracePeriod)
		warns, infos := h.logs.counts()
		assert.Zero(t, warns)
		assert.Zero(t, infos)
		assert.Nil(t, h.store.GetIssue(h.issueID))
	})
}

func TestWarningAndIssueClearedWhenADPRegistersLate(t *testing.T) {
	testWatcher(t, healthplatformmock.New(t), func(t *testing.T, h *watcherHarness, advance func(time.Duration)) {

		advance(gracePeriod)
		warns, _ := h.logs.counts()
		require.Equal(t, 1, warns)
		require.NotNil(t, h.store.GetIssue(h.issueID))

		h.registry.setAgents(remoteagentregistry.AgentDataPlaneFlavor)
		advance(checkInterval)
		_, infos := h.logs.counts()
		assert.Equal(t, 1, infos, "logs that ADP registered")
		assert.Nil(t, h.store.GetIssue(h.issueID))
		assert.Contains(t, h.store.ResolvedIDs(), h.issueID)

		// If ADP disappears again, it gets a full grace period before the next warning.
		h.registry.setAgents()
		advance(gracePeriod - checkInterval)
		warns, _ = h.logs.counts()
		assert.Equal(t, 1, warns)
		assert.Nil(t, h.store.GetIssue(h.issueID))

		advance(checkInterval)
		warns, _ = h.logs.counts()
		assert.Equal(t, 2, warns)
		assert.NotNil(t, h.store.GetIssue(h.issueID))
	})
}

func TestResolvesRestoredIssueWhenADPRegistered(t *testing.T) {
	stale, err := adpnotregistered.BuildIssue(nil)
	require.NoError(t, err)
	stale.Id = adpnotregistered.InstanceIssueID("previous-hostname")
	store := healthplatformmock.New(t, healthplatformmock.WithIssue(stale))

	testWatcher(t, store, func(t *testing.T, h *watcherHarness, advance func(time.Duration)) {
		h.registry.setAgents(remoteagentregistry.AgentDataPlaneFlavor)
		advance(checkInterval)

		assert.Nil(t, store.GetIssue(stale.Id))
		warns, infos := h.logs.counts()
		assert.Zero(t, warns)
		assert.Zero(t, infos)
	})
}

func newStaleIssueStore(t *testing.T) (*healthplatformmock.Mock, string) {
	stale, err := adpnotregistered.BuildIssue(nil)
	require.NoError(t, err)
	stale.Id = adpnotregistered.InstanceIssueID(testHostname)
	return healthplatformmock.New(t, healthplatformmock.WithIssue(stale)), stale.Id
}

func newRequires(t *testing.T, overrides map[string]interface{}, registry remoteagentregistry.Component) (Requires, *compdef.TestLifecycle, *healthplatformmock.Mock, string) {
	t.Setenv("DD_ADP_ENABLED", "")
	store, staleID := newStaleIssueStore(t)
	hostname, _ := hostnamemock.NewMock(hostnamemock.MockHostname(testHostname))
	lc := compdef.NewTestLifecycle(t)
	return Requires{
		Lifecycle:           lc,
		Config:              config.NewMockWithOverrides(t, overrides),
		Log:                 logmock.New(t),
		Hostname:            hostname,
		RemoteAgentRegistry: registry,
		HealthPlatform:      store,
	}, lc, store, staleID
}

func TestNothingWhenDogStatsDNotHandedToADP(t *testing.T) {
	tests := []struct {
		name      string
		overrides map[string]interface{}
	}{
		{
			name:      "data plane disabled",
			overrides: map[string]interface{}{"use_dogstatsd": true, "data_plane.enabled": false, "data_plane.dogstatsd.enabled": true},
		},
		{
			name:      "DogStatsD disabled",
			overrides: map[string]interface{}{"use_dogstatsd": false, "data_plane.enabled": true, "data_plane.dogstatsd.enabled": true},
		},
		{
			name:      "ADP DogStatsD disabled",
			overrides: map[string]interface{}{"use_dogstatsd": true, "data_plane.enabled": true, "data_plane.dogstatsd.enabled": false},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			registry := &fakeRegistry{}
			reqs, lc, store, staleID := newRequires(t, tt.overrides, registry)

			NewComponent(reqs)
			// Only an OnStart hook, which resolves stale issues: no watcher runs.
			lc.AssertHooksNumber(1)
			require.NoError(t, lc.Start(context.Background()))

			assert.Zero(t, registry.queries(), "ADP is not looked for")
			assert.Nil(t, store.GetIssue(staleID), "an issue left by a previous run is resolved")
		})
	}
}

func TestNothingWhenRemoteAgentRegistryDisabled(t *testing.T) {
	reqs, lc, store, staleID := newRequires(t, map[string]interface{}{
		"use_dogstatsd": true, "data_plane.enabled": true, "data_plane.dogstatsd.enabled": true,
	}, nil)

	NewComponent(reqs)
	lc.AssertHooksNumber(1)
	require.NoError(t, lc.Start(context.Background()))

	assert.Nil(t, store.GetIssue(staleID))
}

func TestChecksWhenDogStatsDHandedToADP(t *testing.T) {
	registry := &fakeRegistry{}
	registry.setAgents(remoteagentregistry.AgentDataPlaneFlavor)
	reqs, lc, store, staleID := newRequires(t, map[string]interface{}{
		"use_dogstatsd": true, "data_plane.enabled": true, "data_plane.dogstatsd.enabled": true,
	}, registry)

	NewComponent(reqs)
	require.NoError(t, lc.Start(context.Background()))
	// The first check runs as soon as the watcher starts.
	require.Eventually(t, func() bool { return store.GetIssue(staleID) == nil }, 10*time.Second, 10*time.Millisecond)
	require.NoError(t, lc.Stop(context.Background()))

	assert.Positive(t, registry.queries())
}
