// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package store

import (
	"math"
	"slices"
	"time"

	"github.com/DataDog/datadog-agent/pkg/clusteragent/clusterchecks/types"
	"github.com/DataDog/datadog-agent/pkg/kubestatemetrics/sharding"
)

const (
	// namespaceEventHalfLife is the half-life of the decayed event count, the
	// exclusion refresh interval, so a namespace's load reflects the events
	// since the last refresh more than older ones.
	namespaceEventHalfLife = defaultExclusionRefreshInterval
	// minNamespaceEvents is the decayed event count under which a namespace
	// without objects is considered deleted.
	minNamespaceEvents = 0.5
	// clusterNamespaceLoadTTL is how long the cluster-wide load is used after
	// it was received. Runners report once a minute; after this the ranking
	// falls back to local load. It outlasts a refresh interval so a refresh
	// delayed by the throttle still sees the load that triggered it.
	clusterNamespaceLoadTTL = 2 * defaultExclusionRefreshInterval
	// excludedStickiness multiplies the score of the namespaces a watch
	// already excludes, so a namespace replaces one of them only when it is
	// clearly busier. Each change of the excluded set relists.
	excludedStickiness = 2
)

// namespaceLoad is what a watch observes in one namespace.
type namespaceLoad struct {
	// objects is the object count from the last list, adjusted by add and
	// delete events. An excluded namespace keeps the count it had when it
	// was excluded.
	objects int
	// events is the decayed count of add, update and delete events at
	// eventsAt.
	events   float64
	eventsAt time.Time
}

func (l *namespaceLoad) decayedEvents(now time.Time) float64 {
	if l.events == 0 {
		return 0
	}
	elapsed := now.Sub(l.eventsAt)
	if elapsed <= 0 {
		return l.events
	}
	return l.events * math.Exp2(-elapsed.Seconds()/namespaceEventHalfLife.Seconds())
}

func (l *namespaceLoad) recordEvent(kind watchOpKind, now time.Time) {
	l.events = l.decayedEvents(now) + 1
	l.eventsAt = now
	switch kind {
	case opAdd:
		l.objects++
	case opDelete:
		l.objects = max(l.objects-1, 0)
	}
}

func (l *namespaceLoad) score(now time.Time) float64 {
	return float64(l.objects) + l.decayedEvents(now)
}

// gone reports whether an observed namespace looks deleted: no object left
// and almost no recent event.
func (l *namespaceLoad) gone(now time.Time) bool {
	return l.objects == 0 && l.decayedEvents(now) < minNamespaceEvents
}

// clusterLoad returns the cluster-wide load of kind, or nil when it is
// unknown or too old to use.
func (m *SharedWatchManager) clusterLoad(kind string, now time.Time) map[string]types.NamespaceLoad {
	m.loadMu.Lock()
	defer m.loadMu.Unlock()
	if kind == "" || m.clusterLoads == nil || now.Sub(m.clusterLoadsAt) > clusterNamespaceLoadTTL {
		return nil
	}
	return m.clusterLoads[kind]
}

