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
	"testing"
	"time"

	"github.com/benbjohnson/clock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/comp/core/hostname"
	hostnamemock "github.com/DataDog/datadog-agent/comp/core/hostname/hostnameinterface/mock"
	logmock "github.com/DataDog/datadog-agent/comp/core/log/mock"
	"github.com/DataDog/datadog-agent/comp/logs-library/quota"
	"github.com/DataDog/datadog-agent/comp/logs/agent/config"
	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	"github.com/DataDog/datadog-agent/pkg/config/model"
	"github.com/DataDog/datadog-agent/pkg/logs/message"
	"github.com/DataDog/datadog-agent/pkg/logs/sources"
	logsStatus "github.com/DataDog/datadog-agent/pkg/logs/status"
	"github.com/DataDog/datadog-agent/pkg/remoteconfig/state"
)

var validQuota = fmt.Sprintf(`{"quotas":[{"id":"q","tag_scope_query":"team:a","expires_at":%d}]}`, time.Now().Add(time.Hour).Unix())

func newTestQuotaManager(t *testing.T, product string) *quotaManager {
	hostname, _ := hostnamemock.NewMock("my-host")
	// sampleHostTags reads env, tags and extra_tags, so the test runner's values must not leak into them.
	for _, name := range []string{"DD_ENV", "DD_TAGS", "DD_EXTRA_TAGS"} {
		t.Setenv(name, "")
	}
	cfg := configmock.New(t)
	return &quotaManager{log: logmock.New(t), cfg: cfg, hostname: hostname, enforcer: quota.NewEnforcer(), product: product, clock: clock.NewMock(), stopCh: make(chan struct{})}
}

func quotaConfig(scope string) map[string]state.RawConfig {
	return map[string]state.RawConfig{"datadog/2/LOGS_QUOTA/q/config": {Config: fmt.Appendf(nil,
		`{"quotas":[{"id":"q","tag_scope_query":%q,"expires_at":%d}]}`, scope, time.Now().Add(time.Hour).Unix())}}
}

func noopApply(string, state.ApplyStatus) {}

func TestQuotaRCApplyState(t *testing.T) {
	m := newTestQuotaManager(t, state.ProductLogsQuota)
	got := map[string]state.ApplyStatus{}
	m.onRCUpdate(map[string]state.RawConfig{
		"datadog/2/LOGS_QUOTA/q1/config": {Config: []byte(validQuota)},
		"datadog/2/LOGS_QUOTA/q2/config": {Config: []byte(`{"hello":"world"}`)},
	}, func(path string, s state.ApplyStatus) { got[path] = s })

	assert.Equal(t, state.ApplyStateAcknowledged, got["datadog/2/LOGS_QUOTA/q1/config"].State)
	assert.Equal(t, state.ApplyStateError, got["datadog/2/LOGS_QUOTA/q2/config"].State)
	assert.Contains(t, got["datadog/2/LOGS_QUOTA/q2/config"].Error, "missing quotas")
}

func TestQuotaRCPartlyRejectedConfig(t *testing.T) {
	m := newTestQuotaManager(t, state.ProductLogsQuota)
	got := map[string]state.ApplyStatus{}
	m.onRCUpdate(quotaConfig(`team:a OR`), func(path string, s state.ApplyStatus) { got[path] = s })
	assert.Equal(t, state.ApplyStateError, got["datadog/2/LOGS_QUOTA/q/config"].State)
	assert.Contains(t, got["datadog/2/LOGS_QUOTA/q/config"].Error, "quotas[0]")

	exp := time.Now().Add(time.Hour).Unix()
	m.onRCUpdate(map[string]state.RawConfig{"datadog/2/LOGS_QUOTA/q/config": {Config: fmt.Appendf(nil,
		`{"quotas":[{"id":"q1","tag_scope_query":"team:a OR team:b","expires_at":%d},{"id":"q2","tag_scope_query":"team:c OR","expires_at":%d}]}`, exp, exp)}},
		func(path string, s state.ApplyStatus) { got[path] = s })
	assert.Equal(t, state.ApplyStateError, got["datadog/2/LOGS_QUOTA/q/config"].State)
	assert.Contains(t, got["datadog/2/LOGS_QUOTA/q/config"].Error, "quotas[1]")
	src := sources.NewLogSource("", &config.LogsConfig{Tags: []string{"team:b"}})
	assert.True(t, m.enforcer.Check(message.NewMessageWithSource([]byte("x"), "", src, 0)))
}

func TestQuotaRCDebugProduct(t *testing.T) {
	m := newTestQuotaManager(t, state.ProductDebug)
	got := map[string]state.ApplyStatus{}
	m.onRCUpdate(map[string]state.RawConfig{
		"datadog/2/DEBUG/ours/config":   {Config: []byte(validQuota)},
		"datadog/2/DEBUG/theirs/config": {Config: []byte(`{"hello":"world"}`)},
	}, func(path string, s state.ApplyStatus) { got[path] = s })

	assert.Equal(t, map[string]state.ApplyStatus{
		"datadog/2/DEBUG/ours/config": {State: state.ApplyStateAcknowledged},
	}, got)
	_, configs := m.enforcer.Status()
	require.Len(t, configs, 1)
	require.Len(t, configs[0].Quotas, 1)
	assert.Equal(t, "enforcing", configs[0].Quotas[0].State)
}

