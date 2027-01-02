// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build clusterchecks

package clusterchecks

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/integration"
	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/scheduler"
	taggerfxmock "github.com/DataDog/datadog-agent/comp/core/tagger/fx-mock"
	workloadfilter "github.com/DataDog/datadog-agent/comp/core/workloadfilter/def"
	"github.com/DataDog/datadog-agent/pkg/clusteragent/clusterchecks/types"
	checkid "github.com/DataDog/datadog-agent/pkg/collector/check/id"
	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	"github.com/DataDog/datadog-agent/pkg/config/model"
)

type recordingAutoConfig struct {
	mu          sync.Mutex
	events      []string
	replayCfgs  []integration.Config
	schedulers  map[string]scheduler.Scheduler
	addedNotify chan struct{}
}

func newRecordingAutoConfig(replay []integration.Config) *recordingAutoConfig {
	return &recordingAutoConfig{
		replayCfgs:  replay,
		schedulers:  make(map[string]scheduler.Scheduler),
		addedNotify: make(chan struct{}, 10),
	}
}

func (r *recordingAutoConfig) AddScheduler(name string, s scheduler.Scheduler, replay bool) {
	r.mu.Lock()
	r.events = append(r.events, "add:"+name)
	r.schedulers[name] = s
	cfgs := r.replayCfgs
	r.mu.Unlock()
	if replay && len(cfgs) > 0 {
		s.Schedule(cfgs)
	}
	select {
	case r.addedNotify <- struct{}{}:
	default:
	}
}

func (r *recordingAutoConfig) RemoveScheduler(name string) {
	r.mu.Lock()
	r.events = append(r.events, "remove:"+name)
	delete(r.schedulers, name)
	r.mu.Unlock()
}

type testWrapperScheduler struct {
	downstream scheduler.Scheduler
	onEvent    func(string)
	stopBlock  chan struct{}
	stopCalled atomic.Int32
}

func (w *testWrapperScheduler) Schedule(configs []integration.Config) {
	w.onEvent("wrapper:schedule")
	w.downstream.Schedule(configs)
}

func (w *testWrapperScheduler) Unschedule(configs []integration.Config) {
	w.onEvent("wrapper:unschedule")
	w.downstream.Unschedule(configs)
}

func (w *testWrapperScheduler) Stop() {
	w.stopCalled.Add(1)
	w.onEvent("wrapper:stop-enter")
	if w.stopBlock != nil {
		<-w.stopBlock
	}
	w.onEvent("wrapper:stop-exit")
}

func (w *testWrapperScheduler) ExclusionScopes() []workloadfilter.Scope {
	return w.downstream.ExclusionScopes()
}

func TestHandlerSchedulerWrapperLifecycleAndSessionJoin(t *testing.T) {
	mockConfig := configmock.New(t)
	mockConfig.Set("cluster_checks.warmup_duration", 0, model.SourceAgentRuntime)
	mockConfig.Set("leader_election", false, model.SourceAgentRuntime)

	replayCfg := integration.Config{
		Name:         "postgres",
		ClusterCheck: true,
		Instances:    []integration.Data{integration.Data("host: db.example.com\n")},
	}
	ac := newRecordingAutoConfig([]integration.Config{replayCfg})
	tagger := taggerfxmock.SetupFakeTagger(t)

	h, err := NewHandler(ac, tagger, nil)
	require.NoError(t, err)
	h.warmupDuration = 0

	var mu sync.Mutex
	var events []string
	record := func(e string) {
		mu.Lock()
		events = append(events, e)
		mu.Unlock()
	}

	stopBlock := make(chan struct{})
	stopEntered := make(chan struct{}, 2)
	var wrappers []*testWrapperScheduler

	h.SetSchedulerWrapperFactory(func(_ context.Context, downstream scheduler.Scheduler) scheduler.Scheduler {
		w := &testWrapperScheduler{
			downstream: downstream,
			stopBlock:  stopBlock,
			onEvent: func(e string) {
				record(e)
				if e == "wrapper:stop-enter" {
					select {
					case stopEntered <- struct{}{}:
					default:
					}
				}
			},
		}
		mu.Lock()
		wrappers = append(wrappers, w)
		mu.Unlock()
		return w
	})

	ctx, cancel := context.WithCancel(context.Background())
	runDone := make(chan struct{})
	go func() {
		defer close(runDone)
		h.Run(ctx)
	}()

	// First leadership term starts and synchronously replays through the wrapper.
	select {
	case <-ac.addedNotify:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for first AddScheduler")
	}

	// Verify config was replayed through wrapper into dispatcher store.
	cfgs, err := h.dispatcher.getAllConfigs()
	require.NoError(t, err)
	require.Len(t, cfgs, 1)

	// Lose leadership, then immediately regain leadership while wrapper.Stop() is still blocked.
	h.leadershipChan <- follower
	select {
	case <-stopEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for wrapper.Stop to be called")
	}

	// Before unblocking wrapper.Stop(), the dispatcher store must NOT have been reset yet.
	cfgs, err = h.dispatcher.getAllConfigs()
	require.NoError(t, err)
	require.Len(t, cfgs, 1, "dispatcher.reset must not run before wrapper.Stop returns")

	// Queue rapid leader regain while session 1 is still stopping.
	h.leadershipChan <- leader

	// Unblock wrapper.Stop() so session 1 finishes reset() and session 2 can start.
	close(stopBlock)

	select {
	case <-ac.addedNotify:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for second AddScheduler after session join")
	}

	// Second session must see its replayed config intact (not wiped by session 1 reset).
	cfgs, err = h.dispatcher.getAllConfigs()
	require.NoError(t, err)
	require.Len(t, cfgs, 1)

	// Shut down cleanly and verify Run joins the active dispatch session.
	cancel()
	select {
	case <-runDone:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Handler.Run to exit")
	}

	mu.Lock()
	require.Len(t, wrappers, 2)
	assert.Equal(t, int32(1), wrappers[0].stopCalled.Load())
	assert.Equal(t, int32(1), wrappers[1].stopCalled.Load())
	mu.Unlock()

	ac.mu.Lock()
	assert.Equal(t, []string{
		"add:clusterchecks",
		"remove:clusterchecks",
		"add:clusterchecks",
		"remove:clusterchecks",
	}, ac.events)
	ac.mu.Unlock()
}

