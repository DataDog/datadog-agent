// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package agentmetadata

import (
	"errors"
	"fmt"
	"sort"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"

	"github.com/DataDog/datadog-agent/comp/core/config"
	hostnamemock "github.com/DataDog/datadog-agent/comp/core/hostname/hostnameinterface/mock"
	logmock "github.com/DataDog/datadog-agent/comp/core/log/mock"
	pkgconfigmodel "github.com/DataDog/datadog-agent/pkg/config/model"
	"github.com/DataDog/datadog-agent/pkg/util/flavor"
	"github.com/DataDog/datadog-agent/pkg/util/installinfo"
	"github.com/DataDog/datadog-agent/pkg/util/scrubber"
	"github.com/DataDog/datadog-agent/pkg/version"
)

func newTestData(t *testing.T) *Data {
	hostname, _ := hostnamemock.NewMock("data-hostname")
	d := NewData(config.NewMock(t), logmock.New(t), hostname)
	d.Init()
	return d
}

func TestNewDataCollectsNothingBeforeInit(t *testing.T) {
	hostname, _ := hostnamemock.NewMock("data-hostname")
	d := NewData(config.NewMock(t), logmock.New(t), hostname)
	assert.Empty(t, d.Get())
	d.Init()
	assert.Equal(t, version.AgentVersion, d.Get()["agent_version"])
}

func TestSet(t *testing.T) {
	d := newTestData(t)

	assert.True(t, d.Set("test", 1234))
	assert.False(t, d.Set("test", 1234))
	assert.True(t, d.Set("test", 4321))
}

func TestDelete(t *testing.T) {
	d := newTestData(t)
	d.Set("test", 1234)

	d.Delete("test")
	assert.NotContains(t, d.Get(), "test")
	d.Delete("missing")
}

func TestGet(t *testing.T) {
	d := newTestData(t)
	d.Set("test", 1234)

	data := d.Get()
	assert.Equal(t, 1234, data["test"])

	data["test"] = 4321
	assert.Equal(t, 1234, d.Get()["test"])
}

// TestDataConcurrentAccess pins the internal locking: Set, Get, and GetPayload
// are safe to call concurrently without external serialization.
func TestDataConcurrentAccess(t *testing.T) {
	hostname, _ := hostnamemock.NewMock("data-hostname")
	d := NewData(config.NewMockWithOverrides(t, map[string]any{
		"inventories_configuration_enabled": false,
	}), logmock.New(t), hostname)
	d.Init()

	const writers = 4
	const readers = 2
	const iterations = 100

	var wg sync.WaitGroup
	for g := 0; g < writers; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < iterations; i++ {
				d.Set(fmt.Sprintf("writer-%d", g), i)
			}
		}(g)
	}
	for g := 0; g < readers; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < iterations; i++ {
				_ = d.Get()["writer-0"]
				payload := d.GetPayload(map[string]interface{}{"reader": g}, "uuid")
				_ = payload.Metadata["writer-0"]
			}
		}(g)
	}
	wg.Wait()

	for g := 0; g < writers; g++ {
		assert.Equal(t, iterations-1, d.Get()[fmt.Sprintf("writer-%d", g)])
	}
}

func TestDataGetPayloadOverlaysFieldsWithoutMutatingBase(t *testing.T) {
	d := newTestData(t)

	overlaid := d.GetPayload(map[string]interface{}{"overlay": "value", "flavor": "overridden"}, "first-id")
	assert.Equal(t, "first-id", overlaid.UUID)
	assert.Equal(t, "data-hostname", overlaid.Hostname)
	assert.Equal(t, "value", overlaid.Metadata["overlay"])
	assert.Equal(t, "overridden", overlaid.Metadata["flavor"])

	base := d.GetPayload(nil, "second-id")
	assert.Equal(t, "second-id", base.UUID)
	assert.NotContains(t, base.Metadata, "overlay")
	assert.Equal(t, flavor.GetFlavor(), base.Metadata["flavor"])
	assert.Equal(t, "value", overlaid.Metadata["overlay"])
}

