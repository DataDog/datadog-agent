// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package agentimpl

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/comp/core/hostname"
	hostnamemock "github.com/DataDog/datadog-agent/comp/core/hostname/hostnameinterface/mock"
	logmock "github.com/DataDog/datadog-agent/comp/core/log/mock"
	"github.com/DataDog/datadog-agent/comp/logs-library/quota"
	"github.com/DataDog/datadog-agent/comp/logs/agent/config"
	"github.com/DataDog/datadog-agent/pkg/logs/message"
	"github.com/DataDog/datadog-agent/pkg/logs/sources"
	logsStatus "github.com/DataDog/datadog-agent/pkg/logs/status"
	"github.com/DataDog/datadog-agent/pkg/remoteconfig/state"
)

// fakeHostTags stands in for the host tag cache; storing nil makes it miss.
type fakeHostTags struct{ tags atomic.Pointer[[]string] }

func (f *fakeHostTags) set(tags ...string) { f.tags.Store(&tags) }

func (f *fakeHostTags) get() ([]string, bool) {
	if p := f.tags.Load(); p != nil {
		return *p, true
	}
	return nil, false
}

// newTestQuotaManager must be called inside synctest.Test so cleanup can drain the clocks in virtual time.
func newTestQuotaManager(t *testing.T) (*quotaManager, *fakeHostTags) {
	t.Helper()
	hostname, _ := hostnamemock.NewMock("my-host")
	tags := &fakeHostTags{}
	tags.set()
	m := &quotaManager{log: logmock.New(t), hostname: hostname, enforcer: quota.NewEnforcer(), hostTags: tags.get, stopCh: make(chan struct{})}
	t.Cleanup(func() {
		require.NoError(t, m.stop(context.Background()))
		m.enforcer.Update(nil)
		// Let the enforcer's one-minute telemetry retention and final clock tick finish.
		<-time.After(2 * time.Minute)
		synctest.Wait()
	})
	return m, tags
}

func quotaConfig(scope string) map[string]state.RawConfig {
	return map[string]state.RawConfig{"datadog/2/AGENT_QUOTAS_LOGS/q/config": {Config: fmt.Appendf(nil,
		`{"quotas":[{"id":"q","tag_scope_query":%q,"expires_at":%d}]}`, scope, time.Now().Add(time.Hour).Unix())}}
}

func noopApply(string, state.ApplyStatus) {}

func TestQuotaRCApplyState(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, _ := newTestQuotaManager(t)
		got := map[string]state.ApplyStatus{}
		updates := quotaConfig("team:a")
		updates["datadog/2/AGENT_QUOTAS_LOGS/q2/config"] = state.RawConfig{Config: []byte(`{"hello":"world"}`)}
		m.onRCUpdate(updates, func(path string, s state.ApplyStatus) { got[path] = s })

		assert.Equal(t, state.ApplyStateAcknowledged, got["datadog/2/AGENT_QUOTAS_LOGS/q/config"].State)
		assert.Equal(t, state.ApplyStateError, got["datadog/2/AGENT_QUOTAS_LOGS/q2/config"].State)
		assert.Contains(t, got["datadog/2/AGENT_QUOTAS_LOGS/q2/config"].Error, "missing quotas")
	})
}

func TestQuotaHostTagsFromCache(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, tags := newTestQuotaManager(t)
		tags.set("kube_cluster_name:a", "env:prod")
		m.onRCUpdate(quotaConfig("kube_cluster_name:a AND env:prod"), noopApply)

		hostname, got := m.enforcer.HostTags()
		assert.Equal(t, "my-host", hostname)
		assert.Equal(t, []string{"env:prod", "kube_cluster_name:a"}, got)
		assert.True(t, m.enforcer.Check(newLocalMsg()))
	})
}

func TestQuotaNegatedHostTag(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, tags := newTestQuotaManager(t)
		tags.set("team:a")
		m.onRCUpdate(quotaConfig("NOT team:a"), noopApply)
		assert.False(t, m.enforcer.Check(newLocalMsg()))
	})
}

func TestQuotaHostTagsUncachedWaitForPoll(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, tags := newTestQuotaManager(t)
		tags.tags.Store(nil)
		m.onRCUpdate(quotaConfig("env:prod"), noopApply)
		assert.False(t, m.enforcer.Check(newLocalMsg()), "no host tags before they are collected")
		synctest.Wait()

		tags.set("env:prod")
		<-time.After(hostTagsPollEvery)
		synctest.Wait()
		assert.True(t, m.enforcer.Check(newLocalMsg()), "the next poll picks them up")

		tags.tags.Store(nil)
		<-time.After(hostTagsPollEvery)
		synctest.Wait()
		assert.True(t, m.enforcer.Check(newLocalMsg()), "a miss keeps the last host tags")
	})
}

func TestQuotaHostTagsRefreshedBeforeRCUpdate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, tags := newTestQuotaManager(t)
		tags.set("team:a")
		m.onRCUpdate(quotaConfig(`team:a`), noopApply)
		assert.True(t, m.enforcer.Check(newLocalMsg()))

		tags.set("team:b")
		m.onRCUpdate(quotaConfig(`team:b`), noopApply)
		assert.True(t, m.enforcer.Check(newLocalMsg()), "new quotas use the tags sampled with them")
	})
}

