// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package queryactionsimpl

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"

	autodiscoveryimpl "github.com/DataDog/datadog-agent/comp/core/autodiscovery/impl"
	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/integration"
	providerTypes "github.com/DataDog/datadog-agent/comp/core/autodiscovery/providers/types"
	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/scheduler"
	logmock "github.com/DataDog/datadog-agent/comp/core/log/mock"
	secrets "github.com/DataDog/datadog-agent/comp/core/secrets/def"
	taggerfxmock "github.com/DataDog/datadog-agent/comp/core/tagger/fx-mock"
	telemetry "github.com/DataDog/datadog-agent/comp/core/telemetry/def"
	telemetrynoop "github.com/DataDog/datadog-agent/comp/core/telemetry/fx-noop"
	workloadfilter "github.com/DataDog/datadog-agent/comp/core/workloadfilter/def"
	workloadfilterfxmock "github.com/DataDog/datadog-agent/comp/core/workloadfilter/fx-mock"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	compdef "github.com/DataDog/datadog-agent/comp/def"
	rcclient "github.com/DataDog/datadog-agent/comp/remote-config/rcclient/def"
	"github.com/DataDog/datadog-agent/pkg/config/remote/data"
	"github.com/DataDog/datadog-agent/pkg/remoteconfig/state"
	"github.com/DataDog/datadog-agent/pkg/util/fxutil"
	"github.com/DataDog/datadog-agent/pkg/util/option"
)

type sdos8Lifecycle struct {
	hooks []compdef.Hook
}

func (l *sdos8Lifecycle) Append(h compdef.Hook) { l.hooks = append(l.hooks, h) }

type sdos8FakeRC struct {
	rcclient.Component
	mu      sync.Mutex
	cb      func(map[string]state.RawConfig, func(string, state.ApplyStatus))
	subDone chan struct{}
}

func newSDOS8FakeRC() *sdos8FakeRC {
	return &sdos8FakeRC{subDone: make(chan struct{})}
}

func (f *sdos8FakeRC) Subscribe(p data.Product, fn func(map[string]state.RawConfig, func(string, state.ApplyStatus))) {
	if p != data.ProductDOQueryActions {
		return
	}
	f.mu.Lock()
	first := f.cb == nil
	f.cb = fn
	f.mu.Unlock()
	if first {
		close(f.subDone)
	}
}

func (f *sdos8FakeRC) push(t *testing.T, updates map[string]state.RawConfig, statusCb func(string, state.ApplyStatus)) {
	t.Helper()
	select {
	case <-f.subDone:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for DO queryactions component to subscribe to RC")
	}
	f.mu.Lock()
	cb := f.cb
	f.mu.Unlock()
	cb(updates, statusCb)
}

type sdos8PolledClusterChecksProvider struct {
	mu          sync.Mutex
	configs     []integration.Config
	changed     bool
	collectedCh chan struct{}
}

func newSDOS8PolledProvider(initial []integration.Config) *sdos8PolledClusterChecksProvider {
	return &sdos8PolledClusterChecksProvider{
		configs:     initial,
		changed:     true,
		collectedCh: make(chan struct{}, 16),
	}
}

func (p *sdos8PolledClusterChecksProvider) String() string { return "cluster-checks" }
func (p *sdos8PolledClusterChecksProvider) GetConfigErrors() map[string]providerTypes.ErrorMsgSet {
	return map[string]providerTypes.ErrorMsgSet{}
}
func (p *sdos8PolledClusterChecksProvider) Collect(context.Context) ([]integration.Config, error) {
	p.mu.Lock()
	p.changed = false
	out := append([]integration.Config(nil), p.configs...)
	p.mu.Unlock()
	select {
	case p.collectedCh <- struct{}{}:
	default:
	}
	return out, nil
}
func (p *sdos8PolledClusterChecksProvider) IsUpToDate(context.Context) (bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return !p.changed, nil
}
func (p *sdos8PolledClusterChecksProvider) setAndWait(t *testing.T, cfgs []integration.Config) {
	t.Helper()
	// Drain any stale notifications.
	for {
		select {
		case <-p.collectedCh:
		default:
			goto drained
		}
	}
drained:
	p.mu.Lock()
	p.configs = cfgs
	p.changed = true
	p.mu.Unlock()

	select {
	case <-p.collectedCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for cluster-checks provider poll")
	}
}

