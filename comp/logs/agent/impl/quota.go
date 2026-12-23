// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package agentimpl

import (
	"context"
	"slices"
	"sync"
	"time"

	"github.com/DataDog/datadog-agent/comp/core/hostname"
	log "github.com/DataDog/datadog-agent/comp/core/log/def"
	"github.com/DataDog/datadog-agent/comp/logs-library/quota"
	"github.com/DataDog/datadog-agent/comp/metadata/host/impl/hosttags"
	rctypes "github.com/DataDog/datadog-agent/comp/remote-config/rcclient/types"
	"github.com/DataDog/datadog-agent/pkg/config/remote/data"
	"github.com/DataDog/datadog-agent/pkg/remoteconfig/state"
)

const quotaEnabledKey = "logs_config.quota_enforcement.enabled"

const (
	hostTagsPollEvery = time.Minute
	hostnameTimeout   = 5 * time.Second
)

type quotaManager struct {
	log      log.Component
	hostname hostname.Component
	enforcer *quota.Enforcer
	hostTags func() ([]string, bool)

	// refreshMu serializes host tag refreshes so an older sample never lands last.
	refreshMu    sync.Mutex
	lastHostname string
	lastTags     []string

	mu      sync.Mutex
	polling bool
	stopped bool
	stopCh  chan struct{}
}

func newQuotaManager(logger log.Component, hostnameComp hostname.Component) *quotaManager {
	return &quotaManager{
		log:      logger,
		hostname: hostnameComp,
		enforcer: quota.Default(),
		hostTags: cachedHostTags,
		stopCh:   make(chan struct{}),
	}
}

// cachedHostTags returns the host tags last collected for host metadata or Remote Config, without collecting them.
func cachedHostTags() ([]string, bool) {
	t, ok := hosttags.GetCached(false)
	if !ok {
		return nil, false
	}
	return slices.Concat(t.System, t.GoogleCloudPlatform), true
}

func (m *quotaManager) refreshHostTags() {
	m.refreshMu.Lock()
	defer m.refreshMu.Unlock()
	m.enforcer.SetHostTags(m.sampleHostTags())
}

// sampleHostTags returns the cached host tags and the hostname, keeping the last of either while it is unavailable.
// m.refreshMu must be held.
func (m *quotaManager) sampleHostTags() ([]string, string) {
	if tags, ok := m.hostTags(); ok {
		m.lastTags = tags
	} else {
		m.log.Debugf("Logs quota enforcement: host tags not collected yet, keeping the last ones")
	}
	ctx, cancel := context.WithTimeout(context.Background(), hostnameTimeout)
	defer cancel()
	if name, err := m.hostname.Get(ctx); err == nil {
		m.lastHostname = name
	} else {
		m.log.Debugf("Logs quota enforcement: hostname lookup failed, keeping %q: %v", m.lastHostname, err)
	}
	return m.lastTags, m.lastHostname
}

func (m *quotaManager) startPolling() {
	if m.polling || m.stopped || !m.enforcer.Active() {
		return
	}
	m.polling = true
	go m.poll()
}

func (m *quotaManager) poll() {
	t := time.NewTicker(hostTagsPollEvery)
	defer t.Stop()
	for {
		select {
		case <-m.stopCh:
			return
		case <-t.C:
			if !m.pollOnce() {
				return
			}
		}
	}
}

func (m *quotaManager) stop(context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.stopped {
		m.stopped = true
		close(m.stopCh)
	}
	return nil
}

// pollOnce refreshes the host tags and reports whether quotas are still active.
func (m *quotaManager) pollOnce() bool {
	m.mu.Lock()
	if m.stopped || !m.enforcer.Active() {
		m.polling = false
		m.mu.Unlock()
		return false
	}
	m.mu.Unlock()
	m.refreshHostTags()
	return true
}

func (m *quotaManager) rcListener() rctypes.ListenerProvider {
	m.log.Infof("Logs quota enforcement: subscribing to Remote Config product %s", state.ProductAgentQuotasLogs)
	return rctypes.ListenerProvider{
		ListenerProvider: rctypes.RCListener{data.ProductAgentQuotasLogs: m.onRCUpdate},
	}
}

func (m *quotaManager) onRCUpdate(updates map[string]state.RawConfig, applyStateCallback func(string, state.ApplyStatus)) {
	configs := make(map[string][]byte, len(updates))
	for path, u := range updates {
		configs[path] = u.Config
	}
	m.refreshMu.Lock()
	tags, name := m.sampleHostTags()
	m.mu.Lock()
	results := m.enforcer.UpdateWithHostTags(configs, tags, name)
	m.startPolling()
	m.mu.Unlock()
	m.refreshMu.Unlock()

	for path, err := range results {
		if err != nil {
			m.log.Warnf("Log quota config %s: %v", path, err)
			applyStateCallback(path, state.ApplyStatus{State: state.ApplyStateError, Error: err.Error()})
			continue
		}
		applyStateCallback(path, state.ApplyStatus{State: state.ApplyStateAcknowledged})
	}
}
