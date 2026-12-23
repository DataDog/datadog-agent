// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package configresolver

import (
	"fmt"
	"os"
	"reflect"
	"testing"

	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	"github.com/stretchr/testify/assert"

	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/integration"
	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/listeners"
	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/providers/names"
	workloadfilter "github.com/DataDog/datadog-agent/comp/core/workloadfilter/def"
	mockconfig "github.com/DataDog/datadog-agent/pkg/config/mock"

	// we need some valid check in the catalog to run tests
	_ "github.com/DataDog/datadog-agent/pkg/collector/corechecks/system"
)

type dummyService struct {
	ID            string
	ADIdentifiers []string
	Hosts         map[string]string
	Ports         []workloadmeta.ContainerPort
	Pid           int
	Hostname      string
	ExtraConfig   map[string]string
}

// Equal returns whether the two dummyService are equal
func (s *dummyService) Equal(o listeners.Service) bool {
	return reflect.DeepEqual(s, o)
}

// GetServiceID returns the service entity name
func (s *dummyService) GetServiceID() string {
	return s.ID
}

// GetADIdentifiers returns dummy identifiers
func (s *dummyService) GetADIdentifiers() []string {
	return s.ADIdentifiers
}

// GetHosts returns dummy hosts
func (s *dummyService) GetHosts() (map[string]string, error) {
	return s.Hosts, nil
}

// GetPorts returns dummy ports
func (s *dummyService) GetPorts() ([]workloadmeta.ContainerPort, error) {
	return s.Ports, nil
}

// GetTags returns static tags
func (s *dummyService) GetTags() ([]string, error) {
	return []string{"foo:bar"}, nil
}

// GetTagsWithCardinality returns the tags for this service
func (s *dummyService) GetTagsWithCardinality(_ string) ([]string, error) {
	return s.GetTags()
}

// GetPid return a dummy pid
func (s *dummyService) GetPid() (int, error) {
	return s.Pid, nil
}

// GetHostname return a dummy hostname
func (s *dummyService) GetHostname() (string, error) {
	return s.Hostname, nil
}

// IsReady returns if the service is ready
func (s *dummyService) IsReady() bool {
	return true
}

// HasFilter returns false
func (s *dummyService) HasFilter(_ workloadfilter.Scope) bool {
	return false
}

// GetExtraConfig returns extra configuration
func (s *dummyService) GetExtraConfig(key string) (string, error) {
	return s.ExtraConfig[key], nil
}

// FilterConfigs does nothing.
func (s *dummyService) FilterTemplates(_ map[string]integration.Config) {
}

// GetImageName does nothing
func (s *dummyService) GetImageName() string {
	return ""
}

// noExtraConfigService mirrors the kubelet pod service, whose GetExtraConfig errors for every key.
type noExtraConfigService struct {
	dummyService
}

func (s *noExtraConfigService) GetExtraConfig(key string) (string, error) {
	return "", fmt.Errorf("extra config %q is not supported", key)
}

