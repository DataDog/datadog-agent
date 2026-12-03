// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build kubeapiserver

package hardening

import (
	"bytes"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/remoteconfig/state"
)

func (h *harness) statusText() string {
	var b bytes.Buffer
	require.NoError(h.t, renderText(&b, h.store.page(h.c.leaderState())))
	return b.String()
}

func TestStatusPageShowsWhatTheLeaderFound(t *testing.T) {
	h := newHarness(t, testDeployment("a"), testDeployment("b"), testDeployment("c"))
	applyRC(h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""), []byte(`{"type": "policy", "id": "bad id"}`))
	h.reconcile()

	text := h.statusText()
	for _, line := range []string{
		"Leader: yes",
		`Ignored config: remote_config datadog/2/CWS_SECURITY_PROFILES/c2/config: ignored: invalid policy id "bad id"`,
		"Policy hp-caps\n  --------------\n",
		"Control: capabilities",
		"State: enforce, from Remote Config version 0\n",
		"This cluster: listed, added at 2026-11-01T00:00:00Z",
		"Exceptions generation in use: 1 (at least 1)",
		"Generation 1: 1 of 1 shards loaded\n",
		"Paused: no",
		"Left to harden: 1",
		"Pacing: next batch of 2, 2 in the current batch, 2 of 10 changes in the last hour",
	} {
		assert.Contains(t, text, line)
	}
	assert.NotContains(t, text, "Not marking", "the pass marked a batch")

	h.reconcile()
	assert.Contains(t, h.statusText(), "Not marking: the current batch to finish its rollouts")
}

func TestStatusPageShowsRefusalsAndIncompleteGenerations(t *testing.T) {
	h := newHarness(t, testDeployment("a"))
	applyRC(h.store, withFields(testPolicy(StateEnforce, testAddedAt), `"requires": ["zones"]`), testExceptions(""),
		[]byte(`{"type": "exceptions", "control": "capabilities", "generation": 2, "shard": 1, "shards": 2, "requires": ["regions"]}`))
	h.reconcile()

	text := h.statusText()
	for _, line := range []string{
		"State: enforce, from Remote Config version 0; refused: requires features this Cluster Agent does not know (zones)",
		"Exceptions generation in use: 1 (at least 1)",
		"Generation 2: 1 of 2 shards loaded; refused: requires features this Cluster Agent does not know (regions)",
		"Not marking: refused: requires features this Cluster Agent does not know (zones)",
	} {
		assert.Contains(t, text, line)
	}
}

func TestStatusPageShowsTheExceptionsRefusedByTheLeader(t *testing.T) {
	h := newHarness(t, testDeployment("a"))
	addedAt := testAddedAt.Add(537 * time.Millisecond)
	applyRC(h.store, testPolicy(StateEnforce, addedAt), withFields(exceptionsGeneration2, `"requires": ["regions"]`))
	h.reconcile()

	pg := h.store.page(h.c.leaderState())
	require.Len(t, pg.Policies, 1)
	policy := pg.Policies[0]
	require.NotNil(t, policy.Leader)
	assert.Equal(t, int64(2), policy.Leader.ExceptionsGeneration)
	assert.Equal(t, policy.Leader.ExceptionsGeneration, policy.ExceptionsInUse)
	assert.Contains(t, policy.Leader.Refused, "regions")
	assert.Equal(t, policy.Leader.Refused, policy.Refused)
	assert.Contains(t, h.statusText(), "added at 2026-11-01T00:00:00.537Z")
}

func TestStatusPageOfAFollowerShowsOnlyWhatItLoaded(t *testing.T) {
	h := newHarness(t, testDeployment("a"))
	h.c.leadership = func() (bool, uint64) { return false, 0 }
	setRC(t, h.store, testPolicy(StateStopped, testAddedAt))
	h.reconcile()

	text := h.statusText()
	assert.Contains(t, text, "Leader: no, only the leader knows the pauses and the pacing")
	assert.Contains(t, text, "State: stopped")
	assert.Contains(t, text, "Exceptions generation in use: none (at least 1)")
	assert.NotContains(t, text, "Pacing:")
}

func TestStatusPageBeforeHardeningStarts(t *testing.T) {
	var b bytes.Buffer
	require.NoError(t, Provider{}.Text(false, &b))
	assert.Contains(t, b.String(), "Workload hardening has not started.")

	stats := map[string]interface{}{}
	require.NoError(t, Provider{}.JSON(false, stats))
	assert.Equal(t, page{}, stats["workloadHardening"])
}

// applyVersion sends raws as one Remote Config update, each at version.
func applyVersion(s *Store, version uint64, raws ...[]byte) {
	updates := map[string]state.RawConfig{}
	for i, raw := range raws {
		updates[fmt.Sprintf("datadog/2/CWS_SECURITY_PROFILES/c%d/config", i)] = state.RawConfig{Config: raw, Metadata: state.Metadata{Version: version}}
	}
	s.OnRCUpdate(updates, func(string, state.ApplyStatus) {})
}

