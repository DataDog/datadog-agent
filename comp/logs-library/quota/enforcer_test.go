// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package quota

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/comp/logs-library/metrics"
	"github.com/DataDog/datadog-agent/comp/logs/agent/config"
	"github.com/DataDog/datadog-agent/pkg/logs/message"
	"github.com/DataDog/datadog-agent/pkg/logs/sources"
)

var t0 = time.Date(2026, 10, 16, 12, 0, 0, 0, time.UTC)

func newTestEnforcer(now *time.Time) *Enforcer {
	e := NewEnforcer()
	e.now = func() time.Time { return *now }
	e.tickEvery = 0
	return e
}

func newMsg(tags ...string) *message.Message {
	src := sources.NewLogSource("", &config.LogsConfig{Source: "nginx", Service: "web", Tags: tags})
	return message.NewMessageWithSource([]byte("hello"), "", src, 0)
}

func withHostname(m *message.Message, hostname string) *message.Message {
	m.Hostname = hostname
	return m
}

// snap builds a config with one quota per list, its elements ANDed into the quota's tag_scope_query.
func snap(expiresAt time.Time, tagLists ...[]string) []byte {
	entries := make([]string, len(tagLists))
	for i, tags := range tagLists {
		entries[i] = fmt.Sprintf(`{"id":"q%d","tag_scope_query":%q,"expires_at":%d}`, i, andScope(tags...), expiresAt.Unix())
	}
	return []byte(`{"quotas":[` + strings.Join(entries, ",") + `]}`)
}

func andScope(elements ...string) string {
	parts := make([]string, len(elements))
	for i, e := range elements {
		if strings.ContainsAny(e, " ()") {
			e = "(" + e + ")"
		}
		parts[i] = e
	}
	return strings.Join(parts, " AND ")
}

func TestCheckNoQuotas(t *testing.T) {
	now := t0
	e := newTestEnforcer(&now)
	assert.False(t, e.Check(newMsg("env:prod")))

	e.Update(map[string][]byte{"c": []byte(`{"quotas":[]}`)})
	assert.False(t, e.Check(newMsg("env:prod")))
}

func TestEmptyScopeDropsAll(t *testing.T) {
	now := t0
	e := newTestEnforcer(&now)
	e.SetHostTags([]string{"team:a"}, "web-1")
	require.NoError(t, e.Update(map[string][]byte{"c": snap(t0.Add(time.Hour), []string{"team:nomatch"}, []string{})})["c"])
	filtered := newSnapshotSource([]string{"env:prod"}, nil, "")
	setFilter(t, filtered.source, nil, []string{"env:*", "stream:*"})
	for name, msg := range map[string]*message.Message{
		"no tags":                newMsg(),
		"filter drops every tag": filtered.msg(nil, []string{"stream:stdout"}),
		"nil origin":             message.NewMessage([]byte("x"), nil, "", 0),
		"origin without source":  message.NewMessage([]byte("x"), message.NewOrigin(nil), "", 0),
		"foreign hostname":       withHostname(newMsg("env:prod"), "router-7"),
	} {
		assert.True(t, e.Check(msg), name)
	}
}

func TestExpiry(t *testing.T) {
	now := t0
	e := newTestEnforcer(&now)
	e.Update(map[string][]byte{
		"past":   snap(t0.Add(-time.Minute), []string{"team:a"}),
		"future": snap(t0.Add(10*time.Minute), []string{"team:b"}),
	})

	assert.False(t, e.Check(newMsg("team:a")), "already expired on receipt")
	assert.True(t, e.Check(newMsg("team:b")))

	now = t0.Add(10 * time.Minute)
	e.tick()
	assert.False(t, e.Check(newMsg("team:b")), "stops at expires_at without a new config")

	_, configs := e.Status()
	require.Len(t, configs, 2)
	assert.Equal(t, "expired", configs[0].Quotas[0].State)
	assert.Equal(t, t0.Add(10*time.Minute).Format(time.RFC3339), configs[0].Quotas[0].ExpiresAt)
	assert.Equal(t, "expired", configs[1].Quotas[0].State)
}

func TestExpiredQuotasArePruned(t *testing.T) {
	now := t0
	e := newTestEnforcer(&now)
	e.Update(map[string][]byte{
		"a": snap(t0.Add(time.Minute), []string{"team:a"}),
		"b": snap(t0.Add(time.Hour), []string{"team:b"}),
	})
	assert.Len(t, e.active.Load().quotas, 2)

	now = t0.Add(time.Minute - time.Second)
	assert.True(t, e.tick())
	assert.Len(t, e.active.Load().quotas, 2)

	now = t0.Add(time.Minute)
	assert.True(t, e.tick())
	assert.False(t, e.Check(newMsg("team:a")))
	assert.Len(t, e.active.Load().quotas, 1)
	assert.True(t, e.Check(newMsg("team:b")))

	now = t0.Add(time.Hour)
	assert.False(t, e.tick())
	assert.False(t, e.Check(newMsg("team:b")))
	assert.Empty(t, e.active.Load().quotas)
}