func TestRunnerSnapshotsAndChangeCallbackOutsideLocks(t *testing.T) {
	tagger := taggerfxmock.SetupFakeTagger(t)
	h, err := NewHandler(newRecordingAutoConfig(nil), tagger, nil)
	require.NoError(t, err)

	var callbacks atomic.Int32
	var lastSnapCount atomic.Int32
	h.SetRunnerChangeCallback(func() {
		callbacks.Add(1)
		// Calling GetRunnerSnapshots inside the callback proves no dispatcher store lock is held.
		snaps := h.GetRunnerSnapshots()
		lastSnapCount.Store(int32(len(snaps)))
	})

	h.PostStatus("runner-1", "10.0.0.1", types.NodeStatus{NodeType: types.NodeTypeCLCRunner})
	assert.Equal(t, int32(1), callbacks.Load())
	assert.Equal(t, int32(1), lastSnapCount.Load())

	// Same heartbeat with unchanged metadata should not trigger runner change.
	h.PostStatus("runner-1", "10.0.0.1", types.NodeStatus{NodeType: types.NodeTypeCLCRunner})
	assert.Equal(t, int32(1), callbacks.Load())

	// IP change triggers callback and updates snapshot.
	h.PostStatus("runner-1", "10.0.0.2", types.NodeStatus{NodeType: types.NodeTypeCLCRunner})
	assert.Equal(t, int32(2), callbacks.Load())

	snaps := h.GetRunnerSnapshots()
	require.Len(t, snaps, 1)
	assert.Equal(t, types.RunnerSnapshot{
		Name:     "runner-1",
		ClientIP: "10.0.0.2",
		NodeType: types.NodeTypeCLCRunner,
	}, snaps[0])

	// Node expiration triggers callback outside store lock.
	h.dispatcher.store.Lock()
	h.dispatcher.store.nodes["runner-1"].heartbeat = 0
	h.dispatcher.store.Unlock()
	h.dispatcher.expireNodes()

	assert.Equal(t, int32(3), callbacks.Load())
	assert.Equal(t, int32(0), lastSnapCount.Load())
}

