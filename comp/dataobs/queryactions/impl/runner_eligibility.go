// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package queryactionsimpl

import (
	"context"
	"maps"
	"sync"
	"sync/atomic"
	"time"

	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/integration"
	log "github.com/DataDog/datadog-agent/comp/core/log/def"
	clustercheckstypes "github.com/DataDog/datadog-agent/pkg/clusteragent/clusterchecks/types"
	"github.com/DataDog/datadog-agent/pkg/version"
)

const (
	defaultRunnerProbeConcurrency = 8
	defaultRunnerProbeRetryPeriod = 30 * time.Second
)

// RunnerVersionGetter queries a dedicated cluster-check runner's authenticated version API.
// clusteragent.CLCRunnerClientInterface satisfies this interface directly.
type RunnerVersionGetter interface {
	GetVersion(ip string) (version.Version, error)
}

type runnerProbeEntry struct {
	clientIP   string
	nodeType   clustercheckstypes.NodeType
	version    version.Version
	probed     bool
	probeErr   error
	inFlight   bool
	generation uint64
}

type runnerEligibilityRecord struct {
	clientIP string
	nodeType clustercheckstypes.NodeType
	eligible map[string]bool // integrationName -> eligible
}

// eligibilitySnapshot is an immutable snapshot published via atomic.Pointer so the
// placement predicate never acquires locks or performs network I/O.
type eligibilitySnapshot struct {
	runners map[string]runnerEligibilityRecord
	counts  map[string]int
}

func (s *eligibilitySnapshot) isEligible(runnerName, clientIP, integrationName string) bool {
	if s == nil {
		return false
	}
	rec, ok := s.runners[runnerName]
	if !ok {
		return false
	}
	if rec.nodeType != clustercheckstypes.NodeTypeCLCRunner || rec.clientIP == "" || rec.clientIP != clientIP {
		return false
	}
	return rec.eligible[integrationName]
}

func (s *eligibilitySnapshot) hasEligibleRunner(integrationName string) bool {
	if s == nil {
		return false
	}
	return s.counts[integrationName] > 0
}

func (s *eligibilitySnapshot) eligibleCounts() map[string]int {
	out := make(map[string]int, len(clusterSupportedIntegrations))
	for name := range clusterSupportedIntegrations {
		if s != nil {
			out[name] = s.counts[name]
		} else {
			out[name] = 0
		}
	}
	return out
}

func (s *eligibilitySnapshot) equal(other *eligibilitySnapshot) bool {
	if s == nil || other == nil {
		return s == other
	}
	if len(s.runners) != len(other.runners) {
		return false
	}
	for name, rec := range s.runners {
		otherRec, ok := other.runners[name]
		if !ok || rec.clientIP != otherRec.clientIP || rec.nodeType != otherRec.nodeType || !maps.Equal(rec.eligible, otherRec.eligible) {
			return false
		}
	}
	return true
}

func versionAtLeast(v version.Version, major, minor, patch int64) bool {
	if v.Major != major {
		return v.Major > major
	}
	if v.Minor != minor {
		return v.Minor > minor
	}
	return v.Patch >= patch
}

// runnerEligibilityManager probes dedicated cluster-check runners asynchronously with bounded
// concurrency and publishes immutable eligibility snapshots for cluster-check placement callbacks.
type runnerEligibilityManager struct {
	log           log.Component
	versionGetter RunnerVersionGetter
	retryPeriod   time.Duration
	sem           chan struct{}

	mu           sync.Mutex
	getSnapshots func() []clustercheckstypes.RunnerSnapshot
	onChange     func()
	entries      map[string]*runnerProbeEntry
	nextGen      uint64
	started      bool
	stopped      bool
	cancel       context.CancelFunc
	wg           sync.WaitGroup
	syncCh       chan struct{}

	snapshot atomic.Pointer[eligibilitySnapshot]
}

