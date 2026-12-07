// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package autodiscoveryimpl

import "github.com/DataDog/datadog-agent/comp/core/autodiscovery/integration"

const oracleCheckName = "oracle"

type providerConfigKey struct {
	digest uint64
	source string
}

// Oracle source membership includes the source because FastDigest omits it.
func oracleConfigKey(config integration.Config) providerConfigKey {
	return providerConfigKey{digest: config.FastDigest(), source: config.Source}
}

type providerConfigOwnerKey struct {
	poller *configPoller
	config providerConfigKey
}

type preparedProviderConfig struct {
	key    providerConfigKey
	config integration.Config
}

type ownedProviderConfig struct {
	original  integration.Config
	effective []integration.Config
	replaced  bool
}

type providerConfigReference struct {
	config integration.Config
	count  int
}

// providerConfigState is protected by the config manager's mutation lock.
type providerConfigState struct {
	ownerIDs  map[providerConfigOwnerKey]uint64
	owners    map[uint64]ownedProviderConfig
	effective map[string]providerConfigReference
	scheduled map[string]int
	revision  chan struct{}
	nextID    uint64
}

func newProviderConfigState() providerConfigState {
	return providerConfigState{
		ownerIDs:  make(map[providerConfigOwnerKey]uint64),
		owners:    make(map[uint64]ownedProviderConfig),
		effective: make(map[string]providerConfigReference),
		scheduled: make(map[string]int),
		revision:  make(chan struct{}),
	}
}

func (cm *reconcilingConfigManager) getProviderConfigs(name string) (map[uint64]integration.Config, <-chan struct{}) {
	if name != oracleCheckName {
		return nil, nil
	}

	cm.m.Lock()
	defer cm.m.Unlock()

	s := &cm.oracleConfigs
	configs := make(map[uint64]integration.Config, len(s.owners))
	for id, owner := range s.owners {
		configs[id] = owner.original
	}
	return configs, s.revision
}

func (cm *reconcilingConfigManager) applyProviderConfigReplacements(name string, revision <-chan struct{}, replacements map[uint64][]integration.Config) bool {
	if name != oracleCheckName {
		return false
	}

	cm.m.Lock()
	defer cm.m.Unlock()

	s := &cm.oracleConfigs
	if revision != s.revision {
		return false
	}
	for id, configs := range replacements {
		if _, found := s.owners[id]; !found {
			return false
		}
		for _, config := range configs {
			if config.Name != name {
				return false
			}
		}
	}

	delta := make(map[string]providerConfigReference)
	for id, owner := range s.owners {
		configs, replaced := replacements[id]
		if !replaced && !owner.replaced {
			continue
		}
		if !replaced {
			configs = []integration.Config{owner.original}
		}
		updateProviderConfigReferences(delta, owner.effective, -1)
		owner.replaced = replaced
		owner.effective = append([]integration.Config(nil), configs...)
		updateProviderConfigReferences(delta, owner.effective, 1)
		s.owners[id] = owner
	}
	cm.applyProviderConfigDelta(delta)
	return true
}

func (cm *reconcilingConfigManager) processProviderConfigChanges(cp *configPoller, removed []integration.Config, added []preparedProviderConfig) {
	cm.m.Lock()
	defer cm.m.Unlock()

	s := &cm.oracleConfigs
	delta := make(map[string]providerConfigReference)
	changed := false
	for _, config := range removed {
		key := providerConfigOwnerKey{cp, oracleConfigKey(config)}
		changed = s.removeOwner(key, delta) || changed
	}
	for _, config := range added {
		key := providerConfigOwnerKey{cp, config.key}
		if _, found := s.ownerIDs[key]; found {
			continue
		}
		s.nextID++
		s.ownerIDs[key] = s.nextID
		s.owners[s.nextID] = ownedProviderConfig{
			original:  config.config,
			effective: []integration.Config{config.config},
		}
		updateProviderConfigReferences(delta, []integration.Config{config.config}, 1)
		changed = true
	}
	if changed {
		cm.applyProviderConfigDelta(delta)
		close(s.revision)
		s.revision = make(chan struct{})
	}
}

func (cm *reconcilingConfigManager) removeProviderConfigs(cp *configPoller) {
	cm.m.Lock()
	defer cm.m.Unlock()

	s := &cm.oracleConfigs
	delta := make(map[string]providerConfigReference)
	changed := false
	for key := range s.ownerIDs {
		if key.poller == cp {
			changed = s.removeOwner(key, delta) || changed
		}
	}
	if changed {
		cm.applyProviderConfigDelta(delta)
		close(s.revision)
		s.revision = make(chan struct{})
	}
}

func (s *providerConfigState) removeOwner(key providerConfigOwnerKey, delta map[string]providerConfigReference) bool {
	id, found := s.ownerIDs[key]
	if !found {
		return false
	}
	updateProviderConfigReferences(delta, s.owners[id].effective, -1)
	delete(s.owners, id)
	delete(s.ownerIDs, key)
	return true
}

func updateProviderConfigReferences(delta map[string]providerConfigReference, configs []integration.Config, count int) {
	for _, config := range configs {
		digest := config.Digest()
		ref := delta[digest]
		ref.count += count
		if count > 0 {
			ref.config = config
		}
		delta[digest] = ref
	}
}

func (cm *reconcilingConfigManager) applyProviderConfigDelta(delta map[string]providerConfigReference) {
	s := &cm.oracleConfigs
	var changes integration.ConfigChanges
	for digest, change := range delta {
		if change.count == 0 {
			continue
		}
		ref := s.effective[digest]
		if ref.count == 0 {
			ref.config = change.config
			changes.ScheduleConfig(ref.config)
		}
		ref.count += change.count
		if ref.count == 0 {
			delete(s.effective, digest)
			changes.UnscheduleConfig(ref.config)
		} else {
			s.effective[digest] = ref
		}
	}
	if len(changes.Unschedule) > 0 {
		cm.processDelConfigsLocked(changes.Unschedule)
	}
	for _, config := range changes.Schedule {
		cm.processNewConfigLocked(config)
	}
}

func (cm *reconcilingConfigManager) refreshOracleConfig(origin string) {
	cm.m.Lock()
	defer cm.m.Unlock()

	config, found := cm.activeConfigs[origin]
	if found && config.Name == oracleCheckName {
		cm.processDelConfigsLocked([]integration.Config{config})
		cm.processNewConfigLocked(config)
	}
}
