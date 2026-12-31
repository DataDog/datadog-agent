// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package initialize

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"

	"github.com/DataDog/datadog-agent/pkg/config/create"
	pkgconfigmodel "github.com/DataDog/datadog-agent/pkg/config/model"
)

func newTestConf(_ *testing.T) pkgconfigmodel.BuildableConfig {
	cfg := create.NewConfig("test")
	cfg.SetTestOnlyDynamicSchema(true)
	RegisterDefaults(cfg)
	return cfg
}

var testExampleConf = []byte(`
secret_backend_command: some command
additional_endpoints:
  https://url1.com:
    - first
    - second
  https://url2.eu:
    - third
process_config:
  additional_endpoints:
    https://url1.com:
      - fourth
      - fifth
    https://url2.eu:
      - sixth
`)

var testSimpleConf = []byte(`secret_backend_command: some command
secret_backend_arguments:
- ENC[pass1]
`)

func TestConfigAssignAtPath(t *testing.T) {

	config := newTestConf(t)
	config.SetInTest("use_proxy_for_cloud_metadata", true)

	configPath := filepath.Join(t.TempDir(), "datadog.yaml")
	require.NoError(t, os.WriteFile(configPath, testExampleConf, 0o600))
	config.SetConfigFile(configPath)

	err := config.ReadInConfig()
	require.NoError(t, err)

	err = configAssignAtPath(config, []string{"secret_backend_command"}, "different")
	require.NoError(t, err)

	err = configAssignAtPath(config, []string{"additional_endpoints", "https://url1.com", "1"}, "changed")
	require.NoError(t, err)

	err = configAssignAtPath(config, []string{"process_config", "additional_endpoints", "https://url2.eu", "0"}, "modified")
	require.NoError(t, err)

	expectedYaml := `additional_endpoints:
    https://url1.com:
        - first
        - changed
    https://url2.eu:
        - third
process_config:
    additional_endpoints:
        https://url1.com:
            - fourth
            - fifth
        https://url2.eu:
            - modified
secret_backend_command: different
use_proxy_for_cloud_metadata: true
`
	yamlConf, err := yaml.Marshal(config.AllSettingsWithoutDefault())
	require.NoError(t, err)
	yamlText := string(yamlConf)
	assert.Equal(t, expectedYaml, yamlText)

	err = configAssignAtPath(config, []string{"0"}, "invalid")
	assert.Error(t, err)
	assert.Equal(t, err.Error(), "unknown config setting '[0]'")

	err = configAssignAtPath(config, []string{"additional_endpoints", "https://url1.com", "5"}, "invalid")
	assert.Error(t, err)
	assert.Equal(t, err.Error(), "index out of range 5 >= 2")
}

func TestConfigAssignAtPathForIntMapKeys(t *testing.T) {

	// Even if a map is using keys that looks like stringified ints, calling
	// configAssignAtPath will still work correctly
	testIntKeysConf := []byte(`
additional_endpoints:
  0: apple
  1: banana
  2: carrot
`)
	config := newTestConf(t)
	config.SetInTest("use_proxy_for_cloud_metadata", true)
	configPath := filepath.Join(t.TempDir(), "datadog.yaml")
	require.NoError(t, os.WriteFile(configPath, testIntKeysConf, 0o600))
	config.SetConfigFile(configPath)

	err := config.ReadInConfig()
	require.NoError(t, err)

	err = configAssignAtPath(config, []string{"additional_endpoints", "2"}, "cherry")
	require.NoError(t, err)

	assert.Equal(t,
		map[string][]string{"0": {"apple"}, "1": {"banana"}, "2": {"cherry"}},
		config.GetStringMapStringSlice("additional_endpoints"),
	)
}

func TestConfigAssignAtPathSimple(t *testing.T) {

	config := newTestConf(t)
	config.SetInTest("use_proxy_for_cloud_metadata", true)
	configPath := filepath.Join(t.TempDir(), "datadog.yaml")
	require.NoError(t, os.WriteFile(configPath, testSimpleConf, 0o600))
	config.SetConfigFile(configPath)

	err := config.ReadInConfig()
	require.NoError(t, err)

	err = configAssignAtPath(config, []string{"secret_backend_arguments", "0"}, "password1")
	require.NoError(t, err)

	expectedYaml := `secret_backend_arguments:
    - password1
secret_backend_command: some command
use_proxy_for_cloud_metadata: true
`
	yamlConf, err := yaml.Marshal(config.AllSettingsWithoutDefault())
	require.NoError(t, err)
	yamlText := string(yamlConf)
	assert.Equal(t, expectedYaml, yamlText)
}

func TestConfigAssignAtPathStringMap(t *testing.T) {
	testStringMapConf := []byte(`
kubernetes_node_labels_as_tags:
  label.one: ENC[tag1]
  label.two: ENC[tag2]
`)
	config := newTestConf(t)
	configPath := filepath.Join(t.TempDir(), "datadog.yaml")
	require.NoError(t, os.WriteFile(configPath, testStringMapConf, 0o600))
	config.SetConfigFile(configPath)

	err := config.ReadInConfig()
	require.NoError(t, err)

	err = configAssignAtPath(config, []string{"kubernetes_node_labels_as_tags", "label.one"}, "first")
	require.NoError(t, err)
	err = configAssignAtPath(config, []string{"kubernetes_node_labels_as_tags", "label.two"}, "second")
	require.NoError(t, err)

	assert.Equal(t,
		map[string]string{"label.one": "first", "label.two": "second"},
		config.GetStringMapString("kubernetes_node_labels_as_tags"),
	)
}

func TestConfigAssignAtPathWorksWithGet(t *testing.T) {
	config := newTestConf(t)
	configPath := filepath.Join(t.TempDir(), "datadog.yaml")
	require.NoError(t, os.WriteFile(configPath, testExampleConf, 0o600))
	config.SetConfigFile(configPath)

	err := config.ReadInConfig()
	require.NoError(t, err)

	err = configAssignAtPath(config, []string{"secret_backend_command"}, "different")
	require.NoError(t, err)

	err = configAssignAtPath(config, []string{"additional_endpoints", "https://url1.com", "1"}, "changed")
	require.NoError(t, err)

	err = configAssignAtPath(config, []string{"process_config", "additional_endpoints", "https://url2.eu", "0"}, "modified")
	require.NoError(t, err)

	require.Equal(t, "different", config.Get("secret_backend_command"))

	assert.Equal(t,
		map[string][]string{
			"https://url1.com": {"first", "changed"},
			"https://url2.eu":  {"third"},
		},
		config.Get("additional_endpoints"))
	assert.Equal(t,
		map[string][]string{
			"https://url1.com": {"fourth", "fifth"},
			"https://url2.eu":  {"modified"},
		},
		config.Get("process_config.additional_endpoints"))
}
