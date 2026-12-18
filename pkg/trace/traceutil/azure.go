// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package traceutil

import (
	"os"
	"runtime"
	"sync"

	"github.com/DataDog/datadog-agent/pkg/trace/log"
	"github.com/DataDog/datadog-agent/pkg/util/azureserverless"
)

// Exported AAS tag keys form the contract other packages read out of the map
// returned by GetAppServicesTags.
const (
	AASInstanceID       = "aas.environment.instance_id"
	AASInstanceName     = "aas.environment.instance_name"
	AASOperatingSystem  = "aas.environment.os"
	AASRuntime          = "aas.environment.runtime"
	AASExtensionVersion = "aas.environment.extension_version"
	AASFunctionRuntime  = "aas.environment.function_runtime"
	AASResourceGroup    = "aas.resource.group"
	AASResourceID       = "aas.resource.id"
	AASSiteKind         = "aas.site.kind"
	AASSiteName         = "aas.site.name"
	AASSiteSlot         = "aas.site.slot"
	AASSiteType         = "aas.site.type"
	AASSubscriptionID   = "aas.subscription.id"

	dotnetFramework    = ".NET"
	nodeFramework      = "Node.js"
	javaFramework      = "Java"
	pythonFramework    = "Python"
	phpFramework       = "PHP"
	goFramework        = "Go"
	containerFramework = "Container"
	unknown            = "unknown"

	appService = "app"
)

// slotErrorOnce limits the slot error to one log line for each process.
var slotErrorOnce sync.Once

// GetAppServicesTags returns the env vars pulled from the Azure App Service instance.
// In some cases we will need to add extra tags for function apps.
func GetAppServicesTags() map[string]string {
	siteName := os.Getenv("WEBSITE_SITE_NAME")
	ownerName := os.Getenv("WEBSITE_OWNER_NAME")
	resourceGroup := os.Getenv("WEBSITE_RESOURCE_GROUP")
	instanceID := getEnvOrUnknown("WEBSITE_INSTANCE_ID")
	computerName := getEnvOrUnknown("COMPUTERNAME")
	extensionVersion := os.Getenv("DD_AAS_EXTENSION_VERSION")

	// Windows and linux environments provide the OS differently
	// We should grab it from GO's builtin runtime pkg
	websiteOS := runtime.GOOS

	currentRuntime := getRuntime(websiteOS)
	subscriptionID := azureserverless.SubscriptionID(ownerName)
	slot, err := azureserverless.Slot()
	if err != nil && log.IsSet() {
		slotErrorOnce.Do(func() {
			log.Warnf("Error getting the Azure App Service slot: %v", err)
		})
	}
	resourceID := azureserverless.ResourceID(subscriptionID, resourceGroup, siteName, slot)

	tags := map[string]string{
		AASInstanceID:      instanceID,
		AASInstanceName:    computerName,
		AASOperatingSystem: websiteOS,
		AASRuntime:         currentRuntime,
		AASResourceGroup:   resourceGroup,
		AASResourceID:      resourceID,
		AASSiteKind:        appService,
		AASSiteName:        siteName,
		AASSiteType:        appService,
		AASSubscriptionID:  subscriptionID,
	}

	if slot != "" {
		tags[AASSiteSlot] = slot
	}

	// Remove the Java and .NET logic once non-universal extensions are deprecated
	if websiteOS == "windows" {
		if extensionVersion != "" {
			tags[AASExtensionVersion] = extensionVersion
		} else if val := os.Getenv("DD_AAS_JAVA_EXTENSION_VERSION"); val != "" {
			tags[AASExtensionVersion] = val
		} else if val := os.Getenv("DD_AAS_DOTNET_EXTENSION_VERSION"); val != "" {
			tags[AASExtensionVersion] = val
		}
	}

	// Function Apps require a different runtime and kind
	if rt, ok := os.LookupEnv("FUNCTIONS_WORKER_RUNTIME"); ok {
		tags[AASRuntime] = rt
		tags[AASFunctionRuntime] = os.Getenv("FUNCTIONS_EXTENSION_VERSION")
		tags[AASSiteKind] = "functionapp"
	}

	return tags
}

func getEnvOrUnknown(env string) string {
	if val, ok := os.LookupEnv(env); ok {
		return val
	}
	return unknown
}

func getRuntime(websiteOS string) (rt string) {
	switch websiteOS {
	case "windows":
		rt = getWindowsRuntime()
	case "linux", "darwin", "aix":
		rt = getLinuxRuntime()
	default:
		rt = unknown
	}

	return rt
}

func getWindowsRuntime() (rt string) {
	if os.Getenv("WEBSITE_STACK") == "JAVA" {
		rt = javaFramework
	} else if val := os.Getenv("WEBSITE_NODE_DEFAULT_VERSION"); val != "" {
		rt = nodeFramework
	} else {
		// FIXME: Windows AAS only supports Java, Node, and .NET so we can infer this
		// Needs to be inferred because no other env vars give us context on the runtime
		rt = dotnetFramework
	}

	return rt
}

func getLinuxRuntime() (rt string) {
	rt = unknown

	switch os.Getenv("WEBSITE_STACK") {
	case "DOCKER":
		rt = containerFramework
	case "":
		if val := os.Getenv("DOCKER_SERVER_VERSION"); val != "" {
			rt = containerFramework
		}
	case "NODE":
		rt = nodeFramework
	case "PYTHON":
		rt = pythonFramework
	case "JAVA", "TOMCAT":
		rt = javaFramework
	case "DOTNETCORE":
		rt = dotnetFramework
	case "PHP":
		rt = phpFramework
	}

	return rt
}
