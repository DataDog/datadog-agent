// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package serializerexporter

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"
)

// Azure Container Apps env var names, mirroring cmd/serverless-init/cloudservice/containerapp.go
// (redeclared locally rather than imported, since that package pulls in the full
// serverless-init cloud service bootstrap, not just these constants).
const (
	containerAppNameEnvVar        = "CONTAINER_APP_NAME"
	containerAppReplicaNameEnvVar = "CONTAINER_APP_REPLICA_NAME"
	azureSubscriptionIDEnvVar     = "DD_AZURE_SUBSCRIPTION_ID"
	azureResourceGroupEnvVar      = "DD_AZURE_RESOURCE_GROUP"
)

const (
	ecsFargateEnvVar      = "ECS_FARGATE"
	awsExecutionEnvEnvVar = "AWS_EXECUTION_ENV"
)

// Azure App Service env var names. The App Service platform sets the WEBSITE_*
// ones for web apps and function apps alike. They mirror
// pkg/trace/traceutil/azure.go and cmd/serverless-init/cloudservice/appservice.go,
// redeclared locally for the same module-boundary reason as the Container Apps
// names above.
//
// Only web apps get a workload identity. Function apps are left out: standalone
// DDOT isn't expected to run alongside Azure Functions, so there's no
// .azurefunctions variant and a function app uses the host-based metric. A
// function app is one with FUNCTIONS_WORKER_RUNTIME or
// FUNCTIONS_EXTENSION_VERSION set, the same check as the OTel azurefunctions
// resource detector. FUNCTIONS_WORKER_RUNTIME alone isn't enough: the Flex
// Consumption plan deprecates it in favor of functionAppConfig.runtime, while
// FUNCTIONS_EXTENSION_VERSION is managed by the platform there.
const (
	websiteSiteNameEnvVar           = "WEBSITE_SITE_NAME"
	websiteOwnerNameEnvVar          = "WEBSITE_OWNER_NAME"
	websiteResourceGroupEnvVar      = "WEBSITE_RESOURCE_GROUP"
	functionsWorkerRuntimeEnvVar    = "FUNCTIONS_WORKER_RUNTIME"
	functionsExtensionVersionEnvVar = "FUNCTIONS_EXTENSION_VERSION"
	// computerNameEnvVar names the App Service instance. serverless-init uses it
	// for the instance tag of the App Service usage metric.
	computerNameEnvVar = "COMPUTERNAME"
)

// Cloud Run env var names, mirroring cmd/serverless-init/cloudservice/cloudrun.go.
// Cloud Run sets K_SERVICE on services and on Cloud Run functions; it sets
// FUNCTION_TARGET only on functions.
const (
	cloudRunServiceEnvVar        = "K_SERVICE"
	cloudRunFunctionTargetEnvVar = "FUNCTION_TARGET"
)

// isECSFargate mirrors env.IsECSFargate. It is reimplemented here rather than
// imported because pkg/config/env lives in the root datadog-agent module, which
// this module (and its consumers, e.g. ddflareextension/impl) must not depend on.
func isECSFargate() bool {
	return os.Getenv(ecsFargateEnvVar) != "" || os.Getenv(awsExecutionEnvEnvVar) == "AWS_ECS_FARGATE"
}

func isAzureContainerApps() bool {
	_, exists := os.LookupEnv(containerAppNameEnvVar)
	return exists
}

// isAzureAppServiceWebApp reports whether otel-agent runs in an App Service web
// app. Function apps also set WEBSITE_SITE_NAME, so they're excluded.
func isAzureAppServiceWebApp() bool {
	_, exists := os.LookupEnv(websiteSiteNameEnvVar)
	return exists && !isAzureFunctionApp()
}

func isAzureFunctionApp() bool {
	return os.Getenv(functionsWorkerRuntimeEnvVar) != "" || os.Getenv(functionsExtensionVersionEnvVar) != ""
}

func isCloudRun() bool {
	_, exists := os.LookupEnv(cloudRunServiceEnvVar)
	return exists
}

