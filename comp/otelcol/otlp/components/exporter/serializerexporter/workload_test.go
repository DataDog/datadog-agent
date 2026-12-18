// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package serializerexporter

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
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
		functionsExtensionVersionEnvVar,
		computerNameEnvVar,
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

	wi, err := detectWorkloadIdentity(context.Background())
	require.NoError(t, err)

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

	wi, err := detectWorkloadIdentity(context.Background())
	require.NoError(t, err)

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

	wi, err := detectWorkloadIdentity(context.Background())
	require.NoError(t, err)

	assert.Equal(t, "arn:aws:ecs:eu-west-1:456:task/cluster/def", wi.fargateTaskARN)
}

func TestDetectWorkloadIdentity_FargateFetchFailsReturnsError(t *testing.T) {
	clearWorkloadIdentityEnv(t)

	t.Setenv(ecsFargateEnvVar, "true")
	// ecsMetadataURIv4EnvVar deliberately left unset, so the fetch fails.

	wi, err := detectWorkloadIdentity(context.Background())
	require.ErrorContains(t, err, "failed to fetch ECS task ARN")

	assert.Empty(t, wi.fargateTaskARN)
	assert.Nil(t, wi.aca)
}

func TestDetectWorkloadIdentity_AzureContainerApps(t *testing.T) {
	clearWorkloadIdentityEnv(t)

	t.Setenv(containerAppNameEnvVar, "my-app")
	t.Setenv(containerAppReplicaNameEnvVar, "my-app-replica")
	t.Setenv(azureSubscriptionIDEnvVar, "sub-123")
	t.Setenv(azureResourceGroupEnvVar, "my-rg")

	wi, err := detectWorkloadIdentity(context.Background())
	require.NoError(t, err)

	assert.Empty(t, wi.fargateTaskARN)
	require.NotNil(t, wi.aca)
}

func TestDetectWorkloadIdentity_AzureAppService(t *testing.T) {
	clearWorkloadIdentityEnv(t)

	t.Setenv(websiteSiteNameEnvVar, "my-site")
	t.Setenv(websiteOwnerNameEnvVar, "sub-123+my-rg-EastUSwebspace-Linux")
	t.Setenv(websiteResourceGroupEnvVar, "my-rg")
	t.Setenv(computerNameEnvVar, "lw0sdlwk000001")

	wi, err := detectWorkloadIdentity(context.Background())
	require.NoError(t, err)

	assert.Nil(t, wi.aca)
	assert.Nil(t, wi.gcpServerless)
	require.NotNil(t, wi.azureAppService)
	assert.Equal(t, azureAppServiceIdentity{
		name:           "my-site",
		subscriptionID: "sub-123",
		resourceGroup:  "my-rg",
		instance:       "lw0sdlwk000001",
	}, *wi.azureAppService)
}

func TestDetectWorkloadIdentity_AzureFunctions(t *testing.T) {
	clearWorkloadIdentityEnv(t)

	t.Setenv(websiteSiteNameEnvVar, "my-func")
	t.Setenv(websiteOwnerNameEnvVar, "sub-123+my-rg-EastUSwebspace-Linux")
	t.Setenv(websiteResourceGroupEnvVar, "my-rg")
	t.Setenv(functionsWorkerRuntimeEnvVar, "node")

	wi, err := detectWorkloadIdentity(context.Background())
	require.NoError(t, err)

	require.NotNil(t, wi.azureAppService)
	assert.True(t, wi.azureAppService.isFunction)
	assert.Equal(t, "my-func", wi.azureAppService.name)
}

// On the Flex Consumption plan FUNCTIONS_WORKER_RUNTIME is deprecated, so a
// function app may only have the platform-managed FUNCTIONS_EXTENSION_VERSION.
func TestDetectWorkloadIdentity_AzureFunctionsFlexConsumption(t *testing.T) {
	clearWorkloadIdentityEnv(t)

	t.Setenv(websiteSiteNameEnvVar, "my-flex-func")
	t.Setenv(websiteOwnerNameEnvVar, "sub-123+my-rg-EastUSwebspace-Linux")
	t.Setenv(websiteResourceGroupEnvVar, "my-rg")
	t.Setenv(functionsExtensionVersionEnvVar, "~4")

	wi, err := detectWorkloadIdentity(context.Background())
	require.NoError(t, err)

	require.NotNil(t, wi.azureAppService)
	assert.True(t, wi.azureAppService.isFunction)
}

