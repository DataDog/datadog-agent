// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package quota

import (
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/comp/logs/agent/config"
	"github.com/DataDog/datadog-agent/pkg/logs/message"
	"github.com/DataDog/datadog-agent/pkg/logs/sources"
)

func dropAllMessages(t *testing.T) map[string]*message.Message {
	tagged := newSnapshotSource([]string{"env:prod"}, []string{"image:x"}, "cat")
	filtered := newSnapshotSource([]string{"env:prod", "team:a"}, nil, "")
	setFilter(t, filtered.source, nil, []string{"env:*", "team:*", "stream:*"})
	return map[string]*message.Message{
		"no tags":                  newMsg(),
		"config tags":              newMsg("env:dev", "team:z"),
		"snapshot":                 tagged.msg([]string{"pod:p"}, []string{"stream:stdout"}),
		"fallback":                 tagged.fallbackMsg([]string{"pod:p"}, []string{"stream:stdout"}),
		"filter drops every tag":   filtered.msg(nil, []string{"stream:stdout"}),
		"filter, fallback":         filtered.fallbackMsg(nil, []string{"stream:stdout"}),
		"nil origin":               message.NewMessage([]byte("x"), nil, "", 0),
		"origin without source":    message.NewMessage([]byte("x"), message.NewOrigin(nil), "", 0),
		"foreign hostname":         withHostname(newMsg("env:prod"), "router-7"),
		"local hostname":           withHostname(newMsg(), "web-1"),
		"service only":             message.NewMessageWithSource([]byte("x"), "", sources.NewLogSource("", &config.LogsConfig{Service: "api"}), 0),
		"empty source config":      message.NewMessageWithSource([]byte("x"), "", sources.NewLogSource("", &config.LogsConfig{}), 0),
		"snapshot, no tags at all": newSnapshotSource(nil, nil, "").msg(nil, nil),
	}
}

func TestEmptyTagsDropsAll(t *testing.T) {
	hosts := map[string][]string{
		"no host tags":         nil,
		"host tags":            {"env:prod", "team:payments"},
		"host tags, quota tag": {"team:a"},
	}
	quotaSets := map[string][][]string{
		"only quota":          {{}},
		"after a tagged miss": {{"team:nomatch"}, {}},
		"before a tagged one": {{}, {"team:a"}},
	}
	for hostName, hostTags := range hosts {
		for setName, quotas := range quotaSets {
			t.Run(hostName+"/"+setName, func(t *testing.T) {
				now := t0
				e := newTestEnforcer(&now)
				e.SetHostTags(hostTags, "web-1")
				require.NoError(t, e.Update(map[string][]byte{"c": snap(t0.Add(time.Hour), quotas...)})["c"])
				for name, msg := range dropAllMessages(t) {
					assert.True(t, e.Check(msg), name)
				}
			})
		}
	}
}

func TestEmptyTagsExpires(t *testing.T) {
	now := t0
	e := newTestEnforcer(&now)
	e.Update(map[string][]byte{"c": snap(t0.Add(time.Minute), []string{})})
	assert.True(t, e.Check(newMsg()))

	now = t0.Add(time.Minute - time.Second)
	e.tick()
	assert.True(t, e.Check(newMsg()))

	now = t0.Add(time.Minute)
	e.tick()
	assert.False(t, e.Active())
	for name, msg := range dropAllMessages(t) {
		assert.False(t, e.Check(msg), name)
	}
}

func TestEmptyTagsAlreadyExpired(t *testing.T) {
	now := t0
	e := newTestEnforcer(&now)
	require.NoError(t, e.Update(map[string][]byte{"c": snap(t0, []string{})})["c"])
	assert.False(t, e.Active())
	assert.False(t, e.Check(newMsg()))
}

func TestEmptyTagsRemovedByUpdate(t *testing.T) {
	now := t0
	e := newTestEnforcer(&now)
	e.Update(map[string][]byte{"c": snap(t0.Add(time.Hour), []string{})})
	assert.True(t, e.Check(newMsg("team:b")))

	e.Update(map[string][]byte{"c": snap(t0.Add(time.Hour), []string{"team:a"})})
	assert.False(t, e.Check(newMsg("team:b")))
	assert.True(t, e.Check(newMsg("team:a")))

	e.Update(map[string][]byte{})
	assert.False(t, e.Check(newMsg("team:a")))
}

func TestEmptyTagsInOneConfigOfMany(t *testing.T) {
	now := t0
	e := newTestEnforcer(&now)
	e.Update(map[string][]byte{
		"a": snap(t0.Add(time.Hour), []string{"team:a"}),
		"b": snap(t0.Add(time.Hour), []string{}),
	})
	assert.True(t, e.Check(newMsg("team:b")))
}

func TestEmptyTagsInvalidSiblingRejectedAlone(t *testing.T) {
	now := t0
	e := newTestEnforcer(&now)
	res := e.Update(map[string][]byte{"c": []byte(`{"quotas":[{"id":"a","tag_scope_query":"","expires_at":` +
		strconv.FormatInt(t0.Add(time.Hour).Unix(), 10) + `},{"id":"b","tag_scope_query":""}]}`)})
	assert.ErrorContains(t, res["c"], "quotas[1]")
	assert.True(t, e.Check(newMsg()))
}

func TestRejectedQuotaNeverBecomesDropAll(t *testing.T) {
	now := t0
	e := newTestEnforcer(&now)
	e.Update(map[string][]byte{"c": snap(t0.Add(time.Hour), []string{"team:a OR"}, []string{"  "}, []string{"team:pay*"})})
	assert.False(t, e.Check(newMsg()))
	assert.False(t, e.Check(newMsg("team:a")))
}

func TestEmptyTagsStats(t *testing.T) {
	now := t0
	e := newTestEnforcer(&now)
	e.Update(map[string][]byte{"c": snap(t0.Add(time.Hour), []string{"team:a"}, []string{})})
	e.Check(newMsg("team:a"))
	e.Check(newMsg("team:b"))
	e.Check(newMsg())

	_, configs := e.Status()
	require.Len(t, configs, 1)
	require.Len(t, configs[0].Quotas, 2)
	assert.Equal(t, "team:a", configs[0].Quotas[0].Scope)
	assert.EqualValues(t, 1, configs[0].Quotas[0].DroppedEvents)
	assert.Equal(t, "q1", configs[0].Quotas[1].ID)
	assert.Equal(t, "*", configs[0].Quotas[1].Scope)
	assert.EqualValues(t, 2, configs[0].Quotas[1].DroppedEvents)
	assert.Equal(t, "enforcing", configs[0].Quotas[1].State)
}
