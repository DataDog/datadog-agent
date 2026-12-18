// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package serverlessaasimpl implements Azure App Service extension metadata.
package serverlessaasimpl

import (
	"maps"
	"os"
	"strings"

	"github.com/google/uuid"

	"github.com/DataDog/datadog-agent/comp/core/config"
	hostnameinterface "github.com/DataDog/datadog-agent/comp/core/hostname/hostnameinterface/def"
	log "github.com/DataDog/datadog-agent/comp/core/log/def"
	"github.com/DataDog/datadog-agent/comp/metadata/internal/agentmetadata"
	"github.com/DataDog/datadog-agent/comp/metadata/internal/util"
	runnerdef "github.com/DataDog/datadog-agent/comp/metadata/runner/def"
	serverlessaasdef "github.com/DataDog/datadog-agent/comp/metadata/serverlessaas/def"
	"github.com/DataDog/datadog-agent/pkg/serializer"
	"github.com/DataDog/datadog-agent/pkg/serializer/marshaler"
	"github.com/DataDog/datadog-agent/pkg/util/azureserverless"
)

const (
	aasMetadataFlavor = "serverless-extension"

	reportReasonStartup  = "startup"
	reportReasonPeriodic = "periodic"

	workloadTypeAzureAppService = "azure_app_service"
	workloadTypeAzureFunction   = "azure_function"
)

type serverlessAASComp struct {
	payload   util.InventoryPayload
	data      *agentmetadata.Data
	fields    map[string]interface{}
	conf      config.Component
	log       log.Component
	hostname  hostnameinterface.Component
	uuid      string
	submitted bool
}

// Requires defines the dependencies for the AAS metadata component.
type Requires struct {
	Config     config.Component
	Hostname   hostnameinterface.Component
	Log        log.Component
	Serializer serializer.MetricSerializer
}

// Provides defines the output of the AAS metadata component.
type Provides struct {
	Comp     serverlessaasdef.Component
	Provider runnerdef.Provider
}

// NewComponent registers the AAS provider with the shared metadata runner.
func NewComponent(deps Requires) Provides {
	c := &serverlessAASComp{
		conf:     deps.Config,
		log:      deps.Log,
		hostname: deps.Hostname,
		uuid:     uuid.New().String(),
	}
	metadataSerializer := submissionRecordingSerializer{
		MetricSerializer: deps.Serializer,
		onSubmitted:      c.recordSubmission,
	}
	c.payload = util.CreateInventoryPayload(deps.Config, deps.Log, metadataSerializer, c.getPayload, "serverlessaas.json")
	c.payload.SetFirstRunDelay(0)
	c.payload.Enabled = c.payload.Enabled && deps.Config.GetBool("serverless.aas_extension_metadata_enabled")
	if c.payload.Enabled {
		c.fields = buildFields(deps.Log)
	}

	return Provides{
		Comp:     c,
		Provider: c.payload.MetadataProvider(),
	}
}

// InventoryPayload serializes collection and submission. The shared Data helper
// is private to this provider, and each report gets its own field snapshot.
func (c *serverlessAASComp) getPayload() marshaler.TypedJSONMarshaler {
	if c.fields == nil {
		return nil
	}
	fields := maps.Clone(c.fields)
	fields["dd_env"] = c.conf.GetString("env")
	fields["dd_site"] = c.conf.GetString("site")
	if c.submitted {
		fields["report_reason"] = reportReasonPeriodic
	}
	if c.data == nil {
		c.data = agentmetadata.NewData(c.conf, c.log, c.hostname)
		c.data.Init()
	}
	return c.data.GetPayload(fields, c.uuid)
}

func (c *serverlessAASComp) recordSubmission() {
	c.submitted = true
}

type submissionRecordingSerializer struct {
	serializer.MetricSerializer
	onSubmitted func()
}

