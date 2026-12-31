// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

// Package ndm provides Network Device Monitoring check configs from Remote
// Configuration.
package ndm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/integration"
	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/providers/names"
	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/providers/ndm/handler"
	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/providers/types"
	log "github.com/DataDog/datadog-agent/comp/core/log/def"
	rcconfig "github.com/DataDog/datadog-agent/comp/ndm/rcconfig/def"
	"github.com/DataDog/datadog-agent/pkg/remoteconfig/state"
)

// Provider turns NDM Remote Configuration documents into autodiscovery configs.
type Provider struct {
	log          log.Component
	renderers    map[string]handler.Renderer
	snapshotters map[string]handler.Snapshotter
	keys         []string // registered keys, sorted, for deterministic iteration

	stateMutex sync.RWMutex // guards activeByPath, devicesByPath, snapshotByPath, configErrors and closed

	activeByPath   map[string]map[string][]integration.Config // path -> key -> configs
	devicesByPath  map[string]deviceDigests                   // path -> devices its configs poll
	snapshotByPath map[string]map[string]json.RawMessage      // path -> snapshotted key -> last valid value
	configErrors   map[string]types.ErrorMsgSet

	managed atomic.Pointer[deviceDigests] // union of devicesByPath, read without the lock

	// renderMutex serializes Update and Refresh, and guards the last snapshot
	// they render.
	renderMutex      sync.Mutex
	lastOwned        map[string]map[string]json.RawMessage
	lastMalformed    map[string]error
	lastSnapshotErrs map[string]map[string]error

	configChanges chan integration.ConfigChanges
	shutdownCh    chan struct{}
	closeOnce     sync.Once
	closed        bool
}

var (
	_ types.StreamingConfigProvider = (*Provider)(nil)
	_ rcconfig.Component            = (*Provider)(nil)
)

// NewProvider builds the provider from its handlers, one per document key. It
// fails if a handler is neither a Renderer nor a Snapshotter.
func NewProvider(logComp log.Component, handlers []handler.Handler) (*Provider, error) {
	renderers := make(map[string]handler.Renderer, len(handlers))
	snapshotters := make(map[string]handler.Snapshotter, len(handlers))
	var keys []string

	claimed := make(map[string]struct{}, len(handlers))

	for _, h := range handlers {
		if h == nil {
			// An fx value group yields a zero value for a declining constructor.
			continue
		}
		key := h.Key()
		if key == "" {
			return nil, errors.New("an NDM remote configuration handler reports an empty key")
		}
		if _, taken := claimed[key]; taken {
			return nil, fmt.Errorf("two NDM remote configuration handlers claim the key %q", key)
		}

		renderer, renders := h.(handler.Renderer)
		snapshotter, snapshots := h.(handler.Snapshotter)
		if !renders && !snapshots {
			return nil, fmt.Errorf("the NDM remote configuration handler for key %q is neither a Renderer nor a Snapshotter", key)
		}
		if renders {
			renderers[key] = renderer
		}
		if snapshots {
			snapshotters[key] = snapshotter
		}

		claimed[key] = struct{}{}
		keys = append(keys, key)
	}
	sort.Strings(keys)

	// Autodiscovery expects an initial value on the stream.
	configChanges := make(chan integration.ConfigChanges, 10)
	configChanges <- integration.ConfigChanges{}

	p := &Provider{
		log:            logComp,
		renderers:      renderers,
		snapshotters:   snapshotters,
		keys:           keys,
		activeByPath:   make(map[string]map[string][]integration.Config),
		devicesByPath:  make(map[string]deviceDigests),
		snapshotByPath: make(map[string]map[string]json.RawMessage),
		configErrors:   make(map[string]types.ErrorMsgSet),
		configChanges:  configChanges,
		shutdownCh:     make(chan struct{}),
	}
	p.managed.Store(&deviceDigests{})
	return p, nil
}

// IsManaged reports whether an active config of this provider polls ip in
// namespace, other than a config whose digest is ownDigest. Autodiscovery
// schedules configs with the same digest once, so a check never yields to the
// config it may have been deduplicated with.
func (p *Provider) IsManaged(namespace, ip string, ownDigest uint64) bool {
	for digest := range (*p.managed.Load())[newDeviceKey(namespace, ip)] {
		if digest != ownDigest {
			return true
		}
	}
	return false
}

// String returns the provider name.
func (p *Provider) String() string {
	return names.NDMRemoteConfig
}

// RegisteredKeys returns the document keys this provider dispatches, sorted.
func (p *Provider) RegisteredKeys() []string {
	return p.keys
}