type sdos8MockScheduler struct {
	mu        sync.Mutex
	scheduled map[string]integration.Config
}

func newSDOS8MockScheduler() *sdos8MockScheduler {
	return &sdos8MockScheduler{scheduled: make(map[string]integration.Config)}
}
func (s *sdos8MockScheduler) Schedule(cfgs []integration.Config) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, c := range cfgs {
		s.scheduled[c.Digest()] = c
	}
}
func (s *sdos8MockScheduler) Unschedule(cfgs []integration.Config) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, c := range cfgs {
		delete(s.scheduled, c.Digest())
	}
}
func (s *sdos8MockScheduler) Stop() {}
func (s *sdos8MockScheduler) ExclusionScopes() []workloadfilter.Scope {
	return []workloadfilter.Scope{workloadfilter.MetricsFilter}
}
func (s *sdos8MockScheduler) snapshot() []integration.Config {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]integration.Config, 0, len(s.scheduled))
	for _, c := range s.scheduled {
		out = append(out, c)
	}
	return out
}

func sdos8Instance(host, db string, doEnabled bool) integration.Data {
	m := map[string]any{
		"host": host, "port": 5432, "username": "datadog", "password": "x", "dbname": db,
		"dbm": true,
	}
	if doEnabled {
		m["data_observability"] = map[string]any{"enabled": true}
	}
	b, _ := yaml.Marshal(m)
	return integration.Data(b)
}

func setupSDOS8AutoConfig(t *testing.T, initialBase integration.Config) (*autodiscoveryimpl.AutoConfig, *sdos8PolledClusterChecksProvider, *sdos8FakeRC, *sdos8MockScheduler) {
	t.Helper()
	logger := logmock.New(t)
	tagger := taggerfxmock.SetupFakeTagger(t)
	filterStore := workloadfilterfxmock.SetupMockFilter(t)
	tel := fxutil.Test[telemetry.Component](t, telemetrynoop.Module())

	sc := scheduler.NewController()
	sc.Start()
	t.Cleanup(sc.Stop)
	ac := autodiscoveryimpl.NewAutoConfigFromDeps(
		sc,
		sdos8NoopSecrets{},
		option.None[workloadmeta.Component](),
		tagger,
		logger,
		tel,
		filterStore,
		nil,
	)

	mockSched := newSDOS8MockScheduler()
	ac.AddScheduler("check", mockSched, true)

	provider := newSDOS8PolledProvider([]integration.Config{initialBase})
	ac.AddConfigProvider(provider, true, 25*time.Millisecond)

	fakeRC := newSDOS8FakeRC()
	lc := &sdos8Lifecycle{}
	_, err := NewComponent(Requires{
		Lc:       lc,
		Log:      logger,
		RcClient: fakeRC,
		Ac:       ac,
	})
	require.NoError(t, err)
	for _, h := range lc.hooks {
		if h.OnStart != nil {
			require.NoError(t, h.OnStart(context.Background()))
		}
	}
	t.Cleanup(func() {
		for _, h := range lc.hooks {
			if h.OnStop != nil {
				_ = h.OnStop(context.Background())
			}
		}
	})

	require.NoError(t, ac.LoadAndRun(context.Background()))
	require.Eventually(t, func() bool {
		return len(mockSched.snapshot()) == 1
	}, 5*time.Second, 10*time.Millisecond)

	return ac, provider, fakeRC, mockSched
}

