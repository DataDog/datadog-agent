// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package serverlessaasimpl

import (
	"context"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/comp/core/config"
	hostnameinterface "github.com/DataDog/datadog-agent/comp/core/hostname/hostnameinterface/def"
	logmock "github.com/DataDog/datadog-agent/comp/core/log/mock"
	serializermock "github.com/DataDog/datadog-agent/pkg/serializer/mocks"
)

type panicHostname struct{ hostnameinterface.Component }

func (panicHostname) Get(context.Context) (string, error) {
	panic("hostname must not be collected during construction")
}

func aasEnv(t *testing.T) {
	t.Helper()
	t.Setenv("WEBSITE_SITE_NAME", "My-App")
	t.Setenv("WEBSITE_OWNER_NAME", "sub-123+East US")
	t.Setenv("WEBSITE_RESOURCE_GROUP", "My-RG")
	t.Setenv("DD_AAS_SLOT_NAME", "")
	t.Setenv("WEBSITE_DEFAULT_HOSTNAME", "")
}

func TestConstructorDoesNotCollectHostname(t *testing.T) {
	aasEnv(t)

	assert.NotPanics(t, func() {
		NewComponent(Requires{
			Config: config.NewMockWithOverrides(t, map[string]any{
				"serverless.aas_extension_metadata_enabled": true,
				"enable_metadata_collection":                true,
				"inventories_enabled":                       true,
			}),
			Hostname:   panicHostname{},
			Log:        logmock.New(t),
			Serializer: serializermock.NewMetricSerializer(t),
		})
	})
}

func TestBuildFieldsFunctionApp(t *testing.T) {
	aasEnv(t)
	t.Setenv("FUNCTIONS_WORKER_RUNTIME", "dotnet")
	t.Setenv("DD_AAS_SLOT_NAME", "production")

	fields := buildFields(logmock.New(t))

	require.NotNil(t, fields)
	assert.Equal(t, "azure_function", fields["workload_type"])
}

const siteResourceID = "/subscriptions/sub-123/resourcegroups/my-rg/providers/microsoft.web/sites/my-app"

func TestBuildFieldsResourceIDsWithSlotSetting(t *testing.T) {
	tests := []struct {
		name       string
		setting    string
		want       string
		wantParent string
	}{
		{name: "production slot", setting: "production", want: siteResourceID},
		{name: "staging slot in capitals", setting: "Staging", want: siteResourceID + "/slots/staging", wantParent: siteResourceID},
		{name: "invalid slot name", setting: "staging_1", want: siteResourceID},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			aasEnv(t)
			t.Setenv("DD_AAS_SLOT_NAME", tt.setting)
			t.Setenv("WEBSITE_DEFAULT_HOSTNAME", "my-app-other.azurewebsites.net")
			t.Setenv("WEBSITE_SLOT_NAME", "Other")

			fields := buildFields(logmock.New(t))

			require.NotNil(t, fields)
			assert.Equal(t, tt.want, fields["resource_id"])
			assert.Equal(t, tt.wantParent, fields["parent_resource_id"])
		})
	}
}

// TestBuildFieldsResourceIDsWithoutSlotSetting checks that the host name gives
// the slot on Windows only.
func TestBuildFieldsResourceIDsWithoutSlotSetting(t *testing.T) {
	const longSiteResourceID = "/subscriptions/sub-123/resourcegroups/my-rg/providers/microsoft.web/sites/hc9888-c40-classic-abcdefgh-ijklmnopqrst"

	tests := []struct {
		name              string
		siteName          string
		defaultHostname   string
		windowsWant       string
		windowsWantParent string
	}{
		{
			name:            "production slot",
			siteName:        "My-App",
			defaultHostname: "My-App.azurewebsites.net",
			windowsWant:     siteResourceID,
		},
		{
			name:              "staging slot with a classic host name",
			siteName:          "My-App",
			defaultHostname:   "My-App-Staging.azurewebsites.net",
			windowsWant:       siteResourceID + "/slots/staging",
			windowsWantParent: siteResourceID,
		},
		{
			name:              "staging slot with a unique host name",
			siteName:          "My-App",
			defaultHostname:   "my-app-staging-0123456789abcdef.eastus-01.azurewebsites.net",
			windowsWant:       siteResourceID + "/slots/staging",
			windowsWantParent: siteResourceID,
		},
		{
			name:            "host name that gives no slot",
			siteName:        "My-App",
			defaultHostname: "my-app.example.com",
			windowsWant:     siteResourceID,
		},
		{
			name:              "slot name that may be shortened",
			siteName:          "hc9888-c40-classic-abcdefgh-ijklmnopqrst",
			defaultHostname:   "hc9888-c40-classic-abcdefgh-ijklmnopqrst-stagingxlongxslotx.azurewebsites.net",
			windowsWant:       longSiteResourceID + "/slots/stagingxlongxslotx",
			windowsWantParent: longSiteResourceID,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			aasEnv(t)
			t.Setenv("WEBSITE_SITE_NAME", tt.siteName)
			t.Setenv("WEBSITE_DEFAULT_HOSTNAME", tt.defaultHostname)
			t.Setenv("WEBSITE_SLOT_NAME", "Other")

			fields := buildFields(logmock.New(t))

			require.NotNil(t, fields)
			want := "/subscriptions/sub-123/resourcegroups/my-rg/providers/microsoft.web/sites/" + strings.ToLower(tt.siteName)
			wantParent := ""
			if runtime.GOOS == "windows" {
				want = tt.windowsWant
				wantParent = tt.windowsWantParent
			}
			assert.Equal(t, want, fields["resource_id"])
			assert.Equal(t, wantParent, fields["parent_resource_id"])
		})
	}
}

func TestWorkloadTypeFunctionAppWhenRuntimeIsEmpty(t *testing.T) {
	t.Setenv("WEBSITE_SITE_NAME", "My-App")
	t.Setenv("FUNCTIONS_WORKER_RUNTIME", "")

	assert.Equal(t, "azure_function", workloadType())
}

func TestAppServiceRuntime(t *testing.T) {
	t.Setenv("FUNCTIONS_WORKER_RUNTIME", "")
	t.Setenv("WEBSITE_NODE_DEFAULT_VERSION", "")

	t.Setenv("WEBSITE_STACK", "JAVA")
	assert.Equal(t, "Java", appServiceRuntime())

	t.Setenv("WEBSITE_STACK", "")
	t.Setenv("WEBSITE_NODE_DEFAULT_VERSION", "~22")
	assert.Equal(t, "Node.js", appServiceRuntime())

	t.Setenv("FUNCTIONS_WORKER_RUNTIME", "python")
	assert.Equal(t, "python", appServiceRuntime())
}
