// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package nodetreemodel

import (
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/DataDog/datadog-agent/pkg/config/model"
	"github.com/DataDog/datadog-agent/pkg/util/log"
	"github.com/spf13/cast"
)

func (c *ntmConfig) leafAtPath(key string) *nodeImpl {
	if !c.isReady() && !c.allowDynamicSchema.Load() {
		log.Errorf("attempt to read key before config is constructed: %s", key)
		return missingLeaf
	}

	return c.leafAtPathFromNode(key, c.root)
}

// GetEnvVars gets all environment variables
func (c *ntmConfig) GetEnvVars() []string {
	c.RLock()
	defer c.RUnlock()
	vars := make([]string, 0, len(c.configEnvVars))
	for _, v := range c.configEnvVars {
		vars = append(vars, v...)
	}

	// Removing duplicate as multiple setting can use the same env var.
	// Example: "site" and "system_probe_config.internal_profiling.site" both use "DD_SITE".
	slices.Sort(vars)
	vars = slices.Compact(vars)
	return vars
}

// FilterSensitiveEnvVars returns envVars without the env vars bound to sensitive settings
func (c *ntmConfig) FilterSensitiveEnvVars(envVars []string) []string {
	c.RLock()
	defer c.RUnlock()
	var filtered []string
	for _, envVar := range envVars {
		if _, found := c.sensitiveEnvVars[strings.ToUpper(envVar)]; !found {
			filtered = append(filtered, envVar)
		}
	}
	return filtered
}

// computeSensitiveEnvVars must be called with the lock held
func (c *ntmConfig) computeSensitiveEnvVars() map[string]struct{} {
	vars := map[string]struct{}{}
	for key := range c.sensitiveKeys {
		for _, envVar := range c.configEnvVars[key] {
			vars[strings.ToUpper(envVar)] = struct{}{}
		}
	}
	return vars
}

// EnvVarSettings walks the env layer and returns each setting it provides, mapped to the env vars
// the schema binds to that setting. The layer is walked on each call rather than kept as it is built.
func (c *ntmConfig) EnvVarSettings() map[string][]string {
	c.RLock()
	defer c.RUnlock()

	settings := map[string][]string{}
	if c.envs == nil {
		return settings
	}
	var collect func(node *nodeImpl, path string)
	collect = func(node *nodeImpl, path string) {
		for _, name := range node.ChildrenKeys() {
			child, _ := node.GetChild(name)
			key := name
			if path != "" {
				key = path + "." + name
			}
			if child.IsLeafNode() {
				// The layer does not record which of the bound vars provided the value, so return all of them.
				settings[key] = slices.Clone(c.configEnvVars[key])
				continue
			}
			collect(child, key)
		}
	}
	collect(c.envs, "")
	return settings
}

func isProxyKey(key string) bool {
	return key == "fips.enabled" ||
		key == "proxy.http" ||
		key == "proxy.https" ||
		key == "proxy.no_proxy"
}

// GetProxies returns the proxy settings from the configuration
func (c *ntmConfig) GetProxies() *model.Proxy {
	c.maybeRebuild()

	c.RLock()
	p := c.proxies
	c.RUnlock()
	if p != nil {
		return p
	}

	c.Lock()
	defer c.Unlock()
	if c.proxies != nil {
		return c.proxies
	}
	if c.getBoolLocked("fips.enabled") {
		return nil
	}

	httpProxy := c.getStringLocked("proxy.http")
	httpsProxy := c.getStringLocked("proxy.https")
	noProxy := c.getStringSliceLocked("proxy.no_proxy")
	if httpProxy == "" && httpsProxy == "" && len(noProxy) == 0 {
		return nil
	}
	p = &model.Proxy{
		HTTP:    httpProxy,
		HTTPS:   httpsProxy,
		NoProxy: noProxy,
	}
	c.proxies = p
	return p
}