func newRunnerEligibilityManager(
	logger log.Component,
	versionGetter RunnerVersionGetter,
	onChange func(),
	retryPeriod time.Duration,
	maxConcurrency int,
) *runnerEligibilityManager {
	if retryPeriod <= 0 {
		retryPeriod = defaultRunnerProbeRetryPeriod
	}
	if maxConcurrency <= 0 {
		maxConcurrency = defaultRunnerProbeConcurrency
	}
	m := &runnerEligibilityManager{
		log:           logger,
		versionGetter: versionGetter,
		retryPeriod:   retryPeriod,
		sem:           make(chan struct{}, maxConcurrency),
		onChange:      onChange,
		entries:       make(map[string]*runnerProbeEntry),
		syncCh:        make(chan struct{}, 1),
	}
	m.snapshot.Store(&eligibilitySnapshot{
		runners: map[string]runnerEligibilityRecord{},
		counts:  map[string]int{},
	})
	return m
}

func (m *runnerEligibilityManager) setVersionGetter(getter RunnerVersionGetter) {
	m.mu.Lock()
	m.versionGetter = getter
	m.mu.Unlock()
}

func (m *runnerEligibilityManager) setRunnerSnapshots(fn func() []clustercheckstypes.RunnerSnapshot) {
	m.mu.Lock()
	m.getSnapshots = fn
	m.mu.Unlock()
	m.triggerSync()
}

func (m *runnerEligibilityManager) start(ctx context.Context) {
	m.mu.Lock()
	if m.started || m.stopped {
		m.mu.Unlock()
		return
	}
	runCtx, cancel := context.WithCancel(ctx)
	m.cancel = cancel
	m.started = true
	m.wg.Add(1)
	m.mu.Unlock()

	go func() {
		defer m.wg.Done()
		ticker := time.NewTicker(m.retryPeriod)
		defer ticker.Stop()

		m.syncOnce(runCtx)
		for {
			select {
			case <-runCtx.Done():
				return
			case <-m.syncCh:
				m.syncOnce(runCtx)
			case <-ticker.C:
				m.syncOnce(runCtx)
			}
		}
	}()
}

func (m *runnerEligibilityManager) stop() {
	m.mu.Lock()
	if m.stopped {
		m.mu.Unlock()
		return
	}
	m.stopped = true
	cancel := m.cancel
	m.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	m.wg.Wait()
}

func (m *runnerEligibilityManager) triggerSync() {
	select {
	case m.syncCh <- struct{}{}:
	default:
	}
}