// App Service always sets WEBSITE_OWNER_NAME and WEBSITE_RESOURCE_GROUP, so the
// DD_AZURE_* env vars, which only Azure Container Apps needs, aren't read.
func TestDetectWorkloadIdentity_AzureAppServiceIgnoresDDEnv(t *testing.T) {
	clearWorkloadIdentityEnv(t)

	t.Setenv(websiteSiteNameEnvVar, "my-site")
	t.Setenv(websiteOwnerNameEnvVar, "malformed-without-plus")
	t.Setenv(azureSubscriptionIDEnvVar, "dd-sub")
	t.Setenv(azureResourceGroupEnvVar, "dd-rg")

	wi, err := detectWorkloadIdentity(context.Background())
	require.NoError(t, err)

	require.NotNil(t, wi.azureAppService)
	assert.Empty(t, wi.azureAppService.subscriptionID)
	assert.Empty(t, wi.azureAppService.resourceGroup)
}

// An App Service with no subscription or resource group is still detected as an
// App Service; ddotAzureAppServiceRunningMetric is what declines to emit for it.
func TestDetectWorkloadIdentity_AzureAppServiceIncomplete(t *testing.T) {
	clearWorkloadIdentityEnv(t)

	t.Setenv(websiteSiteNameEnvVar, "my-site")

	wi, err := detectWorkloadIdentity(context.Background())
	require.NoError(t, err)

	require.NotNil(t, wi.azureAppService)
	assert.Empty(t, wi.azureAppService.subscriptionID)
	assert.Empty(t, wi.azureAppService.resourceGroup)
}

func TestDetectWorkloadIdentity_CloudRunService(t *testing.T) {
	clearWorkloadIdentityEnv(t)
	newGCPMetadataServer(t, "instance-abc", "my-project", "projects/123/regions/us-central1")

	t.Setenv(cloudRunServiceEnvVar, "my-service")

	wi, err := detectWorkloadIdentity(context.Background())
	require.NoError(t, err)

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

	wi, err := detectWorkloadIdentity(context.Background())
	require.NoError(t, err)

	require.NotNil(t, wi.gcpServerless)
	assert.True(t, wi.gcpServerless.isFunction)
	assert.Equal(t, "my-function", wi.gcpServerless.serviceName)
}