func TestResolve(t *testing.T) {
	// Prepare envvars for test
	t.Setenv("test_envvar_key", "test_value")
	t.Setenv("DD_CLUSTER_AGENT_AUTH_TOKEN", "test_token")
	t.Setenv("DD_KUBERNETES_KUBELET_HOST", "10.0.0.1")
	os.Unsetenv("test_envvar_not_set")

	testCases := []struct {
		testName       string
		tpl            integration.Config
		svc            listeners.Service
		out            integration.Config
		errorString    string
		configSettings map[string]interface{}
	}{
		//// %%host%% tag testing
		{
			testName: "simple %%host%% with bridge fallback",
			svc: &dummyService{
				ID:            "a5901276aed1",
				ADIdentifiers: []string{"redis"},
				Hosts:         map[string]string{"bridge": "127.0.0.1"},
			},
			tpl: integration.Config{
				Name:          "cpu",
				ADIdentifiers: []string{"redis"},
				Instances:     []integration.Data{integration.Data("host: %%host%%")},
			},
			out: integration.Config{
				Name:          "cpu",
				ADIdentifiers: []string{"redis"},
				Instances:     []integration.Data{integration.Data("host: 127.0.0.1\ntags:\n    - foo:bar\n")},
				ServiceID:     "a5901276aed1",
			},
		},
		{
			testName: "simple %%host%% with non-bridge fallback",
			svc: &dummyService{
				ID:            "a5901276aed1",
				ADIdentifiers: []string{"redis"},
				Hosts:         map[string]string{"custom": "127.0.0.2"},
			},
			tpl: integration.Config{
				Name:          "cpu",
				ADIdentifiers: []string{"redis"},
				Instances:     []integration.Data{integration.Data("host: %%host%%")},
			},
			out: integration.Config{
				Name:          "cpu",
				ADIdentifiers: []string{"redis"},
				Instances:     []integration.Data{integration.Data("host: 127.0.0.2\ntags:\n    - foo:bar\n")},
				ServiceID:     "a5901276aed1",
			},
		},
		{
			testName: "%%host_custom%% with two custom networks",
			svc: &dummyService{
				ID:            "a5901276aed1",
				ADIdentifiers: []string{"redis"},
				Hosts:         map[string]string{"custom": "127.0.0.5", "other": "127.0.0.3"},
			},
			tpl: integration.Config{
				Name:          "cpu",
				ADIdentifiers: []string{"redis"},
				Instances:     []integration.Data{integration.Data("host: %%host_custom%%")},
			},
			out: integration.Config{
				Name:          "cpu",
				ADIdentifiers: []string{"redis"},
				Instances:     []integration.Data{integration.Data("host: 127.0.0.5\ntags:\n    - foo:bar\n")},
				ServiceID:     "a5901276aed1",
			},
		},
		{
			testName: "%%host_custom_net%% for docker compose support",
			svc: &dummyService{
				ID:            "a5901276aed1",
				ADIdentifiers: []string{"redis"},
				Hosts:         map[string]string{"other": "127.0.0.2", "custom_net": "127.0.0.3"},
			},
			tpl: integration.Config{
				Name:          "cpu",
				ADIdentifiers: []string{"redis"},
				Instances:     []integration.Data{integration.Data("host: %%host_custom_net%%")},
			},
			out: integration.Config{
				Name:          "cpu",
				ADIdentifiers: []string{"redis"},
				Instances:     []integration.Data{integration.Data("host: 127.0.0.3\ntags:\n    - foo:bar\n")},
				ServiceID:     "a5901276aed1",
			},
		},
		{
			testName: "%%host_custom%% with invalid name, default to fallbackHost",
			svc: &dummyService{
				ID:            "a5901276aed1",
				ADIdentifiers: []string{"redis"},
				Hosts:         map[string]string{"other": "127.0.0.4"},
			},
			tpl: integration.Config{
				Name:          "cpu",
				ADIdentifiers: []string{"redis"},
				Instances:     []integration.Data{integration.Data("host: %%host_custom%%")},
			},
			out: integration.Config{
				Name:          "cpu",
				ADIdentifiers: []string{"redis"},
				Instances:     []integration.Data{integration.Data("host: 127.0.0.4\ntags:\n    - foo:bar\n")},
				ServiceID:     "a5901276aed1",
			},
		},
		{
			testName: "%%host%% with no host in service, error",
			svc: &dummyService{
				ID:            "a5901276aed1",
				ADIdentifiers: []string{"redis"},
				Hosts:         map[string]string{},
			},
			tpl: integration.Config{
				Name:          "cpu",
				ADIdentifiers: []string{"redis"},
				Instances:     []integration.Data{integration.Data("host: %%host%%")},
				ServiceID:     "a5901276aed1",
			},
			errorString: "no network found for container a5901276aed1, ignoring it",
		},
		//// %%port%% tag testing
		{
			testName: "simple %%port%%, pick last",
			svc: &dummyService{
				ID:            "a5901276aed1",
				ADIdentifiers: []string{"redis"},
				Ports:         newFakeContainerPorts(),
			},
			tpl: integration.Config{
				Name:          "cpu",
				ADIdentifiers: []string{"redis"},
				Instances:     []integration.Data{integration.Data("port: %%port%%")},
			},
			out: integration.Config{
				Name:          "cpu",
				ADIdentifiers: []string{"redis"},
				Instances:     []integration.Data{integration.Data("port: 3\ntags:\n    - foo:bar\n")},
				ServiceID:     "a5901276aed1",
			},
		},
		{
			testName: "%%port_0%%, pick first",
			svc: &dummyService{
				ID:            "a5901276aed1",
				ADIdentifiers: []string{"redis"},
				Ports:         newFakeContainerPorts(),
			},
			tpl: integration.Config{
				Name:          "cpu",
				ADIdentifiers: []string{"redis"},
				Instances:     []integration.Data{integration.Data("port: %%port_0%%")},
			},
			out: integration.Config{
				Name:          "cpu",
				ADIdentifiers: []string{"redis"},
				Instances:     []integration.Data{integration.Data("port: 1\ntags:\n    - foo:bar\n")},
				ServiceID:     "a5901276aed1",
			},
		},
		{
			testName: "%%port_bar%%, found",
			svc: &dummyService{
				ID:            "a5901276aed1",
				ADIdentifiers: []string{"redis"},
				Ports:         newFakeContainerPorts(),
			},
			tpl: integration.Config{
				Name:          "cpu",
				ADIdentifiers: []string{"redis"},
				Instances:     []integration.Data{integration.Data("port: %%port_bar%%")},
			},
			out: integration.Config{
				Name:          "cpu",
				ADIdentifiers: []string{"redis"},
				Instances:     []integration.Data{integration.Data("port: 2\ntags:\n    - foo:bar\n")},
				ServiceID:     "a5901276aed1",
			},
		},
		{
			testName: "%%port_qux%%, not found, error",
			svc: &dummyService{
				ID:            "a5901276aed1",
				ADIdentifiers: []string{"redis"},
				Ports:         newFakeContainerPorts(),
			},
			tpl: integration.Config{
				Name:          "cpu",
				ADIdentifiers: []string{"redis"},
				Instances:     []integration.Data{integration.Data("port: %%port_qux%%")},
			},
			errorString: "port qux not found, skipping container a5901276aed1",
		},
		{
			testName: "%%port_4%% too high, error",
			svc: &dummyService{
				ID:            "a5901276aed1",
				ADIdentifiers: []string{"redis"},
				Ports:         newFakeContainerPorts(),
			},
			tpl: integration.Config{
				Name:          "cpu",
				ADIdentifiers: []string{"redis"},
				Instances:     []integration.Data{integration.Data("port: %%port_4%%")},
			},
			errorString: "index given for the port template var is too big, skipping container a5901276aed1",
		},
		{
			testName: "%%port%% but no port in service, error",
			svc: &dummyService{
				ID:            "a5901276aed1",
				ADIdentifiers: []string{"redis"},
				Ports:         []workloadmeta.ContainerPort{},
			},
			tpl: integration.Config{
				Name:          "cpu",
				ADIdentifiers: []string{"redis"},
				Instances:     []integration.Data{integration.Data("port: %%port%%")},
			},
			errorString: "no port found for container a5901276aed1 - ignoring it",
		},
		//// logs config
		{
			testName: "resolve logs config",
			svc: &dummyService{
				ID:            "a5901276aed1",
				ADIdentifiers: []string{"redis"},
				Hosts:         map[string]string{"bridge": "127.0.0.1"},
			},
			tpl: integration.Config{
				Name:          "cpu",
				ADIdentifiers: []string{"redis"},
				Instances:     []integration.Data{},
				LogsConfig:    integration.Data("host: %%host%%"),
			},
			out: integration.Config{
				Name:          "cpu",
				ADIdentifiers: []string{"redis"},
				Instances:     []integration.Data{},
				ServiceID:     "a5901276aed1",
				LogsConfig:    integration.Data("host: 127.0.0.1\n"),
			},
		},
		{
			testName: "resolve logs config with %%host%% and no host in service",
			svc: &dummyService{
				ID:            "a5901276aed1",
				ADIdentifiers: []string{"redis"},
				Hosts:         map[string]string{},
			},
			tpl: integration.Config{
				Name:          "cpu",
				ADIdentifiers: []string{"redis"},
				Instances:     []integration.Data{},
				LogsConfig:    integration.Data("host: %%host%%"),
				ServiceID:     "a5901276aed1",
			},
			errorString: "no network found for container a5901276aed1, ignoring it",
		},
		//// envvars (metrics check)
		{
			testName: "simple %%env_test_envvar_key%% (metrics check)",
			svc: &dummyService{
				ID:            "a5901276aed1",
				ADIdentifiers: []string{"redis"},
				Pid:           1337,
			},
			tpl: integration.Config{
				Name:          "cpu",
				ADIdentifiers: []string{"redis"},
				Instances:     []integration.Data{integration.Data("test: %%env_test_envvar_key%%")},
			},
			out: integration.Config{
				Name:          "cpu",
				ADIdentifiers: []string{"redis"},
				Instances:     []integration.Data{integration.Data("tags:\n    - foo:bar\ntest: test_value\n")},
				ServiceID:     "a5901276aed1",
			},
		},
		{
			testName: "not found %%env_test_envvar_not_set%% (metrics check)",
			svc: &dummyService{
				ID:            "a5901276aed1",
				ADIdentifiers: []string{"redis"},
				Pid:           1337,
			},
			tpl: integration.Config{
				Name:          "cpu",
				ADIdentifiers: []string{"redis"},
				Instances:     []integration.Data{integration.Data("test: %%env_test_envvar_not_set%%")},
			},
			errorString: "failed to retrieve envvar test_envvar_not_set, skipping service a5901276aed1"},
		{
			testName: "invalid %%env%% (metrics check)",
			svc: &dummyService{
				ID:            "a5901276aed1",
				ADIdentifiers: []string{"redis"},
				Pid:           1337,
			},
			tpl: integration.Config{
				Name:          "cpu",
				ADIdentifiers: []string{"redis"},
				Instances:     []integration.Data{integration.Data("test: %%env%%")},
			},
			errorString: "envvar name is missing, skipping service a5901276aed1",
		},
		{
			testName: "env var in allow list",
			svc: &dummyService{
				ID:            "a5901276aed1",
				ADIdentifiers: []string{"redis"},
				Pid:           1337,
			},
			tpl: integration.Config{
				Name:          "cpu",
				ADIdentifiers: []string{"redis"},
				Instances:     []integration.Data{integration.Data("test: %%env_test_envvar_key%%")},
			},
			out: integration.Config{
				Name:          "cpu",
				ADIdentifiers: []string{"redis"},
				Instances:     []integration.Data{integration.Data("tags:\n    - foo:bar\ntest: test_value\n")},
				ServiceID:     "a5901276aed1",
			},
			configSettings: map[string]interface{}{
				"ad_allowed_env_vars": []string{"test_envvar_key", "other_env"},
			},
		},
		{
			testName: "env var not in allow list",
			svc: &dummyService{
				ID:            "a5901276aed1",
				ADIdentifiers: []string{"redis"},
				Pid:           1337,
			},
			tpl: integration.Config{
				Name:          "cpu",
				ADIdentifiers: []string{"redis"},
				Instances:     []integration.Data{integration.Data("test: %%env_test_envvar_key%%")},
			},
			errorString: "envvar test_envvar_key is not allowed in check configs, skipping service a5901276aed1",
			configSettings: map[string]interface{}{
				"ad_allowed_env_vars": []string{"other_env"}, // env var using in config is not here
			},
		},
		{
			testName: "allow list for env vars is defined and it's empty", // Means that all env vars are allowed
			svc: &dummyService{
				ID:            "a5901276aed1",
				ADIdentifiers: []string{"redis"},
				Pid:           1337,
			},
			tpl: integration.Config{
				Name:          "cpu",
				ADIdentifiers: []string{"redis"},
				Instances:     []integration.Data{integration.Data("test: %%env_test_envvar_key%%")},
			},
			out: integration.Config{
				Name:          "cpu",
				ADIdentifiers: []string{"redis"},
				Instances:     []integration.Data{integration.Data("tags:\n    - foo:bar\ntest: test_value\n")},
				ServiceID:     "a5901276aed1",
			},
			configSettings: map[string]interface{}{
				"ad_allowed_env_vars": []string{},
			},
		},
		{
			testName: "the allow list for env vars is not defined", // Means that all env vars are allowed
			svc: &dummyService{
				ID:            "a5901276aed1",
				ADIdentifiers: []string{"redis"},
				Pid:           1337,
			},
			tpl: integration.Config{
				Name:          "cpu",
				ADIdentifiers: []string{"redis"},
				Instances:     []integration.Data{integration.Data("test: %%env_test_envvar_key%%")},
			},
			out: integration.Config{
				Name:          "cpu",
				ADIdentifiers: []string{"redis"},
				Instances:     []integration.Data{integration.Data("tags:\n    - foo:bar\ntest: test_value\n")},
				ServiceID:     "a5901276aed1",
			},
			configSettings: map[string]interface{}{}, // env allowlist is not defined
		},
		{
			testName: "env var resolution is disabled",
			svc: &dummyService{
				ID:            "a5901276aed1",
				ADIdentifiers: []string{"redis"},
				Pid:           1337,
			},
			tpl: integration.Config{
				Name:          "cpu",
				ADIdentifiers: []string{"redis"},
				Instances:     []integration.Data{integration.Data("test: %%env_test_env%%")},
			},
			errorString: "envvar test_env is not allowed in check configs, skipping service a5901276aed1",
			configSettings: map[string]interface{}{
				"ad_disable_env_var_resolution": true,
			},
		},
		{
			testName: "env var resolution is enabled (it's the default)",
			svc: &dummyService{
				ID:            "a5901276aed1",
				ADIdentifiers: []string{"redis"},
				Pid:           1337,
			},
			tpl: integration.Config{
				Name:          "cpu",
				ADIdentifiers: []string{"redis"},
				Instances:     []integration.Data{integration.Data("test: %%env_test_envvar_key%%")},
			},
			out: integration.Config{
				Name:          "cpu",
				ADIdentifiers: []string{"redis"},
				Instances:     []integration.Data{integration.Data("tags:\n    - foo:bar\ntest: test_value\n")},
				ServiceID:     "a5901276aed1",
			},
			configSettings: map[string]interface{}{
				"ad_disable_env_var_resolution": false,
			},
		},
		{
			// When the env var resolution is disabled, the allowlist is not taken into account
			testName: "env var resolution is disabled and there's an allow-list defined",
			svc: &dummyService{
				ID:            "a5901276aed1",
				ADIdentifiers: []string{"redis"},
				Pid:           1337,
			},
			tpl: integration.Config{
				Name:          "cpu",
				ADIdentifiers: []string{"redis"},
				Instances:     []integration.Data{integration.Data("test: %%env_some_env%%")},
			},
			errorString: "envvar some_env is not allowed in check configs, skipping service a5901276aed1",
			configSettings: map[string]interface{}{
				"ad_disable_env_var_resolution": true,
				"ad_allowed_env_vars":           []string{"some_env"}, // Same env as in the template
			},
		},
		{
			testName: "sensitive agent setting env var is disallowed by default",
			svc: &dummyService{
				ID:            "a5901276aed1",
				ADIdentifiers: []string{"redis"},
				Pid:           1337,
			},
			tpl: integration.Config{
				Name:          "cpu",
				ADIdentifiers: []string{"redis"},
				Instances:     []integration.Data{integration.Data("test: %%env_DD_CLUSTER_AGENT_AUTH_TOKEN%%")},
			},
			errorString: "envvar DD_CLUSTER_AGENT_AUTH_TOKEN is not allowed in check configs, skipping service a5901276aed1",
		},
		{
			testName: "sensitive agent setting env var is disallowed by default (logs check)",
			svc: &dummyService{
				ID:            "a5901276aed1",
				ADIdentifiers: []string{"redis"},
				Pid:           1337,
			},
			tpl: integration.Config{
				Name:          "cpu",
				ADIdentifiers: []string{"redis"},
				Instances:     []integration.Data{},
				LogsConfig:    integration.Data("test: %%env_dd_api_key%%"),
			},
			errorString: "envvar dd_api_key is not allowed in check configs, skipping service a5901276aed1",
		},
		{
			testName: "non-sensitive agent setting env var is allowed by default",
			svc: &dummyService{
				ID:            "a5901276aed1",
				ADIdentifiers: []string{"redis"},
				Pid:           1337,
			},
			tpl: integration.Config{
				Name:          "cpu",
				ADIdentifiers: []string{"redis"},
				Instances:     []integration.Data{integration.Data("test: %%env_DD_KUBERNETES_KUBELET_HOST%%")},
			},
			out: integration.Config{
				Name:          "cpu",
				ADIdentifiers: []string{"redis"},
				Instances:     []integration.Data{integration.Data("tags:\n    - foo:bar\ntest: 10.0.0.1\n")},
				ServiceID:     "a5901276aed1",
			},
		},
		{
			testName: "sensitive agent setting env var in the allow list",
			svc: &dummyService{
				ID:            "a5901276aed1",
				ADIdentifiers: []string{"redis"},
				Pid:           1337,
			},
			tpl: integration.Config{
				Name:          "cpu",
				ADIdentifiers: []string{"redis"},
				Instances:     []integration.Data{integration.Data("test: %%env_DD_CLUSTER_AGENT_AUTH_TOKEN%%")},
			},
			out: integration.Config{
				Name:          "cpu",
				ADIdentifiers: []string{"redis"},
				Instances:     []integration.Data{integration.Data("tags:\n    - foo:bar\ntest: test_token\n")},
				ServiceID:     "a5901276aed1",
			},
			configSettings: map[string]interface{}{
				"ad_allowed_env_vars": []string{"DD_CLUSTER_AGENT_AUTH_TOKEN"},
			},
		},
		//// envvars (logs check)
		{
			testName: "simple %%env_test_envvar_key%% (logs check)",
			svc: &dummyService{
				ID:            "a5901276aed1",
				ADIdentifiers: []string{"redis"},
				Pid:           1337,
			},
			tpl: integration.Config{
				Name:          "cpu",
				ADIdentifiers: []string{"redis"},
				Instances:     []integration.Data{},
				LogsConfig:    integration.Data("test: %%env_test_envvar_key%%"),
			},
			out: integration.Config{
				Name:          "cpu",
				ADIdentifiers: []string{"redis"},
				Instances:     []integration.Data{},
				LogsConfig:    integration.Data("test: test_value\n"),
				ServiceID:     "a5901276aed1",
			},
		},
		{
			testName: "not found %%env_test_envvar_not_set%% (logs check)",
			svc: &dummyService{
				ID:            "a5901276aed1",
				ADIdentifiers: []string{"redis"},
				Pid:           1337,
			},
			tpl: integration.Config{
				Name:          "cpu",
				ADIdentifiers: []string{"redis"},
				Instances:     []integration.Data{},
				LogsConfig:    integration.Data("test: %%env_test_envvar_not_set%%"),
			},
			errorString: "failed to retrieve envvar test_envvar_not_set, skipping service a5901276aed1"},
		{
			testName: "invalid %%env%% (logs check)",
			svc: &dummyService{
				ID:            "a5901276aed1",
				ADIdentifiers: []string{"redis"},
				Pid:           1337,
			},
			tpl: integration.Config{
				Name:          "cpu",
				ADIdentifiers: []string{"redis"},
				Instances:     []integration.Data{},
				LogsConfig:    integration.Data("test: %%env%%"),
			},
			errorString: "envvar name is missing, skipping service a5901276aed1",
		},
		//// hostname
		{
			testName: "simple %%hostname%%",
			svc: &dummyService{
				ID:            "a5901276aed1",
				ADIdentifiers: []string{"redis"},
				Hostname:      "imhere",
			},
			tpl: integration.Config{
				Name:          "cpu",
				ADIdentifiers: []string{"redis"},
				Instances:     []integration.Data{integration.Data("test: %%hostname%%")},
			},
			out: integration.Config{
				Name:          "cpu",
				ADIdentifiers: []string{"redis"},
				Instances:     []integration.Data{integration.Data("tags:\n    - foo:bar\ntest: imhere\n")},
				ServiceID:     "a5901276aed1",
			},
		},
		//// other tags testing
		{
			testName: "simple %%pid%%",
			svc: &dummyService{
				ID:            "a5901276aed1",
				ADIdentifiers: []string{"redis"},
				Pid:           1337,
			},
			tpl: integration.Config{
				Name:                    "cpu",
				ADIdentifiers:           []string{"redis"},
				Instances:               []integration.Data{integration.Data("pid: %%pid%%\ntags: [\"foo\"]")},
				IgnoreAutodiscoveryTags: true,
			},
			out: integration.Config{
				Name:          "cpu",
				ADIdentifiers: []string{"redis"},
				Instances:     []integration.Data{integration.Data("pid: 1337\ntags:\n    - foo\n")},
				ServiceID:     "a5901276aed1",
			},
		},
		//// unknown tag
		{
			testName: "invalid %%FOO%% tag in metrics check",
			svc: &dummyService{
				ID:            "a5901276aed1",
				ADIdentifiers: []string{"redis"},
			},
			tpl: integration.Config{
				Name:          "cpu",
				ADIdentifiers: []string{"redis"},
				Instances:     []integration.Data{integration.Data("host: %%FOO%%")},
			},
			errorString: "unable to add tags for service 'a5901276aed1', err: invalid %%FOO%% tag",
		},
		{
			testName: "SNMP testing",
			svc: &dummyService{
				ID:            "a5901276aed1",
				ADIdentifiers: []string{"snmp"},
				ExtraConfig:   map[string]string{"user": "admin", "auth_key": "secret"},
			},
			tpl: integration.Config{
				Name:          "device",
				ADIdentifiers: []string{"snmp"},
				Instances:     []integration.Data{integration.Data("user: %%extra_user%%\nauthKey: %%extra_auth_key%%")},
			},
			out: integration.Config{
				Name:          "device",
				ADIdentifiers: []string{"snmp"},
				Instances:     []integration.Data{integration.Data("authKey: secret\ntags:\n    - foo:bar\nuser: admin\n")},
				ServiceID:     "a5901276aed1",
			},
		},
		{
			testName: "database monitoring aurora configuration resolves",
			svc: &dummyService{
				ID:            "dummy",
				ADIdentifiers: []string{"_dbm_aws_aurora"},
				Hosts: map[string]string{
					"": "my-cluster.cluster-123456789012.us-west-2.rds.amazonaws.com",
				},
				Ports:       []workloadmeta.ContainerPort{{Port: 5432, Name: fmt.Sprintf("p%d", 5432)}},
				ExtraConfig: map[string]string{"region": "us-west-2", "dbclusteridentifier": "my-cluster", "managed_authentication_enabled": "true"},
			},
			tpl: integration.Config{
				Name:          "postgres",
				ADIdentifiers: []string{"_dbm_aws_aurora"},
				Instances:     []integration.Data{integration.Data("host: %%host%%\nport: %%port%%\nregion: %%extra_region%%\nmanaged_authentication_enabled: %%extra_managed_authentication_enabled%%\ndbclusteridentifier: %%extra_dbclusteridentifier%%")},
			},
			out: integration.Config{
				Name:          "postgres",
				ADIdentifiers: []string{"_dbm_aws_aurora"},
				Instances:     []integration.Data{integration.Data("dbclusteridentifier: my-cluster\nhost: my-cluster.cluster-123456789012.us-west-2.rds.amazonaws.com\nmanaged_authentication_enabled: true\nport: 5432\nregion: us-west-2\ntags:\n    - foo:bar\n")},
				ServiceID:     "dummy",
			},
		},
		{
			testName: "with IgnoreAutodiscoveryTags disabled",
			svc: &dummyService{
				ID:            "a5901276aed1",
				ADIdentifiers: []string{"kube-state-metrics"},
				Hosts:         map[string]string{"pod": "10.3.2.1"},
			},
			tpl: integration.Config{
				Name:                    "ksm",
				ADIdentifiers:           []string{"kube-state-metrics"},
				Instances:               []integration.Data{integration.Data("host: %%host%%")},
				IgnoreAutodiscoveryTags: false,
			},
			out: integration.Config{
				Name:          "ksm",
				ADIdentifiers: []string{"kube-state-metrics"},
				Instances:     []integration.Data{integration.Data("host: 10.3.2.1\ntags:\n    - foo:bar\n")},
				ServiceID:     "a5901276aed1",
			},
		},
		{
			testName: "with IgnoreAutodiscoveryTags enabled",
			svc: &dummyService{
				ID:            "a5901276aed1",
				ADIdentifiers: []string{"kube-state-metrics"},
				Hosts:         map[string]string{"pod": "10.3.2.1"},
			},
			tpl: integration.Config{
				Name:                    "ksm",
				ADIdentifiers:           []string{"kube-state-metrics"},
				Instances:               []integration.Data{integration.Data("host: %%host%%")},
				IgnoreAutodiscoveryTags: true,
			},
			out: integration.Config{
				Name:          "ksm",
				ADIdentifiers: []string{"kube-state-metrics"},
				Instances:     []integration.Data{integration.Data("host: 10.3.2.1\n")},
				ServiceID:     "a5901276aed1",
			},
		},
		{
			testName: "extra kube_* config",
			svc: &dummyService{
				ID:            "a5901276aed1",
				ADIdentifiers: []string{"redis"},
				ExtraConfig:   map[string]string{"pod_name": "redis", "namespace": "default", "pod_uid": "05567616-cb47-41ea-af04-295c1297e957"},
			},
			tpl: integration.Config{
				Name:          "redis",
				ADIdentifiers: []string{"redis"},
				Instances:     []integration.Data{integration.Data("pod_name: %%kube_pod_name%%\npod_namespace: %%kube_namespace%%\npod_uid: %%kube_pod_uid%%")},
			},
			out: integration.Config{
				Name:          "redis",
				ADIdentifiers: []string{"redis"},
				Instances:     []integration.Data{integration.Data("pod_name: redis\npod_namespace: default\npod_uid: 05567616-cb47-41ea-af04-295c1297e957\ntags:\n    - foo:bar\n")},
				ServiceID:     "a5901276aed1",
				PodNamespace:  "default",
			},
		},
		{
			testName: "template namespace kept when the service has no extra config",
			svc: &noExtraConfigService{dummyService{
				ID:            "kubernetes_pod://9f1c7a52",
				ADIdentifiers: []string{"kubernetes_pod://9f1c7a52"},
				Hosts:         map[string]string{"pod": "10.3.2.1"},
			}},
			tpl: integration.Config{
				Name:          "http_check",
				ADIdentifiers: []string{"kube_endpoint_uid://team-a/web/10.3.2.1", "kubernetes_pod://9f1c7a52"},
				Instances:     []integration.Data{integration.Data("host: %%host%%")},
				NodeName:      "node-1",
				PodNamespace:  "team-a",
			},
			out: integration.Config{
				Name:          "http_check",
				ADIdentifiers: []string{"kube_endpoint_uid://team-a/web/10.3.2.1", "kubernetes_pod://9f1c7a52"},
				Instances:     []integration.Data{integration.Data("host: 10.3.2.1\ntags:\n    - foo:bar\n")},
				ServiceID:     "kubernetes_pod://9f1c7a52",
				NodeName:      "node-1",
				PodNamespace:  "team-a",
			},
		},
		{
			testName: "template namespace kept when the service namespace is empty",
			svc: &dummyService{
				ID:            "kubernetes_pod://9f1c7a52",
				ADIdentifiers: []string{"kubernetes_pod://9f1c7a52"},
				Hosts:         map[string]string{"pod": "10.3.2.1"},
			},
			tpl: integration.Config{
				Name:          "http_check",
				ADIdentifiers: []string{"kubernetes_pod://9f1c7a52"},
				Instances:     []integration.Data{integration.Data("host: %%host%%")},
				PodNamespace:  "team-a",
			},
			out: integration.Config{
				Name:          "http_check",
				ADIdentifiers: []string{"kubernetes_pod://9f1c7a52"},
				Instances:     []integration.Data{integration.Data("host: 10.3.2.1\ntags:\n    - foo:bar\n")},
				ServiceID:     "kubernetes_pod://9f1c7a52",
				PodNamespace:  "team-a",
			},
		},
		{
			testName: "service namespace takes precedence over the template namespace",
			svc: &dummyService{
				ID:            "a5901276aed1",
				ADIdentifiers: []string{"redis"},
				Hosts:         map[string]string{"pod": "10.3.2.1"},
				ExtraConfig:   map[string]string{"namespace": "team-b"},
			},
			tpl: integration.Config{
				Name:          "redis",
				ADIdentifiers: []string{"redis"},
				Instances:     []integration.Data{integration.Data("host: %%host%%")},
				PodNamespace:  "team-a",
			},
			out: integration.Config{
				Name:          "redis",
				ADIdentifiers: []string{"redis"},
				Instances:     []integration.Data{integration.Data("host: 10.3.2.1\ntags:\n    - foo:bar\n")},
				ServiceID:     "a5901276aed1",
				PodNamespace:  "team-b",
			},
		},
		{
			testName: "IPv6 %%host%%",
			svc: &dummyService{
				ID:            "a5901276aed1",
				ADIdentifiers: []string{"redis"},
				Hosts:         map[string]string{"ipv4": "192.168.0.1", "ipv6": "fd::1"},
				Ports:         newFakeContainerPorts(),
			},
			tpl: integration.Config{
				Name:          "cpu",
				ADIdentifiers: []string{"redis"},
				Instances:     []integration.Data{integration.Data("host_ipv4: %%host_ipv4%%\nhost_ipv6: %%host_ipv6%%\nurl_ipv4: http://%%host_ipv4%%:%%port%%/data\nurl_ipv6: http://%%host_ipv6%%:%%port%%/data")},
			},
			out: integration.Config{
				Name:          "cpu",
				ADIdentifiers: []string{"redis"},
				Instances:     []integration.Data{integration.Data("host_ipv4: 192.168.0.1\nhost_ipv6: fd::1\ntags:\n    - foo:bar\nurl_ipv4: http://192.168.0.1:3/data\nurl_ipv6: http://[fd::1]:3/data\n")},
				ServiceID:     "a5901276aed1",
			},
		},
		{
			testName: "logs config in yaml from file",
			svc: &dummyService{
				ID:            "a5901276aed1",
				ADIdentifiers: []string{"redis"},
				Hosts:         map[string]string{"bridge": "127.0.0.1"},
			},
			tpl: integration.Config{
				Name:          "cpu",
				ADIdentifiers: []string{"redis"},
				Instances:     []integration.Data{integration.Data("host: %%host%%\n")},
				LogsConfig:    integration.Data("logs:\n- log_processing_rules:\n  - name: numbers\n    pattern: ^[0-9]+$\n    type: include_at_match\n  type: docker\n"),
				Source:        "file:/etc/datadog-agent/conf.d/redisdb.d/auto_conf.yaml",
				Provider:      names.File,
			},
			out: integration.Config{
				Name:          "cpu",
				ADIdentifiers: []string{"redis"},
				Instances:     []integration.Data{integration.Data("host: 127.0.0.1\ntags:\n    - foo:bar\n")},
				LogsConfig:    integration.Data("logs:\n    - log_processing_rules:\n        - name: numbers\n          pattern: ^[0-9]+$\n          type: include_at_match\n      type: docker\n"),
				ServiceID:     "a5901276aed1",
				Source:        "file:/etc/datadog-agent/conf.d/redisdb.d/auto_conf.yaml",
				Provider:      names.File,
			},
		},
		{
			testName: "logs config in json from container",
			svc: &dummyService{
				ID:            "a5901276aed1",
				ADIdentifiers: []string{"redis"},
				Hosts:         map[string]string{"bridge": "127.0.0.1"},
			},
			tpl: integration.Config{
				Name:          "cpu",
				ADIdentifiers: []string{"redis"},
				Instances:     []integration.Data{integration.Data("host: %%host%%\n")},
				LogsConfig:    integration.Data(`[{"service":"any_service","source":"any_source","tags":["a","b:d"]}]`),
				Provider:      names.Container,
			},
			out: integration.Config{
				Name:          "cpu",
				ADIdentifiers: []string{"redis"},
				Instances:     []integration.Data{integration.Data("host: 127.0.0.1\ntags:\n    - foo:bar\n")},
				LogsConfig:    integration.Data(`[{"service":"any_service","source":"any_source","tags":["a","b:d"]}]`),
				ServiceID:     "a5901276aed1",
				Provider:      names.Container,
			},
		},
		{
			testName: "logs config in json from kubernetes",
			svc: &dummyService{
				ID:            "a5901276aed1",
				ADIdentifiers: []string{"redis"},
				Hosts:         map[string]string{"bridge": "127.0.0.1"},
			},
			tpl: integration.Config{
				Name:          "cpu",
				ADIdentifiers: []string{"redis"},
				Instances:     []integration.Data{integration.Data("host: %%host%%\n")},
				LogsConfig:    integration.Data(`[{"service":"any_service","source":"any_source","tags":["a","b:d"]}]`),
				Provider:      names.Kubernetes,
			},
			out: integration.Config{
				Name:          "cpu",
				ADIdentifiers: []string{"redis"},
				Instances:     []integration.Data{integration.Data("host: 127.0.0.1\ntags:\n    - foo:bar\n")},
				LogsConfig:    integration.Data(`[{"service":"any_service","source":"any_source","tags":["a","b:d"]}]`),
				ServiceID:     "a5901276aed1",
				Provider:      names.Kubernetes,
			},
		},
		{
			testName: "static tags",
			svc: &dummyService{
				ID:            "a5901276aed1",
				ADIdentifiers: []string{"redis"},
				Hosts:         map[string]string{"bridge": "127.0.0.1"},
			},
			tpl: integration.Config{
				Name:          "cpu",
				ADIdentifiers: []string{"redis"},
				Instances:     []integration.Data{integration.Data("host: %%host%%\ntags:\n- statictag:TEST")},
			},
			out: integration.Config{
				Name:          "cpu",
				ADIdentifiers: []string{"redis"},
				Instances:     []integration.Data{integration.Data("host: 127.0.0.1\ntags:\n    - foo:bar\n    - statictag:TEST\n")},
				ServiceID:     "a5901276aed1",
			},
		},
		{
			testName: "empty key",
			svc: &dummyService{
				ID:            "a5901276aed1",
				ADIdentifiers: []string{"redis"},
				Hosts:         map[string]string{"bridge": "127.0.0.1"},
			},
			tpl: integration.Config{
				Name:          "cpu",
				ADIdentifiers: []string{"redis"},
				Instances:     []integration.Data{integration.Data("host: %%host%%\ntags:\n- statictag:TEST\nzemptykey:\n")},
			},
			out: integration.Config{
				Name:          "cpu",
				ADIdentifiers: []string{"redis"},
				Instances:     []integration.Data{integration.Data("host: 127.0.0.1\ntags:\n    - foo:bar\n    - statictag:TEST\nzemptykey: null\n")},
				ServiceID:     "a5901276aed1",
			},
		},
		{
			testName: "%% that is not a template variable delimiter",
			svc: &dummyService{
				ID:            "a5901276aed1",
				ADIdentifiers: []string{"redis"},
				Hosts:         map[string]string{"bridge": "127.0.0.1"},
			},
			tpl: integration.Config{
				Name:          "cpu",
				ADIdentifiers: []string{"redis"},
				Instances:     []integration.Data{integration.Data("host: %%host%%\ntags:\n- password:\"complex%%password\"")},
			},
			out: integration.Config{
				Name:          "cpu",
				ADIdentifiers: []string{"redis"},
				Instances:     []integration.Data{integration.Data("host: 127.0.0.1\ntags:\n    - foo:bar\n    - password:\"complex%%password\"\n")},
				ServiceID:     "a5901276aed1",
			},
		},
		{
			testName: "discovery marker is preserved through resolution",
			svc: &dummyService{
				ID:            "a5901276aed1",
				ADIdentifiers: []string{"redis"},
				Hosts:         map[string]string{"bridge": "127.0.0.1"},
			},
			tpl: integration.Config{
				Name:          "redis",
				ADIdentifiers: []string{"redis"},
				Discovery:     &integration.DiscoveryConfig{},
			},
			out: integration.Config{
				Name:          "redis",
				ADIdentifiers: []string{"redis"},
				Instances:     []integration.Data{},
				Discovery:     &integration.DiscoveryConfig{},
				ServiceID:     "a5901276aed1",
			},
		},
	}

	for i, tc := range testCases {
		t.Run(fmt.Sprintf("case %d: %s", i, tc.testName), func(t *testing.T) {
			config := mockconfig.New(t)
			for configOption, configValue := range tc.configSettings {
				config.SetInTest(configOption, configValue)
			}

			// Make sure we don't modify the template object
			checksum := tc.tpl.Digest()

			cfg, err := Resolve(tc.tpl, tc.svc)
			if tc.errorString != "" {
				assert.EqualError(t, err, tc.errorString)
			} else {
				assert.NoError(t, err)
				assert.Equal(t, tc.out, cfg)
				assert.Equal(t, checksum, tc.tpl.Digest())
			}
		})
	}
}

