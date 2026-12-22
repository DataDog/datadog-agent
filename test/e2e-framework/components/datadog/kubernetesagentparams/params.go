// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

package kubernetesagentparams

import (
	"fmt"

	"go.yaml.in/yaml/v3"

	"github.com/DataDog/datadog-agent/test/e2e-framework/common"
	"github.com/DataDog/datadog-agent/test/e2e-framework/common/config"
	"github.com/DataDog/datadog-agent/test/e2e-framework/common/utils"
	"github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/fakeintake"

	"github.com/pulumi/pulumi/sdk/v3/go/pulumi"
)

const (
	defaultBaseName       = "dda"
	defaultAgentNamespace = "datadog"
	DatadogHelmRepo       = "https://helm.datadoghq.com"
)

// Params defines the parameters for the Kubernetes Agent installation.
// The Params configuration uses the [Functional options pattern].
//
// The available options are:
//   - [WithAgentFullImagePath]
//   - [WithClusterAgentFullImagePath]
//   - [WithPulumiResourceOptions]
//   - [WithDeployWindows]
//   - [WithHostname]
//   - [WithHelmRepoURL]
//   - [WithHelmChartPath]
//   - [WithHelmValues]
//   - [WithNamespace]
//   - [WithOpenShiftControlPlaneMonitoring]
//   - [WithDeployWindows]
//   - [WithFakeintake]
//   - [WithoutLogsContainerCollectAll]
//
// [Functional options pattern]: https://dave.cheney.net/2014/10/17/functional-options-for-friendly-apis

type Params struct {
	// BaseName is the base name used to derive the Helm release and Pulumi resource
	// names for this Agent installation. It defaults to "dda". Override it (e.g. via
	// WithBaseName) when deploying multiple Agent installations in the same cluster to
	// avoid resource name collisions.
	BaseName string
	// AgentFullImagePath is the full path of the docker agent image to use.
	AgentFullImagePath string
	// ClusterAgentFullImagePath is the full path of the docker cluster agent image to use.
	ClusterAgentFullImagePath string
	// AgentImageTag is the agent image tag (e.g. a version like "7.55.0") to use when no
	// full image path is given. Ignored when AgentFullImagePath is set. See
	// WithAgentVersion.
	AgentImageTag string
	// ClusterAgentImageTag is the cluster agent image tag to use when no full image path
	// is given. Ignored when ClusterAgentFullImagePath is set. See WithClusterAgentVersion.
	ClusterAgentImageTag string
	// Namespace is the namespace to deploy the agent to.
	Namespace string
	// Hostname is the hostname of the agent.
	Hostname string
	// HelmRepoURL is the Helm repo URL to use for the agent installation.
	HelmRepoURL string
	// HelmChartPath is the Helm chart path to use for the agent installation.
	HelmChartPath string
	// HelmValues is the Helm values to use for the agent installation.
	HelmValues pulumi.AssetOrArchiveArray
	// ConfigMaps are ConfigMaps to create in Namespace before the Helm release, by name, so
	// that the Helm values can mount them, e.g. in a component the chart gives no confd. See
	// WithConfigMap.
	ConfigMaps map[string]map[string]string
	// PulumiDependsOn is a list of resources to depend on.
	PulumiResourceOptions []pulumi.ResourceOption
	// FakeIntake is the fake intake to use for the agent installation.
	FakeIntake *fakeintake.Fakeintake
	// DeployWindows is a flag to deploy the agent on Windows.
	DeployWindows bool
	// DisableLogsContainerCollectAll is a flag to disable collection of logs from all containers by default.
	DisableLogsContainerCollectAll bool
	// DualShipping is a flag to enable dual shipping.
	DualShipping bool
	// OTelAgent is a flag to deploy the OTel agent.
	OTelAgent bool
	// OTelAgentGateway is a flag to deploy the OTel agent with gateway enabled.
	OTelAgentGateway bool
	// OTelConfig is the OTel configuration to use for the agent installation.
	OTelConfig string
	// OTelGatewayConfig is the OTel configuration to use for the gateway collector installation.
	OTelGatewayConfig string
	// GKEAutopilot is a flag to deploy the agent with only GKE Autopilot compatible values.
	GKEAutopilot bool
	// FIPS is a flag to deploy the agent with FIPS agent image.
	FIPS bool
	// JMX is a flag to deploy the agent with JMX agent image.
	JMX bool
	// WindowsImage is a flag to use Windows-compatible image (multi-arch with Windows).
	WindowsImage bool
	// TimeoutSeconds is the timeout for Helm operations in seconds (default: 300)
	TimeoutSeconds int
	// HelmChartVersion overrides the default Helm chart version for this installation.
	// When empty, the framework default HelmVersion is used.
	HelmChartVersion string
	// OpenShiftControlPlaneMonitoring enables OpenShift control plane monitoring setup.
	OpenShiftControlPlaneMonitoring bool
}