// GetConfigErrors returns the last update's errors, indexed by config path.
func (p *Provider) GetConfigErrors() map[string]types.ErrorMsgSet {
	p.stateMutex.RLock()
	defer p.stateMutex.RUnlock()

	errorsByPath := make(map[string]types.ErrorMsgSet, len(p.configErrors))
	maps.Copy(errorsByPath, p.configErrors)
	return errorsByPath
}

// Stream sends NDM config changes to autodiscovery until ctx is cancelled.
func (p *Provider) Stream(ctx context.Context) <-chan integration.ConfigChanges {
	go func() {
		<-ctx.Done()
		p.close()
	}()
	return p.configChanges
}

func (p *Provider) close() {
	p.closeOnce.Do(func() {
		// Before the lock: sendChanges can block on a full channel holding the read lock.
		close(p.shutdownCh)

		p.stateMutex.Lock()
		defer p.stateMutex.Unlock()
		p.closed = true
		close(p.configChanges)
	})
}

// Update handles a complete NDM Remote Configuration snapshot, emitting all of
// its changes as one ConfigChanges.
func (p *Provider) Update(updates map[string]state.RawConfig, applyStateCallback func(string, state.ApplyStatus)) {
	p.renderMutex.Lock()
	defer p.renderMutex.Unlock()

	owned := make(map[string]map[string]json.RawMessage, len(updates))
	malformed := make(map[string]error)
	for path, raw := range updates {
		keys, err := parseDocument(raw.Config)
		if err != nil {
			// A malformed replacement keeps the path's last valid configs.
			p.log.Errorf("ndm: keeping the last valid configs of %s: %v", path, err)
			malformed[path] = err
			continue
		}
		if !p.owns(keys) {
			p.log.Debugf("ndm: ignoring config %s: it carries no NDM key, only %v", path, documentKeys(keys))
			continue
		}
		owned[path] = keys
	}

	// The snapshot handlers schedule their own work, so they run outside the
	// state lock and before any apply state is reported.
	snapshotErrs := p.snapshot(p.snapshotDocuments(owned, malformed))

	changes, statuses := p.render(owned, malformed, snapshotErrs)
	p.lastOwned, p.lastMalformed, p.lastSnapshotErrs = owned, malformed, snapshotErrs

	for path, status := range statuses {
		applyStateCallback(path, status)
	}
	p.sendChanges(changes)
}

// Refresh renders the last snapshot again, so the check configs pick up what
// changed on the Agent since, such as the SNMP credentials.
func (p *Provider) Refresh() {
	p.renderMutex.Lock()
	defer p.renderMutex.Unlock()

	if p.lastOwned == nil && p.lastMalformed == nil {
		return
	}
	changes, _ := p.render(p.lastOwned, p.lastMalformed, p.lastSnapshotErrs)
	p.sendChanges(changes)
}

// render turns every owned path into check configs, diffs them against the
// active state, and returns the changes with the apply state per path.
func (p *Provider) render(owned map[string]map[string]json.RawMessage, malformed map[string]error, snapshotErrs map[string]map[string]error) (integration.ConfigChanges, map[string]state.ApplyStatus) {
	p.stateMutex.Lock()

	changes := integration.ConfigChanges{}
	statuses := make(map[string]state.ApplyStatus, len(owned)+len(malformed))

	for path, err := range malformed {
		p.configErrors[path] = types.ErrorMsgSet{err.Error(): {}}
		statuses[path] = state.ApplyStatus{State: state.ApplyStateError, Error: err.Error()}
	}

	for path, keys := range owned {
		p.retainSnapshotValues(path, keys)

		configsByKey, errsByKey := p.dispatch(path, keys)
		for key, err := range snapshotErrs[path] {
			if errsByKey == nil {
				errsByKey = make(map[string]error, 1)
			}
			// A handler doing both can fail both, and each reason is reported.
			if rendered := errsByKey[key]; rendered != nil {
				errsByKey[key] = fmt.Errorf("%w; %w", rendered, err)
				continue
			}
			errsByKey[key] = err
		}

		if set := errorSet(errsByKey, p.keys); set != nil {
			p.configErrors[path] = set
		} else {
			delete(p.configErrors, path)
		}
		statuses[path] = applyStatus(errsByKey, p.keys)

		if p.diffPath(path, configsByKey, &changes) {
			p.setPathDevices(path, configsByKey)
		}
	}

	seen := func(path string) bool {
		if _, found := owned[path]; found {
			return true
		}
		_, found := malformed[path]
		return found
	}

	for path := range p.activeByPath {
		if seen(path) {
			continue
		}
		p.removePath(path, &changes)
	}
	for path := range p.snapshotByPath {
		if seen(path) {
			continue
		}
		delete(p.snapshotByPath, path)
	}
	for path := range p.configErrors {
		if seen(path) {
			continue
		}
		delete(p.configErrors, path)
	}

	scheduled, unscheduled := len(changes.Schedule), len(changes.Unschedule)
	if scheduled > 0 || unscheduled > 0 {
		p.publishManaged()
	}
	p.stateMutex.Unlock()

	if scheduled > 0 || unscheduled > 0 {
		p.log.Infof("ndm: scheduling %d and unscheduling %d check configs across %d configs", scheduled, unscheduled, len(owned))
	}
	return changes, statuses
}