// Check configs commonly template these Agent env vars, so they must never be marked sensitive.
func TestResolveNonSensitiveAgentEnvVars(t *testing.T) {
	envVars := []string{
		"DD_APM_RECEIVER_PORT",
		"DD_CLUSTER_NAME",
		"DD_DOGSTATSD_PORT",
		"DD_ENV",
		"DD_HOSTNAME",
		"DD_KUBE_RESOURCES_NAMESPACE",
		"DD_KUBERNETES_KUBELET_HOST",
		"DD_KUBERNETES_KUBELET_NODENAME",
		"DD_SITE",
		"DD_TAGS",
	}

	mockconfig.New(t)
	svc := &dummyService{ID: "a5901276aed1", ADIdentifiers: []string{"redis"}}

	for _, envVar := range envVars {
		t.Run(envVar, func(t *testing.T) {
			t.Setenv(envVar, "test_value")
			tpl := integration.Config{
				Name:          "cpu",
				ADIdentifiers: []string{"redis"},
				Instances:     []integration.Data{integration.Data("test: %%env_" + envVar + "%%")},
			}

			cfg, err := Resolve(tpl, svc)
			assert.NoError(t, err)
			assert.Equal(t, []integration.Data{integration.Data("tags:\n    - foo:bar\ntest: test_value\n")}, cfg.Instances)
		})
	}
}