func TestSDOS8RebalanceDoesNotResurrectWithdrawnBaseConfig(t *testing.T) {
	const (
		hostADI = "db-target.example.internal"
		hostB   = "db-sibling-b.example.internal"
		hostC   = "db-sibling-c.example.internal"
		cfgID   = "do-sdos8"
	)

	base := integration.Config{
		Name:         "postgres",
		ClusterCheck: true,
		Source:       "cluster-checks",
		InitConfig:   integration.Data("{}"),
		Instances: []integration.Data{
			sdos8Instance(hostB, "dhadmin", false),
			sdos8Instance(hostADI, "adi", true),
			sdos8Instance(hostC, "hds", false),
		},
	}

	_, provider, fakeRC, mockSched := setupSDOS8AutoConfig(t, base)

	// Push 4 sequential RC updates (matching SDOS-8 S3) plus a one-off task payload in the same snapshot.
	taskPath := "datadog/2/DO_QUERY_ACTIONS/do-mysql-once-11111111-1111-1111-1111-111111111111/v1"
	taskRaw, err := json.Marshal(map[string]any{
		"config_id":     "do-mysql-once-11111111-1111-1111-1111-111111111111",
		"kind":          "task",
		"db_identifier": map[string]any{"type": "self-hosted", "host": "other-mysql.internal"},
	})
	require.NoError(t, err)

	for v := uint64(1); v <= 4; v++ {
		statuses := newStatusRecorder()
		rcPath := fmt.Sprintf("datadog/2/DO_QUERY_ACTIONS/%s/v%d", cfgID, v)
		fakeRC.push(t, map[string]state.RawConfig{
			rcPath: makeRawDOConfig(t, cfgID, "", hostADI, v, []QuerySpec{
				sampleQuery("adi", fmt.Sprintf("SELECT %d AS dd_value", v)),
			}),
			taskPath: {Config: taskRaw, Metadata: state.Metadata{Product: state.ProductDOQueryActions, ID: "task-1", Version: 1}},
		}, statuses.record)

		require.Eventually(t, func() bool {
			st, ok := statuses.get(rcPath)
			return ok && st.State == state.ApplyStateAcknowledged
		}, 5*time.Second, 10*time.Millisecond)

		// Local recurring handler must leave task payload untouched (no status written).
		_, taskTouched := statuses.get(taskPath)
		assert.False(t, taskTouched, "local recurring handler must not write apply status for kind=task payloads")
	}

	// Verify both the DO check (adi) and remainder (dhadmin + hds) are scheduled.
	require.Eventually(t, func() bool {
		return len(mockSched.snapshot()) == 2
	}, 5*time.Second, 10*time.Millisecond)

	// Simulate Cluster Agent rebalancing the cluster check to another node: provider withdraws base.
	provider.setAndWait(t, nil)

	// Now RC disables the DO config on the old node.
	fakeRC.push(t, map[string]state.RawConfig{}, func(string, state.ApplyStatus) {})

	// Regression assertion for SDOS-8 S3: ZERO configs may remain scheduled on this node!
	require.Eventually(t, func() bool {
		return len(mockSched.snapshot()) == 0
	}, 5*time.Second, 10*time.Millisecond, "reconcileBases must not resurrect a base config withdrawn by its provider")
}

func TestSDOS8ControlRestoresOriginalWhenProviderStillOwnsBase(t *testing.T) {
	const (
		hostADI = "db-target.example.internal"
		hostB   = "db-sibling-b.example.internal"
		cfgID   = "do-sdos8-ctrl"
	)

	base := integration.Config{
		Name:         "postgres",
		ClusterCheck: true,
		Source:       "cluster-checks",
		InitConfig:   integration.Data("{}"),
		Instances: []integration.Data{
			sdos8Instance(hostB, "dhadmin", false),
			sdos8Instance(hostADI, "adi", true),
		},
	}

	_, _, fakeRC, mockSched := setupSDOS8AutoConfig(t, base)

	rcPath := fmt.Sprintf("datadog/2/DO_QUERY_ACTIONS/%s/v1", cfgID)
	fakeRC.push(t, map[string]state.RawConfig{
		rcPath: makeRawDOConfig(t, cfgID, "", hostADI, 1, []QuerySpec{sampleQuery("adi", "SELECT 1 AS dd_value")}),
	}, func(string, state.ApplyStatus) {})

	require.Eventually(t, func() bool {
		return len(mockSched.snapshot()) == 2
	}, 5*time.Second, 10*time.Millisecond)

	// Provider STILL owns base; removing RC config must restore the original 2-instance config.
	fakeRC.push(t, map[string]state.RawConfig{}, func(string, state.ApplyStatus) {})

	require.Eventually(t, func() bool {
		cfgs := mockSched.snapshot()
		return len(cfgs) == 1 && cfgs[0].Digest() == base.Digest()
	}, 5*time.Second, 10*time.Millisecond, "original base must be restored when provider still owns it")
}

type sdos8NoopSecrets struct {
	secrets.Component
}

func (sdos8NoopSecrets) SetOriginName(string, string)                    {}
func (sdos8NoopSecrets) SubscribeToChanges(secrets.SecretChangeCallback) {}
func (sdos8NoopSecrets) RemoveOrigin(string)                             {}
func (sdos8NoopSecrets) Resolve(data []byte, _, _, _ string, _ bool) ([]byte, error) {
	return data, nil
}
