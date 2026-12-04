// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package cloudservice

import (
	"maps"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	serverlessdef "github.com/DataDog/datadog-agent/comp/metadata/serverlessinit/def"
	serverlessMetrics "github.com/DataDog/datadog-agent/pkg/serverless/metrics"
)

func TestGetLinuxAppServiceTags(t *testing.T) {
	service := &AppService{}

	t.Setenv("WEBSITE_SITE_NAME", "test_site_name")
	t.Setenv("REGION_NAME", "eastus")
	t.Setenv("WEBSITE_STACK", "false")
	t.Setenv("WEBSITE_DEFAULT_HOSTNAME", "")
	t.Setenv("DD_AAS_SLOT_NAME", "")

	tags := service.GetTags()
	tags["aas.environment.os"] = "linux"
	tags["aas.environment.runtime"] = "test_runtime"
	tags["aas.environment.instance_name"] = "test_instance_name"

	assert.Equal(t, map[string]string{
		"app_name":                      "test_site_name",
		"origin":                        "appservice",
		"region":                        "eastus",
		"_dd.origin":                    "appservice",
		"aas.environment.instance_id":   "unknown",
		"aas.environment.instance_name": "test_instance_name",
		"aas.environment.os":            "linux",
		"aas.environment.runtime":       "test_runtime",
		"aas.resource.group":            "",
		"aas.resource.id":               "",
		"aas.site.kind":                 "app",
		"aas.site.name":                 "test_site_name",
		"aas.site.type":                 "app",
		"aas.subscription.id":           "",
	}, tags)
}

func TestGetWindowsAppServiceTags(t *testing.T) {
	service := &AppService{}

	t.Setenv("WEBSITE_SITE_NAME", "test_site_name")
	t.Setenv("REGION_NAME", "eastus")
	t.Setenv("WEBSITE_APPSERVICEAPPLOGS_TRACE_ENABLED", "false")
	t.Setenv("WEBSITE_DEFAULT_HOSTNAME", "")
	t.Setenv("DD_AAS_SLOT_NAME", "")

	tags := service.GetTags()
	tags["aas.environment.os"] = "windows"
	tags["aas.environment.runtime"] = "test_runtime"
	tags["aas.environment.instance_name"] = "test_instance_name"

	assert.Equal(t, map[string]string{
		"app_name":                      "test_site_name",
		"origin":                        "appservice",
		"region":                        "eastus",
		"_dd.origin":                    "appservice",
		"aas.environment.instance_id":   "unknown",
		"aas.environment.instance_name": "test_instance_name",
		"aas.environment.os":            "windows",
		"aas.environment.runtime":       "test_runtime",
		"aas.resource.group":            "",
		"aas.resource.id":               "",
		"aas.site.kind":                 "app",
		"aas.site.name":                 "test_site_name",
		"aas.site.type":                 "app",
		"aas.subscription.id":           "",
	}, tags)
}

func TestAppServiceGetMetadata(t *testing.T) {
	const armID = "/subscriptions/Test_Subscription_ID/resourcegroups/Test_Resource_Group/providers/microsoft.web/sites/Test_Site_Name"
	for _, tt := range []struct {
		name         string
		functionApp  bool
		worker       string
		workloadType string
		resourceID   string
	}{
		{name: "web app", workloadType: workloadTypeAzureAppService, resourceID: strings.ToLower(armID)},
		{name: "function app", functionApp: true, worker: "node", workloadType: workloadTypeAzureFunction, resourceID: armID},
		{name: "function app with empty worker", functionApp: true, workloadType: workloadTypeAzureFunction, resourceID: armID},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("WEBSITE_SITE_NAME", "Test_Site_Name")
			t.Setenv("REGION_NAME", "eastus")
			t.Setenv("WEBSITE_OWNER_NAME", "Test_Subscription_ID+resourcegroup-EastUSwebspace")
			t.Setenv("WEBSITE_RESOURCE_GROUP", "Test_Resource_Group")
			t.Setenv("WEBSITE_STACK", "NODE")
			t.Setenv("DD_AAS_SLOT_NAME", "")
			t.Setenv("WEBSITE_DEFAULT_HOSTNAME", "")
			t.Setenv("FUNCTIONS_WORKER_RUNTIME", tt.worker)
			if !tt.functionApp {
				require.NoError(t, os.Unsetenv("FUNCTIONS_WORKER_RUNTIME"))
			}
			service := &AppService{}

			assert.Equal(t, serverlessdef.CloudServiceMetadata{
				WorkloadType:        tt.workloadType,
				ResourceID:          tt.resourceID,
				ResourceName:        "Test_Site_Name",
				Region:              "eastus",
				AzureSubscriptionID: "Test_Subscription_ID",
				AzureResourceGroup:  "Test_Resource_Group",
				RuntimeCandidates:   []string{tt.worker, "Node.js"},
			}, service.GetMetadata())
			assert.Equal(t, armID, service.GetTags()["aas.resource.id"], "tags keep the ARM ID casing")
			assert.True(t, service.CanCollectMetadata())
		})
	}
}

