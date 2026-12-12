// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

package gcp

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
	"unicode/utf8"

	"github.com/DataDog/datadog-agent/test/e2e-framework/common/config"
	"github.com/DataDog/datadog-agent/test/e2e-framework/common/namer"
	"github.com/pulumi/pulumi-gcp/sdk/v10/go/gcp"
	"github.com/pulumi/pulumi/sdk/v3/go/pulumi"
	pulumiConfig "github.com/pulumi/pulumi/sdk/v3/go/pulumi/config"
)

const (
	gcpConfigNamespace = "gcp"
	gcpNamerNamespace  = "gcp"

	// MaxResourceLabelValueLen is the maximum length allowed by GCP for a
	// resource label value (in bytes). Values longer than this are rejected
	// by the API with `Resource_labels.value must be less than 63 bytes`.
	// See https://cloud.google.com/resource-manager/docs/labels-overview.
	MaxResourceLabelValueLen = 63
)

// TruncateLabelValue truncates v to at most MaxResourceLabelValueLen bytes
// without splitting a multi-byte UTF-8 rune. GCP rejects label values longer
// than MaxResourceLabelValueLen bytes; a naive byte slice could cut through the
// middle of a rune and make Pulumi send a corrupted value, so any trailing
// partial rune is dropped.
func TruncateLabelValue(v string) string {
	if len(v) <= MaxResourceLabelValueLen {
		return v
	}
	truncated := v[:MaxResourceLabelValueLen]
	for len(truncated) > 0 && !utf8.ValidString(truncated) {
		truncated = truncated[:len(truncated)-1]
	}
	return truncated
}

const (
	// GCP Infra
	DDInfraDefaultPublicKeyPath            = "gcp/defaultPublicKeyPath"
	DDInfraDefaultPrivateKeyPath           = "gcp/defaultPrivateKeyPath"
	DDInfraDefaultPrivateKeyPassword       = "gcp/defaultPrivateKeyPassword"
	DDInfraDefaultInstanceTypeParamName    = "gcp/defaultInstanceType"
	DDInfraDefaultNetworkNameParamName     = "gcp/defaultNetworkName"
	DDInfraDefaultSubnetNameParamName      = "gcp/defaultSubnet"
	DDInfraDefaultRegionNameParamName      = "gcp/defaultRegion"
	DDInfraDefaultZoneNameParamName        = "gcp/defaultZone"
	DDInfraDefaultInternalRegistry         = "gcp/defaultInternalRegistry"
	DDInfraDefaultPullThroughCacheRegistry = "gcp/defaultPullThroughCacheRegistry"
	DDInfraDefautVMServiceAccountParamName = "gcp/defaultVMServiceAccount"
	DDInfraGKEEnableAutopilot              = "gcp/gke/enableAutopilot"
	DDInfraGKENodeCountParamName           = "gcp/gke/nodeCount"
	DDInfraOpenShiftPullSecretPath         = "gcp/openshift/pullSecretPath"
	DDInfraOpenShiftCPUs                   = "gcp/openshift/cpus"
	DDInfraOpenShiftMemory                 = "gcp/openshift/memory"
	DDInfraOpenShiftDisk                   = "gcp/openshift/disk"
	DDInfraEnableNestedVirtualization      = "gcp/enableNestedVirtualization"
)

type Environment struct {
	*config.CommonEnvironment

	Namer namer.Namer

	envDefault environmentDefault
}

var _ config.Env = (*Environment)(nil)
var pulumiEnvVariables = []string{"GOOGLE_APPLICATION_CREDENTIALS"}

