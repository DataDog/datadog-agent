// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

package configstreamconsumerimpl

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"reflect"
	"slices"
	"strings"

	yaml "go.yaml.in/yaml/v3"

	log "github.com/DataDog/datadog-agent/comp/core/log/def"
	pkgconfigmodel "github.com/DataDog/datadog-agent/pkg/config/model"
	"github.com/DataDog/datadog-agent/pkg/configstreambootstrap"
	pb "github.com/DataDog/datadog-agent/pkg/proto/pbgo/core"
)

// streamedSetting is a core Agent setting as streamed: its merged value and winning source.
type streamedSetting struct {
	value  any
	source pkgconfigmodel.Source
}

const (
	// localOnlyDiff is a setting the core Agent leaves at its default: it can likely move to the core Agent.
	localOnlyDiff = "local_only"
	// conflictDiff is a setting both set, to different values.
	conflictDiff = "conflict"
)

// shadowDiff is a setting this process runs on with another value than the core Agent's.
type shadowDiff struct {
	kind        string
	localSource pkgconfigmodel.Source
	// origin is the env var or source the local value comes from, for the warning.
	origin string
}

// isDefaultSource reports whether a value set at source is no one's choice.
func isDefaultSource(source pkgconfigmodel.Source) bool {
	switch source {
	case "", pkgconfigmodel.SourceDefault, pkgconfigmodel.SourceSchema, pkgconfigmodel.SourceUnknown:
		return true
	}
	return false
}

// applyShadowSnapshot replaces the shadow copy of the core Agent's settings.
func (c *consumer) applyShadowSnapshot(snapshot *pb.ConfigSnapshot) {
	streamed := make(map[string]streamedSetting, len(snapshot.Settings))
	for _, setting := range snapshot.Settings {
		streamed[setting.Key] = streamedSetting{value: pbValueToGo(setting.Value), source: pkgconfigmodel.Source(setting.Source)}
	}
	c.shadowStreamed = streamed
}

// applyShadowUpdate applies one update to the shadow copy; an unset with no source removes the key.
func (c *consumer) applyShadowUpdate(update *pb.ConfigUpdate) {
	if c.shadowStreamed == nil {
		c.shadowStreamed = make(map[string]streamedSetting)
	}
	key := update.Setting.Key
	if update.Setting.UnsetSource != "" && update.Setting.Source == "" {
		delete(c.shadowStreamed, key)
		return
	}
	c.shadowStreamed[key] = streamedSetting{value: pbValueToGo(update.Setting.Value), source: pkgconfigmodel.Source(update.Setting.Source)}
}

// keysAffectedBy lists key and the base key of any namespaced override it feeds.
func (c *consumer) keysAffectedBy(key string) []string {
	keys := []string{key}
	for _, o := range overridesByClient[c.params.ClientName] {
		if o.namespacedKey == key {
			keys = append(keys, o.baseKey)
		}
	}
	return keys
}

// expectedStreamed is the setting this process would run key on under streaming.
func (c *consumer) expectedStreamed(key string) streamedSetting {
	base := c.shadowStreamed[key]
	for _, o := range overridesByClient[c.params.ClientName] {
		// system-probe's override targets a config object that isn't compared here.
		if o.baseKey != key || o.target != streamedTarget {
			continue
		}
		// A base value from above SourceAgentRuntime outranks the override.
		if base.source.IsGreaterThan(pkgconfigmodel.SourceAgentRuntime) {
			break
		}
		if namespaced := c.shadowStreamed[o.namespacedKey]; namespaced.value != nil && namespaced.value != "" {
			return namespaced
		}
	}
	return base
}