func TestQuotaRCEmptyTagsDropsAll(t *testing.T) {
	for _, product := range []string{state.ProductLogsQuota, state.ProductDebug} {
		t.Run(product, func(t *testing.T) {
			m := newTestQuotaManager(t, product)
			m.cfg.(model.Config).SetInTest("tags", []string{"team:a"})
			got := map[string]state.ApplyStatus{}
			m.onRCUpdate(quotaConfig(``), func(path string, s state.ApplyStatus) { got[path] = s })

			for _, s := range got {
				assert.Equal(t, state.ApplyStateAcknowledged, s.State)
			}
			require.Len(t, got, 1)
			assert.True(t, m.enforcer.Check(newLocalMsg()))
			remote := newLocalMsg()
			remote.Hostname = "other-host"
			assert.True(t, m.enforcer.Check(remote))
		})
	}
}

func TestQuotaHostTagsFromConfig(t *testing.T) {
	m := newTestQuotaManager(t, state.ProductLogsQuota)
	t.Setenv("DD_TAGS", "team:env-var")
	m.cfg = configmock.NewFromYAML(t, "tags: [team:yaml]\nextra_tags: [extra:x]\nenv: Prod\n")
	m.onRCUpdate(quotaConfig(`env:prod`), noopApply)

	hostname, tags := m.enforcer.HostTags()
	assert.Equal(t, "my-host", hostname)
	assert.Equal(t, []string{"env:prod", "extra:x", "team:env-var"}, tags, "DD_TAGS overrides tags")
}

func TestQuotaHostTagsRefreshedBeforeRCUpdate(t *testing.T) {
	m := newTestQuotaManager(t, state.ProductLogsQuota)
	m.cfg.(model.Config).SetInTest("tags", []string{"team:a"})
	m.onRCUpdate(quotaConfig(`team:a`), noopApply)
	assert.True(t, m.enforcer.Check(newLocalMsg()))

	m.cfg.(model.Config).SetInTest("tags", []string{"team:b"})
	m.onRCUpdate(quotaConfig(`team:b`), noopApply)
	assert.True(t, m.enforcer.Check(newLocalMsg()), "new quotas use the tags sampled with them")
}

func TestQuotaHostTagsPolled(t *testing.T) {
	m := newTestQuotaManager(t, state.ProductLogsQuota)
	mock := m.clock.(*clock.Mock)
	cfg := m.cfg.(model.Config)
	m.onRCUpdate(quotaConfig(`team:a`), noopApply)
	require.False(t, m.enforcer.Check(newLocalMsg()))

	cfg.SetInTest("tags", []string{"team:a"})
	advanceUntil(t, mock, func() bool { return m.enforcer.Check(newLocalMsg()) })

	cfg.SetInTest("tags", []string{})
	advanceUntil(t, mock, func() bool { return !m.enforcer.Check(newLocalMsg()) })

	m.onRCUpdate(map[string]state.RawConfig{}, noopApply)
	assert.Eventually(t, func() bool {
		mock.Add(hostTagsPollEvery)
		m.mu.Lock()
		defer m.mu.Unlock()
		return !m.polling
	}, 5*time.Second, 10*time.Millisecond, "polling stops once no quota is active")
}

func TestQuotaStopEndsPolling(t *testing.T) {
	m := newTestQuotaManager(t, state.ProductLogsQuota)
	mock := m.clock.(*clock.Mock)
	m.onRCUpdate(quotaConfig(`team:a`), noopApply)
	require.NoError(t, m.stop(context.Background()))
	require.NoError(t, m.stop(context.Background()))

	m.cfg.(model.Config).SetInTest("tags", []string{"team:a"})
	for range 5 {
		mock.Add(hostTagsPollEvery)
	}
	assert.False(t, m.enforcer.Check(newLocalMsg()), "no refresh after stop")
}

func TestQuotaNoPollingAfterStop(t *testing.T) {
	m := newTestQuotaManager(t, state.ProductLogsQuota)
	require.NoError(t, m.stop(context.Background()))
	m.onRCUpdate(quotaConfig(`team:a`), noopApply)
	m.mu.Lock()
	defer m.mu.Unlock()
	assert.False(t, m.polling)
}

func TestQuotaConcurrentPollAndRCUpdate(t *testing.T) {
	m := newTestQuotaManager(t, state.ProductLogsQuota)
	mock := m.clock.(*clock.Mock)
	cfg := m.cfg.(model.Config)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for range 200 {
			mock.Add(hostTagsPollEvery)
		}
	}()
	for i := range 100 {
		cfg.SetInTest("tags", []string{fmt.Sprintf("team:%d", i)})
		m.onRCUpdate(quotaConfig(`team:x`), noopApply)
		_, tags := m.enforcer.HostTags()
		require.Equal(t, []string{fmt.Sprintf("team:%d", i)}, tags)
	}
	wg.Wait()
}