func NewEnvironment(ctx *pulumi.Context) (Environment, error) {
	env := Environment{
		Namer: namer.NewNamer(ctx, gcpNamerNamespace),
	}
	commonEnv, err := config.NewCommonEnvironment(ctx)
	if err != nil {
		return Environment{}, err
	}
	env.CommonEnvironment = &commonEnv
	env.envDefault = getEnvironmentDefault(config.FindEnvironmentName(commonEnv.InfraEnvironmentNames(), gcpNamerNamespace))

	if scenario := pulumiConfig.Get(ctx, "scenario"); strings.Contains(scenario, "openshift") {
		env.envDefault.ddInfra.openshift.nestedVirtualization = true
	}

	// TODO: Remove this when we find a better way to automatically log in
	logIn(ctx)

	defaultLabels := env.ResourcesTags()
	defaultLabels = defaultLabels.ToStringMapOutput().ApplyT(func(labels map[string]string) map[string]string {
		for k, v := range labels {
			labels[k] = TruncateLabelValue(strings.ReplaceAll(strings.ToLower(v), ".", "-"))
		}
		return labels
	}).(pulumi.StringMapOutput)

	gcpProvider, err := gcp.NewProvider(ctx, string(config.ProviderGCP), &gcp.ProviderArgs{
		Project:       pulumi.StringPtr(env.envDefault.gcp.project),
		Region:        pulumi.StringPtr(env.envDefault.gcp.region),
		Zone:          pulumi.StringPtr(env.envDefault.gcp.zone),
		DefaultLabels: defaultLabels,
	})
	if err != nil {
		return Environment{}, err
	}
	env.RegisterProvider(config.ProviderGCP, gcpProvider)

	return env, nil
}

func logIn(ctx *pulumi.Context) {
	// Don't log in if the env variables are already set
	envVariablesSet := false
	for _, envVar := range pulumiEnvVariables {
		if os.Getenv(envVar) != "" {
			fmt.Printf("The env variable %s is set\n", envVar)
			envVariablesSet = true
			break
		}
	}

	// Passing the environment variable is not enough for the gcloud CLI to work, per https://cloud.google.com/docs/authentication/provide-credentials-adc
	// We need the CLI to be working for accessing GKE cluster with Pulumi Kubernetes provider.
	if path, ok := os.LookupEnv("GOOGLE_APPLICATION_CREDENTIALS"); ok {
		cmd := exec.Command("gcloud", "auth", "activate-service-account", "--key-file", path)
		_, err := cmd.Output()
		if err != nil {
			ctx.Log.Error(fmt.Sprintf("Error running `gcloud auth activate-service-account --key-file %s`: %v", path, err), nil)
		}
	}

	if envVariablesSet {
		return
	}

	cmd := exec.Command("gcloud", "auth", "application-default", "print-access-token")

	// There's no error if the token exists and is still valid
	if err := cmd.Run(); err != nil {
		// Login if the token is not valid anymore
		cmd = exec.Command("gcloud", "auth", "application-default", "login")
		_, err := cmd.Output()

		if err != nil {
			ctx.Log.Error(fmt.Sprintf("Error running `gcloud auth application-default login`: %v", err), nil)
		}
	}
}

// Cross Cloud Provider config

func (e *Environment) InternalRegistry() string {
	return e.GetStringWithDefault(e.InfraConfig, DDInfraDefaultInternalRegistry, e.envDefault.ddInfra.defaultInternalRegistry)
}

func (e *Environment) InternalDockerhubMirror() string {
	return "registry-1.docker.io"
}

// DatadogPublicRegistry returns registry.datadoghq.com: the official Datadog registry (backed by Google Artifact Registry).
func (e *Environment) DatadogPublicRegistry() string {
	return "registry.datadoghq.com"
}

// DatadogDevRegistry returns registry.datadoghq.com: no Docker Hub cache is available, and Docker Hub rate-limits anonymous pulls.
func (e *Environment) DatadogDevRegistry() string {
	return "registry.datadoghq.com"
}

// PullThroughCacheRegistry returns the base registry hosting upstream pull-through caches,
// or "" when no pull-through cache is configured.
func (e *Environment) PullThroughCacheRegistry() string {
	return e.GetStringWithDefault(e.InfraConfig, DDInfraDefaultPullThroughCacheRegistry, e.envDefault.ddInfra.defaultPullThroughCacheRegistry)
}

