// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package providers

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v2"

	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/integration"
	workloadfilter "github.com/DataDog/datadog-agent/comp/core/workloadfilter/def"
	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	"github.com/DataDog/datadog-agent/pkg/util/scrubber"
)

func TestConfigReaderConcurrentInitialization(t *testing.T) {
	configmock.New(t)
	paths := []string{"testdata"}
	ResetReader(paths)
	expected, expectedErrors, err := ReadConfigFiles(GetAll)
	require.NoError(t, err)
	expectedFormats := ReadConfigFormats()

	readerMu.Lock()
	reader = nil
	doOnce = sync.Once{}
	readerMu.Unlock()

	var wg sync.WaitGroup
	for range 10 {
		wg.Go(func() { InitConfigFilesReader(paths) })
		wg.Go(func() {
			// A caller arriving before initialization can see an empty reader;
			// callers arriving during the initial fill must not race its publication.
			ReadConfigFormats()
			_, _, _ = ReadConfigFiles(GetAll)
		})
	}
	wg.Wait()
	actual, actualErrors, err := ReadConfigFiles(GetAll)
	require.NoError(t, err)
	require.Equal(t, expected, actual)
	require.Equal(t, expectedErrors, actualErrors)
	require.Equal(t, expectedFormats, ReadConfigFormats())

	// Metadata and provider reads must also serialize cache-miss refreshes.
	reader.cache.Flush()
	for range 10 {
		wg.Go(func() { ReadConfigFormats() })
		wg.Go(func() { _, _, _ = ReadConfigFiles(GetAll) })
	}
	wg.Wait()
	require.Equal(t, expectedFormats, ReadConfigFormats())
}

