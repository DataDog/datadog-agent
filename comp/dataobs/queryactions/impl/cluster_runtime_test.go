// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package queryactionsimpl

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"

	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/integration"
	"github.com/DataDog/datadog-agent/comp/core/config"
	logmock "github.com/DataDog/datadog-agent/comp/core/log/mock"
	workloadfilter "github.com/DataDog/datadog-agent/comp/core/workloadfilter/def"
	clustercheckstypes "github.com/DataDog/datadog-agent/pkg/clusteragent/clusterchecks/types"
	"github.com/DataDog/datadog-agent/pkg/remoteconfig/state"
	"github.com/DataDog/datadog-agent/pkg/version"
)

type fakeClusterRCSubscriber struct {
	mu sync.Mutex
	cb func(map[string]state.RawConfig, func(string, state.ApplyStatus))
}

func (f *fakeClusterRCSubscriber) Subscribe(product string, cb func(map[string]state.RawConfig, func(string, state.ApplyStatus))) {
	if product != state.ProductDOQueryActions {
		return
	}
	f.mu.Lock()
	f.cb = cb
	f.mu.Unlock()
}

func (f *fakeClusterRCSubscriber) push(updates map[string]state.RawConfig, statusCb func(string, state.ApplyStatus)) {
	f.mu.Lock()
	cb := f.cb
	f.mu.Unlock()
	if cb != nil {
		cb(updates, statusCb)
	}
}

type fakeVersionGetter struct {
	mu       sync.Mutex
	versions map[string]version.Version
	errs     map[string]error
	hooks    map[string]func()
}

func (f *fakeVersionGetter) GetVersion(ip string) (version.Version, error) {
	f.mu.Lock()
	hook := f.hooks[ip]
	ver := f.versions[ip]
	err := f.errs[ip]
	f.mu.Unlock()
	if hook != nil {
		hook()
	}
	return ver, err
}

type recordingDownstreamScheduler struct {
	mu          sync.Mutex
	active      map[string]integration.Config
	scheduled   []integration.Config
	unscheduled []integration.Config
}

func newRecordingDownstreamScheduler() *recordingDownstreamScheduler {
	return &recordingDownstreamScheduler{
		active: make(map[string]integration.Config),
	}
}

func (d *recordingDownstreamScheduler) Schedule(configs []integration.Config) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, c := range configs {
		d.active[c.Digest()] = c
		d.scheduled = append(d.scheduled, c)
	}
}

func (d *recordingDownstreamScheduler) Unschedule(configs []integration.Config) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, c := range configs {
		delete(d.active, c.Digest())
		d.unscheduled = append(d.unscheduled, c)
	}
}

func (d *recordingDownstreamScheduler) Stop() {}

func (d *recordingDownstreamScheduler) ExclusionScopes() []workloadfilter.Scope {
	return []workloadfilter.Scope{workloadfilter.MetricsFilter}
}

func (d *recordingDownstreamScheduler) activeConfigs() []integration.Config {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]integration.Config, 0, len(d.active))
	for _, c := range d.active {
		out = append(out, c)
	}
	return out
}

type statusRecorder struct {
	mu       sync.Mutex
	statuses map[string]state.ApplyStatus
}

func newStatusRecorder() *statusRecorder {
	return &statusRecorder{statuses: make(map[string]state.ApplyStatus)}
}

func (r *statusRecorder) record(path string, st state.ApplyStatus) {
	r.mu.Lock()
	r.statuses[path] = st
	r.mu.Unlock()
}

func (r *statusRecorder) get(path string) (state.ApplyStatus, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	st, ok := r.statuses[path]
	return st, ok
}

func newEnabledClusterConfig(t *testing.T) config.Component {
	t.Helper()
	return config.NewMockWithOverrides(t, map[string]any{
		ClusterQueryActionsEnabledConfigKey:           true,
		"cluster_checks.enabled":                      true,
		"cluster_checks.advanced_dispatching_enabled": true,
	})
}

