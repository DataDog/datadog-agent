// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package azure provides utilities to detect Azure cloud provider.
package azure

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/cenkalti/backoff/v7"

	"github.com/DataDog/datadog-agent/pkg/config/model"
	pkgconfigsetup "github.com/DataDog/datadog-agent/pkg/config/setup"
	configutils "github.com/DataDog/datadog-agent/pkg/config/utils"
	"github.com/DataDog/datadog-agent/pkg/util/cachedfetch"
	"github.com/DataDog/datadog-agent/pkg/util/hostname/validate"
	httputils "github.com/DataDog/datadog-agent/pkg/util/http"
)

// declare these as vars not const to ease testing
var (
	metadataURL = "http://169.254.169.254"

	// CloudProviderName contains the inventory name of for EC2
	CloudProviderName = "Azure"
)

const (
	hostnameStyleSetting      = "azure_hostname_style"
	metadataAPIVersionSetting = "azure_metadata_api_version"

	hostnameFetchInitialInterval = 500 * time.Millisecond
	hostnameFetchMaxElapsedTime  = 3 * time.Second
)

// GetMetadataAPIVersion returns the Azure metadata API version query parameter used by the agent
func GetMetadataAPIVersion() string {
	return "api-version=" + pkgconfigsetup.Datadog().GetString(metadataAPIVersionSetting)
}

// IsRunningOn returns true if the agent is running on Azure
func IsRunningOn(ctx context.Context) bool {
	if isChassisAssetTagAzure() {
		return true
	}
	if _, err := GetHostAliases(ctx); err == nil {
		return true
	}
	return false
}

// errInvalidVMID doesn't include the rejected value: a response that isn't a
// vmId can be an HTML page or a proxy error, and some carry login URLs or
// session tokens.
var errInvalidVMID = errors.New("vmId is not a UUID")

var vmIDPattern = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

var vmIDFetcher = cachedfetch.Fetcher{
	Name: "Azure vmID",
	Attempt: func(ctx context.Context) (interface{}, error) {
		res, err := getResponseWithMaxLength(ctx,
			fmt.Sprintf("%s/metadata/instance/compute/vmId?%s&format=text", metadataURL, GetMetadataAPIVersion()),
			pkgconfigsetup.Datadog().GetInt("metadata_endpoints_max_hostname_size"))
		if err != nil {
			return nil, fmt.Errorf("Azure HostAliases: unable to query metadata endpoint: %s", err)
		}
		// The vmId is also the evidence that the Agent runs on Azure when the
		// DMI asset tag is missing (see IsRunningOn). Reject anything that isn't
		// one, such as an IMDS JSON error or a captive portal page served with a
		// 200 status, so that it isn't reported as a host alias or cached.
		if !vmIDPattern.MatchString(res) {
			return nil, fmt.Errorf("Azure HostAliases: %w", errInvalidVMID)
		}
		return []string{res}, nil
	},
}

// GetHostAliases returns the VM ID from the Azure Metadata api
func GetHostAliases(ctx context.Context) ([]string, error) {
	return vmIDFetcher.FetchStringSlice(ctx)
}

var resourceGroupNameFetcher = cachedfetch.Fetcher{
	Name: "Azure Cluster Name",
	Attempt: func(ctx context.Context) (interface{}, error) {
		rg, err := getResponse(ctx,
			fmt.Sprintf("%s/metadata/instance/compute/resourceGroupName?%s&format=text", metadataURL, GetMetadataAPIVersion()))
		if err != nil {
			return "", fmt.Errorf("unable to query metadata endpoint: %s", err)
		}
		return rg, nil
	},
}

// GetClusterName returns the name of the cluster containing the current VM by parsing the resource group name.

func GetClusterName(ctx context.Context) (string, error) {
	all, err := resourceGroupNameFetcher.FetchString(ctx)
	if err != nil {
		return "", err
	}

	return ParseClusterNameFromResourceGroup(all)
}

// ParseClusterNameFromResouceGroup expects the rg name to have the format (MC|mc)_resource-group_cluster-name_zone
func ParseClusterNameFromResourceGroup(rg string) (string, error) {
	splitAll := strings.Split(rg, "_")
	if len(splitAll) < 4 || strings.ToLower(splitAll[0]) != "mc" {
		return "", fmt.Errorf("cannot parse the clustername from resource group name: %s", rg)
	}

	return splitAll[len(splitAll)-2], nil
}

// GetNTPHosts returns the NTP hosts for Azure if it is detected as the cloud provider, otherwise an empty array.
// Demo: https://docs.microsoft.com/en-us/azure/virtual-machines/linux/time-sync
func GetNTPHosts(ctx context.Context) []string {
	if IsRunningOn(ctx) {
		return []string{"time.windows.com"}
	}

	return nil
}

var instanceTypeFetcher = cachedfetch.Fetcher{
	Name: "Azure Instance Type",
	Attempt: func(ctx context.Context) (interface{}, error) {
		instanceType, err := getResponse(ctx,
			fmt.Sprintf("%s/metadata/instance/compute/vmSize?%s&format=text", metadataURL, GetMetadataAPIVersion()))
		if err != nil {
			return "", fmt.Errorf("failed to get Azure instance type: %s", err)
		}
		return instanceType, nil
	},
}

// GetInstanceType returns the instance type as reported by Azure instance metadata.
func GetInstanceType(ctx context.Context) (string, error) {
	return instanceTypeFetcher.FetchString(ctx)
}

func getResponseWithMaxLength(ctx context.Context, endpoint string, maxLength int) (string, error) {
	result, err := getResponse(ctx, endpoint)
	if err != nil {
		return result, err
	}
	if len(result) > maxLength {
		return "", fmt.Errorf("%v gave a response with length > to %v", endpoint, maxLength)
	}
	return result, err
}

