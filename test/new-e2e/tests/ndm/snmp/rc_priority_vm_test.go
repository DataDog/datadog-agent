// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package snmp

import (
	_ "embed"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/agentparams"
	scenec2 "github.com/DataDog/datadog-agent/test/e2e-framework/scenarios/aws/ec2"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/components"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/e2e"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/environments"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/provisioners"
	awshost "github.com/DataDog/datadog-agent/test/e2e-framework/testing/provisioners/aws/host"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/runner"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/runner/parameters"
	"github.com/DataDog/datadog-agent/test/fakeintake/aggregator"
	fakeintakeclient "github.com/DataDog/datadog-agent/test/fakeintake/client"
)

//go:embed config-vm/subnet.yaml
var subnetConfig string

//go:embed config-vm/rc-device.json
var rcDeviceDocument string

//go:embed config-vm/snmp_credentials.yaml
var rcCredentials string

const (
	ndmConfigProduct = "NDM_CONFIG"
	// rcOwnedIP is polled by the YAML subnet instance and, once it is pushed, by the Remote Configuration document.
	rcOwnedIP = "127.0.0.1"
	// yamlOnlyIP is polled only by the YAML subnet instance.
	yamlOnlyIP = "127.0.0.2"
	// subnetTag marks the metrics of devices the YAML subnet instance collects.
	subnetTag = "autodiscovery_subnet:127.0.0.0/30"
	// probeMetric is a scalar every cisco-nexus device reports on every run.
	probeMetric = "snmp.sysUpTimeInstance"
)

// The fakeintake serves Remote Configuration to the Agent, so the NDM_CONFIG document is delivered
// and withdrawn as the backend would.
//
// language=yaml
const rcAgentConfig = `
network_devices:
  remote_config:
    enabled: true
`

type rcPrioritySuite struct {
	e2e.BaseSuite[environments.Host]
}

func rcPriorityProvisioner() provisioners.Provisioner {
	return awshost.Provisioner(
		awshost.WithRunOptions(
			scenec2.WithDocker(),
			scenec2.WithEC2InstanceOptions(scenec2.WithInternetAccess()),
			scenec2.WithAgentOptions(
				agentparams.WithAgentConfig(rcAgentConfig),
				agentparams.WithFile("/etc/datadog-agent/conf.d/snmp.d/snmp.yaml", subnetConfig, true),
				agentparams.WithFile("/etc/datadog-agent/conf.d/snmp.d/credentials/snmp_credentials.yaml", rcCredentials, true),
			),
		),
	)
}

func TestRCPrioritySuite(t *testing.T) {
	t.Parallel()
	e2e.Run(t, &rcPrioritySuite{}, e2e.WithProvisioner(rcPriorityProvisioner()))
}

// SetupSuite removes the NDM_CONFIG documents a previous run left on a reused fakeintake.
func (v *rcPrioritySuite) SetupSuite() {
	v.BaseSuite.SetupSuite()
	v.deleteNDMConfigs()
}

