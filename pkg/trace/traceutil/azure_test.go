// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package traceutil

import (
	"bytes"
	"os"
	"runtime"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/trace/log"
)

var mockAppServiceEnv = map[string]string{
	"WEBSITE_SITE_NAME":            "site-name-test",
	"WEBSITE_OWNER_NAME":           "00000000-0000-0000-0000-000000000000+apm-dotnet-EastUSwebspace-Linux",
	"WEBSITE_RESOURCE_GROUP":       "test-resource-group",
	"WEBSITE_INSTANCE_ID":          "1234abcd",
	"COMPUTERNAME":                 "test-instance",
	"WEBSITE_STACK":                "NODE",
	"WEBSITE_NODE_DEFAULT_VERSION": "~18",
	"FUNCTIONS_EXTENSION_VERSION":  "~4",
	"DD_AAS_SLOT_NAME":             "",
	"WEBSITE_DEFAULT_HOSTNAME":     "",
}

const mockSiteID = "/subscriptions/00000000-0000-0000-0000-000000000000/resourcegroups/test-resource-group/providers/microsoft.web/sites/site-name-test"

func TestGetAppServiceTags(t *testing.T) {
	setEnvVars(t, mockAppServiceEnv)
	websiteOS := runtime.GOOS
	// Not in a function app
	linux := GetAppServicesTags()
	t.Setenv("FUNCTIONS_WORKER_RUNTIME", "node")
	functionApp := GetAppServicesTags()

	assert.Equal(t, "1234abcd", linux[AASInstanceID])
	assert.Equal(t, "test-instance", linux[AASInstanceName])
	assert.Equal(t, websiteOS, linux[AASOperatingSystem])
	assert.Equal(t, "Node.js", linux[AASRuntime])
	assert.Equal(t, "test-resource-group", linux[AASResourceGroup])
	assert.Equal(t, mockSiteID, linux[AASResourceID])
	assert.Equal(t, "app", linux[AASSiteKind])
	assert.Equal(t, "site-name-test", linux[AASSiteName])
	assert.Equal(t, "app", linux[AASSiteType])
	assert.Equal(t, "00000000-0000-0000-0000-000000000000", linux[AASSubscriptionID])
	assert.Equal(t, "", linux[AASFunctionRuntime])
	assert.Equal(t, "~4", functionApp[AASFunctionRuntime])
	assert.NotContains(t, linux, AASSiteSlot)
}

func TestGetAppServiceTagsSlot(t *testing.T) {
	for _, tt := range []struct {
		name           string
		setting        string
		wantSlot       string
		wantResourceID string
	}{
		{name: "production slot", setting: "production", wantSlot: "production", wantResourceID: mockSiteID},
		{name: "staging slot", setting: "staging", wantSlot: "staging", wantResourceID: mockSiteID + "/slots/staging"},
		{name: "setting with uppercase letters", setting: "Staging", wantSlot: "staging", wantResourceID: mockSiteID + "/slots/staging"},
		{name: "invalid setting", setting: "staging_1", wantResourceID: mockSiteID},
	} {
		t.Run(tt.name, func(t *testing.T) {
			setEnvVars(t, mockAppServiceEnv)
			t.Setenv("DD_AAS_SLOT_NAME", tt.setting)
			t.Setenv("WEBSITE_DEFAULT_HOSTNAME", "site-name-test-qa.azurewebsites.net")

			tags := GetAppServicesTags()

			assert.Equal(t, tt.wantResourceID, tags[AASResourceID])
			if tt.wantSlot == "" {
				assert.NotContains(t, tags, AASSiteSlot)
			} else {
				assert.Equal(t, tt.wantSlot, tags[AASSiteSlot])
			}
		})
	}
}

// TestGetAppServiceTagsWithoutSlotSetting has the host name of a slot, which
// gives the slot on Windows only.
func TestGetAppServiceTagsWithoutSlotSetting(t *testing.T) {
	for _, tt := range []struct {
		name            string
		siteName        string
		defaultHostname string
		windowsSlot     string
	}{
		{name: "staging slot", siteName: "site-name-test", defaultHostname: "site-name-test-staging.azurewebsites.net", windowsSlot: "staging"},
		{
			name:            "slot name that may be shortened",
			siteName:        "hc9888-c40-classic-abcdefgh-ijklmnopqrst",
			defaultHostname: "hc9888-c40-classic-abcdefgh-ijklmnopqrst-stagingxlongxslotx.azurewebsites.net",
			windowsSlot:     "stagingxlongxslotx",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			setEnvVars(t, mockAppServiceEnv)
			t.Setenv("WEBSITE_SITE_NAME", tt.siteName)
			t.Setenv("WEBSITE_DEFAULT_HOSTNAME", tt.defaultHostname)
			siteID := "/subscriptions/00000000-0000-0000-0000-000000000000/resourcegroups/test-resource-group/providers/microsoft.web/sites/" + tt.siteName

			tags := GetAppServicesTags()

			if runtime.GOOS == "windows" {
				assert.Equal(t, tt.windowsSlot, tags[AASSiteSlot])
				assert.Equal(t, siteID+"/slots/"+tt.windowsSlot, tags[AASResourceID])
			} else {
				assert.NotContains(t, tags, AASSiteSlot)
				assert.Equal(t, siteID, tags[AASResourceID])
			}
		})
	}
}