func TestAppServiceGetMetadataSlot(t *testing.T) {
	const (
		siteID = "/subscriptions/Test_Subscription_ID/resourcegroups/Test_Resource_Group/providers/microsoft.web/sites/Test_Site_Name"
		slotID = siteID + "/slots/staging"
	)
	for _, tt := range []struct {
		name          string
		functionApp   bool
		setting       string
		resourceID    string
		parentID      string
		tagResourceID string
		tagSlot       string
	}{
		{name: "web app staging slot", setting: "Staging", resourceID: strings.ToLower(slotID), parentID: strings.ToLower(siteID), tagResourceID: slotID, tagSlot: "staging"},
		{name: "function app staging slot", functionApp: true, setting: "Staging", resourceID: slotID, parentID: strings.ToLower(siteID), tagResourceID: slotID, tagSlot: "staging"},
		{name: "web app production slot", setting: "production", resourceID: strings.ToLower(siteID), tagResourceID: siteID, tagSlot: "production"},
		{name: "function app production slot", functionApp: true, setting: "production", resourceID: siteID, tagResourceID: siteID, tagSlot: "production"},
		{name: "web app without a slot", resourceID: strings.ToLower(siteID), tagResourceID: siteID},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("WEBSITE_SITE_NAME", "Test_Site_Name")
			t.Setenv("WEBSITE_OWNER_NAME", "Test_Subscription_ID+resourcegroup-EastUSwebspace")
			t.Setenv("WEBSITE_RESOURCE_GROUP", "Test_Resource_Group")
			t.Setenv("WEBSITE_DEFAULT_HOSTNAME", "")
			t.Setenv("DD_AAS_SLOT_NAME", tt.setting)
			t.Setenv("FUNCTIONS_WORKER_RUNTIME", "node")
			if !tt.functionApp {
				require.NoError(t, os.Unsetenv("FUNCTIONS_WORKER_RUNTIME"))
			}
			service := &AppService{}

			metadata := service.GetMetadata()
			assert.Equal(t, tt.resourceID, metadata.ResourceID, "metadata lowercases the ARM ID of a web app only")
			assert.Equal(t, tt.parentID, metadata.ParentResourceID, "only a slot other than production has a parent")
			tags := service.GetTags()
			assert.Equal(t, tt.tagResourceID, tags["aas.resource.id"], "tags keep the ARM ID letter case")
			if tt.tagSlot == "" {
				assert.NotContains(t, tags, "aas.site.slot")
			} else {
				assert.Equal(t, tt.tagSlot, tags["aas.site.slot"])
			}
		})
	}
}

func TestAppServiceGetEnhancedMetricTags(t *testing.T) {
	for _, tt := range []struct {
		name     string
		slot     string
		wantSlot string
	}{
		{name: "production slot", slot: "production", wantSlot: "production"},
		{name: "staging slot", slot: "staging", wantSlot: "staging"},
		{name: "no slot", wantSlot: "unknown"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tags := map[string]string{
				"app_name":                      "test_site_name",
				"origin":                        "appservice",
				"region":                        "eastus",
				"aas.resource.group":            "test_resource_group",
				"aas.subscription.id":           "test_subscription_id",
				"aas.environment.instance_name": "test_instance_name",
			}
			if tt.slot != "" {
				tags["aas.site.slot"] = tt.slot
			}

			result := (&AppService{}).GetEnhancedMetricTags(tags)

			wantBase := map[string]string{
				"name":            "test_site_name",
				"origin":          "appservice",
				"region":          "eastus",
				"resource_group":  "test_resource_group",
				"subscription_id": "test_subscription_id",
				"aas.site.slot":   tt.wantSlot,
			}
			assert.Equal(t, wantBase, result.Base)
			wantUsage := maps.Clone(wantBase)
			wantUsage["instance"] = "test_instance_name"
			assert.Equal(t, wantUsage, result.Usage)
		})
	}
}