// acaIdentity holds the Azure Container Apps identifying attributes read from
// environment variables. All four are required: the running metric isn't
// emitted for a partially-identified replica.
type acaIdentity struct {
	replica        string
	name           string
	subscriptionID string
	resourceGroup  string
}

// azureAppServiceIdentity holds the identifying attributes of an Azure App
// Service web app, read from environment variables. All four are required.
type azureAppServiceIdentity struct {
	name           string
	subscriptionID string
	resourceGroup  string
	instance       string
}

// gcpServerlessIdentity holds the Cloud Run identifying attributes. serviceName
// comes from the environment; instance, projectID and location come from the GCP
// metadata server. isFunction distinguishes a Cloud Run function from a Cloud Run
// service. All four identity fields are required.
type gcpServerlessIdentity struct {
	isFunction  bool
	instance    string
	serviceName string
	projectID   string
	location    string
}

// workloadIdentity identifies which (if any) workload environment otel-agent is
// running in, so that the otel.ddot_collector.metrics.running billing metric can be
// tagged with the workload's identity instead of a hostname.
type workloadIdentity struct {
	// fargateTaskARN is non-empty when otel-agent is running as an ECS Fargate task
	// and the task ARN was fetched successfully.
	fargateTaskARN string
	// aca is non-nil when otel-agent is running as an Azure Container Apps replica.
	aca *acaIdentity
	// azureAppService is non-nil when otel-agent is running in an Azure App
	// Service web app or function app.
	azureAppService *azureAppServiceIdentity
	// gcpServerless is non-nil when otel-agent is running as a Cloud Run service
	// or function instance and its metadata was fetched successfully.
	gcpServerless *gcpServerlessIdentity
}

// detectWorkloadIdentity checks whether otel-agent is running on ECS Fargate,
// Azure Container Apps, an Azure App Service web app or Cloud Run
// (service or function). It makes a network call on ECS Fargate (the ECS Task
// Metadata Endpoint v4) and on Cloud Run (the GCP metadata server), so callers
// go through workloadIdentityCache rather than calling it on every flush.
//
// It returns an error only when the platform was recognized but its metadata
// lookup failed, a possibly transient condition worth retrying. Off any of these
// platforms it returns an empty identity and no error.
func detectWorkloadIdentity(ctx context.Context) (workloadIdentity, error) {
	switch {
	case isECSFargate():
		taskARN, err := fetchECSTaskARN(ctx)
		if err != nil {
			return workloadIdentity{}, fmt.Errorf("failed to fetch ECS task ARN: %w", err)
		}
		return workloadIdentity{fargateTaskARN: taskARN}, nil
	case isAzureContainerApps():
		return workloadIdentity{
			aca: &acaIdentity{
				replica:        os.Getenv(containerAppReplicaNameEnvVar),
				name:           os.Getenv(containerAppNameEnvVar),
				subscriptionID: os.Getenv(azureSubscriptionIDEnvVar),
				resourceGroup:  os.Getenv(azureResourceGroupEnvVar),
			},
		}, nil
	case isAzureAppServiceWebApp():
		return workloadIdentity{azureAppService: detectAzureAppServiceIdentity()}, nil
	case isCloudRun():
		md, err := fetchGCPServerlessMetadata(ctx)
		if err != nil {
			return workloadIdentity{}, fmt.Errorf("failed to fetch GCP metadata: %w", err)
		}
		_, isFunction := os.LookupEnv(cloudRunFunctionTargetEnvVar)
		return workloadIdentity{
			gcpServerless: &gcpServerlessIdentity{
				isFunction:  isFunction,
				instance:    md.instanceID,
				serviceName: os.Getenv(cloudRunServiceEnvVar),
				projectID:   md.projectID,
				location:    md.region,
			},
		}, nil
	default:
		return workloadIdentity{}, nil
	}
}

