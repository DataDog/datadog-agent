// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build kubeapiserver

package hardening

import (
	"bytes"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/remoteconfig/state"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

const testCluster = "6f2c9a1e-0000-4000-8000-000000000001"

var testAddedAt = time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)

// testPolicy returns a capabilities policy that lists testCluster as added at addedAt.
func testPolicy(state State, addedAt time.Time) []byte {
	return []byte(fmt.Sprintf(`{
		"type": "policy", "id": "hp-caps", "control": "capabilities", "state": %q,
		"clusters": [{"id": %q, "added_at": %q}, {"id": "other", "added_at": "2026-10-01T00:00:00Z"}],
		"limits": {"first_batch": 2, "hourly_cap": 10, "pause_threshold": 2},
		"min_exceptions_generation": 1
	}`, state, testCluster, addedAt.Format(time.RFC3339Nano)))
}

// testExceptions returns the only shard of exceptions generation 1, with fields
// a JSON fragment of extra fields.
func testExceptions(fields string) []byte {
	if fields != "" {
		fields = ", " + fields
	}
	return []byte(`{"type": "exceptions", "control": "capabilities", "generation": 1, "shard": 0, "shards": 1` + fields + `}`)
}

// withFields returns the config raw with a JSON fragment of extra fields.
func withFields(raw []byte, fields string) []byte {
	return []byte(strings.TrimSuffix(strings.TrimSpace(string(raw)), "}") + ", " + fields + "}")
}

// applyRC sends raws as one Remote Config update, and returns the apply status of each.
func applyRC(s *Store, raws ...[]byte) []state.ApplyStatus {
	updates := map[string]state.RawConfig{}
	index := map[string]int{}
	for i, raw := range raws {
		path := fmt.Sprintf("datadog/2/CWS_SECURITY_PROFILES/c%d/config", i)
		updates[path], index[path] = state.RawConfig{Config: raw}, i
	}
	statuses := make([]state.ApplyStatus, len(raws))
	s.OnRCUpdate(updates, func(path string, status state.ApplyStatus) { statuses[index[path]] = status })
	return statuses
}

func setRC(t *testing.T, s *Store, raws ...[]byte) {
	t.Helper()
	for i, status := range applyRC(s, raws...) {
		require.Equal(t, state.ApplyStateAcknowledged, status.State, "config %d: %s", i, status.Error)
	}
}

func TestParsePolicy(t *testing.T) {
	p, _, err := parseConfig(testPolicy(StateEnforce, testAddedAt), testCluster)
	require.NoError(t, err)
	assert.True(t, p.Active())
	assert.Equal(t, testAddedAt, p.cluster.AddedAt)

	p, _, err = parseConfig(testPolicy(StateEnforce, testAddedAt), "unlisted")
	require.NoError(t, err)
	assert.False(t, p.Active())

	for name, raw := range map[string]string{
		"unknown control": `{"type": "policy", "id": "hp-1", "control": "read_only_root_fs", "state": "enforce", "limits": {"first_batch": 1, "hourly_cap": 1, "pause_threshold": 1}}`,
		"no limits":       `{"type": "policy", "id": "hp-1", "control": "capabilities", "state": "enforce"}`,
		"no added_at":     `{"type": "policy", "id": "hp-1", "control": "capabilities", "state": "enforce", "limits": {"first_batch": 1, "hourly_cap": 1, "pause_threshold": 1}, "clusters": [{"id": "c"}]}`,
		"unknown type":    `{"type": "request"}`,
	} {
		_, _, err := parseConfig([]byte(raw), testCluster)
		assert.Error(t, err, name)
	}
}

func TestExceptionsMatch(t *testing.T) {
	_, e, err := parseConfig(testExceptions(`
		"namespaces": ["kube-system"],
		"image_repositories": ["nginx"],
		"workloads": [{"kind": "Deployment", "namespace": "shop", "name": "web", "container": "app", "reason": "evidence"}],
		"emergency_stops": [{"clusters": ["`+testCluster+`"], "namespaces": ["pay"]}, {"clusters": ["other"]}]`), testCluster)
	require.NoError(t, err)
	set := mergeShards([]*Exceptions{e})

	assert.True(t, set.Exempts("kube-system", "dns", "c", "coredns:1"))
	assert.True(t, set.Exempts("shop", "front", "c", "docker.io/library/nginx:1.25"), "repositories are normalized")
	assert.True(t, set.Exempts("shop", "web", "app", "web:1"))
	assert.False(t, set.Exempts("shop", "web", "sidecar", "web:1"))

	assert.True(t, set.Stops(testCluster, "pay", "api", "c", "api:1"))
	assert.False(t, set.Stops(testCluster, "shop", "api", "c", "api:1"))
	assert.True(t, set.Stops("other", "shop", "api", "c", "api:1"), "a stop with no matcher covers its whole cluster")
}

