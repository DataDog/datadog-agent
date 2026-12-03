// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build kubeapiserver

package hardening

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/DataDog/datadog-agent/pkg/remoteconfig/state"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

// configs is one source's policies and exception shards, and the configs it ignored.
type configs struct {
	source     string
	policies   map[Control]*Policy
	exceptions map[exceptionsKey]*Exceptions
	ignored    []ignoredConfig
}

// ignoredConfig is a config the Store ignored, and why.
type ignoredConfig struct {
	Source string
	// Config is the Remote Config path, or the entry of the configs file.
	Config string
	Error  string
}

type exceptionsKey struct {
	control    Control
	generation int64
	shard      int
}

func newConfigs(source string) configs {
	return configs{source: source, policies: map[Control]*Policy{}, exceptions: map[exceptionsKey]*Exceptions{}}
}

// add returns false when another config already holds the policy of its control.
func (c configs) add(p *Policy, e *Exceptions) bool {
	if p != nil {
		if _, dup := c.policies[p.Control]; dup {
			return false
		}
		c.policies[p.Control] = p
	}
	if e != nil {
		c.exceptions[exceptionsKey{e.Control, e.Generation, e.Shard}] = e
	}
	return true
}

// load parses raw, the config named name at rcVersion, and adds it to c. It
// returns why the config is ignored, or why this Cluster Agent refuses it. A
// refused config is added all the same, for the leader to keep watching what
// it hardened.
func (c *configs) load(name string, raw []byte, clusterID string, rcVersion uint64) error {
	p, e, err := parseConfig(raw, clusterID)
	switch {
	case err != nil:
		return c.ignore(name, err)
	case !c.add(p, e):
		return c.ignore(name, errDuplicatePolicy)
	case p != nil:
		p.rcVersion = rcVersion
		return p.refused
	}
	return e.refused
}

func (c *configs) ignore(name string, err error) error {
	err = fmt.Errorf("ignored: %w", err)
	c.ignored = append(c.ignored, ignoredConfig{Source: c.source, Config: name, Error: err.Error()})
	return err
}

// refusedCount counts the policies and exception shards this Cluster Agent refuses.
func (c configs) refusedCount() int {
	n := 0
	for _, p := range c.policies {
		if p.refused != nil {
			n++
		}
	}
	for _, e := range c.exceptions {
		if e.refused != nil {
			n++
		}
	}
	return n
}

// Store holds the hardening configs known to this Cluster Agent replica. Every
// replica keeps one, because the API server may send an admission request to
// any of them. Remote Config wins over the configs file, control by control.
type Store struct {
	clusterID string

	mu   sync.RWMutex
	rc   configs
	file configs
	// fileError is why the Store keeps the previous configs of a file it cannot decode.
	fileError string
	// generation counts the updates, so that a reader tells what changed since.
	generation uint64

	changes chan struct{}
	metrics *metrics
}

// NewStore returns an empty Store for the cluster whose ID is clusterID.
func NewStore(clusterID string) *Store {
	return &Store{clusterID: strings.ToLower(clusterID), rc: newConfigs(sourceRC), file: newConfigs(sourceFile), changes: make(chan struct{}, 1), metrics: defaultMetrics}
}

// ClusterID returns the ID of this cluster.
func (s *Store) ClusterID() string {
	return s.clusterID
}

// Changes is signalled after every update.
func (s *Store) Changes() <-chan struct{} {
	return s.changes
}

// Policies returns every policy, sorted by control.
func (s *Store) Policies() []*Policy {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.policies()
}

// snapshot returns every policy, sorted by control, and the update they come from.
func (s *Store) snapshot() ([]*Policy, uint64) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.policies(), s.generation
}

// currentGeneration returns the number of the Store's last update.
func (s *Store) currentGeneration() uint64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.generation
}

// policies is Policies, for a caller that holds s.mu.
func (s *Store) policies() []*Policy {
	var out []*Policy
	for control, p := range s.file.policies {
		if _, ok := s.rc.policies[control]; !ok {
			out = append(out, p)
		}
	}
	for _, p := range s.rc.policies {
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Control < out[j].Control })
	return out
}

// Policy returns the policy with this id.
func (s *Store) Policy(id string) (*Policy, bool) {
	for _, p := range s.Policies() {
		if p.ID == id {
			return p, true
		}
	}
	return nil, false
}

// Exceptions returns the newest exceptions generation of control, at least
// minGeneration, whose every shard is loaded. It returns false when there is
// none, so a missing shard never means harden everything.
func (s *Store) Exceptions(control Control, minGeneration int64) (*ExceptionSet, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.exceptions(control, minGeneration)
}