func (e *Environment) InternalRegistryImageTagExists(_, _ string) (bool, error) {
	return true, nil
}

func (e *Environment) InternalRegistryFullImagePathExists(_ string) (bool, error) {
	return true, nil
}

// Common

func (e *Environment) DefaultPublicKeyPath() string {
	return e.InfraConfig.Get(DDInfraDefaultPublicKeyPath)
}

func (e *Environment) DefaultPrivateKeyPath() string {
	return e.InfraConfig.Get(DDInfraDefaultPrivateKeyPath)
}

func (e *Environment) DefaultPrivateKeyPassword() string {
	return e.InfraConfig.Get(DDInfraDefaultPrivateKeyPassword)
}

func (e *Environment) DefaultNetworkName() string {
	return e.GetStringWithDefault(e.InfraConfig, DDInfraDefaultNetworkNameParamName, e.envDefault.ddInfra.defaultNetworkName)
}

func (e *Environment) DefaultSubnet() string {
	return e.GetStringWithDefault(e.InfraConfig, DDInfraDefaultSubnetNameParamName, e.envDefault.ddInfra.defaultSubnetName)
}

func (e *Environment) GetCommonEnvironment() *config.CommonEnvironment {
	return e.CommonEnvironment
}

func (e *Environment) DefaultInstanceType() string {
	return e.GetStringWithDefault(e.InfraConfig, DDInfraDefaultInstanceTypeParamName, e.envDefault.ddInfra.defaultInstanceType)
}

func (e *Environment) DefaultGKENodeCount() int {
	return e.GetIntWithDefault(e.InfraConfig, DDInfraGKENodeCountParamName, e.envDefault.ddInfra.defaultGKENodeCount)
}

func (e *Environment) DefaultVMServiceAccount() string {
	return e.GetStringWithDefault(e.InfraConfig, DDInfraDefautVMServiceAccountParamName, e.envDefault.ddInfra.defaultVMServiceAccount)
}

// GKEAutopilot Whether to enable GKE Autopilot or not
func (e *Environment) GKEAutopilot() bool {
	return e.GetBoolWithDefault(e.InfraConfig, DDInfraGKEEnableAutopilot, e.envDefault.ddInfra.gke.autopilot)
}

// Region returns the default region for the GCP environment
func (e *Environment) Region() string {
	return e.GetStringWithDefault(e.InfraConfig, DDInfraDefaultRegionNameParamName, e.envDefault.gcp.region)
}

// Zone returns the default zone for the GCP environment
func (e *Environment) Zone() string {
	return e.GetStringWithDefault(e.InfraConfig, DDInfraDefaultZoneNameParamName, e.envDefault.gcp.zone)
}

// OpenShiftPullSecretPath returns the path to the OpenShift pull secret file
func (e *Environment) OpenShiftPullSecretPath() string {
	return e.InfraConfig.Get(DDInfraOpenShiftPullSecretPath)
}

// OpenShiftCPUs returns the number of CPUs to allocate to the CRC cluster (default: 12).
func (e *Environment) OpenShiftCPUs() string {
	if v := e.InfraConfig.Get(DDInfraOpenShiftCPUs); v != "" {
		return v
	}
	return "12"
}

// OpenShiftMemory returns the memory in MB to allocate to the CRC cluster (default: 32768).
func (e *Environment) OpenShiftMemory() string {
	if v := e.InfraConfig.Get(DDInfraOpenShiftMemory); v != "" {
		return v
	}
	return "32768"
}

// OpenShiftDisk returns the disk size in GB to allocate to the CRC cluster (default: 100).
func (e *Environment) OpenShiftDisk() string {
	if v := e.InfraConfig.Get(DDInfraOpenShiftDisk); v != "" {
		return v
	}
	return "100"
}

// EnableNestedVirtualization returns whether to enable nested virtualization
func (e *Environment) EnableNestedVirtualization() bool {
	return e.GetBoolWithDefault(e.InfraConfig, DDInfraEnableNestedVirtualization, e.envDefault.ddInfra.openshift.nestedVirtualization)
}