func (c *ntmConfig) getNodeValue(key string) interface{} {
	if !c.isReady() && !c.allowDynamicSchema.Load() {
		log.Errorf("attempt to read key before config is constructed: %s", key)
		return ""
	}

	node := c.nodeAtPathFromNode(key, c.root)

	if node.IsLeafNode() {
		return node.Get()
	}

	// When querying an InnerNode we convert it as a map[string]interface{} to mimic Viper's logic
	var converter func(node *nodeImpl) map[string]interface{}
	converter = func(node *nodeImpl) map[string]interface{} {
		res := map[string]interface{}{}
		for _, name := range node.ChildrenKeys() {
			child, _ := node.GetChild(name)

			if child.IsLeafNode() {
				res[name] = child.Get()
			} else {
				res[name] = converter(child)
			}
		}
		return res
	}

	return converter(node)
}

// Get returns a copy of the value for the given key
func (c *ntmConfig) Get(key string) interface{} {
	c.maybeRebuild()

	c.RLock()
	defer c.RUnlock()
	c.checkKnownKey(key)

	return copyIfNeeded(c.getNodeValue(key))
}

// GetAllSources returns all values for a key for each source in sorted from lower to higher priority
func (c *ntmConfig) GetAllSources(key string) []model.ValueWithSource {
	c.maybeRebuild()

	c.RLock()
	defer c.RUnlock()
	c.checkKnownKey(key)
	vals := make([]model.ValueWithSource, len(sources))
	for idx, source := range sources {
		tree, err := c.getTreeBySource(source)
		if err != nil {
			log.Errorf("unknown source '%s'", source)
			continue
		}
		vals[idx].Source = source
		vals[idx].Value = c.leafAtPathFromNode(key, tree).Get()
	}
	return vals
}

// GetString returns a string-typed value for the given key
func (c *ntmConfig) GetString(key string) string {
	c.maybeRebuild()

	c.RLock()
	defer c.RUnlock()
	return c.getStringLocked(key)
}

func (c *ntmConfig) getStringLocked(key string) string {
	c.checkKnownKey(key)
	str, err := cast.ToStringE(c.getNodeValue(key))
	if err != nil {
		log.Warnf("failed to get configuration value for key %q: %s", key, err)
	}
	return str
}

// GetBool returns a bool-typed value for the given key
func (c *ntmConfig) GetBool(key string) bool {
	c.maybeRebuild()

	c.RLock()
	defer c.RUnlock()
	return c.getBoolLocked(key)
}

func (c *ntmConfig) getBoolLocked(key string) bool {
	c.checkKnownKey(key)
	b, err := cast.ToBoolE(c.getNodeValue(key))
	if err != nil {
		log.Warnf("failed to get configuration value for key %q: %s", key, err)
	}
	return b
}

// GetInt returns an int-typed value for the given key
func (c *ntmConfig) GetInt(key string) int {
	c.maybeRebuild()

	c.RLock()
	defer c.RUnlock()
	c.checkKnownKey(key)
	val, err := cast.ToIntE(c.getNodeValue(key))
	if err != nil {
		log.Warnf("failed to get configuration value for key %q: %s", key, err)
	}
	return val
}

// GetInt32 returns an int32-typed value for the given key
func (c *ntmConfig) GetInt32(key string) int32 {
	c.maybeRebuild()

	c.RLock()
	defer c.RUnlock()
	c.checkKnownKey(key)
	val, err := cast.ToInt32E(c.getNodeValue(key))
	if err != nil {
		log.Warnf("failed to get configuration value for key %q: %s", key, err)
	}
	return int32(val)
}

// GetInt64 returns an int64-typed value for the given key
func (c *ntmConfig) GetInt64(key string) int64 {
	c.maybeRebuild()

	c.RLock()
	defer c.RUnlock()
	c.checkKnownKey(key)
	val, err := cast.ToInt64E(c.getNodeValue(key))
	if err != nil {
		log.Warnf("failed to get configuration value for key %q: %s", key, err)
	}
	return int64(val)
}