func makeRawDOConfig(t *testing.T, configID, kind, host string, versionNum uint64, queries []QuerySpec) state.RawConfig {
	t.Helper()
	payload := DOQueryPayload{
		ConfigID:     configID,
		Kind:         kind,
		DBIdentifier: DBIdentifier{Type: "self-hosted", Host: host},
		Queries:      queries,
	}
	raw, err := json.Marshal(payload)
	require.NoError(t, err)
	return state.RawConfig{
		Config: raw,
		Metadata: state.Metadata{
			Product: state.ProductDOQueryActions,
			ID:      configID,
			Version: versionNum,
		},
	}
}

func sampleQuery(dbname, sql string) QuerySpec {
	return QuerySpec{
		DBName:          dbname,
		MonitorID:       42,
		Type:            "run_query",
		Query:           sql,
		IntervalSeconds: 300,
		TimeoutSeconds:  60,
		Entity: EntityMetadata{
			Platform: "postgresql",
			Account:  "db.example.com",
			Database: dbname,
			Schema:   "public",
			Table:    "orders",
		},
	}
}

func TestClusterRuntimeCheckPrerequisites(t *testing.T) {
	logger := logmock.New(t)
	goodGetter := &fakeVersionGetter{}

	t.Run("disabled by default", func(t *testing.T) {
		cfg := config.NewMock(t)
		rt := NewClusterRuntime(logger, cfg, nil, ClusterRuntimeOptions{
			RunnerClientFactory: func() (RunnerVersionGetter, error) { return goodGetter, nil },
		})
		defer rt.Stop()

		ok, _ := rt.CheckPrerequisites("cluster-1", true)
		assert.False(t, ok)
		assert.False(t, rt.Status().Enabled)
	})

	t.Run("fails when RC unavailable", func(t *testing.T) {
		rt := NewClusterRuntime(logger, newEnabledClusterConfig(t), nil, ClusterRuntimeOptions{
			RunnerClientFactory: func() (RunnerVersionGetter, error) { return goodGetter, nil },
		})
		defer rt.Stop()

		ok, reason := rt.CheckPrerequisites("cluster-1", false)
		assert.False(t, ok)
		assert.Contains(t, reason, "remote configuration")
	})

	t.Run("fails when cluster ID missing", func(t *testing.T) {
		rt := NewClusterRuntime(logger, newEnabledClusterConfig(t), nil, ClusterRuntimeOptions{
			RunnerClientFactory: func() (RunnerVersionGetter, error) { return goodGetter, nil },
		})
		defer rt.Stop()

		ok, reason := rt.CheckPrerequisites("", true)
		assert.False(t, ok)
		assert.Contains(t, reason, "cluster ID")
	})

	t.Run("fails when advanced dispatching disabled", func(t *testing.T) {
		cfg := config.NewMockWithOverrides(t, map[string]any{
			ClusterQueryActionsEnabledConfigKey:           true,
			"cluster_checks.enabled":                      true,
			"cluster_checks.advanced_dispatching_enabled": false,
		})
		rt := NewClusterRuntime(logger, cfg, nil, ClusterRuntimeOptions{
			RunnerClientFactory: func() (RunnerVersionGetter, error) { return goodGetter, nil },
		})
		defer rt.Stop()

		ok, reason := rt.CheckPrerequisites("cluster-1", true)
		assert.False(t, ok)
		assert.Contains(t, reason, "advanced_dispatching_enabled")
	})

	t.Run("fails when runner client init fails", func(t *testing.T) {
		rt := NewClusterRuntime(logger, newEnabledClusterConfig(t), nil, ClusterRuntimeOptions{
			RunnerClientFactory: func() (RunnerVersionGetter, error) { return nil, errors.New("no auth token") },
		})
		defer rt.Stop()

		ok, reason := rt.CheckPrerequisites("cluster-1", true)
		assert.False(t, ok)
		assert.Contains(t, reason, "runners client")
	})

	t.Run("succeeds when all prerequisites pass", func(t *testing.T) {
		rt := NewClusterRuntime(logger, newEnabledClusterConfig(t), nil, ClusterRuntimeOptions{
			RunnerClientFactory: func() (RunnerVersionGetter, error) { return goodGetter, nil },
		})
		defer rt.Stop()

		ok, reason := rt.CheckPrerequisites("cluster-1", true)
		assert.True(t, ok)
		assert.Empty(t, reason)
		assert.True(t, rt.Status().Enabled)
	})
}