func newFakeContainerPorts() []workloadmeta.ContainerPort {
	return []workloadmeta.ContainerPort{
		{Port: 1, Name: "foo"},
		{Port: 2, Name: "bar"},
		{Port: 3, Name: "baz"},
	}
}

func BenchmarkResolve(b *testing.B) {
	// Prepare envvars for test
	b.Setenv("test_envvar_key", "test_value")
	os.Unsetenv("test_envvar_not_set")

	testCases := []struct {
		testName    string
		tpl         integration.Config
		svc         listeners.Service
		out         integration.Config
		errorString string
	}{
		{
			testName: "simple",
			svc: &dummyService{
				ID:            "a5901276aed1",
				ADIdentifiers: []string{"redis"},
				Hosts:         map[string]string{"bridge": "127.0.0.1"},
				Ports:         newFakeContainerPorts(),
			},
			tpl: integration.Config{
				Name:          "cpu",
				ADIdentifiers: []string{"redis"},
				Instances:     []integration.Data{integration.Data("host: %%host%%\nport: %%port%%\nports:\n- foo: %%port_foo%%\n- bar: %%port_bar%%\n- baz: %%port_baz%%\ntest: %%env_test_envvar_key%%\nurl: http://%%host%%:%%port%%/data")},
			},
			out: integration.Config{
				Name:          "cpu",
				ADIdentifiers: []string{"redis"},
				Instances:     []integration.Data{integration.Data("host: 127.0.0.1\nport: 3\nports:\n- foo: 1\n- bar: 2\n- baz: 3\ntags:\n- foo:bar\ntest: test_value\nurl: http://127.0.0.1:3/data\n")},
				ServiceID:     "a5901276aed1",
			},
		},
	}

	for i, tc := range testCases {
		b.Run(fmt.Sprintf("case %d: %s", i, tc.testName), func(b *testing.B) {
			// Make sure we don't modify the template object
			checksum := tc.tpl.Digest()

			var cfg integration.Config
			var err error
			for i := 0; i < b.N; i++ {
				cfg, err = Resolve(tc.tpl, tc.svc)
			}
			if tc.errorString != "" {
				assert.EqualError(b, err, tc.errorString)
			} else {
				assert.NoError(b, err)
				assert.Equal(b, tc.out, cfg)
				assert.Equal(b, checksum, tc.tpl.Digest())
			}
		})
	}
}