type Option = func(*Params) error

func NewParams(env config.Env, options ...Option) (*Params, error) {
	version := &Params{
		BaseName:      defaultBaseName,
		Namespace:     defaultAgentNamespace,
		HelmRepoURL:   DatadogHelmRepo,
		HelmChartPath: "datadog",
		WindowsImage:  !env.AgentLinuxOnly(),
	}

	if env.AgentLocalChartPath() != "" {
		options = append([]Option{WithHelmChartPath(env.AgentLocalChartPath())}, options...)
		options = append([]Option{WithHelmRepoURL("")}, options...)
	}

	return common.ApplyOption(version, options)
}

// WithBaseName sets the base name used to derive the Helm release and Pulumi
// resource names for the Agent installation. Use it to deploy several Agent
// installations in the same cluster without resource name collisions.
func WithBaseName(baseName string) func(*Params) error {
	return func(p *Params) error {
		p.BaseName = baseName
		return nil
	}
}

// WithClusterName sets the name of the cluster. Should only be used if you know what you are doing. Must no be necessary in most cases.
// Mainly used to set the clusterName when the agent is installed on Kind clusters. Because the agent is not able to detect the cluster name.
// It takes a pulumi.StringInput as input to be able to use either a plain string (via pulumi.String()) or a pulumi output.
func WithClusterName(clusterName pulumi.StringInput) func(*Params) error {
	return func(p *Params) error {
		values := pulumi.Sprintf(`
datadog:
  clusterName: %s
`, clusterName)

		p.HelmValues = append(p.HelmValues, values.ApplyT(func(clusterName string) (pulumi.Asset, error) {
			return pulumi.NewStringAsset(clusterName), nil
		}).(pulumi.AssetOutput))
		return nil
	}
}

// WithAgentFullImagePath sets the full path of the agent image to use.
func WithAgentFullImagePath(fullImagePath string) func(*Params) error {
	return func(p *Params) error {
		p.AgentFullImagePath = fullImagePath
		return nil
	}
}

// WithClusterAgentFullImagePath sets the full path of the agent image to use.
func WithClusterAgentFullImagePath(fullImagePath string) func(*Params) error {
	return func(p *Params) error {
		p.ClusterAgentFullImagePath = fullImagePath
		return nil
	}
}

// WithAgentVersion sets the agent version to deploy, used as the image tag when no full
// image path is provided. A full image path (WithAgentFullImagePath) takes precedence.
// The version is used verbatim as the tag: FIPS/OTel then only select the repository and
// JMX has no effect at all, so pass a version that already carries the suffix the variant
// needs (e.g. "7.55.0-fips", "7.55.0-jmx") when combining this with WithFIPS/WithJMX.
func WithAgentVersion(version string) func(*Params) error {
	return func(p *Params) error {
		p.AgentImageTag = version
		return nil
	}
}