func TestClusterRuntimePostgresAndMySQLOverlayLifecycle(t *testing.T) {
	logger := logmock.New(t)
	getter := &fakeVersionGetter{
		versions: map[string]version.Version{
			"10.0.0.1": {Major: 7, Minor: 82, Patch: 3},
			"10.0.0.2": {Major: 7, Minor: 84, Patch: 0},
		},
	}
	runners := []clustercheckstypes.RunnerSnapshot{
		{Name: "runner-old", ClientIP: "10.0.0.1", NodeType: clustercheckstypes.NodeTypeCLCRunner},
		{Name: "runner-new", ClientIP: "10.0.0.2", NodeType: clustercheckstypes.NodeTypeCLCRunner},
	}

	rt := NewClusterRuntime(logger, newEnabledClusterConfig(t), nil, ClusterRuntimeOptions{
		RunnerClientFactory: func() (RunnerVersionGetter, error) { return getter, nil },
		ProbeRetryPeriod:    time.Hour,
	})
	defer rt.Stop()

	ok, reason := rt.CheckPrerequisites("cluster-abc", true)
	require.True(t, ok, reason)

	rcSub := &fakeClusterRCSubscriber{}
	rt.Subscribe(rcSub)
	rt.AttachRunnerSnapshots(func() []clustercheckstypes.RunnerSnapshot { return runners })

	// Wait for runner-new to be probed as eligible.
	require.Eventually(t, func() bool {
		counts := rt.Status().EligibleRunners
		return counts["postgres"] == 1 && counts["mysql"] == 1
	}, 5*time.Second, 10*time.Millisecond)

	downstream := newRecordingDownstreamScheduler()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	wrapper := rt.SchedulerWrapperFactory()(ctx, downstream)
	defer wrapper.Stop()

	// Schedule canonical Postgres (3 instances, InitConfig, secrets ref, tags, non-RC DO setting)
	// and MySQL (omitted default port 3306, uppercase DNS).
	pgBase := integration.Config{
		Name:         "postgres",
		ClusterCheck: true,
		Provider:     "kube_services",
		Source:       "kube_services:default/pg",
		InitConfig:   integration.Data("service: pg-cluster\n"),
		Instances: []integration.Data{
			integration.Data("host: sibling-a.example.internal\nport: 5432\nusername: dd\n"),
			integration.Data("host: PG-Primary.Example.Internal\nusername: dd\npassword: ENC[pg_pass]\ntags:\n  - env:prod\ndata_observability:\n  enabled: true\n  collection_interval: 20\n"),
			integration.Data("host: sibling-b.example.internal\nport: 5432\nusername: dd\n"),
		},
	}
	mysqlBase := integration.Config{
		Name:         "mysql",
		ClusterCheck: true,
		Provider:     "file",
		Source:       "file:/etc/datadog-agent/conf.d/mysql.d/conf.yaml",
		InitConfig:   integration.Data("service: mysql-cluster\n"),
		Instances: []integration.Data{
			integration.Data("host: MySQL.Example.Internal\nusername: dd\ndata_observability:\n  enabled: true\n"),
		},
	}
	wrapper.Schedule([]integration.Config{pgBase, mysqlBase})
	require.Len(t, downstream.activeConfigs(), 2)

	// Push recurring RC configs for both Postgres (with explicit default port :5432) and MySQL (with :3306),
	// plus a one-off task payload which must be rejected.
	statuses := newStatusRecorder()
	pgPath := "datadog/2/DO_QUERY_ACTIONS/do-pg1/v1"
	mysqlPath := "datadog/2/DO_QUERY_ACTIONS/do-mysql-1/v1"
	taskPath := "datadog/2/DO_QUERY_ACTIONS/do-mysql-once-1/v1"

	rcSub.push(map[string]state.RawConfig{
		pgPath:    makeRawDOConfig(t, "do-pg1", "", "pg-primary.example.internal:5432", 1, []QuerySpec{sampleQuery("adi", "SELECT 1 AS dd_value")}),
		mysqlPath: makeRawDOConfig(t, "do-mysql-1", "", "mysql.example.internal:3306", 1, []QuerySpec{sampleQuery("inventory", "SELECT COUNT(*) AS dd_value FROM brands")}),
		taskPath:  makeRawDOConfig(t, "do-mysql-once-11111111-1111-1111-1111-111111111111", "task", "mysql.example.internal", 1, nil),
	}, statuses.record)

	require.Eventually(t, func() bool {
		st1, ok1 := statuses.get(pgPath)
		st2, ok2 := statuses.get(mysqlPath)
		st3, ok3 := statuses.get(taskPath)
		return ok1 && st1.State == state.ApplyStateAcknowledged &&
			ok2 && st2.State == state.ApplyStateAcknowledged &&
			ok3 && st3.State == state.ApplyStateError
	}, 5*time.Second, 10*time.Millisecond)

	taskSt, _ := statuses.get(taskPath)
	assert.Contains(t, taskSt.Error, "do_cluster/unsupported_payload")

	// Verify overlaid Postgres config preserves ClusterCheck, InitConfig, sibling bytes, secrets, tags, and collection_interval=20.
	var overlaidPG integration.Config
	for _, cfg := range downstream.activeConfigs() {
		if cfg.Name == "postgres" {
			overlaidPG = cfg
		}
	}
	require.Equal(t, "postgres", overlaidPG.Name)
	assert.True(t, overlaidPG.ClusterCheck)
	assert.Equal(t, pgBase.InitConfig, overlaidPG.InitConfig)
	assert.Equal(t, pgBase.Provider, overlaidPG.Provider)
	assert.Equal(t, pgBase.Source, overlaidPG.Source)
	require.Len(t, overlaidPG.Instances, 3)
	assert.Equal(t, pgBase.Instances[0], overlaidPG.Instances[0], "sibling 0 must remain byte-for-byte identical")
	assert.Equal(t, pgBase.Instances[2], overlaidPG.Instances[2], "sibling 2 must remain byte-for-byte identical")

	var parsedInst map[string]any
	require.NoError(t, yaml.Unmarshal(overlaidPG.Instances[1], &parsedInst))
	assert.Equal(t, "ENC[pg_pass]", parsedInst["password"])
	doSection, ok := parsedInst["data_observability"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, true, doSection["enabled"])
	assert.Equal(t, 20, doSection["collection_interval"])
	assert.Equal(t, "do-pg1", doSection["config_id"])
	assert.Len(t, doSection["queries"], 1)

	// Verify placement predicate enforces runner eligibility on the final overlaid config AND on a single-instance shard.
	pred := rt.PlacementPredicate()
	assert.False(t, pred(overlaidPG, runners[0]), "7.82.3 runner must be ineligible for DO-overlaid config")
	assert.True(t, pred(overlaidPG, runners[1]), "7.84.0 runner must be eligible for DO-overlaid config")
	assert.True(t, pred(pgBase, runners[0]), "ordinary canonical base config without DO queries must remain allowed on 7.82.3 runner")

	shardWithDO := integration.Config{Name: "postgres", Instances: []integration.Data{overlaidPG.Instances[1]}}
	shardWithoutDO := integration.Config{Name: "postgres", Instances: []integration.Data{overlaidPG.Instances[0]}}
	assert.False(t, pred(shardWithDO, runners[0]), "child shard carrying DO queries must not bypass eligibility")
	assert.True(t, pred(shardWithDO, runners[1]))
	assert.True(t, pred(shardWithoutDO, runners[0]), "sibling child shard without DO queries stays allowed on old runner")

	// Update RC query list without any discovery event: previous effective digest unscheduled, new digest scheduled.
	prevPGDigest := overlaidPG.Digest()
	statuses2 := newStatusRecorder()
	rcSub.push(map[string]state.RawConfig{
		pgPath:    makeRawDOConfig(t, "do-pg1", "", "pg-primary.example.internal", 2, []QuerySpec{sampleQuery("adi", "SELECT 2 AS dd_value")}),
		mysqlPath: makeRawDOConfig(t, "do-mysql-1", "", "mysql.example.internal", 1, []QuerySpec{sampleQuery("inventory", "SELECT COUNT(*) AS dd_value FROM brands")}),
	}, statuses2.record)

	require.Eventually(t, func() bool {
		st, ok := statuses2.get(pgPath)
		if !ok || st.State != state.ApplyStateAcknowledged {
			return false
		}
		for _, cfg := range downstream.activeConfigs() {
			if cfg.Name == "postgres" && cfg.Digest() != prevPGDigest {
				return true
			}
		}
		return false
	}, 5*time.Second, 10*time.Millisecond)

	// Send empty-query drain snapshot for Postgres: canonical base must be restored byte-for-byte BEFORE ACK.
	statuses3 := newStatusRecorder()
	rcSub.push(map[string]state.RawConfig{
		pgPath: makeRawDOConfig(t, "do-pg1", "", "pg-primary.example.internal", 3, []QuerySpec{}),
	}, statuses3.record)

	require.Eventually(t, func() bool {
		st, ok := statuses3.get(pgPath)
		return ok && st.State == state.ApplyStateAcknowledged
	}, 5*time.Second, 10*time.Millisecond)

	var restoredPG, restoredMySQL integration.Config
	for _, cfg := range downstream.activeConfigs() {
		if cfg.Name == "postgres" {
			restoredPG = cfg
		}
		if cfg.Name == "mysql" {
			restoredMySQL = cfg
		}
	}
	assert.Equal(t, pgBase.Digest(), restoredPG.Digest(), "empty-query drain must restore canonical postgres base byte-for-byte")
	assert.Equal(t, mysqlBase.Digest(), restoredMySQL.Digest(), "removal from RC snapshot must restore canonical mysql base byte-for-byte")

	// Base removal while RC config is active must never resurrect the removed base.
	statuses4 := newStatusRecorder()
	rcSub.push(map[string]state.RawConfig{
		mysqlPath: makeRawDOConfig(t, "do-mysql-1", "", "mysql.example.internal", 4, []QuerySpec{sampleQuery("inventory", "SELECT 1 AS dd_value")}),
	}, statuses4.record)
	require.Eventually(t, func() bool {
		st, ok := statuses4.get(mysqlPath)
		return ok && st.State == state.ApplyStateAcknowledged
	}, 5*time.Second, 10*time.Millisecond)

	wrapper.Unschedule([]integration.Config{mysqlBase})
	for _, cfg := range downstream.activeConfigs() {
		assert.NotEqual(t, "mysql", cfg.Name, "removed base must never be resurrected")
	}
	stAfterRemove, ok := statuses4.get(mysqlPath)
	require.True(t, ok)
	assert.Equal(t, state.ApplyStateError, stAfterRemove.State)
	assert.Contains(t, stAfterRemove.Error, "do_cluster/missing_base")
}

