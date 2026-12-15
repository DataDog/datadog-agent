// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

package configstreamconsumerimpl

import (
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"

	pkgconfigmodel "github.com/DataDog/datadog-agent/pkg/config/model"
	"github.com/DataDog/datadog-agent/pkg/configstreambootstrap"
	pb "github.com/DataDog/datadog-agent/pkg/proto/pbgo/core"
)

// applyShadowSnapshot replaces the shadow copy of the core Agent's settings.
func (c *consumer) applyShadowSnapshot(snapshot *pb.ConfigSnapshot) {
	streamed := make(map[string]any, len(snapshot.Settings))
	for _, setting := range snapshot.Settings {
		streamed[setting.Key] = pbValueToGo(setting.Value)
	}
	c.shadowStreamed = streamed
}

// applyShadowUpdate applies one update to the shadow copy; an unset with no source removes the key.
func (c *consumer) applyShadowUpdate(update *pb.ConfigUpdate) {
	if c.shadowStreamed == nil {
		c.shadowStreamed = make(map[string]any)
	}
	key := update.Setting.Key
	if update.Setting.UnsetSource != "" && update.Setting.Source == "" {
		delete(c.shadowStreamed, key)
		return
	}
	c.shadowStreamed[key] = pbValueToGo(update.Setting.Value)
}

// compareShadow rechecks keys (every setting when nil), reporting each one this process sets, other than by
// agent-runtime or an additional config file, to another value than the core Agent's. Names and sources only, never
// values: some are credentials.
func (c *consumer) compareShadow(keys []string) {
	local := configstreambootstrap.Config()
	if keys == nil {
		keys = local.AllKeysLowercased()
	}
	if c.reportedShadowDiffs == nil {
		c.reportedShadowDiffs = make(map[string]pkgconfigmodel.Source)
	}
	var newlyDiffering []string
	for _, key := range keys {
		source := local.GetSource(key)
		// Streaming keeps both: the process overrides an agent-runtime value, and merges additional files on top.
		kept := source == pkgconfigmodel.SourceAgentRuntime || source == pkgconfigmodel.SourceAdditionalConfigFile
		differs := source.IsGreaterThan(pkgconfigmodel.SourceUnknown) && !kept && !equalSettingValues(local.Get(key), c.shadowStreamed[key])

		reported, wasReported := c.reportedShadowDiffs[key]
		if wasReported && (!differs || reported != source) {
			c.shadowDiffMetric.Delete(key, string(reported), unknownInstallMethod, unknownInstallMethod)
			delete(c.reportedShadowDiffs, key)
		}
		if differs && (!wasReported || reported != source) {
			c.shadowDiffMetric.Set(1, key, string(source), unknownInstallMethod, unknownInstallMethod)
			c.reportedShadowDiffs[key] = source
			newlyDiffering = append(newlyDiffering, fmt.Sprintf("%s (%s)", key, source))
		}
	}

	if len(newlyDiffering) > 0 {
		slices.Sort(newlyDiffering)
		c.log.Warnf("configstreamconsumer[%s]: these settings are set to different values on this process and on the core Agent, whose value config streaming would apply: %s",
			c.params.ClientName, strings.Join(newlyDiffering, ", "))
	}
}

// equalSettingValues compares a local value with a streamed one, normalized by a JSON round trip.
func equalSettingValues(local, streamed any) bool {
	normalized, err := normalizeSettingValue(local)
	if err != nil {
		return false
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
