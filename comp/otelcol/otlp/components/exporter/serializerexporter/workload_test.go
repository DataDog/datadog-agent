// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package serializerexporter

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

func clearWorkloadIdentityEnv(t *testing.T) {
	for _, envVar := range []string{
		ecsFargateEnvVar,
		awsExecutionEnvEnvVar,
		ecsMetadataURIv4EnvVar,
		containerAppNameEnvVar,
		containerAppReplicaNameEnvVar,
		azureSubscriptionIDEnvVar,
		azureResourceGroupEnvVar,
		websiteSiteNameEnvVar,
		websiteOwnerNameEnvVar,
		websiteResourceGroupEnvVar,
		functionsWorkerRuntimeEnvVar,
		cloudRunServiceEnvVar,
		cloudRunFunctionTargetEnvVar,
	} {
		prev, existed := os.LookupEnv(envVar)
		require.NoError(t, os.Unsetenv(envVar))
		t.Cleanup(func() {
			if existed {
				os.Setenv(envVar, prev)
			}
		})
	}
}

func TestDetectWorkloadIdentity_None(t *testing.T) {
	clearWorkloadIdentityEnv(t)

	wi := detectWorkloadIdentity(context.Background(), zap.NewNop())

	assert.Empty(t, wi.fargateTaskARN)
	assert.Nil(t, wi.aca)
}

func TestDetectWorkloadIdentity_Fargate(t *testing.T) {
	clearWorkloadIdentityEnv(t)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Write([]byte(`{"TaskARN":"arn:aws:ecs:us-east-1:123:task/cluster/abc"}`))
	}))
	defer server.Close()

	t.Setenv(ecsFargateEnvVar, "true")
	t.Setenv(ecsMetadataURIv4EnvVar, server.URL)

	wi := detectWorkloadIdentity(context.Background(), zap.NewNop())

	assert.Equal(t, "arn:aws:ecs:us-east-1:123:task/cluster/abc", wi.fargateTaskARN)
	assert.Nil(t, wi.aca)
}

func TestDetectWorkloadIdentity_FargateViaAWSExecutionEnv(t *testing.T) {
	clearWorkloadIdentityEnv(t)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Write([]byte(`{"TaskARN":"arn:aws:ecs:eu-west-1:456:task/cluster/def"}`))
	}))
	defer server.Close()

	t.Setenv(awsExecutionEnvEnvVar, "AWS_ECS_FARGATE")
	t.Setenv(ecsMetadataURIv4EnvVar, server.URL)

	wi := detectWorkloadIdentity(context.Background(), zap.NewNop())

	assert.Equal(t, "arn:aws:ecs:eu-west-1:456:task/cluster/def", wi.fargateTaskARN)
}

func TestDetectWorkloadIdentity_FargateFetchFailsFallsBackToEmpty(t *testing.T) {
	clearWorkloadIdentityEnv(t)

	t.Setenv(ecsFargateEnvVar, "true")
	// ecsMetadataURIv4EnvVar deliberately left unset, so the fetch fails.

	wi := detectWorkloadIdentity(context.Background(), zap.NewNop())

	assert.Empty(t, wi.fargateTaskARN)
	assert.Nil(t, wi.aca)
}

func TestDetectWorkloadIdentity_AzureContainerApps(t *testing.T) {
	clearWorkloadIdentityEnv(t)

	t.Setenv(containerAppNameEnvVar, "my-app")
	t.Setenv(containerAppReplicaNameEnvVar, "my-app-replica")
	t.Setenv(azureSubscriptionIDEnvVar, "sub-123")
	t.Setenv(azureResourceGroupEnvVar, "my-rg")

	wi := detectWorkloadIdentity(context.Background(), zap.NewNop())

	assert.Empty(t, wi.fargateTaskARN)
	require.NotNil(t, wi.aca)
}

func TestDetectWorkloadIdentity_AzureAppService(t *testing.T) {
	clearWorkloadIdentityEnv(t)

	t.Setenv(websiteSiteNameEnvVar, "my-site")
	t.Setenv(websiteOwnerNameEnvVar, "sub-123+my-rg-EastUSwebspace-Linux")
	t.Setenv(websiteResourceGroupEnvVar, "my-rg")

	wi := detectWorkloadIdentity(context.Background(), zap.NewNop())

	assert.Nil(t, wi.aca)
	assert.Nil(t, wi.gcpServerless)
	require.NotNil(t, wi.azureAppService)
	assert.Equal(t, azureAppServiceIdentity{
		name:           "my-site",
		subscriptionID: "sub-123",
		resourceGroup:  "my-rg",
	}, *wi.azureAppService)
}