func TestQuotaHostTagsPolled(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, tags := newTestQuotaManager(t)
		m.onRCUpdate(quotaConfig(`team:a`), noopApply)
		require.False(t, m.enforcer.Check(newLocalMsg()))
		synctest.Wait()

		tags.set("team:a")
		<-time.After(hostTagsPollEvery)
		synctest.Wait()
		assert.True(t, m.enforcer.Check(newLocalMsg()))

		tags.set()
		<-time.After(hostTagsPollEvery)
		synctest.Wait()
		assert.False(t, m.enforcer.Check(newLocalMsg()))

		m.onRCUpdate(map[string]state.RawConfig{}, noopApply)
		<-time.After(hostTagsPollEvery)
		synctest.Wait()
		assert.False(t, m.polling, "polling stops once no quota is active")
	})
}

func TestQuotaStopEndsPolling(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, _ := newTestQuotaManager(t)
		require.NoError(t, m.stop(context.Background()))
		m.onRCUpdate(quotaConfig(`team:a`), noopApply)
		m.mu.Lock()
		assert.False(t, m.polling, "an update after stop doesn't poll")
		m.mu.Unlock()

		m, tags := newTestQuotaManager(t)
		m.onRCUpdate(quotaConfig(`team:a`), noopApply)
		synctest.Wait()

		require.NoError(t, m.stop(context.Background()))
		require.NoError(t, m.stop(context.Background()))

		tags.set("team:a")
		<-time.After(5 * hostTagsPollEvery)
		synctest.Wait()
		assert.False(t, m.enforcer.Check(newLocalMsg()), "no refresh after stop")
	})
}

func TestQuotaConcurrentPollAndRCUpdate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, tags := newTestQuotaManager(t)
		m.onRCUpdate(quotaConfig(`team:x`), noopApply)
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 200 {
				m.pollOnce()
			}
		}()
		for i := range 100 {
			tags.set(fmt.Sprintf("team:%d", i))
			m.onRCUpdate(quotaConfig(`team:x`), noopApply)
			_, tags := m.enforcer.HostTags()
			require.Equal(t, []string{fmt.Sprintf("team:%d", i)}, tags)
		}
		wg.Wait()
	})
}

type fakeHostname struct {
	hostname.Component
	get func(ctx context.Context) (string, error)
}

func (f fakeHostname) Get(ctx context.Context) (string, error) { return f.get(ctx) }

func TestQuotaHostnameErrorKeepsLastHostname(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, _ := newTestQuotaManager(t)
		var fail bool
		m.hostname = fakeHostname{get: func(context.Context) (string, error) {
			if fail {
				return "", errors.New("metadata timeout")
			}
			return "my-host", nil
		}}
		m.refreshHostTags()
		fail = true
		m.refreshHostTags()

		hostname, _ := m.enforcer.HostTags()
		assert.Equal(t, "my-host", hostname)
	})
}

func TestQuotaHostnameLookupBounded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, _ := newTestQuotaManager(t)
		m.hostname = fakeHostname{get: func(ctx context.Context) (string, error) {
			_, ok := ctx.Deadline()
			assert.True(t, ok, "hostname lookup has a deadline")
			if assert.True(t, m.mu.TryLock(), "hostname lookup runs without m.mu held") {
				m.mu.Unlock()
			}
			return "my-host", nil
		}}
		m.onRCUpdate(quotaConfig(`team:a`), noopApply)
		assert.True(t, m.pollOnce())
	})
}

func TestQuotaStatusText(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		originalProvider := logsProvider
		logsProvider = func(bool) logsStatus.Status { return logsStatus.Status{IsRunning: true} }
		t.Cleanup(func() {
			logsProvider = originalProvider
			quota.Default().Update(map[string][]byte{})
			quota.Default().SetHostTags(nil, "")
			<-time.After(2 * time.Minute)
			synctest.Wait()
		})
		quota.Default().SetHostTags([]string{"env:prod", "team:payments"}, "web-1")
		exp := time.Now().Add(time.Hour).Unix()
		quota.Default().Update(map[string][]byte{"datadog/2/AGENT_QUOTAS_LOGS/logs_quotas/0123abcd": fmt.Appendf(nil, `{"quotas":[`+
			`{"id":"q0","tag_scope_query":"env:prod AND service:checkout","expires_at":%d},`+
			`{"id":"q1","tag_scope_query":"team:a OR team:b","expires_at":%d},`+
			`{"id":"q2","tag_scope_query":"team:c OR","expires_at":%d}]}`, exp, exp, exp)})

		var b bytes.Buffer
		require.NoError(t, StatusProvider{}.Text(false, &b))
		assert.NotContains(t, b.String(), "logs_quotas")
		assert.NotContains(t, b.String(), "Host tags")
		assert.NotContains(t, b.String(), "From host tags")
		assert.Contains(t, b.String(), "ID: q0\n        Scope: env:prod AND service:checkout\n        State: enforcing")
		assert.Contains(t, b.String(), "ID: q1\n        Scope: team:a OR team:b\n        State: enforcing")
		assert.Contains(t, b.String(), "ID: q2\n        Scope: team:c OR\n        State: rejected\n        Error: quotas[2]: \"team:c OR\": syntax")
		t.Log(b.String())
	})
}

func newLocalMsg() *message.Message {
	return message.NewMessageWithSource([]byte("x"), "", sources.NewLogSource("", &config.LogsConfig{}), 0)
}