func TestClusterRuntimeFollowerDrainAndLeaderFailoverReplay(t *testing.T) {
	logger := logmock.New(t)
	getter := &fakeVersionGetter{
		versions: map[string]version.Version{
			"10.0.0.2": {Major: 7, Minor: 85, Patch: 0},
		},
	}
	runners := []clustercheckstypes.RunnerSnapshot{
		{Name: "runner-1", ClientIP: "10.0.0.2", NodeType: clustercheckstypes.NodeTypeCLCRunner},
	}

	rt := NewClusterRuntime(logger, newEnabledClusterConfig(t), nil, ClusterRuntimeOptions{
		RunnerClientFactory: func() (RunnerVersionGetter, error) { return getter, nil },
		ProbeRetryPeriod:    time.Hour,
	})
	defer rt.Stop()
	ok, _ := rt.CheckPrerequisites("cluster-abc", true)
	require.True(t, ok)

	rcSub := &fakeClusterRCSubscriber{}
	rt.Subscribe(rcSub)
	rt.AttachRunnerSnapshots(func() []clustercheckstypes.RunnerSnapshot { return runners })
	require.Eventually(t, func() bool {
		return rt.Status().EligibleRunners["postgres"] == 1
	}, 5*time.Second, 10*time.Millisecond)

	// While follower: valid non-empty payload stays pending (Unacknowledged), empty drain snapshot is ACKed.
	followerStatuses := newStatusRecorder()
	pgPath := "datadog/2/DO_QUERY_ACTIONS/do-pg1/v1"
	drainPath := "datadog/2/DO_QUERY_ACTIONS/do-mysql-drain/v1"
	rcSub.push(map[string]state.RawConfig{
		pgPath:    makeRawDOConfig(t, "do-pg1", "", "pg.example.internal", 1, []QuerySpec{sampleQuery("adi", "SELECT 1 AS dd_value")}),
		drainPath: makeRawDOConfig(t, "do-mysql-drain", "", "mysql.example.internal", 2, []QuerySpec{}),
	}, followerStatuses.record)

	stPG, ok := followerStatuses.get(pgPath)
	require.True(t, ok)
	assert.Equal(t, state.ApplyStateUnacknowledged, stPG.State, "follower must keep non-empty recurring payload pending")

	stDrain, ok := followerStatuses.get(drainPath)
	require.True(t, ok)
	assert.Equal(t, state.ApplyStateAcknowledged, stDrain.State, "follower must ACK valid empty-query drain snapshot")

	// Become leader: synchronous replay combines base with cached desired RC state.
	downstream := newRecordingDownstreamScheduler()
	ctx, cancel := context.WithCancel(context.Background())
	wrapper := rt.SchedulerWrapperFactory()(ctx, downstream)

	pgBase := integration.Config{
		Name:         "postgres",
		ClusterCheck: true,
		Instances:    []integration.Data{integration.Data("host: pg.example.internal\ndata_observability:\n  enabled: true\n")},
	}
	wrapper.Schedule([]integration.Config{pgBase})

	// Overlay is applied synchronously during replay.
	cfgs := downstream.activeConfigs()
	require.Len(t, cfgs, 1)
	assert.NotEqual(t, pgBase.Digest(), cfgs[0].Digest())
	stPG, _ = followerStatuses.get(pgPath)
	assert.Equal(t, state.ApplyStateAcknowledged, stPG.State)

	// Lose leadership: Stop() joins worker and retires leader status back to pending while retaining desired cache.
	cancel()
	wrapper.Stop()
	assert.False(t, rt.Status().Leader)
	assert.Equal(t, 1, rt.Status().DesiredConfigs)
	stPG, _ = followerStatuses.get(pgPath)
	assert.Equal(t, state.ApplyStateUnacknowledged, stPG.State, "losing leadership must retire leader apply status to pending")
}

