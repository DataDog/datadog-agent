// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package hostname

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/agentparams"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/e2e"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/environments"
	azurehost "github.com/DataDog/datadog-agent/test/e2e-framework/testing/provisioners/azure/host/linux"
)

// azureMetadataAPIVersion is the default Azure IMDS API version used by the agent.
const azureMetadataAPIVersion = "api-version=2021-02-01"

type linuxAzureHostnameSuite struct {
	e2e.BaseSuite[environments.Host]
}

func TestLinuxAzureHostnameSuite(t *testing.T) {
	t.Parallel()
	e2e.Run(t, &linuxAzureHostnameSuite{}, e2e.WithProvisioner(azurehost.ProvisionerNoFakeIntake()))
}

func (v *linuxAzureHostnameSuite) TestAgentConfigHostnameFileOverride() {
	fileContent := "hostname.from.file"
	v.UpdateEnv(azurehost.ProvisionerNoFakeIntake(azurehost.WithAgentOptions(agentparams.WithFile("/tmp/var/hostname", fileContent, false), agentparams.WithAgentConfig("hostname_file: /tmp/var/hostname"))))

	hostname := v.Env().Agent.Client.Hostname()
	assert.Equal(v.T(), fileContent, hostname)
}

type azureComputeMetadata struct {
	VMID              string
	Name              string
	ResourceGroupName string
	SubscriptionID    string
}

func (v *linuxAzureHostnameSuite) getAzureMetadata() azureComputeMetadata {
	var metadata azureComputeMetadata
	ok := v.EventuallyWithExponentialBackoff(func() error {
		metadataStr, err := v.Env().RemoteHost.Execute("curl -fsS -H \"Metadata: true\" http://169.254.169.254/metadata/instance/compute?" + azureMetadataAPIVersion)
		if err != nil {
			return fmt.Errorf("failed to query Azure IMDS: %w", err)
		}
		if err := json.Unmarshal([]byte(metadataStr), &metadata); err != nil {
			return fmt.Errorf("failed to unmarshal Azure IMDS response: %w", err)
		}
		return nil
	}, 30*time.Second, 5*time.Second)
	require.True(v.T(), ok)
	return metadata
}

// https://github.com/DataDog/datadog-agent/blob/main/pkg/util/hostname/README.md#the-current-logic
// azure specific logic from pkg/util/cloudproviders/azure/azure.go
func (v *linuxAzureHostnameSuite) TestAgentHostnameStyle() {
	testCases := []struct {
		style    string
		expected func(osHostname string, m azureComputeMetadata) string
	}{
		{
			style:    "",
			expected: func(osHostname string, _ azureComputeMetadata) string { return osHostname },
		},
		{
			style:    "os",
			expected: func(osHostname string, _ azureComputeMetadata) string { return osHostname },
		},
		{
			style:    "vmid",
			expected: func(_ string, m azureComputeMetadata) string { return m.VMID },
		},
		{
			style:    "name",
			expected: func(_ string, m azureComputeMetadata) string { return m.Name },
		},
		{
			style: "name_and_resource_group",
			expected: func(_ string, m azureComputeMetadata) string {
				return fmt.Sprintf("%s.%s", m.Name, m.ResourceGroupName)
			},
		},
		{
			style: "full",
			expected: func(_ string, m azureComputeMetadata) string {
				return fmt.Sprintf("%s.%s.%s", m.Name, m.ResourceGroupName, m.SubscriptionID)
			},
		},
		{
			// the machine hostname will be used if the style is invalid
			style:    "some_invalid_value",
			expected: func(osHostname string, _ azureComputeMetadata) string { return osHostname },
		},
	}

	for _, tc := range testCases {
		v.Run("hostname_style_"+tc.style, func() {
			agentConfig := ""
			if tc.style != "" {
				agentConfig = "azure_hostname_style: " + tc.style
			}

			v.UpdateEnv(azurehost.ProvisionerNoFakeIntake(azurehost.WithAgentOptions(agentparams.WithAgentConfig(agentConfig))))

			// Fetch the OS hostname and Azure IMDS metadata after UpdateEnv so every subtest
			// stays independent and uses the current VM's metadata (e.g. VMID) if Pulumi
			// recreates the VM on a retry.
			osHostname := strings.TrimSpace(v.Env().RemoteHost.MustExecute("hostname"))
			metadata := v.getAzureMetadata()
			expected := tc.expected(osHostname, metadata)

			// Retries hostname value mismatches (e.g. transient IMDS fallback after restart);
			// Agent.Client.Hostname has no error-returning variant and fails the subtest directly on command errors.
			v.EventuallyWithExponentialBackoff(func() error {
				actual := v.Env().Agent.Client.Hostname()
				if actual != expected {
					return fmt.Errorf("expected hostname %q, got %q", expected, actual)
				}
				return nil
			}, 1*time.Minute, 10*time.Second)
		})
	}
}