func TestGetIntegrationConfig(t *testing.T) {
	// file does not exist
	_, _, err := GetIntegrationConfigFromFile("foo", "")
	assert.NotNil(t, err)

	// file contains invalid Yaml
	_, _, err = GetIntegrationConfigFromFile("foo", "testdata/invalid.yaml")
	assert.NotNil(t, err)

	// valid yaml but not a valid integration configuration
	config, _, err := GetIntegrationConfigFromFile("foo", "testdata/notaconfig.yaml")
	assert.NotNil(t, err)
	assert.Equal(t, len(config.Instances), 0)

	// empty file
	config, _, err = GetIntegrationConfigFromFile("foo", "testdata/empty.yaml")
	assert.NotNil(t, err)
	assert.Equal(t, err.Error(), emptyFileError)
	assert.Equal(t, len(config.Instances), 0)

	// valid yaml with a stub integration instance
	config, _, err = GetIntegrationConfigFromFile("foo", "testdata/stub.yaml")
	assert.Nil(t, err)
	assert.Equal(t, len(config.Instances), 1)

	// valid yaml, instances array is null
	config, _, err = GetIntegrationConfigFromFile("foo", "testdata/null_instances.yaml")
	assert.NotNil(t, err)
	assert.Equal(t, len(config.Instances), 0)

	// valid metric file
	config, _, err = GetIntegrationConfigFromFile("foo", "testdata/metrics.yaml")
	assert.Nil(t, err)
	assert.NotNil(t, config.MetricConfig)

	// valid logs-agent file
	config, _, err = GetIntegrationConfigFromFile("foo", "testdata/logs-agent_only.yaml")
	assert.Nil(t, err)
	assert.NotNil(t, config.LogsConfig)

	// valid configuration file
	config, _, err = GetIntegrationConfigFromFile("foo", "testdata/testcheck.yaml")
	require.Nil(t, err)
	assert.Equal(t, config.Name, "foo")
	assert.Equal(t, []byte(config.InitConfig), []byte("- test: 21\n"))
	assert.Equal(t, config.Source, "file:testdata/testcheck.yaml")
	assert.Equal(t, len(config.Instances), 1)
	assert.Equal(t, []byte(config.Instances[0]), []byte("foo: bar\n"))
	assert.Len(t, config.ADIdentifiers, 0)
	assert.Nil(t, config.MetricConfig)
	assert.Nil(t, config.LogsConfig)

	// autodiscovery
	config, _, err = GetIntegrationConfigFromFile("foo", "testdata/ad.yaml")
	require.Nil(t, err)
	assert.Equal(t, config.ADIdentifiers, []string{"foo_id", "bar_id"})

	// advanced autodiscovery
	config, _, err = GetIntegrationConfigFromFile("foo", "testdata/advanced_ad.yaml")
	require.Nil(t, err)
	assert.Equal(t, config.AdvancedADIdentifiers, []integration.AdvancedADIdentifier{{KubeService: integration.KubeNamespacedName{Name: "svc-name", Namespace: "svc-ns"}}})

	// advanced autodiscovery kube_endpoints
	config, _, err = GetIntegrationConfigFromFile("foo", "testdata/advanced_ad_kube_endpoints.yaml")
	require.Nil(t, err)
	assert.Equal(t,
		[]integration.AdvancedADIdentifier{
			{
				KubeEndpoints: integration.KubeEndpointsIdentifier{
					KubeNamespacedName: integration.KubeNamespacedName{
						Name:      "svc-name",
						Namespace: "svc-ns",
					},
					Resolve: "ip",
				},
			},
		},
		config.AdvancedADIdentifiers,
	)

	// advanced autodiscovery: cel_selector
	config, _, err = GetIntegrationConfigFromFile("foo", "testdata/cel_selector.yaml")
	require.Nil(t, err)
	assert.Equal(t, "file:testdata/cel_selector.yaml", config.Source)
	expectedRules := workloadfilter.Rules{Containers: []string{"ctn1.rule1", "ctn2.rule2"}}
	assert.Equal(t, expectedRules, config.CELSelector)
	assert.Len(t, config.ADIdentifiers, 0)

	// autodiscovery: check if we correctly refuse to load if a 'docker_images' section is present
	config, _, err = GetIntegrationConfigFromFile("foo", "testdata/ad_deprecated.yaml")
	assert.NotNil(t, err)

	// autodiscovery: check that the service ID is ignored when set explicitly.
	// Service ID is not meant to be set in configs provided by users. It's set
	// automatically when needed.
	config, _, err = GetIntegrationConfigFromFile("foo", "testdata/ad_with_service_id.yaml")
	assert.Nil(t, err)
	assert.Empty(t, config.ServiceID)

	// discovery: presence of `discovery: {}` populates Config.Discovery.
	config, _, err = GetIntegrationConfigFromFile("foo", "testdata/discovery.yaml")
	require.Nil(t, err)
	require.NotNil(t, config.Discovery, "discovery: {} should produce a non-nil Discovery field")

	// no discovery: a regular config leaves Discovery nil.
	config, _, err = GetIntegrationConfigFromFile("foo", "testdata/testcheck.yaml")
	require.Nil(t, err)
	assert.Nil(t, config.Discovery)

	// discovery-only: a file with only `discovery: {}` is valid and has no instances.
	config, _, err = GetIntegrationConfigFromFile("foo", "testdata/discovery_only.yaml")
	require.Nil(t, err)
	require.NotNil(t, config.Discovery, "discovery-only file should produce a non-nil Discovery field")
	assert.Empty(t, config.Instances)
	assert.Nil(t, config.MetricConfig)
	assert.Nil(t, config.LogsConfig)
}