func TestGetAppServiceTagsLogsSlotError(t *testing.T) {
	slotErrorOnce = sync.Once{}
	var logs bytes.Buffer
	old := log.SetLogger(log.NewBufferLogger(&logs))
	defer log.SetLogger(old)
	setEnvVars(t, mockAppServiceEnv)

	t.Setenv("DD_AAS_SLOT_NAME", "staging")
	GetAppServicesTags()
	assert.Empty(t, logs.String(), "a found slot logs nothing")

	t.Setenv("DD_AAS_SLOT_NAME", "staging_1")
	GetAppServicesTags()
	GetAppServicesTags()
	assert.Equal(t, `[WARN] Error getting the Azure App Service slot: DD_AAS_SLOT_NAME "staging_1" is not a valid slot name`, logs.String(),
		"the error is logged once")
}

func TestGetAppServiceTagsSkipsSlotErrorWithoutLogger(t *testing.T) {
	slotErrorOnce = sync.Once{}
	setEnvVars(t, mockAppServiceEnv)
	t.Setenv("DD_AAS_SLOT_NAME", "staging_1")
	require.False(t, log.IsSet())
	GetAppServicesTags()

	var logs bytes.Buffer
	old := log.SetLogger(log.NewBufferLogger(&logs))
	defer log.SetLogger(old)
	GetAppServicesTags()
	assert.Contains(t, logs.String(), "Error getting the Azure App Service slot", "a call without a logger does not use up the single log line")
}

func TestGetAppServiceTagsResourceIDKeepsCase(t *testing.T) {
	setEnvVars(t, mockAppServiceEnv)
	t.Setenv("WEBSITE_SITE_NAME", "Site-Name-Test")
	t.Setenv("WEBSITE_RESOURCE_GROUP", "Test_Resource_Group")
	t.Setenv("DD_AAS_SLOT_NAME", "Staging")

	tags := GetAppServicesTags()

	assert.Equal(t, "/subscriptions/00000000-0000-0000-0000-000000000000/resourcegroups/Test_Resource_Group/providers/microsoft.web/sites/Site-Name-Test/slots/staging", tags[AASResourceID],
		"the site keeps its letter case, and the slot is lowercase")
	assert.Equal(t, "staging", tags[AASSiteSlot])
}

func TestGetEnvOrUnknown(t *testing.T) {
	unknownEnvVar := getEnvOrUnknown("")
	assert.Equal(t, "unknown", unknownEnvVar)
}

func TestGetWindowsRuntime(t *testing.T) {
	// Java
	t.Setenv("WEBSITE_STACK", "JAVA")
	java := getRuntime("windows")

	// Node
	os.Unsetenv("WEBSITE_STACK")
	t.Setenv("WEBSITE_NODE_DEFAULT_VERSION", "18")
	node := getRuntime("windows")

	// .NET
	os.Unsetenv("WEBSITE_NODE_DEFAULT_VERSION")
	dotnet := getRuntime("windows")

	// Unset
	t.Setenv("WEBSITE_STACK", "")
	unknown := getRuntime("windows")

	assert.Equal(t, "Java", java)
	assert.Equal(t, "Node.js", node)
	assert.Equal(t, ".NET", dotnet)
	assert.Equal(t, ".NET", unknown)
}

func TestGetLinuxRuntime(t *testing.T) {
	var tests = []struct {
		envvar string
		name   string
		want   string
	}{
		{"WEBSITE_STACK", "DOCKER", "Container"},
		{"DOCKER_SERVER_VERSION", "19.03.15+azure", "Container"},
		{"WEBSITE_STACK", "JAVA", "Java"},
		{"WEBSITE_STACK", "TOMCAT", "Java"},
		{"WEBSITE_STACK", "NODE", "Node.js"},
		{"WEBSITE_STACK", "PYTHON", "Python"},
		{"WEBSITE_STACK", "DOTNETCORE", ".NET"},
		{"WEBSITE_STACK", "PHP", "PHP"},
		{"WEBSITE_STACK", "", "unknown"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(tt.envvar, tt.name)
			ans := getRuntime("linux")
			assert.Equal(t, tt.want, ans)
		})

	}
}
func setEnvVars(t *testing.T, env map[string]string) {
	for k, v := range env {
		t.Setenv(k, v)
	}
}