// WithClusterAgentVersion sets the cluster agent version to deploy, used as the image
// tag when no full image path is provided. A full image path
// (WithClusterAgentFullImagePath) takes precedence. Used verbatim, as WithAgentVersion.
func WithClusterAgentVersion(version string) func(*Params) error {
	return func(p *Params) error {
		p.ClusterAgentImageTag = version
		return nil
	}
}

// WithNamespace sets the namespace to deploy the agent to.
func WithNamespace(namespace string) func(*Params) error {
	return func(p *Params) error {
		p.Namespace = namespace
		return nil
	}
}

// WithPulumiDependsOn sets the resources to depend on.
func WithPulumiResourceOptions(resources ...pulumi.ResourceOption) func(*Params) error {
	return func(p *Params) error {
		p.PulumiResourceOptions = append(p.PulumiResourceOptions, resources...)
		return nil
	}
}

// WithDeployWindows sets the flag to deploy the agent on Windows.
func WithDeployWindows() func(*Params) error {
	return func(p *Params) error {
		p.DeployWindows = true
		return nil
	}
}

// WithHostname sets the hostname of the agent.
func WithHostname(hostname string) func(*Params) error {
	return func(p *Params) error {
		p.Hostname = hostname
		return nil
	}
}

// WithHelmRepoURL specifies the remote Helm repo URL to use for the agent installation.
func WithHelmRepoURL(repoURL string) func(*Params) error {
	return func(p *Params) error {
		p.HelmRepoURL = repoURL
		return nil
	}
}

// WithHelmChartVersion overrides the Helm chart version for this installation.
// Use this to pin a specific chart version without changing the global framework default.
func WithHelmChartVersion(version string) func(*Params) error {
	return func(p *Params) error {
		p.HelmChartVersion = version
		return nil
	}
}

// WithHelmChartPath specifies the remote chart name or local chart path to use for the agent installation.
func WithHelmChartPath(chartPath string) func(*Params) error {
	return func(p *Params) error {
		p.HelmChartPath = chartPath
		return nil
	}
}

// WithHelmValues adds helm values to the agent installation. If used several times, the helm values are merged together
// If the same values is defined several times the latter call will override the previous one.
func WithHelmValues(values string) func(*Params) error {
	return func(p *Params) error {
		p.HelmValues = append(p.HelmValues, pulumi.NewStringAsset(values))
		return nil
	}
}

// WithOpenShiftControlPlaneMonitoring configures OpenShift control plane monitoring.
func WithOpenShiftControlPlaneMonitoring() func(*Params) error {
	return func(p *Params) error {
		p.OpenShiftControlPlaneMonitoring = true
		p.HelmValues = append(p.HelmValues, pulumi.NewStringAsset(`
providers:
  openshift:
    controlPlaneMonitoring: true
`))
		return nil
	}
}

// WithFakeintake configures the Agent to use the given fake intake.
func WithFakeintake(fakeintake *fakeintake.Fakeintake) func(*Params) error {
	return func(p *Params) error {
		p.PulumiResourceOptions = append(p.PulumiResourceOptions, utils.PulumiDependsOn(fakeintake))
		p.FakeIntake = fakeintake
		return nil
	}
}

// WithoutLogsContainerCollectAll disables collection of logs from all containers by default.
func WithoutLogsContainerCollectAll() func(*Params) error {
	return func(p *Params) error {
		p.DisableLogsContainerCollectAll = true
		return nil
	}
}

// DualShipping enables dual shipping. By default the agent is configured to send data only to the fakeintake and not dddev (the fakeintake will forward payloads to dddev).
// With that flag data will be sent to the fakeintake and also to dddev.
func WithDualShipping() func(*Params) error {
	return func(p *Params) error {
		p.DualShipping = true
		return nil
	}
}

func WithOTelAgent() func(*Params) error {
	return func(p *Params) error {
		p.OTelAgent = true
		otelCollectorEnabledValues := `
datadog:
  otelCollector:
    enabled: true`

		p.HelmValues = append(p.HelmValues, pulumi.NewStringAsset(otelCollectorEnabledValues))
		return nil
	}
}