func TestConfigMetadataPreservesYAMLV2Config(t *testing.T) {
	for _, relativePath := range []string{"compatibility.yaml", filepath.Join("compatibility.d", "conf.yaml")} {
		t.Run(relativePath, func(t *testing.T) {
			configmock.New(t)
			dir := t.TempDir()
			file := filepath.Join(dir, relativePath)
			const content = `instances:
  - password: compatibility-plaintext-password
    api_key: ENC[compatibility-key]
    options:
      1: numeric-value
      "1": string-value
`
			require.NoError(t, os.MkdirAll(filepath.Dir(file), 0700))
			require.NoError(t, os.WriteFile(file, []byte(content), 0600))

			withoutMetadata, _, err := getIntegrationConfigFromFile("compatibility", file, false)
			require.NoError(t, err)
			require.Len(t, withoutMetadata.Instances, 1)

			withMetadata, format, err := getIntegrationConfigFromFile("compatibility", file, true)
			require.NoError(t, err)
			assert.Equal(t, withoutMetadata, withMetadata)
			assert.Empty(t, format.Secrets, "strict YAML validation only affects secret references")
			assert.Equal(t, file, format.Filename)
			assert.NotContains(t, format.ConfigFormat, "compatibility-plaintext-password")
			assert.Contains(t, format.ConfigFormat, "ENC[compatibility-key]")
			assert.Contains(t, format.ConfigFormat, "numeric-value")
			assert.Contains(t, format.ConfigFormat, "string-value")
			assertLegacyConfigFormat(t, content, format)

			supportedFile := filepath.Join(dir, "supported.yaml")
			require.NoError(t, os.WriteFile(supportedFile, []byte("instances: [{password: raw-password, api_key: 'ENC[supported-key]'}]\n"), 0600))
			supportedConfig, supportedFormat, err := getIntegrationConfigFromFile("supported", supportedFile, true)
			require.NoError(t, err)
			require.ElementsMatch(t, []scrubber.ConfigSecret{
				{Path: "instances.0.password", Kind: "raw"},
				{Path: "instances.0.api_key", Kind: "enc", Handle: "supported-key"},
			}, supportedFormat.Secrets)
			assertLegacyConfigFormat(t, "instances: [{password: raw-password, api_key: 'ENC[supported-key]'}]\n", supportedFormat)

			ResetReader([]string{dir})
			t.Cleanup(func() { ResetReader(nil) })
			configs, configErrors, err := ReadConfigFiles(GetAll)
			require.NoError(t, err)
			require.Empty(t, configErrors)
			require.ElementsMatch(t, []integration.Config{withoutMetadata, supportedConfig}, configs)
			formats := ReadConfigFormats()
			require.ElementsMatch(t, []ConfigFormatWrapper{format, supportedFormat}, formats)
			afterMetadata, configErrors, err := ReadConfigFiles(GetAll)
			require.NoError(t, err)
			assert.Empty(t, configErrors)
			assert.Equal(t, configs, afterMetadata)
		})
	}
}

// Integration configs have always been parsed as YAML 1.1 by yaml v2. Later yaml
// major versions reject or reinterpret these inputs, so any parser or scrubber
// change on this path must keep loading them the same way.
func TestGetIntegrationConfigYamlV2Compatibility(t *testing.T) {
	tests := []struct {
		name         string
		content      string
		wantInstance []string
	}{
		{
			name: "duplicate keys keep the last value",
			content: `
instances:
  - host: first
    host: last
    password: hunter2`,
			wantInstance: []string{"host: last"},
		},
		{
			name: "integer and string keys with the same text",
			content: `
instances:
  - 1: integer
    "1": string
    password: hunter2`,
			wantInstance: []string{"1: integer", `"1": string`},
		},
		{
			name: "YAML 1.1 booleans",
			content: `
instances:
  - tls_verify: yes
    tls_ignore_warning: off
    password: hunter2`,
			wantInstance: []string{"tls_verify: true", "tls_ignore_warning: false"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			configmock.New(t)
			fpath := filepath.Join(t.TempDir(), "foo.yaml")
			require.NoError(t, os.WriteFile(fpath, []byte(tt.content), 0o660))

			config, format, err := GetIntegrationConfigFromFile("foo", fpath)
			require.NoError(t, err)
			require.Len(t, config.Instances, 1)
			for _, want := range tt.wantInstance {
				assert.Contains(t, string(config.Instances[0]), want)
			}

			assert.Equal(t, fpath, format.Filename)
			assert.NotEmpty(t, format.Hash)
			assert.Contains(t, format.ConfigFormat, "password:")
			assert.NotContains(t, format.ConfigFormat, "hunter2")
		})
	}
}

func assertLegacyConfigFormat(t *testing.T, input string, format ConfigFormatWrapper) {
	t.Helper()
	var cf configFormat
	require.NoError(t, yaml.Unmarshal([]byte(input), &cf))
	serialized, err := yaml.Marshal(cf)
	require.NoError(t, err)
	expected, err := scrubber.ScrubYamlString(string(serialized))
	require.NoError(t, err)
	assert.Equal(t, expected, format.ConfigFormat)
	hash := sha256.Sum256([]byte(expected))
	assert.Equal(t, hex.EncodeToString(hash[:]), format.Hash)
}