// SetClusterNamespaceLoad implements types.NamespaceLoadExchanger. A nil
// report keeps the previous one until it expires. Either way every watch
// re-ranks its exclusions, still at most once per refresh interval.
func (m *SharedWatchManager) SetClusterNamespaceLoad(report *types.NamespaceLoadReport) {
	if report != nil {
		loads := make(map[string]map[string]types.NamespaceLoad, len(report.Kinds))
		for kind, list := range report.Kinds {
			byNamespace := make(map[string]types.NamespaceLoad, len(list))
			for _, load := range list {
				byNamespace[load.Namespace] = load
			}
			loads[kind] = byNamespace
		}
		m.loadMu.Lock()
		m.clusterLoads = loads
		m.clusterLoadsAt = m.now()
		m.loadMu.Unlock()
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	for _, w := range m.watches {
		w.refreshExclusionsLocked(0)
	}
}

// NamespaceLoadReport implements types.NamespaceLoadExchanger. It lists, per
// kind, the busiest namespaces the running watches observe. Namespaces a
// watch excludes are left out: their counts are frozen, and the runners that
// own them report them.
func (m *SharedWatchManager) NamespaceLoadReport() *types.NamespaceLoadReport {
	now := m.now()
	byKind := make(map[string]map[string]types.NamespaceLoad)

	m.mu.Lock()
	for _, w := range m.watches {
		if w.kind == "" || w.cancel == nil {
			continue
		}
		byNamespace := byKind[w.kind]
		if byNamespace == nil {
			if len(byKind) == types.MaxNamespaceLoadKinds {
				continue
			}
			byNamespace = make(map[string]types.NamespaceLoad)
			byKind[w.kind] = byNamespace
		}
		for _, load := range w.observedLoads(now) {
			merged := byNamespace[load.Namespace]
			merged.Namespace = load.Namespace
			merged.Objects = max(merged.Objects, load.Objects)
			merged.Events = max(merged.Events, load.Events)
			byNamespace[load.Namespace] = merged
		}
	}
	m.mu.Unlock()

	if len(byKind) == 0 {
		return nil
	}
	report := &types.NamespaceLoadReport{Kinds: make(map[string][]types.NamespaceLoad, len(byKind))}
	for kind, byNamespace := range byKind {
		loads := make([]types.NamespaceLoad, 0, len(byNamespace))
		for _, load := range byNamespace {
			loads = append(loads, load)
		}
		report.Kinds[kind] = types.TopNamespaceLoad(loads, types.MaxNamespaceLoadPerKind)
	}
	return report
}

// observedLoads returns the load of the namespaces the running reflector
// watches, dropping the ones that look deleted. The caller holds manager.mu.
func (w *sharedWatch) observedLoads(now time.Time) []types.NamespaceLoad {
	w.nsMu.Lock()
	defer w.nsMu.Unlock()
	loads := make([]types.NamespaceLoad, 0, len(w.namespaces))
	for namespace, load := range w.namespaces {
		if slices.Contains(w.excluded, namespace) {
			continue
		}
		if load.gone(now) {
			delete(w.namespaces, namespace)
			continue
		}
		loads = append(loads, types.NamespaceLoad{Namespace: namespace, Objects: load.objects, Events: load.decayedEvents(now)})
	}
	return loads
}

// namespaceScores returns the score of every namespace the watch knows. With
// a cluster-wide load, an observed namespace scores the higher of both views,
// and an excluded one the cluster-wide score only, 0 when no runner reports
// it, so a deleted namespace stops holding a slot. Without one, the local
// scores are used. The caller holds manager.mu.
func (w *sharedWatch) namespaceScores(now time.Time) (scores map[string]float64, ranking string) {
	cluster := w.manager.clusterLoad(w.kind, now)

	w.nsMu.Lock()
	defer w.nsMu.Unlock()
	scores = make(map[string]float64, len(w.namespaces))
	for namespace, load := range w.namespaces {
		excluded := slices.Contains(w.excluded, namespace)
		if !excluded && load.gone(now) {
			delete(w.namespaces, namespace)
			continue
		}
		switch {
		case cluster == nil:
			scores[namespace] = load.score(now)
		case excluded:
			scores[namespace] = cluster[namespace].Score()
		default:
			scores[namespace] = max(load.score(now), cluster[namespace].Score())
		}
	}
	if cluster == nil {
		return scores, sharding.RankedByLocalLoad
	}
	return scores, sharding.RankedByClusterLoad
}

// namespaceLoadSnapshot describes what the watch measures and how it ranks.
// The caller holds manager.mu.
func (w *sharedWatch) namespaceLoadSnapshot(now time.Time) sharding.WatchNamespaceLoad {
	_, ranking := w.namespaceScores(now)
	local := types.TopNamespaceLoad(w.observedLoads(now), types.MaxNamespaceLoadPerKind)
	snapshot := sharding.WatchNamespaceLoad{
		Kind:     w.kind,
		RankedBy: ranking,
		Excluded: slices.Clone(w.excluded),
		Local:    toWeights(local),
	}
	if cluster := w.manager.clusterLoad(w.kind, now); cluster != nil {
		loads := make([]types.NamespaceLoad, 0, len(cluster))
		for _, load := range cluster {
			loads = append(loads, load)
		}
		snapshot.Cluster = toWeights(types.TopNamespaceLoad(loads, types.MaxNamespaceLoadPerKind))
	}
	return snapshot
}

func toWeights(loads []types.NamespaceLoad) []sharding.NamespaceWeight {
	weights := make([]sharding.NamespaceWeight, 0, len(loads))
	for _, load := range loads {
		weights = append(weights, sharding.NamespaceWeight{Namespace: load.Namespace, Objects: load.Objects, Events: load.Events})
	}
	return weights
}