func TestPlacementPredicateEnforcementAcrossPaths(t *testing.T) {
	mockConfig := configmock.New(t)
	mockConfig.Set("cluster_checks.instance_sharding_enabled", true, model.SourceAgentRuntime)

	tagger := taggerfxmock.SetupFakeTagger(t)
	h, err := NewHandler(newRecordingAutoConfig(nil), tagger, nil)
	require.NoError(t, err)

	d := h.dispatcher
	d.store.active = true
	d.advancedDispatching.Store(false)

	// Register one eligible runner and one ineligible runner.
	h.PostStatus("runner-old", "10.0.0.1", types.NodeStatus{NodeType: types.NodeTypeCLCRunner})
	h.PostStatus("runner-new", "10.0.0.2", types.NodeStatus{NodeType: types.NodeTypeCLCRunner})

	// Predicate: configs tagged with "requires_new: true" may only run on runner-new.
	h.SetPlacementPredicate(func(cfg integration.Config, runner types.RunnerSnapshot) bool {
		for _, inst := range cfg.Instances {
			if string(inst) == "requires_new: true\n" || string(inst) == "empty_default_hostname: true\nrequires_new: true\n" {
				return runner.Name == "runner-new"
			}
		}
		return true
	})

	// 1. Initial placement & instance sharding: shard A (ordinary) can go anywhere,
	// shard B (requires_new) MUST land on runner-new even if runner-old has fewer checks.
	shardedCfg := integration.Config{
		Name:         "postgres",
		ClusterCheck: true,
		Instances: []integration.Data{
			integration.Data("host: plain\n"),
			integration.Data("requires_new: true\n"),
		},
	}
	d.Schedule([]integration.Config{shardedCfg})

	oldCfgs, _, err := d.getClusterCheckConfigs("runner-old")
	require.NoError(t, err)
	newCfgs, _, err := d.getClusterCheckConfigs("runner-new")
	require.NoError(t, err)
	require.Equal(t, 2, len(oldCfgs)+len(newCfgs))

	var restrictedDigest string
	for _, cfg := range oldCfgs {
		for _, inst := range cfg.Instances {
			assert.NotContains(t, string(inst), "requires_new", "restricted shard must never land on ineligible runner")
		}
	}
	for _, cfg := range newCfgs {
		for _, inst := range cfg.Instances {
			if string(inst) == "empty_default_hostname: true\nrequires_new: true\n" || string(inst) == "requires_new: true\n" {
				restrictedDigest = cfg.Digest()
			}
		}
	}
	require.NotEmpty(t, restrictedDigest, "restricted shard must be placed on runner-new")

	// 2. Final moveConfig guard: rejecting a move leaves ownership and runner stats untouched.
	d.store.RLock()
	var restrictedCheckID string
	for cid, dig := range d.store.idToDigest {
		if dig == restrictedDigest {
			restrictedCheckID = string(cid)
			break
		}
	}
	newNode := d.store.nodes["runner-new"]
	oldNode := d.store.nodes["runner-old"]
	d.store.RUnlock()
	require.NotEmpty(t, restrictedCheckID)

	origStats := types.CLCRunnerStats{AverageExecutionTime: 5000, IsClusterCheck: true}
	newNode.AddRunnerStats(restrictedCheckID, origStats)

	err = d.moveConfig("runner-new", "runner-old", restrictedDigest)
	require.Error(t, err, "moveConfig must reject moving onto an ineligible runner")

	gotStats, err := newNode.GetRunnerStats(restrictedCheckID)
	require.NoError(t, err)
	assert.Equal(t, origStats, gotStats, "source runner stats must remain intact on rejected move")
	_, err = oldNode.GetRunnerStats(restrictedCheckID)
	assert.Error(t, err, "destination runner must not receive stats on rejected move")

	d.store.RLock()
	assert.Equal(t, "runner-new", d.store.digestToNode[restrictedDigest])
	d.store.RUnlock()

	// 3. Rebalance respects placement predicate even when runner-old is completely empty.
	d.clcRunnersClient = nil
	d.advancedDispatching.Store(true)
	newNode.Lock()
	newNode.workers = 4
	newNode.Unlock()
	oldNode.Lock()
	oldNode.workers = 4
	oldNode.Unlock()

	moves := d.rebalanceUsingUtilization(true)
	for _, m := range moves {
		assert.NotEqual(t, restrictedDigest, m.Digest, "rebalance must not move restricted config onto ineligible runner-old")
	}

	// 4. Dangling recovery & addConfigLocked guard when no eligible runner exists.
	h.SetPlacementPredicate(func(_ integration.Config, _ types.RunnerSnapshot) bool {
		return false
	})
	danglingCfg := integration.Config{
		Name:         "mysql",
		ClusterCheck: true,
		Instances:    []integration.Data{integration.Data("host: db.internal\n")},
	}
	added := d.addConfig(danglingCfg, "runner-new")
	assert.False(t, added, "addConfigLocked must reject ineligible explicit target")

	stateResp, err := d.getState(false)
	require.NoError(t, err)
	assert.Equal(t, "no eligible runner for this check", stateResp.UnassignedReasons["mysql"])

	// Once runner-new becomes eligible again, dispatchDangling places it there.
	h.SetPlacementPredicate(func(_ integration.Config, runner types.RunnerSnapshot) bool {
		return runner.Name == "runner-new"
	})
	d.dispatchDangling()

	d.store.RLock()
	assert.Equal(t, "runner-new", d.store.digestToNode[danglingCfg.Digest()])
	_, stillDangling := d.store.danglingConfigs[danglingCfg.Digest()]
	d.store.RUnlock()
	assert.False(t, stillDangling)

	// Silence unused import check for checkid if refactored.
	_ = checkid.ID("")
}