func TestClockPrunesAndStops(t *testing.T) {
	e := NewEnforcer()
	e.tickEvery = 10 * time.Millisecond
	e.Update(map[string][]byte{"c": snap(time.Now().Add(2*time.Second), []string{"team:a"})})
	require.True(t, e.Check(newMsg("team:a")))

	assert.Eventually(t, func() bool { return !e.Check(newMsg("team:a")) }, 5*time.Second, 10*time.Millisecond)
	assert.Eventually(t, func() bool {
		e.mu.Lock()
		defer e.mu.Unlock()
		return !e.ticking
	}, time.Second, 10*time.Millisecond)

	e.Update(map[string][]byte{"c": snap(time.Now().Add(time.Hour), []string{"team:a"})})
	assert.True(t, e.Check(newMsg("team:a")), "a new config restarts enforcement")
	e.Update(map[string][]byte{})
}

// Drops since the telemetry check last ran must still be sent when a config update removes the quota.
func TestTelemetrySeriesOutliveRemovedQuota(t *testing.T) {
	now := t0
	e := newTestEnforcer(&now)
	cfg := map[string][]byte{"c": []byte(`{"quotas":[{"id":"grace-id","tag_scope_query":"team:x","expires_at":` +
		strconv.FormatInt(t0.Add(time.Hour).Unix(), 10) + `}]}`)}
	e.Update(cfg)
	e.Check(newMsg("team:x"))
	lastRun := metrics.TlmQuotaDroppedEvents.WithValues("grace-id").Get()
	for range 4 {
		e.Check(newMsg("team:x"))
	}

	now = now.Add(5 * time.Second)
	e.Update(map[string][]byte{})
	now = now.Add(defaultSeriesGrace - time.Second)
	assert.True(t, e.tick(), "the clock runs until the removed quota's series is deleted")
	assert.EqualValues(t, 4, metrics.TlmQuotaDroppedEvents.WithValues("grace-id").Get()-lastRun, "drops since the last run are still readable")

	// A quota that comes back before its series is deleted keeps counting from where it was.
	e.Update(cfg)
	e.Check(newMsg("team:x"))
	assert.EqualValues(t, 6, metrics.TlmQuotaDroppedEvents.WithValues("grace-id").Get())
	assert.EqualValues(t, 6*len("hello"), metrics.TlmQuotaDroppedBytes.WithValues("grace-id").Get())

	now = now.Add(time.Hour)
	e.Update(map[string][]byte{})
	now = now.Add(defaultSeriesGrace)
	assert.False(t, e.tick(), "the clock stops once no quota or series is left")
	assert.Zero(t, metrics.TlmQuotaDroppedEvents.WithValues("grace-id").Get())
	assert.Empty(t, e.retired)
}

func TestUpdateReplacesConfigs(t *testing.T) {
	now := t0
	e := newTestEnforcer(&now)
	exp := t0.Add(time.Hour)
	e.Update(map[string][]byte{"a": snap(exp, []string{"team:a"}), "b": snap(exp, []string{"team:b"})})
	e.Update(map[string][]byte{"b": []byte(`{"quotas":[]}`)})

	assert.False(t, e.Check(newMsg("team:a")))
	assert.False(t, e.Check(newMsg("team:b")))
	_, configs := e.Status()
	require.Len(t, configs, 1)
	assert.Empty(t, configs[0].Quotas)
}

func TestUnchangedUpdateKeepsRuleSet(t *testing.T) {
	now := t0
	e := newTestEnforcer(&now)
	cfg := snap(t0.Add(time.Hour), []string{"team:a"}, []string{"env:prod OR app:x"})
	e.Update(map[string][]byte{"c": cfg, "d": []byte(`{"quotas":[]}`)})
	rs := e.active.Load()
	require.True(t, e.Check(newMsg("team:a")))

	now = t0.Add(time.Second)
	e.Update(map[string][]byte{"c": slices.Clone(cfg), "d": []byte(`{"quotas":[]}`)})
	assert.Same(t, rs, e.active.Load(), "an identical config must not rebuild the rule set")
	_, configs := e.Status()
	assert.EqualValues(t, 1, configs[0].Quotas[0].DroppedEvents)
	assert.Same(t, rs.quotas[0], e.configs["c"].quotas[0], "configs hold the active quotas")

	e.Update(map[string][]byte{"c": snap(t0.Add(time.Hour), []string{"team:a"}, []string{"env:prod OR app:y"})})
	rs2 := e.active.Load()
	assert.NotSame(t, rs, rs2)
	assert.Same(t, rs.quotas[0], rs2.quotas[0], "the unchanged quota is reused")

	e.UpdateWithHostTags(map[string][]byte{"c": snap(t0.Add(time.Hour), []string{"team:a"}, []string{"env:prod OR app:y"})}, []string{"env:prod"}, "h")
	assert.NotSame(t, rs2, e.active.Load(), "new host tags rebuild")
	assert.True(t, e.Check(newMsg()))
}

