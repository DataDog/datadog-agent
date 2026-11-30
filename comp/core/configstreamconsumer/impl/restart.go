// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

package configstreamconsumerimpl

import (
	"fmt"
	"reflect"
	"slices"
	"strings"

	pkgconfigmodel "github.com/DataDog/datadog-agent/pkg/config/model"
	"github.com/DataDog/datadog-agent/pkg/configstreambootstrap"
)

// hotReloadedKeys take effect without a restart in every remote Agent; any other setting needs one.
var hotReloadedKeys = map[string]struct{}{
	"log_level": {},
}

// hotReloadedKeysByClient take effect without a restart in the named remote Agent.
var hotReloadedKeysByClient = map[string][]string{
	"trace-agent":   {"api_key", "app_key", "apm_config.additional_endpoints"},
	"process-agent": {"api_key", "additional_endpoints"},
}

// notReloadedWhileSetByClient are not hot-reloaded while the named setting is configured.
var notReloadedWhileSetByClient = map[string]map[string]string{
	"trace-agent": {"api_key": "apm_config.api_key"},
}

// destinationKeys map hosts to API keys; only rotating the keys of the startup hosts is hot-reloaded.
var destinationKeys = map[string]struct{}{
	"additional_endpoints":            {},
	"apm_config.additional_endpoints": {},
}

// reloadedOnceSetByClient are hot-reloaded only if they had a value at startup.
var reloadedOnceSetByClient = map[string][]string{
	"trace-agent": {"app_key"},
}

// isHotReloaded reports whether key changing from its startup value to current needs no restart.
func (c *consumer) isHotReloaded(key string, startup, current any) bool {
	if _, ok := destinationKeys[key]; ok && !slices.Equal(endpointHosts(startup), endpointHosts(current)) {
		return false
	}
	if slices.Contains(reloadedOnceSetByClient[c.params.ClientName], key) && (startup == nil || startup == "") {
		return false
	}
	if blocker, ok := notReloadedWhileSetByClient[c.params.ClientName][key]; ok && configstreambootstrap.Config().IsConfigured(blocker) {
		return false
	}
	if _, ok := hotReloadedKeys[key]; ok {
		return true
	}
	if slices.Contains(hotReloadedKeysByClient[c.params.ClientName], key) {
		return true
	}
	for _, o := range overridesByClient[c.params.ClientName] {
		if o.namespacedKey == key {
			return true
		}
	}
	return false
}

func endpointHosts(endpoints any) []string {
	v := reflect.ValueOf(endpoints)
	if v.Kind() != reflect.Map {
		return nil
	}
	hosts := make([]string, 0, v.Len())
	for _, host := range v.MapKeys() {
		hosts = append(hosts, fmt.Sprint(host.Interface()))
	}
	slices.Sort(hosts)
	return hosts
}

// startupValue returns key's startup value: the previous value of its first post-startup change.
func (c *consumer) startupValue(key string, previous any) any {
	if startup, seen := c.startupValues[key]; seen {
		return startup
	}
	if c.startupValues == nil {
		c.startupValues = make(map[string]any)
	}
	c.startupValues[key] = previous
	return previous
}

func captureValues(cfg pkgconfigmodel.Reader, keys []string) map[string]any {
	values := make(map[string]any, len(keys))
	for _, key := range keys {
		values[key] = cfg.Get(key)
	}
	return values
}

// keysTouchedBy lists the keys a snapshot may change, including retracted layers and override bases.
func (c *consumer) keysTouchedBy(settingKeys []string) []string {
	keys := slices.Clone(settingKeys)
	for key := range c.streamedLayers {
		keys = append(keys, key)
	}
	for _, o := range overridesByClient[c.params.ClientName] {
		keys = append(keys, o.baseKey)
	}
	slices.Sort(keys)
	return slices.Compact(keys)
}

// trackRestartRequired reports the settings a post-startup change moved away from their startup value.
func (c *consumer) trackRestartRequired(before map[string]any) {
	cfg := configstreambootstrap.Config()
	var newlyPending []string
	for key, previous := range before {
		current := cfg.Get(key)
		startup := c.startupValue(key, previous)
		hot := c.isHotReloaded(key, startup, current)
		if _, pending := c.restartPending[key]; pending {
			if hot || reflect.DeepEqual(startup, current) {
				delete(c.restartPending, key)
				c.restartRequired.Delete(key, c.installMethod())
				c.log.Infof("configstreamconsumer[%s]: %s no longer needs a restart of %s", c.params.ClientName, key, c.params.ClientName)
			}
			continue
		}
		if hot || reflect.DeepEqual(previous, current) {
			continue
		}
		if c.restartPending == nil {
			c.restartPending = make(map[string]any)
		}
		c.restartPending[key] = startup
		c.restartRequired.Set(1, key, c.installMethod())
		newlyPending = append(newlyPending, key)
	}
	if len(newlyPending) == 0 {
		return
	}
	slices.Sort(newlyPending)
	if !c.started.Load() {
		c.log.Warnf("configstreamconsumer[%s]: these settings changed on the core Agent while %s was starting, and may only take effect once %s restarts: %s",
			c.params.ClientName, c.params.ClientName, c.params.ClientName, strings.Join(newlyPending, ", "))
		return
	}
	c.log.Warnf("configstreamconsumer[%s]: these settings changed on the core Agent after %s started, and only take effect once %s restarts: %s",
		c.params.ClientName, c.params.ClientName, c.params.ClientName, strings.Join(newlyPending, ", "))
}