func (s submissionRecordingSerializer) SendMetadata(payload marshaler.JSONMarshaler) error {
	if err := s.MetricSerializer.SendMetadata(payload); err != nil {
		return err
	}
	s.onSubmitted()
	return nil
}

// buildFields returns nil when the resource ID is unavailable, preventing submission.
func buildFields(logger log.Component) map[string]interface{} {
	slot, err := azureserverless.Slot()
	if err != nil {
		logger.Warnf("Error getting the Azure App Service slot: %v", err)
	}
	metadata := readAppServiceMetadata(slot)
	if metadata.resourceID == "" {
		return nil
	}

	return map[string]interface{}{
		"flavor":                aasMetadataFlavor,
		"report_reason":         reportReasonStartup,
		"resource_id":           metadata.resourceID,
		"parent_resource_id":    metadata.parentResourceID,
		"resource_name":         metadata.siteName,
		"workload_type":         workloadType(),
		"region":                os.Getenv("REGION_NAME"),
		"azure_subscription_id": metadata.subscriptionID,
		"azure_resource_group":  metadata.resourceGroup,
		"runtime":               metadata.runtime,
		"extension_version":     metadata.extensionVersion,
		"dd_service":            os.Getenv("DD_SERVICE"),
		"dd_version":            os.Getenv("DD_VERSION"),
	}
}

func workloadType() string {
	if strings.TrimSpace(os.Getenv("WEBSITE_SITE_NAME")) == "" {
		return ""
	}
	if _, isFunctionApp := os.LookupEnv("FUNCTIONS_WORKER_RUNTIME"); isFunctionApp {
		return workloadTypeAzureFunction
	}
	return workloadTypeAzureAppService
}

type appServiceMetadata struct {
	resourceID       string
	parentResourceID string
	siteName         string
	subscriptionID   string
	resourceGroup    string
	runtime          string
	extensionVersion string
}

// Read environment values directly to avoid pulling traceutil's protobuf dependencies into dogstatsd.
// A slot other than the production slot has the lowercase site ID as its parent.
func readAppServiceMetadata(slot string) appServiceMetadata {
	siteName := os.Getenv("WEBSITE_SITE_NAME")
	resourceGroup := os.Getenv("WEBSITE_RESOURCE_GROUP")
	ownerName := os.Getenv("WEBSITE_OWNER_NAME")
	subscriptionID := ""
	if parts := strings.SplitN(ownerName, "+", 2); len(parts) == 2 {
		subscriptionID = parts[0]
	}

	parentResourceID := ""
	if slot != "" && slot != azureserverless.ProductionSlot {
		parentResourceID = strings.ToLower(azureserverless.ResourceID(subscriptionID, resourceGroup, siteName, ""))
	}

	return appServiceMetadata{
		resourceID:       strings.ToLower(azureserverless.ResourceID(subscriptionID, resourceGroup, siteName, slot)),
		parentResourceID: parentResourceID,
		siteName:         siteName,
		subscriptionID:   subscriptionID,
		resourceGroup:    resourceGroup,
		runtime:          appServiceRuntime(),
		extensionVersion: firstNonEmptyEnv("DD_AAS_EXTENSION_VERSION", "DD_AAS_JAVA_EXTENSION_VERSION", "DD_AAS_DOTNET_EXTENSION_VERSION"),
	}
}

func appServiceRuntime() string {
	if runtime := strings.TrimSpace(os.Getenv("FUNCTIONS_WORKER_RUNTIME")); runtime != "" {
		return runtime
	}
	if os.Getenv("WEBSITE_STACK") == "JAVA" {
		return "Java"
	}
	if os.Getenv("WEBSITE_NODE_DEFAULT_VERSION") != "" {
		return "Node.js"
	}
	return ".NET"
}

func firstNonEmptyEnv(names ...string) string {
	for _, name := range names {
		if value := os.Getenv(name); value != "" {
			return value
		}
	}
	return ""
}