func getResponse(ctx context.Context, url string) (string, error) {
	if !configutils.IsCloudProviderEnabled(CloudProviderName, pkgconfigsetup.Datadog()) {
		return "", errors.New("cloud provider is disabled by configuration")
	}

	timeout := time.Duration(pkgconfigsetup.Datadog().GetInt("azure_metadata_timeout")) * time.Millisecond
	return httputils.Get(ctx, url, map[string]string{"Metadata": "true"}, timeout, pkgconfigsetup.Datadog())
}

// GetHostname returns hostname based on Azure instance metadata.
func GetHostname(ctx context.Context) (string, error) {
	return getHostnameWithConfig(ctx, pkgconfigsetup.Datadog())
}

var instanceMetaFetcher = cachedfetch.Fetcher{
	Name: "Azure Instance Metadata",
	Attempt: func(ctx context.Context) (interface{}, error) {
		metadataJSON, err := getResponse(ctx,
			fmt.Sprintf("%s/metadata/instance/compute?%s", metadataURL, GetMetadataAPIVersion()))
		if err != nil {
			return "", fmt.Errorf("failed to get Azure instance metadata: %s", err)
		}
		return metadataJSON, nil
	},
}

func fetchInstanceMetadataWithRetry(ctx context.Context) (string, error) {
	if !configutils.IsCloudProviderEnabled(CloudProviderName, pkgconfigsetup.Datadog()) {
		return instanceMetaFetcher.FetchString(ctx)
	}

	expBackoff := backoff.NewExponentialBackOff()
	expBackoff.InitialInterval = hostnameFetchInitialInterval

	return backoff.Retry(ctx, func() (string, error) {
		return instanceMetaFetcher.FetchString(ctx)
	}, backoff.WithBackOff(expBackoff), backoff.WithMaxElapsedTime(hostnameFetchMaxElapsedTime))
}

func getHostnameWithConfig(ctx context.Context, config model.Config) (string, error) {
	style := config.GetString(hostnameStyleSetting)

	if style == "os" {
		return "", errors.New("azure_hostname_style is set to 'os'")
	}

	metadataJSON, err := fetchInstanceMetadataWithRetry(ctx)
	if err != nil {
		return "", err
	}

	var metadata struct {
		VMID              string
		Name              string
		ResourceGroupName string
		SubscriptionID    string
	}
	if err := json.Unmarshal([]byte(metadataJSON), &metadata); err != nil {
		return "", fmt.Errorf("failed to parse Azure instance metadata: %s", err)
	}

	var name string
	switch style {
	case "vmid":
		name = metadata.VMID
	case "name":
		name = metadata.Name
	case "name_and_resource_group":
		name = fmt.Sprintf("%s.%s", metadata.Name, metadata.ResourceGroupName)
	case "full":
		name = fmt.Sprintf("%s.%s.%s", metadata.Name, metadata.ResourceGroupName, metadata.SubscriptionID)
	default:
		return "", fmt.Errorf("invalid azure_hostname_style value: %s", style)
	}

	if err := validate.ValidHostname(name); err != nil {
		return "", err
	}

	return name, nil
}

var hostCCRIDFetcher = cachedfetch.Fetcher{
	Name: "Azure Host CCRID",
	Attempt: func(ctx context.Context) (interface{}, error) {
		rg, err := getResponse(ctx,
			fmt.Sprintf("%s/metadata/instance/compute/resourceId?%s&format=text", metadataURL, GetMetadataAPIVersion()))
		if err != nil {
			return "", fmt.Errorf("unable to query metadata endpoint: %s", err)
		}
		return rg, nil
	},
}

// GetHostCCRID returns the Canonical Cloud Resource ID for the Azure host
func GetHostCCRID(ctx context.Context) (string, error) {
	caseInsensitiveCCRID, err := hostCCRIDFetcher.FetchString(ctx)
	if err != nil {
		return "", err
	}
	// Azure APIs are inconsistent with handling case, so it is recommended to
	// lower-case returned strings that represent stable IDs
	// https://learn.microsoft.com/en-us/azure/azure-resource-manager/management/move-resource-group-and-subscription?tabs=azure-cli
	return strings.ToLower(caseInsensitiveCCRID), nil
}

var publicIPv4Fetcher = cachedfetch.Fetcher{
	Name: "Azure Public IP",
	Attempt: func(ctx context.Context) (interface{}, error) {
		publicIPv4, err := getResponse(ctx,
			fmt.Sprintf("%s/metadata/instance/network/interface/0/ipv4/ipAddress/0/publicIpAddress?%s&format=text", metadataURL, GetMetadataAPIVersion()))
		if err != nil {
			return "", fmt.Errorf("failed to get Azure public ip: %s", err)
		}

		return publicIPv4, nil
	},
}

// GetPublicIPv4 returns the public IPv4 address of the current Azure instance
func GetPublicIPv4(ctx context.Context) (string, error) {
	return publicIPv4Fetcher.FetchString(ctx)
}

type instanceMetadata struct {
	SubscriptionID string `json:"subscriptionId"`
}

// GetSubscriptionID returns the subscription ID of the current Azure instance
func GetSubscriptionID(ctx context.Context) (string, error) {
	body, err := instanceMetaFetcher.FetchString(ctx)
	if err != nil {
		return "", err
	}

	var metadata instanceMetadata
	if err := json.Unmarshal([]byte(body), &metadata); err != nil {
		return "", err
	}

	return metadata.SubscriptionID, nil
}