func (m *runnerEligibilityManager) syncOnce(ctx context.Context) {
	m.mu.Lock()
	getSnapshots := m.getSnapshots
	getter := m.versionGetter
	stopped := m.stopped
	m.mu.Unlock()

	if stopped || getSnapshots == nil {
		return
	}

	// Copy runner snapshots outside m.mu and outside any RPC work.
	runners := getSnapshots()

	type probeTask struct {
		name string
		ip   string
		gen  uint64
	}
	var toProbe []probeTask
	var changed bool

	m.mu.Lock()
	if m.stopped {
		m.mu.Unlock()
		return
	}
	seen := make(map[string]struct{}, len(runners))
	for _, r := range runners {
		seen[r.Name] = struct{}{}
		entry, exists := m.entries[r.Name]
		if !exists {
			m.nextGen++
			entry = &runnerProbeEntry{
				clientIP:   r.ClientIP,
				nodeType:   r.NodeType,
				generation: m.nextGen,
			}
			m.entries[r.Name] = entry
		} else if entry.clientIP != r.ClientIP || entry.nodeType != r.NodeType {
			// Invalidate cached qualification whenever the runner IP or node type changes.
			m.nextGen++
			entry.clientIP = r.ClientIP
			entry.nodeType = r.NodeType
			entry.version = version.Version{}
			entry.probed = false
			entry.probeErr = nil
			entry.inFlight = false
			entry.generation = m.nextGen
		}

		// Only qualify dedicated cluster-check runners with a non-empty IP.
		if r.NodeType != clustercheckstypes.NodeTypeCLCRunner || r.ClientIP == "" || getter == nil {
			continue
		}
		if (!entry.probed || entry.probeErr != nil) && !entry.inFlight {
			entry.inFlight = true
			toProbe = append(toProbe, probeTask{name: r.Name, ip: r.ClientIP, gen: entry.generation})
		}
	}

	for name := range m.entries {
		if _, alive := seen[name]; !alive {
			delete(m.entries, name)
		}
	}

	changed = m.publishLocked()
	onChange := m.onChange
	m.mu.Unlock()

	if changed && onChange != nil {
		onChange()
	}

	for _, task := range toProbe {
		m.wg.Add(1)
		go func(t probeTask) {
			defer m.wg.Done()
			select {
			case m.sem <- struct{}{}:
				defer func() { <-m.sem }()
			case <-ctx.Done():
				m.clearInFlight(t.name, t.gen)
				return
			}

			ver, err := getter.GetVersion(t.ip)

			m.mu.Lock()
			entry, exists := m.entries[t.name]
			if !exists || entry.generation != t.gen || entry.clientIP != t.ip {
				// Stale probe result from an expired runner or previous IP; drop it.
				m.mu.Unlock()
				return
			}
			entry.inFlight = false
			entry.probed = true
			entry.probeErr = err
			if err == nil {
				entry.version = ver
			} else {
				entry.version = version.Version{}
				m.log.Warnf("Failed to probe cluster-check runner %s version for DO query actions eligibility: %v", t.name, err)
			}
			snapChanged := m.publishLocked()
			cb := m.onChange
			m.mu.Unlock()

			if snapChanged && cb != nil {
				cb()
			}
		}(task)
	}
}

func (m *runnerEligibilityManager) clearInFlight(name string, gen uint64) {
	m.mu.Lock()
	if entry, ok := m.entries[name]; ok && entry.generation == gen {
		entry.inFlight = false
	}
	m.mu.Unlock()
}

// publishLocked builds and atomically stores a new immutable snapshot. Caller holds m.mu.
func (m *runnerEligibilityManager) publishLocked() bool {
	next := &eligibilitySnapshot{
		runners: make(map[string]runnerEligibilityRecord, len(m.entries)),
		counts:  make(map[string]int, len(clusterSupportedIntegrations)),
	}
	for name, entry := range m.entries {
		elig := make(map[string]bool, len(clusterSupportedIntegrations))
		if entry.nodeType == clustercheckstypes.NodeTypeCLCRunner && entry.clientIP != "" && entry.probed && entry.probeErr == nil {
			for integName, spec := range clusterSupportedIntegrations {
				if versionAtLeast(entry.version, spec.minAgentMajor, spec.minAgentMinor, spec.minAgentPatch) {
					elig[integName] = true
					next.counts[integName]++
				}
			}
		}
		next.runners[name] = runnerEligibilityRecord{
			clientIP: entry.clientIP,
			nodeType: entry.nodeType,
			eligible: elig,
		}
	}
	prev := m.snapshot.Swap(next)
	return !prev.equal(next)
}

// allowsPlacement is the lock-free PlacementPredicate callback invoked by cluster-check core.
func (m *runnerEligibilityManager) allowsPlacement(cfg integration.Config, runner clustercheckstypes.RunnerSnapshot) bool {
	integName, requires := configRequiresDOExecution(cfg)
	if !requires {
		return true
	}
	return m.snapshot.Load().isEligible(runner.Name, runner.ClientIP, integName)
}

func (m *runnerEligibilityManager) hasEligibleRunner(integrationName string) bool {
	return m.snapshot.Load().hasEligibleRunner(integrationName)
}

func (m *runnerEligibilityManager) eligibleCounts() map[string]int {
	return m.snapshot.Load().eligibleCounts()
}
