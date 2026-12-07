// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package serverlessaasimpl

import (
	"context"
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
	t.Setenv("FUNCTIONS_WORKER_RUNTIME", "dotnet")
	t.Setenv("WEBSITE_DEFAULT_HOSTNAME", "my-app.azurewebsites.net")
	aasEnv(t)

	fields := buildFields(logmock.New(t))

	require.NotNil(t, fields)
	assert.Equal(t, "azure_function", fields["workload_type"])
}

func TestBuildFieldsResourceID(t *testing.T) {
	const siteResourceID = "/subscriptions/sub-123/resourcegroups/my-rg/providers/microsoft.web/sites/my-app"

	tests := []struct {
		name            string
		defaultHostname string
		want            string
	}{
		{
			name:            "production slot",
			defaultHostname: "My-App.azurewebsites.net",
			want:            siteResourceID,
		},
		{
			name:            "staging slot with a classic host name",
			defaultHostname: "My-App-Staging.azurewebsites.net",
			want:            siteResourceID + "/slots/staging",
		},
		{
			name:            "staging slot with a unique host name",
			defaultHostname: "my-app-staging-0123456789abcdef.eastus-01.azurewebsites.net",
			want:            siteResourceID + "/slots/staging",
		},
		{
			name:            "host name that gives no slot",
			defaultHostname: "my-app.example.com",
			want:            siteResourceID,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			aasEnv(t)
			t.Setenv("WEBSITE_DEFAULT_HOSTNAME", tt.defaultHostname)
			t.Setenv("WEBSITE_SLOT_NAME", "Other")

			fields := buildFields(logmock.New(t))

			require.NotNil(t, fields)
			assert.Equal(t, tt.want, fields["resource_id"])
		})
	}
}

func TestBuildFieldsResourceIDWithSlotNameThatMayBeShortened(t *testing.T) {
	aasEnv(t)
	t.Setenv("WEBSITE_SITE_NAME", "hc9888-c40-classic-abcdefgh-ijklmnopqrst")
	t.Setenv("WEBSITE_DEFAULT_HOSTNAME", "hc9888-c40-classic-abcdefgh-ijklmnopqrst-stagingxlongxslotx.azurewebsites.net")

	fields := buildFields(logmock.New(t))

	require.NotNil(t, fields)
	assert.Equal(
		t,
		"/subscriptions/sub-123/resourcegroups/my-rg/providers/microsoft.web/sites/hc9888-c40-classic-abcdefgh-ijklmnopqrst/slots/stagingxlongxslotx",
		fields["resource_id"],
	)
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