func TestDataGetPayloadContainsFullAgentBaseFields(t *testing.T) {
	d := newTestData(t)

	payload := d.GetPayload(nil, "id")
	assert.Equal(t, version.AgentVersion, payload.Metadata["agent_version"])
	assert.Equal(t, version.AgentPackageVersion, payload.Metadata["package_version"])
	assert.Equal(t, d.conf.StartTime().UnixMilli(), payload.Metadata["agent_startup_time_ms"])
	assert.Equal(t, flavor.GetFlavor(), payload.Metadata["flavor"])
	assert.Equal(t, "full", payload.Metadata["infrastructure_mode"])
	for _, key := range []string{"install_method_tool", "install_method_tool_version", "install_method_installer_version"} {
		assert.Contains(t, payload.Metadata, key)
	}
}

func TestDataInitErrorInstallInfo(t *testing.T) {
	defer func() { installinfoGet = installinfo.Get }()
	installinfoGet = func(pkgconfigmodel.Reader) (*installinfo.InstallInfo, error) {
		return nil, errors.New("some error")
	}

	d := newTestData(t)
	assert.Equal(t, "undefined", d.data["install_method_tool"])
	assert.Equal(t, "", d.data["install_method_tool_version"])
	assert.Equal(t, "", d.data["install_method_installer_version"])

	installinfoGet = func(pkgconfigmodel.Reader) (*installinfo.InstallInfo, error) {
		return &installinfo.InstallInfo{
			Tool:             "test_tool",
			ToolVersion:      "1.2.3",
			InstallerVersion: "4.5.6",
		}, nil
	}

	d.Init()
	assert.Equal(t, "test_tool", d.data["install_method_tool"])
	assert.Equal(t, "1.2.3", d.data["install_method_tool_version"])
	assert.Equal(t, "4.5.6", d.data["install_method_installer_version"])
}

func TestDataGetPayloadScrubsKeysStrippedAtRuntime(t *testing.T) {
	const secret = "stripped-at-runtime-value"
	hostname, _ := hostnamemock.NewMock("data-hostname")
	d := NewData(config.NewMockWithOverrides(t, map[string]any{
		"inventories_configuration_enabled": true,
		"cluster_name":                      secret,
	}), logmock.New(t), hostname)
	d.GetPayload(nil, "id")

	scrubber.AddStrippedKeys([]string{"cluster_name"})

	payload := d.GetPayload(nil, "id")
	assert.NotContains(t, payload.Metadata["full_configuration"], secret)
}

func TestDataGetConfigs(t *testing.T) {
	hostname, _ := hostnamemock.NewMock("data-hostname")
	d := NewData(config.NewMockWithOverrides(t, map[string]any{
		"inventories_configuration_enabled": true,
	}), logmock.New(t), hostname)
	d.Init()

	data := make(map[string]interface{})
	d.getConfigs(data)

	keys := []string{}
	for k := range data {
		keys = append(keys, k)
	}

	sort.Strings(keys)
	expected := []string{
		"provided_configuration",
		"full_configuration",
		"file_configuration",
		"environment_variable_configuration",
		"agent_runtime_configuration",
		"fleet_policies_configuration",
		"remote_configuration",
		"cli_configuration",
		"source_local_configuration",
	}
	sort.Strings(expected)

	assert.Equal(t, expected, keys)
}