func TestStats(t *testing.T) {
	now := t0
	e := newTestEnforcer(&now)
	e.SetHostTags([]string{"team:payments", "env:prod"}, "h")
	cfg := map[string][]byte{"c": snap(t0.Add(time.Hour),
		[]string{"team:a", "env:prod"},
		[]string{"team:payments OR service:x", "NOT env:prod"},
		[]string{},
	)}
	e.Update(cfg)
	for range 3 {
		e.Check(newMsg("team:a"))
	}
	e.Check(newMsg("team:b"))
	e.Update(cfg)

	hostname, tags := e.HostTags()
	assert.Equal(t, "h", hostname)
	assert.Equal(t, []string{"env:prod", "team:payments"}, tags)
	lastSync, configs := e.Status()
	assert.NotEmpty(t, lastSync)
	require.Len(t, configs, 1)
	require.Len(t, configs[0].Quotas, 3)
	assert.Equal(t, QuotaStatus{
		ID: "q0", Scope: "team:a AND env:prod", Path: "plain", HostTags: "env:prod", State: "enforcing",
		ExpiresAt: t0.Add(time.Hour).Format(time.RFC3339), DroppedEvents: 3, DroppedBytes: 15, LastDrop: t0.Format(time.RFC3339),
	}, configs[0].Quotas[0], "counts survive a re-sent config")
	q1 := configs[0].Quotas[1]
	assert.Equal(t, "(team:payments OR service:x) AND NOT env:prod", q1.Scope)
	assert.Equal(t, "expression", q1.Path)
	assert.Equal(t, "team:payments", q1.HostTags, "negated leaves are not host tags")
	assert.Zero(t, q1.DroppedEvents)
	q2 := configs[0].Quotas[2]
	assert.Equal(t, "*", q2.Scope)
	assert.Equal(t, "plain", q2.Path)
	assert.EqualValues(t, 1, q2.DroppedEvents)
}

func TestSetHostTagsRebuildsOnlyOnChange(t *testing.T) {
	now := t0
	e := newTestEnforcer(&now)
	e.Update(map[string][]byte{"c": snap(t0.Add(time.Hour), []string{"team:a"})})
	src := newSnapshotSource(nil, nil, "")
	msg := src.msg(nil, nil)
	assert.False(t, e.Check(msg))

	e.SetHostTags([]string{"team:a"}, "h")
	rs := e.active.Load()
	assert.True(t, e.Check(msg))

	e.SetHostTags([]string{"team:a", "team:a"}, "h")
	assert.Same(t, rs, e.active.Load(), "equivalent tags keep the rule set")

	e.SetHostTags(nil, "h")
	assert.NotSame(t, rs, e.active.Load())
	assert.False(t, e.Check(msg), "removed host tags stop matching")

	e.SetHostTags([]string{"team:a"}, "h")
	assert.True(t, e.Check(withHostname(src.msg(nil, nil), "h")))
	e.SetHostTags([]string{"team:a"}, "renamed")
	assert.False(t, e.Check(withHostname(src.msg(nil, nil), "h")), "a hostname change moves which logs are local")

	rs = e.active.Load()
	e.UpdateWithHostTags(map[string][]byte{"c": snap(t0.Add(time.Hour), []string{"team:b"})}, []string{"team:b"}, "h2")
	assert.NotSame(t, rs, e.active.Load())
	hostname, tags := e.HostTags()
	assert.Equal(t, "h2", hostname)
	assert.Equal(t, []string{"team:b"}, tags)
	assert.True(t, e.Check(newMsg()), "new quotas match on the host tags set with them")
}

func TestSetHostTagsTrimsWhitespace(t *testing.T) {
	e := NewEnforcer()
	e.SetHostTags([]string{" env:prod", "team:a ", "  "}, "h")
	_, tags := e.HostTags()
	assert.Equal(t, []string{"env:prod", "team:a"}, tags)
}

func TestConcurrentCheckAndUpdate(_ *testing.T) {
	e := NewEnforcer()
	src := newSnapshotSource(nil, []string{"app:x"}, "")
	msgs := []*message.Message{src.msg(nil, nil), withHostname(src.msg(nil, nil), "other"), newMsg("app:x"), newMsg("team:a")}
	var wg sync.WaitGroup
	stop := make(chan struct{})
	for _, msg := range msgs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					e.Check(msg)
				}
			}
		}()
	}
	for i := range 200 {
		e.SetHostTags([]string{"env:" + strconv.Itoa(i%3)}, "h")
		e.Update(map[string][]byte{"c": snap(time.Now().Add(time.Duration(i+1)*time.Second),
			[]string{"env:1", "app:x"}, []string{"env:2"}, []string{"team:a"})})
		e.Status()
	}
	close(stop)
	wg.Wait()
}
