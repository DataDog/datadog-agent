// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package install

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"

	e2eos "github.com/DataDog/datadog-agent/test/e2e-framework/components/os"
)

func TestAnsiblePlaybook(t *testing.T) {
	playbook := ansiblePlaybook(map[string]string{
		"DD_REMOTE_UPDATES":                           "true",
		"DD_INSTALLER_REGISTRY_URL_INSTALLER_PACKAGE": "installtesting.datad0g.com",
		"TESTING_APT_REPO_VERSION":                    "pipeline-1-a7-x86_64 7",
		"TESTING_YUM_VERSION_PATH":                    "testing/pipeline-1-a7/7",
		"DD_AGENT_FLAVOR":                             "datadog-fips-agent",
	}, e2eos.ARM64Arch)

	var parsed []struct {
		Tasks []struct {
			Environment map[string]string `yaml:"environment"`
		} `yaml:"tasks"`
		Vars map[string]any `yaml:"vars"`
	}
	require.NoError(t, yaml.Unmarshal([]byte(playbook), &parsed), playbook)
	require.Len(t, parsed, 1)
	require.Equal(t, map[string]string{
		"DD_INSTALLER_REGISTRY_URL_INSTALLER_PACKAGE": "installtesting.datad0g.com",
		"TESTING_APT_REPO_VERSION":                    "pipeline-1-a7-x86_64 7",
		"TESTING_YUM_VERSION_PATH":                    "testing/pipeline-1-a7/7",
		"DD_AGENT_FLAVOR":                             "datadog-fips-agent",
	}, parsed[0].Tasks[0].Environment)
	require.Equal(t, true, parsed[0].Vars["datadog_remote_updates"])
	require.Equal(t, "installtesting.datad0g.com", parsed[0].Vars["datadog_installer_registry"])
	require.Equal(t, "deb [signed-by=/usr/share/keyrings/datadog-archive-keyring.gpg] https://apt.datadoghq.com/ pipeline-1-a7-x86_64 7", parsed[0].Vars["datadog_apt_repo"])
	require.Equal(t, "https://yum.datadoghq.com/testing/pipeline-1-a7/7/aarch64/", parsed[0].Vars["datadog_yum_repo"])
}