func TestStoreExceptionsNeedEveryShard(t *testing.T) {
	shard := func(gen, i, n int) []byte {
		return []byte(fmt.Sprintf(`{"type": "exceptions", "control": "capabilities", "generation": %d, "shard": %d, "shards": %d, "namespaces": ["g%d"]}`, gen, i, n, gen))
	}
	s := NewStore(testCluster)
	setRC(t, s, testPolicy(StateEnforce, testAddedAt), shard(1, 0, 1), shard(2, 0, 2))

	set, ok := s.Exceptions(ControlCapabilities, 1)
	require.True(t, ok)
	assert.Equal(t, int64(1), set.Generation, "generation 2 misses a shard")

	_, ok = s.Exceptions(ControlCapabilities, 2)
	assert.False(t, ok, "no complete generation is new enough")

	setRC(t, s, testPolicy(StateEnforce, testAddedAt), shard(1, 0, 1), shard(2, 0, 2), shard(2, 1, 2))
	set, ok = s.Exceptions(ControlCapabilities, 2)
	require.True(t, ok)
	assert.ElementsMatch(t, []string{"g2", "g2"}, set.Namespaces)
}

func TestStoreRefusesASecondPolicyForAControl(t *testing.T) {
	s := NewStore(testCluster)
	var errs int
	s.OnRCUpdate(map[string]state.RawConfig{
		"a": {Config: testPolicy(StateEnforce, testAddedAt)},
		"b": {Config: testPolicy(StateStopped, testAddedAt)},
	}, func(_ string, status state.ApplyStatus) {
		if status.State == state.ApplyStateError {
			errs++
		}
	})
	assert.Equal(t, 1, errs)
	assert.Len(t, s.Policies(), 1)
}

func TestStoreAppliesConfigsWithUnknownFields(t *testing.T) {
	s := NewStore(testCluster)
	policy := strings.Replace(string(testPolicy(StateEnforce, testAddedAt)), `"pause_threshold": 2}`, `"pause_threshold": 2, "progress_deadline": "1h"}`, 1)
	setRC(t, s, withFields([]byte(policy), `"rollout": {"order": "namespace"}`),
		testExceptions(`"emergency_stops": [{"namespaces": ["pay"], "until": "2027-01-01T00:00:00Z"}, {"clusters": ["other"], "until": "2027-01-01T00:00:00Z"}],
			"labels": {"team": "shop"}`))

	p, ok := s.Policy("hp-caps")
	require.True(t, ok)
	assert.True(t, p.Active())
	assert.Equal(t, 2, p.Limits.PauseThreshold)
	set, ok := s.Exceptions(ControlCapabilities, 1)
	require.True(t, ok)
	assert.False(t, set.Stops(testCluster, "pay", "api", "c", "api:1"), "an unknown field may narrow a known matcher")
	assert.False(t, set.Stops("other", "shop", "api", "c", "api:1"), "an unknown field cannot become a cluster-wide stop")
}

// captureLogs sends the warnings to a buffer, and returns a function that reads it.
func captureLogs(t *testing.T) func() string {
	var buf bytes.Buffer
	logger, err := log.LoggerFromWriterWithMinLevelAndMsgFormat(&buf, log.WarnLvl)
	require.NoError(t, err)
	log.SetupLogger(logger, "warn")
	t.Cleanup(func() { log.SetupLogger(log.Default(), "info") })
	return func() string {
		log.Flush()
		return buf.String()
	}
}

func TestStoreRefusesConfigsThatRequireUnknownFeatures(t *testing.T) {
	defer func(known []string) { knownFeatures = known }(knownFeatures)
	knownFeatures = []string{"progress_deadline"}
	logs := captureLogs(t)
	s := NewStore(testCluster)
	statuses := applyRC(s, withFields(testPolicy(StateEnforce, testAddedAt), `"requires": ["progress_deadline"]`),
		testExceptions(`"requires": ["progress_deadline", "label_matchers"], "namespaces": ["kube-system"]`))

	assert.Equal(t, state.ApplyStateAcknowledged, statuses[0].State, statuses[0].Error)
	reason := "refused: requires features this Cluster Agent does not know (label_matchers)"
	assert.Equal(t, state.ApplyStatus{State: state.ApplyStateError, Error: reason}, statuses[1])
	assert.Contains(t, logs(), "hardening: remote config datadog/2/CWS_SECURITY_PROFILES/c1/config: "+reason)
	set, ok := s.Exceptions(ControlCapabilities, 1)
	require.True(t, ok, "a refused generation is kept, for the leader to remove what it covers")
	assert.Error(t, set.refused)
	assert.True(t, set.Exempts("kube-system", "dns", "c", "coredns:1"))
}