func TestDataGetConfigsFullConfigurationSetting(t *testing.T) {
	build := func(t *testing.T, overrides map[string]any) *Data {
		hostname, _ := hostnamemock.NewMock("data-hostname")
		return NewData(config.NewMockWithOverrides(t, overrides), logmock.New(t), hostname)
	}

	t.Run("setting on by default", func(t *testing.T) {
		d := build(t, map[string]any{"inventories_configuration_enabled": true})
		data := make(map[string]interface{})
		d.getConfigs(data)
		assert.Contains(t, data, "full_configuration")
	})

	t.Run("setting off", func(t *testing.T) {
		d := build(t, map[string]any{
			"inventories_configuration_enabled":      true,
			"inventories_full_configuration_enabled": false,
		})
		data := make(map[string]interface{})
		d.getConfigs(data)
		assert.NotContains(t, data, "full_configuration")
		for _, k := range []string{
			"provided_configuration",
			"file_configuration",
			"environment_variable_configuration",
			"agent_runtime_configuration",
			"fleet_policies_configuration",
			"remote_configuration",
			"cli_configuration",
			"source_local_configuration",
		} {
			assert.Contains(t, data, k)
		}
	})

	t.Run("configuration disabled", func(t *testing.T) {
		d := build(t, map[string]any{
			"inventories_configuration_enabled":      false,
			"inventories_full_configuration_enabled": true,
		})
		data := make(map[string]interface{})
		d.getConfigs(data)
		assert.Empty(t, data)
	})
}

func TestDataGetConfigsExcludedSettings(t *testing.T) {
	t.Setenv("DD_LOGS_CONFIG_USE_HTTP", "true")
	t.Setenv("DD_LOGS_CONFIG_USE_COMPRESSION", "true")
	t.Setenv("DD_CLUSTER_NAME", "excluded-cluster")
	hostname, _ := hostnamemock.NewMock("data-hostname")
	conf := config.NewMock(t)
	conf.Set("inventories_configuration_excluded_settings", []string{"logs_config.use_http", "cluster_name"}, pkgconfigmodel.SourceFile)
	layers := map[pkgconfigmodel.Source]string{
		pkgconfigmodel.SourceFile:               "file_configuration",
		pkgconfigmodel.SourceAgentRuntime:       "agent_runtime_configuration",
		pkgconfigmodel.SourceLocalConfigProcess: "source_local_configuration",
		pkgconfigmodel.SourceRC:                 "remote_configuration",
		pkgconfigmodel.SourceFleetPolicies:      "fleet_policies_configuration",
		pkgconfigmodel.SourceCLI:                "cli_configuration",
	}
	for source := range layers {
		conf.Set("logs_config.use_http", true, source)
		conf.Set("logs_config.use_compression", true, source)
		conf.Set("cluster_name", "excluded-cluster", source)
	}

	data := make(map[string]interface{})
	NewData(conf, logmock.New(t), hostname).getConfigs(data)

	names := []string{"full_configuration", "provided_configuration", "environment_variable_configuration"}
	for _, name := range layers {
		names = append(names, name)
	}
	for _, name := range names {
		var parsed map[string]interface{}
		require.NoError(t, yaml.Unmarshal([]byte(data[name].(string)), &parsed), name)
		assert.NotContains(t, parsed, "cluster_name", name)
		require.Contains(t, parsed, "logs_config", name)
		assert.NotContains(t, parsed["logs_config"], "use_http", name)
		assert.Contains(t, parsed["logs_config"], "use_compression", name)
	}
	assert.Equal(t, "excluded-cluster", conf.GetString("cluster_name"))
}

func TestDataGetConfigsExcludedSettingsFromEnv(t *testing.T) {
	t.Setenv("DD_INVENTORIES_CONFIGURATION_EXCLUDED_SETTINGS", "cluster_name logs_config.use_http")
	hostname, _ := hostnamemock.NewMock("data-hostname")
	data := make(map[string]interface{})
	NewData(config.NewMock(t), logmock.New(t), hostname).getConfigs(data)

	var full map[string]interface{}
	require.NoError(t, yaml.Unmarshal([]byte(data["full_configuration"].(string)), &full))
	assert.NotContains(t, full, "cluster_name")
	require.Contains(t, full, "logs_config")
	assert.NotContains(t, full["logs_config"], "use_http")
}