// metadataHTTPClient is used for the instance-local metadata endpoints (the ECS
// Task Metadata Endpoint v4 and the GCP metadata server). Unlike
// http.DefaultClient it never goes through HTTP_PROXY/HTTPS_PROXY: a proxy can't
// reach these endpoints, so without a NO_PROXY entry for them every lookup would
// fail and the workload would never be identified. Google's own metadata client
// disables proxying for the same reason. It's a variable so tests can swap it.
var metadataHTTPClient = newMetadataHTTPClient()

func newMetadataHTTPClient() *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	return &http.Client{Transport: transport}
}

// workloadIdentityRetryInterval is how long workloadIdentityCache waits after a
// failed metadata lookup before trying again.
const workloadIdentityRetryInterval = time.Minute

// workloadIdentityCache holds the result of detectWorkloadIdentity. A workload's
// identity can't change over the life of the process, so a successful detection
// is kept forever. A failed metadata lookup is not: caching it would leave the
// process without a workload identity until restart, and on Cloud Run, whose
// telemetry usually carries no host, without any running metric at all. Failed
// lookups are retried at most once per workloadIdentityRetryInterval, so a
// platform whose metadata never answers (e.g. Knative off GCP) doesn't block
// every flush.
type workloadIdentityCache struct {
	// detect and now are swapped out in tests.
	detect func(context.Context) (workloadIdentity, error)
	now    func() time.Time

	mu        sync.Mutex
	resolved  bool
	inFlight  bool
	wi        workloadIdentity
	nextRetry time.Time
	failures  int
}

func newWorkloadIdentityCache() *workloadIdentityCache {
	return &workloadIdentityCache{detect: detectWorkloadIdentity, now: time.Now}
}

// get returns the cached identity, detecting it first if it hasn't been
// resolved yet and no retry is pending. While unresolved it returns an empty
// identity, so the host-attributed running metric is used.
//
// The lock isn't held during detection, which can block on metadata requests
// for seconds: one caller claims the lookup by setting inFlight, and concurrent
// callers return an empty identity instead of waiting for it.
func (c *workloadIdentityCache) get(ctx context.Context, logger *zap.Logger) workloadIdentity {
	c.mu.Lock()
	if c.resolved {
		wi := c.wi
		c.mu.Unlock()
		return wi
	}
	now := c.now()
	if c.inFlight || now.Before(c.nextRetry) {
		c.mu.Unlock()
		return workloadIdentity{}
	}
	c.inFlight = true
	c.mu.Unlock()

	wi, err := c.detect(ctx)

	c.mu.Lock()
	defer c.mu.Unlock()
	c.inFlight = false
	if err != nil {
		c.failures++
		c.nextRetry = c.now().Add(workloadIdentityRetryInterval)
		// Warn on the first failure only: off GCP with K_SERVICE set, every
		// retry fails, and a warning per minute would be noise.
		log := logger.Debug
		if c.failures == 1 {
			log = logger.Warn
		}
		log("workload metadata lookup failed; using the host-based running metric and retrying later",
			zap.Error(err), zap.Duration("retry_in", workloadIdentityRetryInterval))
		return workloadIdentity{}
	}

	c.resolved = true
	c.wi = wi
	return wi
}

// detectAzureAppServiceIdentity reads the App Service identity from the platform
// env vars. The subscription ID is the part of WEBSITE_OWNER_NAME before the
// "+", the same derivation pkg/trace/traceutil uses. Unlike Azure Container
// Apps, App Service sets all of these itself, so there are no DD_AZURE_*
// fallbacks.
func detectAzureAppServiceIdentity() *azureAppServiceIdentity {
	subscriptionID := ""
	if owner, _, found := strings.Cut(os.Getenv(websiteOwnerNameEnvVar), "+"); found {
		subscriptionID = owner
	}
	return &azureAppServiceIdentity{
		name:           os.Getenv(websiteSiteNameEnvVar),
		subscriptionID: subscriptionID,
		resourceGroup:  os.Getenv(websiteResourceGroupEnvVar),
		instance:       os.Getenv(computerNameEnvVar),
	}
}