func TestConfigsFileRefusesPoliciesThatRequireUnknownFeatures(t *testing.T) {
	logs := captureLogs(t)
	s := NewStore(testCluster)
	require.NoError(t, s.setFileConfigs([]byte(`[`+string(withFields(testPolicy(StateEnforce, testAddedAt), `"requires": ["future"]`))+`]`)))
	p, ok := s.Policy("hp-caps")
	require.True(t, ok, "a refused policy is kept, for the leader to watch what it marked")
	assert.ErrorContains(t, p.refused, "(future)")
	assert.Contains(t, logs(), "hardening: configs file entry 0: refused: requires features this Cluster Agent does not know (future)")
}

func TestRefusedStopsApplyOnlyWhenReadInFull(t *testing.T) {
	_, e, err := parseConfig(testExceptions(`"requires": ["stop_selectors"], "emergency_stops": [
		{"clusters": ["`+testCluster+`"], "labels": {"team": "checkout"}},
		{"clusters": ["`+testCluster+`"], "namespaces": ["pay"], "exclude_workloads": [{"namespace": "pay", "name": "ledger"}]},
		{"clusters": ["`+testCluster+`"], "namespaces": ["ops"]},
		{"clusters": ["other"]}]`), testCluster)
	require.NoError(t, err)
	set := mergeShards([]*Exceptions{e})

	assert.False(t, set.Stops(testCluster, "shop", "web", "app", "web:1"), "an unknown matcher does not make a stop cover every container")
	assert.False(t, set.Stops(testCluster, "pay", "ledger", "app", "ledger:1"), "an unknown field may narrow a known matcher")
	assert.True(t, set.Stops(testCluster, "ops", "api", "app", "api:1"))
	assert.True(t, set.Stops("other", "shop", "web", "app", "web:1"), "a stop with no matcher still covers its whole cluster")
}

func TestUnreadableStopsCannotMatch(t *testing.T) {
	_, e, err := parseConfig(testExceptions(`"emergency_stops": [
		null,
		{"namespaces": null},
		{"clusters": null, "namespaces": ["pay"]},
		{"workloads": [{"kind":"Deployment","namespace":"shop","name":"api","container":null}]},
		{"namespaces": ["ops", "null"]}
	]`), testCluster)
	require.NoError(t, err)
	set := mergeShards([]*Exceptions{e})
	assert.False(t, set.Stops(testCluster, "shop", "api", "app", "api:1"))
	assert.False(t, set.Stops(testCluster, "pay", "api", "app", "api:1"))
	assert.True(t, set.Stops(testCluster, "ops", "api", "app", "api:1"))
	assert.True(t, set.Stops(testCluster, "null", "api", "app", "api:1"))

	for _, entry := range []string{`"malformed"`, `[]`, `42`, `true`} {
		_, _, err := parseConfig(testExceptions(`"emergency_stops": [`+entry+`]`), testCluster)
		assert.Error(t, err, "invalid stop %s", entry)
	}
}

func TestConfigsFileValidatesRequires(t *testing.T) {
	for name, requires := range map[string]string{
		"uppercase": `["Future"]`,
		"hyphen":    `["future-feature"]`,
		"digit":     `["2future"]`,
		"empty":     `[""]`,
		"null item": `[null]`,
		"duplicate": `["future_2","future_2"]`,
	} {
		t.Run(name, func(t *testing.T) {
			s := NewStore(testCluster)
			field := `"requires": ` + requires
			policy := withFields(testPolicy(StateEnforce, testAddedAt), field)
			require.NoError(t, s.setFileConfigs([]byte("["+string(policy)+","+string(testExceptions(field))+"]")))

			_, hasPolicy := s.Policy("hp-caps")
			assert.False(t, hasPolicy)
			_, hasExceptions := s.Exceptions(ControlCapabilities, 1)
			assert.False(t, hasExceptions)
		})
	}

	s := NewStore(testCluster)
	require.NoError(t, s.setFileConfigs([]byte("["+string(testExceptions(`"requires": ["future_2"]`))+"]")))
	set, ok := s.Exceptions(ControlCapabilities, 1)
	require.True(t, ok)
	assert.ErrorContains(t, set.refused, "future_2")
}

func TestInvalidConfigNamesTheFeaturesItRequires(t *testing.T) {
	raw := strings.Replace(string(testPolicy(StateEnforce, testAddedAt)), `"first_batch": 2`, `"first_batch": 0`, 1)
	_, _, err := parseConfig(withFields([]byte(raw), `"requires": ["manual_batches"]`), testCluster)
	assert.ErrorContains(t, err, "invalid limits")
	assert.ErrorContains(t, err, "it also requires features this Cluster Agent does not know (manual_batches)")
}

func TestStoreRemoteConfigWinsOverFile(t *testing.T) {
	s := NewStore(testCluster)
	require.NoError(t, s.setFileConfigs([]byte(`[`+string(testPolicy(StateStopped, testAddedAt))+`]`)))
	setRC(t, s, testPolicy(StateEnforce, testAddedAt))
	p, ok := s.Policy("hp-caps")
	require.True(t, ok)
	assert.Equal(t, StateEnforce, p.State)
}