// exceptions is Exceptions, for a caller that holds s.mu.
func (s *Store) exceptions(control Control, minGeneration int64) (*ExceptionSet, bool) {
	var best []*Exceptions
	for _, shards := range s.sourceFor(control).generations(control, minGeneration) {
		if complete(shards) && (best == nil || shards[0].Generation > best[0].Generation) {
			best = shards
		}
	}
	if best == nil {
		return nil, false
	}
	return mergeShards(best), true
}

// sourceFor returns the configs that hold control's policy and exceptions:
// Remote Config's when it holds the policy. The caller holds s.mu.
func (s *Store) sourceFor(control Control) configs {
	if _, ok := s.rc.policies[control]; ok {
		return s.rc
	}
	return s.file
}

// generations returns the loaded shards of each exceptions generation of
// control, at least minGeneration.
func (c configs) generations(control Control, minGeneration int64) map[int64][]*Exceptions {
	byGeneration := map[int64][]*Exceptions{}
	for k, e := range c.exceptions {
		if k.control == control && k.generation >= minGeneration {
			byGeneration[k.generation] = append(byGeneration[k.generation], e)
		}
	}
	return byGeneration
}

// complete reports whether shards holds every shard of its generation.
func complete(shards []*Exceptions) bool {
	n := shards[0].Shards
	seen := map[int]bool{}
	for _, s := range shards {
		if s.Shards != n {
			return false
		}
		seen[s.Shard] = true
	}
	return len(seen) == n
}

func (s *Store) set(fromRC bool, c configs) {
	s.mu.Lock()
	if fromRC {
		s.rc = c
	} else {
		s.file, s.fileError = c, ""
	}
	s.generation++
	s.countConfigs(c)
	s.mu.Unlock()
	select {
	case s.changes <- struct{}{}:
	default:
	}
}

// keepFileConfigs keeps the previous file configs, as the file is invalid.
func (s *Store) keepFileConfigs(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fileError = "invalid JSON, so the previous configs stay loaded: " + err.Error()
	s.countConfigs(s.file)
}

// ignoredIn returns the configs of c's source that the Store ignores. The
// caller holds s.mu.
func (s *Store) ignoredIn(c configs) []ignoredConfig {
	if c.source == sourceFile && s.fileError != "" {
		return append(slices.Clone(c.ignored), ignoredConfig{Source: sourceFile, Config: "the whole file", Error: s.fileError})
	}
	return c.ignored
}

// countConfigs sets the gauges of what the Store holds from c's source. The
// caller holds s.mu.
func (s *Store) countConfigs(c configs) {
	s.metrics.setConfigs(c.source, len(s.ignoredIn(c)), c.refusedCount())
}

// OnRCUpdate is the Remote Config callback. Each update carries every config of
// the product, so it replaces the Remote Config configs wholesale.
func (s *Store) OnRCUpdate(updates map[string]state.RawConfig, applyStateCallback func(string, state.ApplyStatus)) {
	c := newConfigs(sourceRC)
	paths := make([]string, 0, len(updates))
	for path := range updates {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	for _, path := range paths {
		if err := c.load(path, updates[path].Config, s.clusterID, updates[path].Metadata.Version); err != nil {
			log.Warnf("hardening: remote config %s: %v", path, err)
			applyStateCallback(path, state.ApplyStatus{State: state.ApplyStateError, Error: err.Error()})
			continue
		}
		applyStateCallback(path, state.ApplyStatus{State: state.ApplyStateAcknowledged})
	}
	s.set(true, c)
}

var errDuplicatePolicy = errors.New("another config already holds the policy of this control")

// setFileConfigs replaces the file configs with data, a JSON array of
// configs. Invalid entries are skipped, and refused ones kept as from Remote
// Config; invalid JSON keeps the previous set.
func (s *Store) setFileConfigs(data []byte) error {
	var raws []json.RawMessage
	if err := json.Unmarshal(data, &raws); err != nil {
		s.keepFileConfigs(err)
		return err
	}
	c := newConfigs(sourceFile)
	for i, raw := range raws {
		if err := c.load(fmt.Sprintf("entry %d", i), raw, s.clusterID, 0); err != nil {
			log.Warnf("hardening: configs file entry %d: %v", i, err)
		}
	}
	s.set(false, c)
	return nil
}

// WatchFile loads path now, then again every interval when its content changes,
// until ctx is done.
// ponytail: polling, as the file is a dev/testing feed; use fsnotify if it ever matters.
func (s *Store) WatchFile(ctx context.Context, path string, interval time.Duration) {
	var last []byte
	var lastErr string
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		data, err := os.ReadFile(path)
		switch {
		case err != nil:
			if err.Error() != lastErr {
				log.Warnf("hardening: cannot read configs file: %v", err)
				lastErr = err.Error()
			}
		case !bytes.Equal(data, last):
			if err := s.setFileConfigs(data); err != nil {
				log.Warnf("hardening: keeping previous configs, %s is invalid: %v", path, err)
			}
			last, lastErr = data, ""
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