// exceptionsGeneration2 is the only shard of capabilities exceptions generation 2.
var exceptionsGeneration2 = []byte(`{"type": "exceptions", "control": "capabilities", "generation": 2, "shard": 0, "shards": 1}`)

func TestStatusPageShowsOnlyAPassOverTheCurrentConfigs(t *testing.T) {
	inFile := func(raws ...[]byte) []byte { return []byte("[" + string(bytes.Join(raws, []byte(","))) + "]") }
	for name, tc := range map[string]struct{ load, update func(*Store) }{
		"a new policy version": {
			load:   func(s *Store) { applyVersion(s, 1, testPolicy(StateEnforce, testAddedAt), testExceptions("")) },
			update: func(s *Store) { applyVersion(s, 2, testPolicy(StateEnforce, testAddedAt), testExceptions("")) },
		},
		"a new exceptions generation": {
			load: func(s *Store) { applyVersion(s, 1, testPolicy(StateEnforce, testAddedAt), testExceptions("")) },
			update: func(s *Store) {
				applyVersion(s, 1, testPolicy(StateEnforce, testAddedAt), testExceptions(""), exceptionsGeneration2)
			},
		},
		"an edited configs file": {
			load: func(s *Store) {
				_ = s.setFileConfigs(inFile(testPolicy(StateEnforce, testAddedAt), testExceptions("")))
			},
			update: func(s *Store) {
				_ = s.setFileConfigs(inFile(withFields(testPolicy(StateEnforce, testAddedAt), `"requires": ["zones"]`), testExceptions("")))
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, testDeployment("a"))
			tc.load(h.store)
			h.reconcile()
			require.Contains(t, h.statusText(), "Pacing: next batch of 2")

			tc.update(h.store)
			text := h.statusText()
			assert.Contains(t, text, "Pacing: the leader has not completed a pass since the configs changed")
			assert.NotContains(t, text, "Left to harden")

			h.reconcile()
			assert.Contains(t, h.statusText(), "Left to harden")
		})
	}
}

func TestStatusPageShowsNoPacingOfAStoppedPolicy(t *testing.T) {
	h := newHarness(t, testDeployment("a"))
	applyVersion(h.store, 1, testPolicy(StateEnforce, testAddedAt), testExceptions(""))
	h.reconcile()

	applyVersion(h.store, 2, testPolicy(StateStopped, testAddedAt), testExceptions(""))
	text := h.statusText()
	assert.Contains(t, text, "State: stopped")
	assert.NotContains(t, text, "Pacing:", "the leader no longer enforces a stopped policy")
	assert.NotContains(t, text, "Paused:")
}

func TestStatusPageOfALeaderBeforeItsFirstPass(t *testing.T) {
	h := newHarness(t, testDeployment("a"))
	setRC(t, h.store, testPolicy(StateEnforce, testAddedAt), testExceptions(""))

	text := h.statusText()
	assert.Contains(t, text, "Leader: yes, waiting for its Deployment and pod informers to sync before its first pass")
	assert.NotContains(t, text, "Pacing:")

	h.c.synced.Store(true)
	assert.Contains(t, h.statusText(), "Leader: yes, its first pass as leader has not completed yet")
}

func TestStatusPageShowsAnInvalidConfigsFile(t *testing.T) {
	h := newHarness(t)
	require.NoError(t, h.store.setFileConfigs([]byte("["+string(testPolicy(StateEnforce, testAddedAt))+"]")))
	require.Error(t, h.store.setFileConfigs([]byte("not json")))

	text := h.statusText()
	assert.Contains(t, text, "Ignored config: file the whole file: invalid JSON, so the previous configs stay loaded")
	assert.Contains(t, text, "State: enforce, from the configs file")
	ignored, _ := gauged(t, h.telemetry, "configs_ignored", map[string]string{"source": sourceFile})
	assert.Equal(t, 1.0, ignored)

	require.NoError(t, h.store.setFileConfigs([]byte("[]")))
	assert.NotContains(t, h.statusText(), "Ignored config")
	ignored, _ = gauged(t, h.telemetry, "configs_ignored", map[string]string{"source": sourceFile})
	assert.Zero(t, ignored)
}

func TestStatusPageShowsExceptionsNoPolicyUses(t *testing.T) {
	h := newHarness(t)
	applyRC(h.store, []byte(`{"type": "exceptions", "control": "non_root", "generation": 2, "shard": 0, "shards": 1, "requires": ["regions"]}`))

	text := h.statusText()
	assert.Contains(t, text, "No policy loaded.")
	assert.Contains(t, text, "Exceptions for non_root from Remote Config, which no policy uses\n      Generation 2: 1 of 1 shards loaded; refused: requires features this Cluster Agent does not know (regions)")
}