// TestRemoteConfigDeviceTakesOverFromYAML checks that a device scheduled by both a YAML subnet
// instance and Remote Configuration is reported once, by Remote Configuration, while the subnet's
// other devices keep reporting, and that the YAML instance collects it again once Remote
// Configuration no longer schedules it.
func (v *rcPrioritySuite) TestRemoteConfigDeviceTakesOverFromYAML() {
	fakeIntake := v.Env().FakeIntake
	setupTwoDevices(v.Require(), v.Env().RemoteHost)

	v.T().Log("the YAML instance collects both devices")
	require.EventuallyWithT(v.T(), func(c *assert.CollectT) {
		assert.NotEmpty(c, probeSeries(c, fakeIntake, rcOwnedIP, true), "the YAML instance reports %s", rcOwnedIP)
		assert.NotEmpty(c, probeSeries(c, fakeIntake, yamlOnlyIP, true), "the YAML instance reports %s", yamlOnlyIP)
	}, 5*time.Minute, 10*time.Second)

	v.T().Log("Remote Configuration schedules " + rcOwnedIP)
	configID := fmt.Sprintf("e2e-rc-priority-%d", time.Now().UnixNano())
	v.Require().NoError(fakeIntake.Client().RCAddConfig("", ndmConfigProduct, configID, "config", []byte(rcDeviceDocument)))
	require.EventuallyWithT(v.T(), func(c *assert.CollectT) {
		assert.NotEmpty(c, probeSeries(c, fakeIntake, rcOwnedIP, false), "Remote Configuration reports %s", rcOwnedIP)
	}, 3*time.Minute, 10*time.Second)

	// A YAML run that started before the document arrived can still be flushed after it, so the
	// intake is reset twice: once both sources report after the second reset, every YAML run they
	// come from started after Remote Configuration took the device.
	for range 2 {
		v.Require().NoError(fakeIntake.Client().FlushServerAndResetAggregators())
		require.EventuallyWithT(v.T(), func(c *assert.CollectT) {
			assert.NotEmpty(c, probeSeries(c, fakeIntake, yamlOnlyIP, true), "the YAML instance still reports %s", yamlOnlyIP)
			assert.NotEmpty(c, probeSeries(c, fakeIntake, rcOwnedIP, false), "Remote Configuration reports %s", rcOwnedIP)
		}, 2*time.Minute, 10*time.Second)
	}
	v.Empty(probeSeries(v.T(), fakeIntake, rcOwnedIP, true), "the YAML instance leaves %s to Remote Configuration", rcOwnedIP)

	v.T().Log("Remote Configuration stops scheduling " + rcOwnedIP)
	v.deleteNDMConfigs()
	v.Require().NoError(fakeIntake.Client().FlushServerAndResetAggregators())
	require.EventuallyWithT(v.T(), func(c *assert.CollectT) {
		assert.NotEmpty(c, probeSeries(c, fakeIntake, rcOwnedIP, true), "the YAML instance reports %s again", rcOwnedIP)
		assert.NotEmpty(c, probeSeries(c, fakeIntake, yamlOnlyIP, true), "the YAML instance still reports %s", yamlOnlyIP)
	}, 3*time.Minute, 10*time.Second)
}

func (v *rcPrioritySuite) deleteNDMConfigs() {
	client := v.Env().FakeIntake.Client()
	configs, err := client.RCListConfigs()
	v.Require().NoError(err)
	for _, config := range configs {
		if config.Product != ndmConfigProduct {
			continue
		}
		key := strings.Join([]string{config.OrgID, config.Product, config.ConfigID, config.ConfigName}, "/")
		v.Require().NoError(client.RCDeleteConfig(key), "could not delete the NDM_CONFIG document %s", key)
	}
}

// setupTwoDevices runs the SNMP simulator on rcOwnedIP and yamlOnlyIP, pulling its image from the
// ECR Docker Hub pull-through cache when the runner configures one.
func setupTwoDevices(r *require.Assertions, vm *components.RemoteHost) {
	registry, err := runner.GetProfile().ParamStore().GetWithDefault(parameters.ImagePullRegistry, "")
	r.NoError(err)
	env := ""
	if registry != "" {
		env = "DD_REGISTRY=" + strings.SplitN(registry, ",", 2)[0] + "/dockerhub "
	}

	r.NoError(vm.CopyFolder("compose/data", "/tmp/data"))
	vm.CopyFile("compose-vm/snmpComposeTwoDevices.yaml", "/tmp/snmpComposeTwoDevices.yaml")
	_, err = vm.Execute(env + "docker-compose -f /tmp/snmpComposeTwoDevices.yaml up -d")
	r.NoError(err)
}

// probeSeries returns the probeMetric series of ip collected by the YAML subnet instance, if fromYAML,
// or by another instance otherwise.
func probeSeries(c require.TestingT, fakeIntake *components.FakeIntake, ip string, fromYAML bool) []*aggregator.MetricSeries {
	series, err := fakeIntake.Client().FilterMetrics(probeMetric,
		fakeintakeclient.WithTags[*aggregator.MetricSeries]([]string{"snmp_device:" + ip, "device_namespace:default"}))
	require.NoError(c, err)

	var matching []*aggregator.MetricSeries
	for _, s := range series {
		if hasTag(s, subnetTag) == fromYAML {
			matching = append(matching, s)
		}
	}
	return matching
}

func hasTag(series *aggregator.MetricSeries, tag string) bool {
	for _, t := range series.Tags {
		if t == tag {
			return true
		}
	}
	return false
}