// compareShadow reports the settings this process sets to another value than the core Agent's,
// rechecking keys (every setting when nil). Names only, never values: some are credentials.
func (c *consumer) compareShadow(keys []string) {
	local := configstreambootstrap.Config()
	diffs := make(map[string]shadowDiff, len(c.reportedShadowDiffs))
	if keys == nil {
		settings, _ := local.AllFlattenedSettingsWithSequenceID()
		keys = slices.Collect(maps.Keys(settings))
	} else {
		maps.Copy(diffs, c.reportedShadowDiffs)
	}
	envVars := localEnvVars(local)
	for _, key := range keys {
		delete(diffs, key)
		if _, bootstrap := configstreambootstrap.BootstrapKeys[key]; bootstrap {
			continue
		}
		if c.setByLocalFile(key) {
			continue
		}
		source := local.GetSource(key)
		// The process overrides an agent-runtime value whatever is streamed.
		if isDefaultSource(source) || source == pkgconfigmodel.SourceAgentRuntime {
			continue
		}
		streamed := c.expectedStreamed(key)
		if equalSettingValues(local.Get(key), streamed.value) {
			continue
		}
		diff := shadowDiff{kind: conflictDiff, localSource: source, origin: string(source)}
		// An empty core value, such as the proxy loader writes, is no one's choice either.
		if isDefaultSource(streamed.source) || isEmptySettingValue(streamed.value) {
			diff.kind = localOnlyDiff
		}
		if source == pkgconfigmodel.SourceSecret {
			diff.origin = string(handleSource(local, key))
		}
		if envVar, ok := envVars[key]; ok && fromLocalEnv(local, key, source) {
			diff.origin = envVar
		}
		diffs[key] = diff
	}

	installMethod := c.installMethod()
	newlyDiffering := map[string][]string{}
	for key, diff := range diffs {
		if reported, ok := c.reportedShadowDiffs[key]; ok && reported == diff {
			continue
		}
		c.shadowDiffMetric.Set(1, key, diff.kind, string(diff.localSource), installMethod)
		newlyDiffering[diff.kind] = append(newlyDiffering[diff.kind], key)
	}
	for key, reported := range c.reportedShadowDiffs {
		if still, ok := diffs[key]; !ok || still != reported {
			c.shadowDiffMetric.Delete(key, reported.kind, string(reported.localSource), installMethod)
		}
	}
	c.reportedShadowDiffs = diffs

	origins := make(map[string]string, len(diffs))
	for key, diff := range diffs {
		origins[key] = diff.origin
	}
	if keys := newlyDiffering[localOnlyDiff]; len(keys) > 0 {
		c.log.Warnf("configstreamconsumer[%s]: these settings are set on this process but left at their default on the core Agent, which config streaming would apply instead; set them on the core Agent: %s",
			c.params.ClientName, strings.Join(configstreambootstrap.DescribeByEnvVar(keys, origins), ", "))
	}
	if keys := newlyDiffering[conflictDiff]; len(keys) > 0 {
		c.log.Warnf("configstreamconsumer[%s]: these settings are set to different values on this process and on the core Agent, whose value config streaming would apply: %s",
			c.params.ClientName, strings.Join(configstreambootstrap.DescribeByEnvVar(keys, origins), ", "))
	}
}

// readLocalConfigFiles parses each readable file into a YAML tree.
func readLocalConfigFiles(paths []string, logger log.Component) []map[string]any {
	trees := make([]map[string]any, 0, len(paths))
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var tree map[string]any
		if err := yaml.Unmarshal(data, &tree); err != nil {
			logger.Debugf("configstreamconsumer: not excluding the settings of %s: %v", path, err)
			continue
		}
		trees = append(trees, tree)
	}
	return trees
}

// setByLocalFile reports whether one of Params.LocalConfigFiles sets key, which streaming would keep.
func (c *consumer) setByLocalFile(key string) bool {
	for _, tree := range c.localFileSettings {
		node := any(tree)
		found := true
		for _, part := range strings.Split(key, ".") {
			m, ok := node.(map[string]any)
			if !ok {
				found = false
				break
			}
			if node, ok = m[part]; !ok {
				found = false
				break
			}
		}
		if found {
			return true
		}
	}
	return false
}