func TestAppServiceEnhancedMetricTagsFromSlotSetting(t *testing.T) {
	for _, tt := range []struct {
		name     string
		setting  string
		wantSlot string
	}{
		{name: "staging setting", setting: "Staging", wantSlot: "staging"},
		{name: "production setting", setting: "production", wantSlot: "production"},
		{name: "no setting", wantSlot: "unknown"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("WEBSITE_SITE_NAME", "test_site_name")
			t.Setenv("WEBSITE_DEFAULT_HOSTNAME", "")
			t.Setenv("DD_AAS_SLOT_NAME", tt.setting)
			service := &AppService{}

			result := service.GetEnhancedMetricTags(service.GetTags())

			assert.Equal(t, tt.wantSlot, result.Base["aas.site.slot"])
			assert.Equal(t, tt.wantSlot, result.Usage["aas.site.slot"])
			assert.Equal(t, "test_site_name", result.Base["name"])
		})
	}
}

func TestAppServiceMissingIdentity(t *testing.T) {
	for _, missing := range []string{"WEBSITE_OWNER_NAME", "WEBSITE_RESOURCE_GROUP", WebsiteName} {
		t.Run(missing, func(t *testing.T) {
			t.Setenv("WEBSITE_OWNER_NAME", "Test_Subscription_ID+resourcegroup-EastUSwebspace")
			t.Setenv("WEBSITE_RESOURCE_GROUP", "Test_Resource_Group")
			t.Setenv(WebsiteName, "Test_Site_Name")
			t.Setenv(missing, "")

			assert.Empty(t, (&AppService{}).GetMetadata().ResourceID)
		})
	}
}

func TestAppServiceMetadataRuntimeCandidates(t *testing.T) {
	for _, tt := range []struct {
		stack string
		want  string
	}{
		{stack: "NODE", want: "Node.js"},
		{stack: "PYTHON", want: "Python"},
		{stack: "JAVA", want: "Java"},
		{stack: "TOMCAT", want: "Java"},
		{stack: "DOTNETCORE", want: ".NET"},
		{stack: "PHP", want: "PHP"},
		{stack: "RUBY", want: "Ruby"},
		{stack: "DOCKER"},
		{stack: "SITECONTAINERS"},
		{stack: ""},
	} {
		t.Run("stack="+tt.stack, func(t *testing.T) {
			t.Setenv(WebsiteStack, tt.stack)
			t.Setenv("FUNCTIONS_WORKER_RUNTIME", " MyWorker ")

			assert.Equal(t, []string{" MyWorker ", tt.want}, (&AppService{}).GetMetadata().RuntimeCandidates,
				"the worker comes first and keeps its raw value")
		})
	}
}

func TestAppServiceShutdownEmitsMetrics(t *testing.T) {
	skipOnWindows(t)
	demux := createDemultiplexer(t)
	agent := &serverlessMetrics.ServerlessMetricAgent{Demux: demux}

	service := &AppService{}
	service.Shutdown(agent, true, nil)

	generatedMetrics, timedMetrics := demux.WaitForSamples(100 * time.Millisecond)
	assert.Empty(t, timedMetrics)
	assert.Len(t, generatedMetrics, 2)

	foundShutdown := false
	for _, sample := range generatedMetrics {
		if sample.Name == appServiceShutdownMetricName {
			foundShutdown = true
		}
	}
	assert.True(t, foundShutdown, "shutdown metric not emitted")
}

func TestAppServiceShutdownNilMetricAgent(t *testing.T) {
	service := &AppService{}
	require.NotPanics(t, func() {
		service.Shutdown(nil, true, nil)
	})
}