// diffPath replaces a path's configs, recording only what changed, and reports
// whether anything did. The caller must hold p.stateMutex for writing.
func (p *Provider) diffPath(path string, configsByKey map[string][]integration.Config, changes *integration.ConfigChanges) bool {
	current := p.activeByPath[path]
	changed := false

	for _, key := range p.keys {
		existing, held := current[key]
		replacement, produced := configsByKey[key]

		if held && sameConfigs(existing, replacement) {
			continue
		}
		changed = changed || held || produced
		if held {
			changes.Unschedule = append(changes.Unschedule, existing...)
		}
		if produced {
			changes.Schedule = append(changes.Schedule, replacement...)
		}
	}

	if len(configsByKey) == 0 {
		delete(p.activeByPath, path)
		return changed
	}
	p.activeByPath[path] = configsByKey
	return changed
}

// setPathDevices records the devices a path's configs poll, with the digest of
// each config. The caller must hold p.stateMutex for writing.
func (p *Provider) setPathDevices(path string, configsByKey map[string][]integration.Config) {
	devices := make(deviceDigests)
	for key, configs := range configsByKey {
		reporter, reports := p.renderers[key].(handler.DeviceReporter)
		if !reports {
			continue
		}
		for _, config := range configs {
			if namespace, ip, found := reporter.Device(config); found {
				devices.add(newDeviceKey(namespace, ip), config.IntDigest())
			}
		}
	}
	if len(devices) == 0 {
		delete(p.devicesByPath, path)
		return
	}
	p.devicesByPath[path] = devices
}

// publishManaged rebuilds the set IsManaged reads. The caller must hold
// p.stateMutex for writing.
func (p *Provider) publishManaged() {
	managed := make(deviceDigests)
	for _, devices := range p.devicesByPath {
		for key, digests := range devices {
			for digest := range digests {
				managed.add(key, digest)
			}
		}
	}
	p.managed.Store(&managed)
}

// deviceKey identifies a device the way the snmp check does, by namespace and IP.
type deviceKey struct {
	namespace string
	ip        string
}

func newDeviceKey(namespace, ip string) deviceKey {
	return deviceKey{namespace: namespace, ip: canonicalIP(ip)}
}

// deviceDigests maps each device to the digests of the configs polling it.
type deviceDigests map[deviceKey]map[uint64]struct{}

func (d deviceDigests) add(key deviceKey, digest uint64) {
	if d[key] == nil {
		d[key] = make(map[uint64]struct{})
	}
	d[key][digest] = struct{}{}
}

func canonicalIP(ip string) string {
	ip = strings.TrimSpace(ip)
	if addr, err := netip.ParseAddr(ip); err == nil {
		return addr.Unmap().String()
	}
	return ip
}

// removePath drops a departed path's state. The caller must hold p.stateMutex.
func (p *Provider) removePath(path string, changes *integration.ConfigChanges) {
	for _, configs := range p.activeByPath[path] {
		changes.Unschedule = append(changes.Unschedule, configs...)
	}
	delete(p.activeByPath, path)
	delete(p.devicesByPath, path)
	delete(p.snapshotByPath, path)
	delete(p.configErrors, path)
}

func (p *Provider) sendChanges(changes integration.ConfigChanges) {
	if changes.IsEmpty() {
		return
	}

	p.stateMutex.RLock()
	defer p.stateMutex.RUnlock()
	if p.closed {
		return
	}
	select {
	case p.configChanges <- changes:
	case <-p.shutdownCh:
	}
}

func sameConfigs(a, b []integration.Config) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Name != b[i].Name ||
			a[i].Source != b[i].Source ||
			a[i].FastDigest() != b[i].FastDigest() {
			return false
		}
	}
	return true
}

type documentKeys map[string]json.RawMessage

func (d documentKeys) String() string {
	present := make([]string, 0, len(d))
	for key := range d {
		present = append(present, key)
	}
	sort.Strings(present)
	return strings.Join(present, ", ")
}