// GetFloat64 returns a float64-typed value for the given key
func (c *ntmConfig) GetFloat64(key string) float64 {
	c.maybeRebuild()

	c.RLock()
	defer c.RUnlock()
	c.checkKnownKey(key)
	val, err := cast.ToFloat64E(c.getNodeValue(key))
	if err != nil {
		log.Warnf("failed to get configuration value for key %q: %s", key, err)
	}
	return val
}

// GetFloat64 returns a float64-typed value for the given key
func (c *ntmConfig) GetFloat64Slice(key string) []float64 {
	c.maybeRebuild()

	c.RLock()
	defer c.RUnlock()
	c.checkKnownKey(key)

	list, err := cast.ToStringSliceE(c.getNodeValue(key))
	if err != nil {
		log.Warnf("failed to get configuration value for key %q: %s", key, err)
	}

	res := make([]float64, 0, len(list))
	for _, item := range list {
		nb, err := cast.ToFloat64E(item)
		if err != nil {
			log.Errorf("value '%v' from '%v' is not a float64", item, key)
			return nil
		}
		res = append(res, nb)
	}
	return res
}

// GetDuration returns a duration-typed value for the given key
func (c *ntmConfig) GetDuration(key string) time.Duration {
	c.maybeRebuild()

	c.RLock()
	defer c.RUnlock()
	c.checkKnownKey(key)
	val, err := cast.ToDurationE(c.getNodeValue(key))
	if err != nil {
		log.Warnf("failed to get configuration value for key %q: %s", key, err)
	}
	return val
}

// GetStringSlice returns a string slice value for the given key
func (c *ntmConfig) GetStringSlice(key string) []string {
	c.maybeRebuild()

	c.RLock()
	defer c.RUnlock()
	return c.getStringSliceLocked(key)
}

func (c *ntmConfig) getStringSliceLocked(key string) []string {
	c.checkKnownKey(key)
	val, err := cast.ToStringSliceE(c.getNodeValue(key))
	if err != nil {
		log.Warnf("failed to get configuration value for key %q: %s", key, err)
	}
	return slices.Clone(val)
}

// GetStringMap returns a map[string]interface value for the given key
func (c *ntmConfig) GetStringMap(key string) map[string]interface{} {
	c.maybeRebuild()

	c.RLock()
	defer c.RUnlock()
	c.checkKnownKey(key)
	val, err := cast.ToStringMapE(c.getNodeValue(key))
	if err != nil {
		log.Warnf("failed to get configuration value for key %q: %s", key, err)
	}
	return maps.Clone(val)
}

// GetStringMapString returns a map[string]string value for the given key
func (c *ntmConfig) GetStringMapString(key string) map[string]string {
	c.maybeRebuild()

	c.RLock()
	defer c.RUnlock()
	c.checkKnownKey(key)
	val, err := cast.ToStringMapStringE(c.getNodeValue(key))
	if err != nil {
		log.Warnf("failed to get configuration value for key %q: %s", key, err)
	}
	return maps.Clone(val)
}

// GetStringMapStringSlice returns a map[string][]string value for the given key
func (c *ntmConfig) GetStringMapStringSlice(key string) map[string][]string {
	c.maybeRebuild()

	c.RLock()
	defer c.RUnlock()
	c.checkKnownKey(key)
	val, err := cast.ToStringMapStringSliceE(c.getNodeValue(key))
	if err != nil {
		log.Warnf("failed to get configuration value for key %q: %s", key, err)
	}
	// We don't use maps.Clone since we also want to clone the slices
	res := map[string][]string{}
	for k, v := range val {
		res[k] = slices.Clone(v)
	}
	return res
}

// GetSizeInBytes returns the size in bytes of the filename for the given key
func (c *ntmConfig) GetSizeInBytes(key string) uint {
	return parseSizeInBytes(c.GetString(key))
}

// GetSource returns the source of the given key
func (c *ntmConfig) GetSource(key string) model.Source {
	c.maybeRebuild()

	c.RLock()
	defer c.RUnlock()
	c.checkKnownKey(key)
	leaf := c.leafAtPath(key)
	if leaf == missingLeaf {
		return model.SourceUnknown
	}
	return leaf.Source()
}
