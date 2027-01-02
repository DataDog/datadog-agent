// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.
package agentplatform

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/e2e"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/environments"
	awshost "github.com/DataDog/datadog-agent/test/e2e-framework/testing/provisioners/aws/host"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/utils/e2e/client"
	"github.com/DataDog/datadog-agent/test/new-e2e/tests/agent-platform/common"
	filemanager "github.com/DataDog/datadog-agent/test/new-e2e/tests/agent-platform/common/file-manager"
	helpers "github.com/DataDog/datadog-agent/test/new-e2e/tests/agent-platform/common/helper"
	"github.com/DataDog/datadog-agent/test/new-e2e/tests/agent-platform/install"
	"github.com/DataDog/datadog-agent/test/new-e2e/tests/agent-platform/install/installparams"
	"github.com/DataDog/datadog-agent/test/new-e2e/tests/agent-platform/platforms"
	"github.com/DataDog/datadog-agent/test/new-e2e/tests/installer/host"

	e2eos "github.com/DataDog/datadog-agent/test/e2e-framework/components/os"
	"github.com/DataDog/datadog-agent/test/e2e-framework/scenarios/aws/ec2"

	"github.com/stretchr/testify/require"
)

type upgradeSuite struct {
	e2e.BaseSuite[environments.Host]
	osDesc         e2eos.Descriptor
	srcVersion     string
	destVersion    string
	testingKeysURL string
}

func (is *upgradeSuite) SetupSuite() {
	is.BaseSuite.SetupSuite()
	defer is.CleanupOnSetupFailure()

	h := host.New(is.T, is.Env().RemoteHost, is.osDesc, is.osDesc.Architecture)
	h.ConfigureYumMirrors()
	h.ConfigureAptMirrors()
}

func TestUpgradeScript(t *testing.T) {
	osDescriptorsList, err := platforms.ParseOSDescriptors(*osDescriptors)
	if err != nil {
		t.Fatalf("failed to parse os descriptors: %v", err)
	}
	if len(osDescriptorsList) == 0 {
		t.Fatal("expecting some value to be passed for --osdescriptors on test invocation, got none")
	}

	vmOpts := []ec2.VMOption{ec2.WithInternetAccess()}
	if instanceType, ok := os.LookupEnv("E2E_OVERRIDE_INSTANCE_TYPE"); ok {
		vmOpts = append(vmOpts, ec2.WithInstanceType(instanceType))
	}

	for _, osDesc := range osDescriptorsList {

		t.Run("test upgrade on "+platforms.PrettifyOsDescriptor(osDesc), func(tt *testing.T) {
			tt.Parallel()
			tt.Logf("Testing %s", platforms.PrettifyOsDescriptor(osDesc))

			vmOpts = append(vmOpts, ec2.WithOS(osDesc))

			suite := &upgradeSuite{srcVersion: *srcAgentVersion, destVersion: *destAgentVersion, osDesc: osDesc}
			suite.testingKeysURL = "apttesting.datad0g.com/test-keys"

			e2e.Run(tt,
				suite,
				e2e.WithProvisioner(awshost.ProvisionerNoAgentNoFakeIntake(
					awshost.WithRunOptions(ec2.WithEC2InstanceOptions(vmOpts...)),
				)),
				e2e.WithStackName(fmt.Sprintf("upgrade-from-%s-to-%s-test-%s-%s", *srcAgentVersion, *destAgentVersion, *flavorName, platforms.PrettifyOsDescriptor(osDesc))),
			)
		})
	}
}

func (is *upgradeSuite) TestUpgrade() {
	fileManager := filemanager.NewUnix(is.Env().RemoteHost)

	agentClient, err := client.NewHostAgentClient(is, is.Env().RemoteHost.HostOutput, false)
	require.NoError(is.T(), err)

	unixHelper := helpers.NewUnix()
	VMclient := common.NewTestClient(is.Env().RemoteHost, agentClient, fileManager, unixHelper)
	is.SetupAgentStartVersion(VMclient)
	is.UpgradeAgentVersion(VMclient)
	if !is.CheckUpgradeAgentInstallation(VMclient) {
		common.CollectAgentServiceDiagnostics(is.T(), VMclient, filepath.Join(is.SessionOutputDir(), "agent-service-diagnostics"))
	}
}

func (is *upgradeSuite) SetupAgentStartVersion(VMclient *common.TestClient) {
	installOptions := []installparams.Option{
		installparams.WithArch(string(is.osDesc.Architecture)),
		installparams.WithFlavor(*flavorName),
		installparams.WithMajorVersion(is.srcVersion),
		installparams.WithPipelineID(""),
	}
	if is.testingKeysURL != "" {
		installOptions = append(installOptions, installparams.WithTestingKeysURL(is.testingKeysURL))
	}
	install.Unix(is.T(), VMclient, installOptions...)
	var err error
	if is.srcVersion == "5" {
		// install.Unix skipped starting Agent 5 (DD_INSTALL_ONLY), so start it here instead.
		_, err = VMclient.Host.Execute("sudo /etc/init.d/datadog-agent start")
		require.NoError(is.T(), err)
		_, err = VMclient.Host.Execute("sudo /etc/init.d/datadog-agent stop")
	} else {
		_, err = VMclient.SvcManager.Stop("datadog-agent")
	}
	require.NoError(is.T(), err)
}

func (is *upgradeSuite) UpgradeAgentVersion(VMclient *common.TestClient) {
	installOptions := []installparams.Option{
		installparams.WithArch(string(is.osDesc.Architecture)),
		installparams.WithFlavor(*flavorName),
		installparams.WithMajorVersion(is.destVersion),
		installparams.WithUpgrade(true),
	}

	if is.testingKeysURL != "" {
		installOptions = append(installOptions, installparams.WithTestingKeysURL(is.testingKeysURL))
	}
	// The install script restarts the Agent at the end of the upgrade, and the package postinst
	// usually already restarted it, so don't restart it again here: each extra start within
	// systemd's start rate limit window (5 starts in 10s by default) leaves fewer automatic
	// restarts if the Agent then exits, and the test should check the Agent the install script
	// leaves running.
	install.Unix(is.T(), VMclient, installOptions...)
}

// CheckUpgradeAgentInstallation checks the upgraded Agent, and returns whether it reports the expected major version.
func (is *upgradeSuite) CheckUpgradeAgentInstallation(VMclient *common.TestClient) bool {
	common.CheckInstallation(is.T(), VMclient)
	return common.CheckInstallationMajorAgentVersion(is.T(), VMclient, is.destVersion)
}