func TestDetectWorkloadIdentity_AzureFunctions(t *testing.T) {
	clearWorkloadIdentityEnv(t)

	t.Setenv(websiteSiteNameEnvVar, "my-func")
	t.Setenv(websiteOwnerNameEnvVar, "sub-123+my-rg-EastUSwebspace-Linux")
	t.Setenv(websiteResourceGroupEnvVar, "my-rg")
	t.Setenv(functionsWorkerRuntimeEnvVar, "node")

	wi := detectWorkloadIdentity(context.Background(), zap.NewNop())

	require.NotNil(t, wi.azureAppService)
	assert.True(t, wi.azureAppService.isFunction)
	assert.Equal(t, "my-func", wi.azureAppService.name)
}

// The platform doesn't always set WEBSITE_OWNER_NAME and WEBSITE_RESOURCE_GROUP,
// so the DD_AZURE_* env vars fill them in.
func TestDetectWorkloadIdentity_AzureAppServiceDDEnvFallback(t *testing.T) {
	clearWorkloadIdentityEnv(t)

	t.Setenv(websiteSiteNameEnvVar, "my-site")
	t.Setenv(websiteOwnerNameEnvVar, "malformed-without-plus")
	t.Setenv(azureSubscriptionIDEnvVar, "dd-sub")
	t.Setenv(azureResourceGroupEnvVar, "dd-rg")

	wi := detectWorkloadIdentity(context.Background(), zap.NewNop())

	require.NotNil(t, wi.azureAppService)
	assert.Equal(t, "dd-sub", wi.azureAppService.subscriptionID)
	assert.Equal(t, "dd-rg", wi.azureAppService.resourceGroup)
}

// An App Service with no subscription or resource group is still detected as an
// App Service; ddotAzureAppServiceRunningMetric is what declines to emit for it.
func TestDetectWorkloadIdentity_AzureAppServiceIncomplete(t *testing.T) {
	clearWorkloadIdentityEnv(t)

	t.Setenv(websiteSiteNameEnvVar, "my-site")

	wi := detectWorkloadIdentity(context.Background(), zap.NewNop())

	require.NotNil(t, wi.azureAppService)
	assert.Empty(t, wi.azureAppService.subscriptionID)
	assert.Empty(t, wi.azureAppService.resourceGroup)
}

func TestDetectWorkloadIdentity_CloudRunService(t *testing.T) {
	clearWorkloadIdentityEnv(t)
	newGCPMetadataServer(t, "instance-abc", "my-project", "projects/123/regions/us-central1")

	t.Setenv(cloudRunServiceEnvVar, "my-service")

	wi := detectWorkloadIdentity(context.Background(), zap.NewNop())

	assert.Nil(t, wi.azureAppService)
	require.NotNil(t, wi.gcpServerless)
	assert.Equal(t, gcpServerlessIdentity{
		instance:    "instance-abc",
		serviceName: "my-service",
		projectID:   "my-project",
		location:    "us-central1",
	}, *wi.gcpServerless)
}

func TestDetectWorkloadIdentity_CloudRunFunction(t *testing.T) {
	clearWorkloadIdentityEnv(t)
	newGCPMetadataServer(t, "instance-abc", "my-project", "projects/123/regions/us-central1")

	t.Setenv(cloudRunServiceEnvVar, "my-function")
	t.Setenv(cloudRunFunctionTargetEnvVar, "HelloWorld")

	wi := detectWorkloadIdentity(context.Background(), zap.NewNop())

	require.NotNil(t, wi.gcpServerless)
	assert.True(t, wi.gcpServerless.isFunction)
	assert.Equal(t, "my-function", wi.gcpServerless.serviceName)
}

// K_SERVICE is also set by plain Knative, off GCP. Without a metadata server the
// identity is left empty so the host-attributed metric is used.
func TestDetectWorkloadIdentity_CloudRunMetadataFailsFallsBackToEmpty(t *testing.T) {
	clearWorkloadIdentityEnv(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()
	setGCPMetadataBaseURL(t, server.URL)

	t.Setenv(cloudRunServiceEnvVar, "my-service")

	wi := detectWorkloadIdentity(context.Background(), zap.NewNop())

	assert.Nil(t, wi.gcpServerless)
}