func TestClusterRuntimeErrorReasonsAndRunnerEligibilityChanges(t *testing.T) {
	logger := logmock.New(t)
	var runnersMu sync.Mutex
	runners := []clustercheckstypes.RunnerSnapshot{
		{Name: "runner-1", ClientIP: "10.0.0.1", NodeType: clustercheckstypes.NodeTypeCLCRunner},
	}

	probeBlock := make(chan struct{})
	probeEntered := make(chan struct{}, 1)
	getter := &fakeVersionGetter{
		versions: map[string]version.Version{
			"10.0.0.1": {Major: 7, Minor: 82, Patch: 0}, // ineligible initially
			"10.0.0.2": {Major: 7, Minor: 84, Patch: 0}, // eligible after IP change
		},
		hooks: map[string]func(){
			"10.0.0.1": func() {
				select {
				case probeEntered <- struct{}{}:
				default:
				}
				<-probeBlock
			},
		},
	}

	rt := NewClusterRuntime(logger, newEnabledClusterConfig(t), nil, ClusterRuntimeOptions{
		RunnerClientFactory: func() (RunnerVersionGetter, error) { return getter, nil },
		ProbeRetryPeriod:    time.Hour,
	})
	defer rt.Stop()
	ok, _ := rt.CheckPrerequisites("cluster-abc", true)
	require.True(t, ok)

	rcSub := &fakeClusterRCSubscriber{}
	rt.Subscribe(rcSub)
	rt.AttachRunnerSnapshots(func() []clustercheckstypes.RunnerSnapshot {
		runnersMu.Lock()
		defer runnersMu.Unlock()
		return append([]clustercheckstypes.RunnerSnapshot(nil), runners...)
	})

	// Wait for the slow probe of old IP 10.0.0.1 to start.
	select {
	case <-probeEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for probe on 10.0.0.1")
	}

	// While 10.0.0.1 probe is in-flight, change runner IP to 10.0.0.2 (eligible 7.84.0).
	runnersMu.Lock()
	runners = []clustercheckstypes.RunnerSnapshot{
		{Name: "runner-1", ClientIP: "10.0.0.2", NodeType: clustercheckstypes.NodeTypeCLCRunner},
	}
	runnersMu.Unlock()
	rt.OnRunnersChanged()

	require.Eventually(t, func() bool {
		return rt.Status().EligibleRunners["postgres"] == 1
	}, 5*time.Second, 10*time.Millisecond)

	// Now let the stale 10.0.0.1 (7.82.0) probe finish: it MUST be dropped and not downgrade runner-1!
	close(probeBlock)

	downstream := newRecordingDownstreamScheduler()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	wrapper := rt.SchedulerWrapperFactory()(ctx, downstream)
	defer wrapper.Stop()

	// Schedule bases that trigger each error reason.
	bases := []integration.Config{
		{
			Name:         "postgres",
			ClusterCheck: true,
			Instances: []integration.Data{
				integration.Data("host: disabled.example.internal\ndata_observability:\n  enabled: false\n"),
				integration.Data("host: dup.example.internal\ndata_observability:\n  enabled: true\n"),
				integration.Data("host: dup.example.internal\ndata_observability:\n  enabled: true\n"),
				integration.Data("host: localq.example.internal\ndata_observability:\n  enabled: true\n  queries:\n    - query: SELECT 1\n"),
				integration.Data("host: ok.example.internal\ndata_observability:\n  enabled: true\n"),
				integration.Data("host: \"%%host%%\"\ndata_observability:\n  enabled: true\n"),
			},
		},
	}
	wrapper.Schedule(bases)

	statuses := newStatusRecorder()
	rcSub.push(map[string]state.RawConfig{
		"p/disabled":  makeRawDOConfig(t, "do-disabled", "", "disabled.example.internal", 1, []QuerySpec{sampleQuery("d", "SELECT 1")}),
		"p/ambig":     makeRawDOConfig(t, "do-ambig", "", "dup.example.internal", 1, []QuerySpec{sampleQuery("d", "SELECT 1")}),
		"p/localq":    makeRawDOConfig(t, "do-localq", "", "localq.example.internal", 1, []QuerySpec{sampleQuery("d", "SELECT 1")}),
		"p/compete-a": makeRawDOConfig(t, "do-comp-a", "", "ok.example.internal", 1, []QuerySpec{sampleQuery("d", "SELECT 1")}),
		"p/compete-b": makeRawDOConfig(t, "do-comp-b", "", "ok.example.internal", 1, []QuerySpec{sampleQuery("d", "SELECT 2")}),
	}, statuses.record)

	require.Eventually(t, func() bool {
		_, ok1 := statuses.get("p/disabled")
		_, ok2 := statuses.get("p/ambig")
		_, ok3 := statuses.get("p/localq")
		_, ok4 := statuses.get("p/compete-a")
		_, ok5 := statuses.get("p/compete-b")
		return ok1 && ok2 && ok3 && ok4 && ok5
	}, 5*time.Second, 10*time.Millisecond)

	st, _ := statuses.get("p/disabled")
	assert.Contains(t, st.Error, "do_cluster/do_disabled")
	st, _ = statuses.get("p/ambig")
	assert.Contains(t, st.Error, "do_cluster/ambiguous_base")
	st, _ = statuses.get("p/localq")
	assert.Contains(t, st.Error, "do_cluster/local_query_conflict")
	st, _ = statuses.get("p/compete-a")
	assert.Contains(t, st.Error, "do_cluster/duplicate_target")
	st, _ = statuses.get("p/compete-b")
	assert.Contains(t, st.Error, "do_cluster/duplicate_target")

	// Resolve duplicate target to single config, then expire the last eligible runner:
	// overlay must be removed, canonical base restored, and no_eligible_runner reported.
	statuses2 := newStatusRecorder()
	rcSub.push(map[string]state.RawConfig{
		"p/ok": makeRawDOConfig(t, "do-ok", "", "ok.example.internal", 2, []QuerySpec{sampleQuery("d", "SELECT 1")}),
	}, statuses2.record)
	require.Eventually(t, func() bool {
		s, ok := statuses2.get("p/ok")
		return ok && s.State == state.ApplyStateAcknowledged
	}, 5*time.Second, 10*time.Millisecond)

	// Expire all runners.
	runnersMu.Lock()
	runners = nil
	runnersMu.Unlock()
	rt.OnRunnersChanged()

	require.Eventually(t, func() bool {
		s, ok := statuses2.get("p/ok")
		return ok && s.State == state.ApplyStateError && s.Error != ""
	}, 5*time.Second, 10*time.Millisecond)
	s, _ := statuses2.get("p/ok")
	assert.Contains(t, s.Error, "do_cluster/no_eligible_runner")
	require.Len(t, downstream.activeConfigs(), 1)
	assert.Equal(t, bases[0].Digest(), downstream.activeConfigs()[0].Digest(), "canonical base must be restored when last eligible runner disappears")
}