func WithOTelAgentGateway() func(*Params) error {
	return func(p *Params) error {
		p.OTelAgentGateway = true
		otelAgentGatewayValues := `
otelAgentGateway:
  enabled: true
  replicas: 1`

		p.HelmValues = append(p.HelmValues, pulumi.NewStringAsset(otelAgentGatewayValues))
		return nil
	}
}

func WithOTelConfig(config string) func(*Params) error {
	return func(p *Params) error {
		var err error
		p.OTelConfig, err = utils.MergeYAML(p.OTelConfig, config)
		return err
	}
}

func WithOTelGatewayConfig(config string) func(*Params) error {
	return func(p *Params) error {
		var err error
		p.OTelGatewayConfig, err = utils.MergeYAML(p.OTelGatewayConfig, config)
		return err
	}
}

func WithFIPS() func(*Params) error {
	return func(p *Params) error {
		p.FIPS = true
		return nil
	}
}

func WithJMX() func(*Params) error {
	return func(p *Params) error {
		p.JMX = true
		return nil
	}
}

func WithWindowsImage() func(*Params) error {
	return func(p *Params) error {
		p.WindowsImage = true
		return nil
	}
}

func WithGKEAutopilot() func(*Params) error {
	return func(p *Params) error {
		p.GKEAutopilot = true
		return nil
	}
}

func WithTags(tags []string) func(*Params) error {
	return func(p *Params) error {
		tagsYAML, err := yaml.Marshal(tags)
		if err != nil {
			return err
		}
		tagsHelmValues := fmt.Sprintf(`
datadog:
  tags:
%s
  dogstatsd:
    tags:
%s
`, utils.IndentMultilineString(string(tagsYAML), 4), utils.IndentMultilineString(string(tagsYAML), 6))
		return WithHelmValues(tagsHelmValues)(p)
	}
}

// WithStackIDTag sets the stackid tag on the agent using a pulumi.StringInput.
func WithStackIDTag(stackID pulumi.StringInput) func(*Params) error {
	return func(p *Params) error {
		values := pulumi.Sprintf(`
datadog:
  tags:
    - stackid:%s
  dogstatsd:
    tags:
      - stackid:%s
`, stackID, stackID)

		p.HelmValues = append(p.HelmValues, values.ApplyT(func(s string) (pulumi.Asset, error) {
			return pulumi.NewStringAsset(s), nil
		}).(pulumi.AssetOutput))
		return nil
	}
}

// WithGPUMonitoring enables GPU monitoring in the agent.
func WithGPUMonitoring() func(*Params) error {
	return func(p *Params) error {
		gpuMonitoringValues := `
datadog:
  gpuMonitoring:
    enabled: true
    runtimeClassName: ""
`
		p.HelmValues = append(p.HelmValues, pulumi.NewStringAsset(gpuMonitoringValues))
		return nil
	}
}

// WithTimeout sets the timeout for Helm operations in seconds
// WithConfigMap creates the ConfigMap name, holding data, in the namespace of the Agent before
// its Helm release, so that the Helm values can mount it, e.g. through the volumes of a
// component. It replaces a previous ConfigMap of the same name.
func WithConfigMap(name string, data map[string]string) func(*Params) error {
	return func(p *Params) error {
		if p.ConfigMaps == nil {
			p.ConfigMaps = map[string]map[string]string{}
		}
		p.ConfigMaps[name] = data
		return nil
	}
}

func WithTimeout(timeoutSeconds int) func(*Params) error {
	return func(p *Params) error {
		p.TimeoutSeconds = timeoutSeconds
		return nil
	}
}

func WithKubernetesUseEndpointSlices() func(*Params) error {
	return func(p *Params) error {
		values := `
datadog:
  kubernetesUseEndpointSlices: true
`
		p.HelmValues = append(p.HelmValues, pulumi.NewStringAsset(values))
		return nil
	}
}