func TestQuotaHostTagsIncludeEnv(t *testing.T) {
	m := newTestQuotaManager(t, state.ProductLogsQuota)
	cfg := m.cfg.(model.Config)
	cfg.SetInTest("env", "prod")
	cfg.SetInTest("tags", []string{"team:0"})
	m.onRCUpdate(quotaConfig(`team:x`), noopApply)
	_, tags := m.enforcer.HostTags()
	assert.Equal(t, []string{"env:prod", "team:0"}, tags)
}

func TestQuotaHostTagsRespectSplitSeparator(t *testing.T) {
	for _, tc := range []struct {
		scope string
		drop  bool
	}{
		{`team:a`, true},
		{`team:b`, true},
		{`team:a,b`, false},
		{`NOT team:a`, false},
		{`env:qa`, true},
	} {
		t.Run(tc.scope, func(t *testing.T) {
			m := newTestQuotaManager(t, state.ProductLogsQuota)
			cfg := m.cfg.(model.Config)
			cfg.SetInTest("tags", []string{"team:a,b", "plain"})
			cfg.SetInTest("env", "prod|qa")
			cfg.SetInTest("tag_value_split_separator", map[string]string{"team": ",", "env": "|"})
			m.onRCUpdate(quotaConfig(tc.scope), noopApply)

			_, tags := m.enforcer.HostTags()
			assert.Equal(t, []string{"env:prod", "env:qa", "plain", "team:a", "team:b"}, tags)
			assert.Equal(t, tc.drop, m.enforcer.Check(newLocalMsg()))
		})
	}
}

type fakeHostname struct {
	hostname.Component
	get func(ctx context.Context) (string, error)
}

func (f fakeHostname) Get(ctx context.Context) (string, error) { return f.get(ctx) }

func TestQuotaHostnameErrorKeepsLastHostname(t *testing.T) {
	m := newTestQuotaManager(t, state.ProductLogsQuota)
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
}

func TestQuotaHostnameLookupBounded(t *testing.T) {
	m := newTestQuotaManager(t, state.ProductLogsQuota)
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
}

func TestQuotaStatusShowsHostTags(t *testing.T) {
	originalProvider := logsProvider
	logsProvider = func(bool) logsStatus.Status { return logsStatus.Status{IsRunning: true} }
	t.Cleanup(func() {
		logsProvider = originalProvider
		quota.Default().Update(map[string][]byte{})
		quota.Default().SetHostTags(nil, "")
	})
	quota.Default().SetHostTags([]string{"env:prod", "team:payments"}, "web-1")
	for _, c := range quotaConfig(`env:prod AND service:checkout`) {
		quota.Default().Update(map[string][]byte{"q": c.Config})
	}

	var b bytes.Buffer
	require.NoError(t, StatusProvider{}.Text(false, &b))
	assert.Contains(t, b.String(), "Host tags for logs from web-1: env:prod,team:payments")
	assert.Contains(t, b.String(), "ID: q\n        Scope: env:prod AND service:checkout\n        Path: plain\n        From host tags: env:prod\n")
	t.Log(b.String())
}

func TestQuotaStatusShowsExpressionsAndRejections(t *testing.T) {
	originalProvider := logsProvider
	logsProvider = func(bool) logsStatus.Status { return logsStatus.Status{IsRunning: true} }
	t.Cleanup(func() {
		logsProvider = originalProvider
		quota.Default().Update(map[string][]byte{})
	})
	exp := time.Now().Add(time.Hour).Unix()
	quota.Default().Update(map[string][]byte{"q": fmt.Appendf(nil,
		`{"quotas":[{"id":"q1","tag_scope_query":"team:a OR team:b","expires_at":%d},{"id":"q2","tag_scope_query":"team:c OR","expires_at":%d}]}`, exp, exp)})

	var b bytes.Buffer
	require.NoError(t, StatusProvider{}.Text(false, &b))
	assert.Contains(t, b.String(), "ID: q1\n        Scope: team:a OR team:b\n        Path: expression\n")
	assert.Contains(t, b.String(), "ID: q2\n        Scope: team:c OR\n        State: rejected\n        Error: quotas[1]: \"team:c OR\": syntax")
	t.Log(b.String())
}

func newLocalMsg() *message.Message {
	return message.NewMessageWithSource([]byte("x"), "", sources.NewLogSource("", &config.LogsConfig{}), 0)
}

func advanceUntil(t *testing.T, mock *clock.Mock, cond func() bool) {
	t.Helper()
	assert.Eventually(t, func() bool {
		mock.Add(hostTagsPollEvery)
		return cond()
	}, 5*time.Second, 10*time.Millisecond)
}