func TestClusterRuntimeConcurrentRaceStress(t *testing.T) {
	logger := logmock.New(t)
	var runnersMu sync.Mutex
	runners := []clustercheckstypes.RunnerSnapshot{
		{Name: "r1", ClientIP: "10.0.0.1", NodeType: clustercheckstypes.NodeTypeCLCRunner},
	}
	getter := &fakeVersionGetter{
		versions: map[string]version.Version{
			"10.0.0.1": {Major: 7, Minor: 85, Patch: 0},
			"10.0.0.2": {Major: 7, Minor: 82, Patch: 0},
		},
	}

	rt := NewClusterRuntime(logger, newEnabledClusterConfig(t), nil, ClusterRuntimeOptions{
		RunnerClientFactory: func() (RunnerVersionGetter, error) { return getter, nil },
		ProbeRetryPeriod:    time.Hour,
	})
	defer rt.Stop()
	ok, _ := rt.CheckPrerequisites("cluster-race", true)
	require.True(t, ok)

	rcSub := &fakeClusterRCSubscriber{}
	rt.Subscribe(rcSub)
	rt.AttachRunnerSnapshots(func() []clustercheckstypes.RunnerSnapshot {
		runnersMu.Lock()
		defer runnersMu.Unlock()
		return append([]clustercheckstypes.RunnerSnapshot(nil), runners...)
	})

	downstream := newRecordingDownstreamScheduler()
	base := integration.Config{
		Name:         "postgres",
		ClusterCheck: true,
		Instances:    []integration.Data{integration.Data("host: race.example.internal\ndata_observability:\n  enabled: true\n")},
	}

	var wg sync.WaitGroup
	wg.Add(3)
	go func() {
		defer wg.Done()
		for i := uint64(1); i <= 25; i++ {
			rcSub.push(map[string]state.RawConfig{
				"p/race": makeRawDOConfig(t, "do-race", "", "race.example.internal", i, []QuerySpec{sampleQuery("db", fmt.Sprintf("SELECT %d", i))}),
			}, func(string, state.ApplyStatus) {})
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 20; i++ {
			runnersMu.Lock()
			if i%2 == 0 {
				runners = []clustercheckstypes.RunnerSnapshot{{Name: "r1", ClientIP: "10.0.0.1", NodeType: clustercheckstypes.NodeTypeCLCRunner}}
			} else {
				runners = []clustercheckstypes.RunnerSnapshot{{Name: "r1", ClientIP: "10.0.0.2", NodeType: clustercheckstypes.NodeTypeCLCRunner}}
			}
			runnersMu.Unlock()
			rt.OnRunnersChanged()
			_ = rt.PlacementPredicate()(base, clustercheckstypes.RunnerSnapshot{Name: "r1", ClientIP: "10.0.0.1", NodeType: clustercheckstypes.NodeTypeCLCRunner})
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 5; i++ {
			ctx, cancel := context.WithCancel(context.Background())
			w := rt.SchedulerWrapperFactory()(ctx, downstream)
			w.Schedule([]integration.Config{base})
			w.Unschedule([]integration.Config{base})
			cancel()
			w.Stop()
		}
	}()
	wg.Wait()
}