// proxyEnvVars set each proxy setting outside the env layer, at SourceConfigPostInit; in precedence order.
var proxyEnvVars = map[string][]string{
	"proxy.http":     {"DD_PROXY_HTTP", "HTTP_PROXY", "http_proxy"},
	"proxy.https":    {"DD_PROXY_HTTPS", "HTTPS_PROXY", "https_proxy"},
	"proxy.no_proxy": {"DD_PROXY_NO_PROXY", "NO_PROXY", "no_proxy"},
}

// localEnvVars returns, by setting, the env var on this process that supplied its value.
func localEnvVars(cfg pkgconfigmodel.Reader) map[string]string {
	byKey := make(map[string]string)
	if control, ok := cfg.(pkgconfigmodel.EnvVarControl); ok {
		byKey = configstreambootstrap.SuppliedEnvVars(control.EnvVarSettings())
	}
	for key, envVars := range proxyEnvVars {
		for _, envVar := range envVars {
			if _, set := os.LookupEnv(envVar); set {
				byKey[key] = envVar
				break
			}
		}
	}
	return byKey
}

// fromLocalEnv reports whether key's local value, set at source, comes from its env var.
func fromLocalEnv(cfg pkgconfigmodel.Reader, key string, source pkgconfigmodel.Source) bool {
	switch source {
	case pkgconfigmodel.SourceEnvVar:
		return true
	case pkgconfigmodel.SourceSecret:
		// The resolved handle may come from a layer masking the env var, such as a fleet policy.
		return handleSource(cfg, key) == pkgconfigmodel.SourceEnvVar
	case pkgconfigmodel.SourceConfigPostInit:
		_, proxy := proxyEnvVars[key]
		return proxy
	}
	return false
}

// handleSource returns the highest layer below the secrets backend that holds a value for key.
func handleSource(cfg pkgconfigmodel.Reader, key string) pkgconfigmodel.Source {
	handle := pkgconfigmodel.SourceUnknown
	for _, layer := range cfg.GetAllSources(key) {
		if layer.Value != nil && pkgconfigmodel.SourceSecret.IsGreaterThan(layer.Source) {
			handle = layer.Source
		}
	}
	return handle
}

// equalSettingValues compares a local value with a streamed one, normalized by a JSON round trip.
func equalSettingValues(local, streamed any) bool {
	normalized, err := normalizeSettingValue(local)
	if err != nil {
		return false
	}
	if isEmptySettingValue(normalized) && isEmptySettingValue(streamed) {
		return true
	}
	return reflect.DeepEqual(normalized, streamed)
}

func normalizeSettingValue(value any) (any, error) {
	data, err := json.Marshal(stringKeyedMaps(value))
	if err != nil {
		return nil, fmt.Errorf("normalize setting value: %w", err)
	}
	var normalized any
	if err := json.Unmarshal(data, &normalized); err != nil {
		return nil, fmt.Errorf("normalize setting value: %w", err)
	}
	return normalized, nil
}

// stringKeyedMaps converts YAML's map[interface{}]interface{}, which encoding/json rejects.
func stringKeyedMaps(value any) any {
	switch v := value.(type) {
	case map[interface{}]interface{}:
		out := make(map[string]any, len(v))
		for k, item := range v {
			out[fmt.Sprint(k)] = stringKeyedMaps(item)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(v))
		for k, item := range v {
			out[k] = stringKeyedMaps(item)
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = stringKeyedMaps(item)
		}
		return out
	default:
		return value
	}
}

// isEmptySettingValue treats nil, "" and empty collections alike, as nil settings aren't streamed.
func isEmptySettingValue(value any) bool {
	switch v := value.(type) {
	case nil:
		return true
	case string:
		return v == ""
	case []any:
		return len(v) == 0
	case map[string]any:
		return len(v) == 0
	}
	return false
}