// K_SERVICE is also set by plain Knative, off GCP. Without a metadata server
// detection reports an error, so workloadIdentityCache uses the host-attributed
// metric and retries later.
func TestDetectWorkloadIdentity_CloudRunMetadataFailsReturnsError(t *testing.T) {
	clearWorkloadIdentityEnv(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()
	setGCPMetadataBaseURL(t, server.URL)

	t.Setenv(cloudRunServiceEnvVar, "my-service")

	wi, err := detectWorkloadIdentity(context.Background())
	require.ErrorContains(t, err, "failed to fetch GCP metadata")

	assert.Nil(t, wi.gcpServerless)
}

// fakeWorkloadDetector returns the queued results in order and counts calls.
type fakeWorkloadDetector struct {
	results []error
	calls   int
}

func (f *fakeWorkloadDetector) detect(context.Context) (workloadIdentity, error) {
	err := f.results[f.calls]
	f.calls++
	if err != nil {
		return workloadIdentity{}, err
	}
	return workloadIdentity{fargateTaskARN: "arn"}, nil
}

func newTestWorkloadIdentityCache(f *fakeWorkloadDetector, now *time.Time) *workloadIdentityCache {
	return &workloadIdentityCache{detect: f.detect, now: func() time.Time { return *now }}
}

func TestWorkloadIdentityCache_SuccessIsCachedForever(t *testing.T) {
	f := &fakeWorkloadDetector{results: []error{nil}}
	now := time.Unix(0, 0)
	c := newTestWorkloadIdentityCache(f, &now)

	assert.Equal(t, "arn", c.get(context.Background(), zap.NewNop()).fargateTaskARN)
	now = now.Add(time.Hour)
	assert.Equal(t, "arn", c.get(context.Background(), zap.NewNop()).fargateTaskARN)
	assert.Equal(t, 1, f.calls)
}

// A failed lookup must not be cached: it's retried once the retry interval has
// passed, and not before.
func TestWorkloadIdentityCache_FailureIsRetriedAfterInterval(t *testing.T) {
	f := &fakeWorkloadDetector{results: []error{errors.New("metadata timeout"), nil}}
	now := time.Unix(0, 0)
	c := newTestWorkloadIdentityCache(f, &now)

	assert.Empty(t, c.get(context.Background(), zap.NewNop()).fargateTaskARN)
	assert.Equal(t, 1, f.calls)

	now = now.Add(workloadIdentityRetryInterval - time.Second)
	assert.Empty(t, c.get(context.Background(), zap.NewNop()).fargateTaskARN)
	assert.Equal(t, 1, f.calls, "retried before the interval elapsed")

	now = now.Add(time.Second)
	assert.Equal(t, "arn", c.get(context.Background(), zap.NewNop()).fargateTaskARN)
	assert.Equal(t, 2, f.calls)
}

// Only the first failure is logged at warn level, so a platform whose metadata
// never answers doesn't log a warning every minute.
func TestWorkloadIdentityCache_WarnsOnlyOnFirstFailure(t *testing.T) {
	f := &fakeWorkloadDetector{results: []error{errors.New("a"), errors.New("b"), errors.New("c")}}
	now := time.Unix(0, 0)
	c := newTestWorkloadIdentityCache(f, &now)
	core, logs := observer.New(zap.DebugLevel)
	logger := zap.New(core)

	for range 3 {
		c.get(context.Background(), logger)
		now = now.Add(workloadIdentityRetryInterval)
	}

	require.Equal(t, 3, logs.Len())
	assert.Equal(t, zap.WarnLevel, logs.All()[0].Level)
	assert.Equal(t, zap.DebugLevel, logs.All()[1].Level)
	assert.Equal(t, zap.DebugLevel, logs.All()[2].Level)
}

// A proxy can't reach the instance-local metadata endpoints, so the metadata
// client must ignore HTTP_PROXY/HTTPS_PROXY.
func TestMetadataHTTPClientIgnoresProxy(t *testing.T) {
	transport, ok := newMetadataHTTPClient().Transport.(*http.Transport)
	require.True(t, ok)
	assert.Nil(t, transport.Proxy)
}

// recordingTransport counts requests and fails them, so a test can tell which
// client a lookup went through.
type recordingTransport struct{ calls int }

func (r *recordingTransport) RoundTrip(*http.Request) (*http.Response, error) {
	r.calls++
	return nil, errors.New("recorded")
}

// Both metadata lookups must go through metadataHTTPClient, not
// http.DefaultClient, or they'd pick up the environment's proxy.
func TestMetadataLookupsUseMetadataHTTPClient(t *testing.T) {
	recorder := &recordingTransport{}
	prev := metadataHTTPClient
	metadataHTTPClient = &http.Client{Transport: recorder}
	t.Cleanup(func() { metadataHTTPClient = prev })

	t.Setenv(ecsMetadataURIv4EnvVar, "http://169.254.170.2/v4")
	_, err := fetchECSTaskARN(context.Background())
	require.Error(t, err)
	assert.Equal(t, 1, recorder.calls, "ECS task metadata lookup bypassed metadataHTTPClient")

	_, err = fetchGCPServerlessMetadata(context.Background())
	require.Error(t, err)
	assert.Equal(t, 2, recorder.calls, "GCP metadata lookup bypassed metadataHTTPClient")
}

// blockingWorkloadDetector blocks in detect until release is closed, so a test
// can call get while a lookup is in flight.
type blockingWorkloadDetector struct {
	started chan struct{}
	release chan struct{}
	calls   atomic.Int32
}

func (b *blockingWorkloadDetector) detect(context.Context) (workloadIdentity, error) {
	b.calls.Add(1)
	close(b.started)
	<-b.release
	return workloadIdentity{fargateTaskARN: "arn"}, nil
}

// A lookup in flight must not block other callers, and must not be started
// twice: concurrent callers get an empty identity right away.
func TestWorkloadIdentityCache_ConcurrentCallerDoesNotWaitForLookup(t *testing.T) {
	b := &blockingWorkloadDetector{started: make(chan struct{}), release: make(chan struct{})}
	c := &workloadIdentityCache{detect: b.detect, now: time.Now}

	first := make(chan workloadIdentity)
	go func() { first <- c.get(context.Background(), zap.NewNop()) }()
	<-b.started

	// The first lookup is still blocked; this call must return immediately.
	assert.Empty(t, c.get(context.Background(), zap.NewNop()).fargateTaskARN)

	close(b.release)
	assert.Equal(t, "arn", (<-first).fargateTaskARN)
	assert.Equal(t, "arn", c.get(context.Background(), zap.NewNop()).fargateTaskARN)
	assert.Equal(t, int32(1), b.calls.Load())
}
