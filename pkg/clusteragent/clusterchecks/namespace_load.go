// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build clusterchecks

package clusterchecks

import (
	"sync"
	"time"

	"github.com/DataDog/datadog-agent/pkg/clusteragent/clusterchecks/types"
)

// namespaceLoadExpiry drops the report of a runner that stopped reporting.
// Runners report once a minute.
const namespaceLoadExpiry = 5 * time.Minute

type runnerNamespaceLoad struct {
	kinds      map[string][]types.NamespaceLoad
	receivedAt time.Time
}

// namespaceLoadStore keeps the last namespace load report of each runner and
// merges them. Memory is bounded by the runners times MaxNamespaceLoadKinds
// times MaxNamespaceLoadPerKind.
//
// The merge takes, per kind and namespace, the maximum of each field across
// runners. Every runner observing a namespace sees the same cluster-wide
// stream, so reports are repeated observations of one quantity, not parts of
// it: a sum would grow with the number of runners. The maximum also picks the
// runner that owns, and therefore still watches, a namespace others exclude.
type namespaceLoadStore struct {
	mu      sync.Mutex
	runners map[string]runnerNamespaceLoad
	now     func() time.Time
}

func newNamespaceLoadStore() *namespaceLoadStore {
	return &namespaceLoadStore{
		runners: make(map[string]runnerNamespaceLoad),
		now:     time.Now,
	}
}

// report records a runner's report, trimmed to the bounds, and returns the
// merged load of the kinds it reported.
func (s *namespaceLoadStore) report(runner string, report *types.NamespaceLoadReport) *types.NamespaceLoadReport {
	kinds := make(map[string][]types.NamespaceLoad, min(len(report.Kinds), types.MaxNamespaceLoadKinds))
	for kind, loads := range report.Kinds {
		if len(kinds) == types.MaxNamespaceLoadKinds {
			break
		}
		kinds[kind] = types.TopNamespaceLoad(append([]types.NamespaceLoad(nil), loads...), types.MaxNamespaceLoadPerKind)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	s.runners[runner] = runnerNamespaceLoad{kinds: kinds, receivedAt: now}
	s.pruneLocked(now)
	return s.mergeLocked(kinds)
}

// remove forgets an expired runner.
func (s *namespaceLoadStore) remove(runner string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.runners, runner)
}

// merged returns the merged load of every kind, or nil when no runner reports.
func (s *namespaceLoadStore) merged() *types.NamespaceLoadReport {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneLocked(s.now())
	if len(s.runners) == 0 {
		return nil
	}
	return s.mergeLocked(nil)
}

func (s *namespaceLoadStore) pruneLocked(now time.Time) {
	for name, runner := range s.runners {
		if now.Sub(runner.receivedAt) > namespaceLoadExpiry {
			delete(s.runners, name)
		}
	}
}

// mergeLocked merges the kinds in only, or every kind when only is nil.
//
// shortcut: merges on every report, costing runners x kinds x
// MaxNamespaceLoadPerKind per report; cache the merge if large fleets of
// hash-sharded runners make it show up in profiles.
func (s *namespaceLoadStore) mergeLocked(only map[string][]types.NamespaceLoad) *types.NamespaceLoadReport {
	byKind := make(map[string]map[string]types.NamespaceLoad)
	for _, runner := range s.runners {
		for kind, loads := range runner.kinds {
			if only != nil {
				if _, wanted := only[kind]; !wanted {
					continue
				}
			}
			byNamespace := byKind[kind]
			if byNamespace == nil {
				byNamespace = make(map[string]types.NamespaceLoad)
				byKind[kind] = byNamespace
			}
			for _, load := range loads {
				merged := byNamespace[load.Namespace]
				merged.Namespace = load.Namespace
				merged.Objects = max(merged.Objects, load.Objects)
				merged.Events = max(merged.Events, load.Events)
				byNamespace[load.Namespace] = merged
			}
		}
	}

	result := &types.NamespaceLoadReport{Kinds: make(map[string][]types.NamespaceLoad, len(byKind))}
	for kind, byNamespace := range byKind {
		loads := make([]types.NamespaceLoad, 0, len(byNamespace))
		for _, load := range byNamespace {
			loads = append(loads, load)
		}
		result.Kinds[kind] = types.TopNamespaceLoad(loads, types.MaxNamespaceLoadPerKind)
	}
	return result
}