func TestReadConfigFiles(t *testing.T) {
	mockConfig := configmock.New(t)

	readConfigFilesTest := func(t *testing.T, numWorkers int) {
		mockConfig.SetInTest("autoconf_config_files_num_workers", numWorkers)

		paths := []string{"testdata"}
		ResetReader(paths)

		configs, errors, err := ReadConfigFiles(GetAll)
		require.Nil(t, err)
		require.Equal(t, 23, len(configs))
		require.Equal(t, 4, len(errors))

		for _, c := range configs {
			if c.Name == "empty" {
				require.Fail(t, "empty config should not be returned")
			}
		}

		configs, _, err = ReadConfigFiles(WithoutAdvancedAD)
		require.Nil(t, err)
		require.Equal(t, 21, len(configs))

		expectedConfig1 := integration.Config{
			Name: "advanced_ad",
			AdvancedADIdentifiers: []integration.AdvancedADIdentifier{
				{
					KubeService: integration.KubeNamespacedName{
						Name:      "svc-name",
						Namespace: "svc-ns",
					},
				},
			},
			Instances: []integration.Data{
				integration.Data("foo: bar\n"),
			},
			Source: "file:testdata/advanced_ad.yaml",
		}

		expectedConfig2 := integration.Config{
			Name: "advanced_ad_kube_endpoints",
			AdvancedADIdentifiers: []integration.AdvancedADIdentifier{
				{
					KubeEndpoints: integration.KubeEndpointsIdentifier{
						KubeNamespacedName: integration.KubeNamespacedName{
							Name:      "svc-name",
							Namespace: "svc-ns",
						},
						Resolve: "ip",
					},
				},
			},
			Instances: []integration.Data{
				integration.Data("foo: bar\n"),
			},
			Source: "file:testdata/advanced_ad_kube_endpoints.yaml",
		}

		configs, _, err = ReadConfigFiles(WithAdvancedADOnly)
		require.Nil(t, err)
		require.Equal(t, 2, len(configs))

		// Ignore the Source field for comparison because varies by OS
		// Ignore the matchingPrograms field for comparison since it's not relevant for the test
		ignoreFields := cmpopts.IgnoreFields(integration.Config{}, "Source", "matchingPrograms")

		// Check if expectedConfig1 is in the configs slice
		found := false
		for _, config := range configs {
			if cmp.Equal(config, expectedConfig1, ignoreFields) {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("expectedConfig not found in configs.\nExpected: %+v\nActual configs: %+v\nDiff: %s",
				expectedConfig1, configs, cmp.Diff(expectedConfig1, configs, ignoreFields))
		}

		// Check if expectedConfig2 is in the configs slice
		found = false
		for _, config := range configs {
			if cmp.Equal(config, expectedConfig2, ignoreFields) {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("expectedConfig not found in configs.\nExpected: %+v\nActual configs: %+v\nDiff: %s",
				expectedConfig2, configs, cmp.Diff(expectedConfig2, configs, ignoreFields))
		}

		configs, _, err = ReadConfigFiles(func(c integration.Config) bool { return c.Name == "baz" })
		require.Nil(t, err)
		require.Equal(t, 1, len(configs))
		require.Equal(t, configs[0].Name, "baz")
	}

	for _, numWorkers := range []int{1, 2, 4, 8, 64} {
		t.Run(fmt.Sprintf("workers=%d", numWorkers), func(t *testing.T) {
			readConfigFilesTest(t, numWorkers)
		})
	}
}

// TestReadConfigFilesErrorClearing checks that when multiple files share an
// integration name, a later valid file clears an earlier file's recorded
// error (and vice versa: a later invalid file's error survives), both within
// a single `<integration>.d/` directory and across two independent top-level
// entries. See errorAction/applyErrorAction in config_reader.go.
func TestReadConfigFilesErrorClearing(t *testing.T) {
	mockConfig := configmock.New(t)

	readConfigFilesErrorClearingTest := func(t *testing.T, numWorkers int) {
		mockConfig.SetInTest("autoconf_config_files_num_workers", numWorkers)
		ResetReader([]string{"testdata/errorclearing"})

		configs, errs, err := ReadConfigFiles(GetAll)
		require.Nil(t, err)

		names := map[string]bool{}
		for _, c := range configs {
			names[c.Name] = true
		}

		// cleared.d/1.yaml (invalid) sets an error, then cleared.d/2.yaml (valid,
		// processed after in the same directory) clears it: the config is
		// returned and no error is recorded for the name.
		require.True(t, names["cleared"], "valid file's config should be returned")
		require.NotContains(t, errs, "cleared", "later valid file should clear the earlier error")

		// notcleared.d/1.yaml (valid) clears nothing yet, then notcleared.d/2.yaml
		// (invalid, processed last) sets the error: it should survive.
		// Note: config still exists for the integration since notcleared.d/1.yaml was valid
		require.True(t, names["notcleared"], "valid file's config should be returned")
		require.Contains(t, errs, "notcleared", "later invalid file's error should not be erased")

		// Same ordering guarantee across two different top-level entries handled
		// by the worker pool (not just within one directory) - results are still
		// merged back in original, deterministic entry order.
		require.True(t, names["siblingcleared"])
		require.NotContains(t, errs, "siblingcleared")
	}

	// 8 is more than the number of entries in testdata/errorclearing, so it also covers the worker count cap
	for _, numWorkers := range []int{1, 2, 4, 8} {
		t.Run(fmt.Sprintf("workers=%d", numWorkers), func(t *testing.T) {
			// read several times since a scheduling-dependent ordering bug wouldn't show up on every run
			for range 5 {
				readConfigFilesErrorClearingTest(t, numWorkers)
			}
		})
	}
}

func TestReadConfigFilesConcurrentMatchesSequential(t *testing.T) {
	mockConfig := configmock.New(t)

	// read the files with one worker
	mockConfig.SetInTest("autoconf_config_files_num_workers", 1)
	ResetReader([]string{"testdata"})
	expectedConfigs, expectedErrors, err := ReadConfigFiles(GetAll)
	require.Nil(t, err)
	expectedFormats := ReadConfigFormats()
	require.NotEmpty(t, expectedConfigs)
	require.NotEmpty(t, expectedErrors)

	// 64 is more than the number of entries in testdata, so it also covers the worker count cap
	for _, numWorkers := range []int{2, 8, 64} {
		t.Run(fmt.Sprintf("workers=%d", numWorkers), func(t *testing.T) {
			mockConfig.SetInTest("autoconf_config_files_num_workers", numWorkers)
			// read several times since a scheduling-dependent ordering bug wouldn't show up on every run
			for range 5 {
				ResetReader([]string{"testdata"})
				configs, errors, err := ReadConfigFiles(GetAll)
				require.Nil(t, err)
				// Assert outputs match the ouputs we got with one worker
				require.Equal(t, expectedConfigs, configs)
				require.Equal(t, expectedErrors, errors)
				require.Equal(t, expectedFormats, ReadConfigFormats())
			}
		})
	}
}

func TestReadConfigFormats(t *testing.T) {
	testFileContent := `
init_config:

instances:
  - host: localhost
    password: hunter2`

	tempDir := t.TempDir()
	testFilePath := filepath.Join(tempDir, "foo.yaml")
	require.NoError(t, os.WriteFile(testFilePath, []byte(testFileContent), 0o660))

	configmock.New(t)
	// The initial scan at startup does not build the formats
	ResetReader([]string{tempDir})
	configs, _, err := ReadConfigFiles(GetAll)
	require.NoError(t, err)
	require.Len(t, configs, 1)
	_, found := reader.cache.Get("configFormats")
	assert.False(t, found)

	// ReadConfigFormats builds and caches them
	formats := ReadConfigFormats()
	require.Len(t, formats, 1)
	format := formats[0]
	assert.Equal(t, testFilePath, format.Filename)
	assert.False(t, format.IsDiscovery)
	assert.Contains(t, format.ConfigFormat, "host: localhost")
	assert.NotContains(t, format.ConfigFormat, "hunter2")
	hash := sha256.Sum256([]byte(format.ConfigFormat))
	assert.Equal(t, hex.EncodeToString(hash[:]), format.Hash)
	_, found = reader.cache.Get("configFormats")
	assert.True(t, found)

	// They match the ones built by GetIntegrationConfigFromFile
	_, expectedFormat, err := GetIntegrationConfigFromFile("foo", testFilePath)
	require.NoError(t, err)
	assert.Equal(t, expectedFormat, format)

	// Scans after the initial one, like the ones triggered by ReadConfigFiles on a cache miss, build the formats
	reader.cache.Flush()
	_, _, err = ReadConfigFiles(GetAll)
	require.NoError(t, err)
	cachedFormats, found := reader.cache.Get("configFormats")
	require.True(t, found)
	assert.Equal(t, formats, cachedFormats)
}

func TestReadConfigFilesCache(t *testing.T) {
	testFileContent := `
init_config:
  - this: IsNotOnTheDefaultFile

instances:
  # No configuration is needed for this check.
  - foo: bar`

	tempDir := t.TempDir()
	testFilePath := path.Join(tempDir, "foo.yaml")
	assert.NoError(t, os.WriteFile(testFilePath, []byte(testFileContent), 0o660))

	assertCacheTTL := func(expected time.Duration, filledAfter time.Time) {
		t.Helper()
		_, expiration, found := reader.cache.GetWithExpiration("configs")
		require.True(t, found)
		assert.False(t, expiration.Before(filledAfter.Add(expected)), "expiration %s", expiration)
		assert.False(t, expiration.After(time.Now().Add(expected)), "expiration %s", expiration)
	}

	// Init reader with default config, cache is activated with 5mins TTL
	start := time.Now()
	ResetReader([]string{tempDir})
	assertCacheTTL(5*time.Minute, start)

	// Remove file, cache should give us same result
	assert.NoError(t, os.Remove(testFilePath))
	configs, errors, err := ReadConfigFiles(GetAll)
	require.Nil(t, err)
	require.Equal(t, 1, len(configs))
	require.Equal(t, 0, len(errors))

	// Change config
	mockConfig := configmock.New(t)
	mockConfig.SetInTest("autoconf_config_files_poll", true)
	mockConfig.SetInTest("autoconf_config_files_poll_interval", 11)

	// Write file + reset reader (trigger a read on all files)
	assert.NoError(t, os.WriteFile(testFilePath, []byte(testFileContent), 0o660))
	start = time.Now()
	ResetReader([]string{tempDir})
	assertCacheTTL(10*time.Second, start)
	// Verify that we do have the file (hitting the cache)
	configs, errors, err = ReadConfigFiles(GetAll)
	require.Nil(t, err)
	require.Equal(t, 1, len(configs))
	require.Equal(t, 0, len(errors))

	// Remove file, expire the cache, we should read again and have nothing
	assert.NoError(t, os.Remove(testFilePath))
	reader.cache.Flush()
	configs, errors, err = ReadConfigFiles(GetAll)
	require.Nil(t, err)
	require.Equal(t, 0, len(configs))
	require.Equal(t, 0, len(errors))
}

func TestCollectDirSkipsRetiredCheckDefault(t *testing.T) {
	const shippedDefault = "ad_identifiers:\n  - _discovery\ninstances:\n  - {}\n"

	tests := []struct {
		name         string
		dir          string
		file         string
		content      string
		wantDefaults int
		wantConfs    int
		wantActions  int
	}{
		{
			name:    "shipped default of the retired service_discovery check is skipped",
			dir:     "service_discovery.d",
			file:    "conf.yaml.default",
			content: shippedDefault,
		},
		{
			name:        "user-written config for the retired check is still loaded",
			dir:         "service_discovery.d",
			file:        "conf.yaml",
			content:     shippedDefault,
			wantConfs:   1,
			wantActions: 1,
		},
		{
			name:         "default with other ad_identifiers under the retired name is still loaded",
			dir:          "service_discovery.d",
			file:         "conf.yaml.default",
			content:      "ad_identifiers:\n  - _custom\ninstances:\n  - {}\n",
			wantDefaults: 1,
			wantActions:  1,
		},
		{
			name:    "shipped content under another default file name in the retired check folder is skipped",
			dir:     "service_discovery.d",
			file:    "other.yaml.default",
			content: shippedDefault,
		},
		{
			name:         "default edited to add logs is still loaded",
			dir:          "service_discovery.d",
			file:         "conf.yaml.default",
			content:      shippedDefault + "logs:\n  - type: file\n    path: /var/log/app.log\n    service: app\n    source: app\n",
			wantDefaults: 1,
			wantActions:  1,
		},
		{
			name:         "default edited to configure the instance is still loaded",
			dir:          "service_discovery.d",
			file:         "conf.yaml.default",
			content:      "ad_identifiers:\n  - _discovery\ninstances:\n  - min_collection_interval: 30\n",
			wantDefaults: 1,
			wantActions:  1,
		},
		{
			name:         "default edited to add init_config is still loaded",
			dir:          "service_discovery.d",
			file:         "conf.yaml.default",
			content:      "init_config:\n  service: app\n" + shippedDefault,
			wantDefaults: 1,
			wantActions:  1,
		},
		{
			name:    "shipped default with comments is skipped",
			dir:     "service_discovery.d",
			file:    "conf.yaml.default",
			content: "# leftover from an older Agent\n" + shippedDefault,
		},
		{
			name:         "default edited with a key that parses to its zero value is still loaded",
			dir:          "service_discovery.d",
			file:         "conf.yaml.default",
			content:      shippedDefault + "cluster_check: false\n",
			wantDefaults: 1,
			wantActions:  1,
		},
		{
			name:         "default edited with a key the reader discards is still loaded",
			dir:          "service_discovery.d",
			file:         "conf.yaml.default",
			content:      shippedDefault + "docker_images:\n  - custom\n",
			wantDefaults: 1,
			wantActions:  1,
		},
		{
			name:         "default edited with an unknown key is still loaded",
			dir:          "service_discovery.d",
			file:         "conf.yaml.default",
			content:      shippedDefault + "custom_setting: true\n",
			wantDefaults: 1,
			wantActions:  1,
		},
		{
			name:         "default with a duplicated key is still loaded",
			dir:          "service_discovery.d",
			file:         "conf.yaml.default",
			content:      shippedDefault + "ad_identifiers:\n  - _discovery\n",
			wantDefaults: 1,
			wantActions:  1,
		},
		{
			name:         "default of another integration with the same template is still loaded",
			dir:          "custom_check.d",
			file:         "conf.yaml.default",
			content:      shippedDefault,
			wantDefaults: 1,
			wantActions:  1,
		},
		{
			name:         "default of the discovery check sharing the identifier is still loaded",
			dir:          "discovery.d",
			file:         "conf.yaml.default",
			content:      shippedDefault,
			wantDefaults: 1,
			wantActions:  1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			configmock.New(t)
			parent := t.TempDir()
			require.NoError(t, os.MkdirAll(filepath.Join(parent, tt.dir), 0700))
			require.NoError(t, os.WriteFile(filepath.Join(parent, tt.dir, tt.file), []byte(tt.content), 0600))

			entries, err := os.ReadDir(parent)
			require.NoError(t, err)
			require.Len(t, entries, 1)

			configs, actions := collectDir(parent, entries[0], false)
			assert.Len(t, configs.defaults, tt.wantDefaults)
			assert.Len(t, configs.confs, tt.wantConfs)
			assert.Empty(t, configs.others)
			assert.Len(t, actions, tt.wantActions)
			for _, action := range actions {
				assert.True(t, action.clear, "a loaded config only clears previous errors")
			}
		})
	}
}

func TestCollectEntrySkipsRetiredCheckDefaultAtRoot(t *testing.T) {
	configmock.New(t)
	parent := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(parent, "service_discovery.yaml.default"), []byte("ad_identifiers:\n  - _discovery\ninstances:\n  - {}\n"), 0600))

	entries, err := os.ReadDir(parent)
	require.NoError(t, err)
	require.Len(t, entries, 1)

	entry, action := collectEntry(entries[0], parent, "", false)
	assert.Error(t, entry.err)
	assert.Equal(t, "service_discovery", entry.name)
	assert.Nil(t, action, "a skipped retired default must not record an integration error")
}
