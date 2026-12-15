// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.
package agentplatform

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/DataDog/datadog-agent/pkg/util/testutil/flake"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/e2e"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/environments"
	awshost "github.com/DataDog/datadog-agent/test/e2e-framework/testing/provisioners/aws/host"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/utils/e2e/client"
	"github.com/DataDog/datadog-agent/test/new-e2e/tests/agent-platform/common"
	filemanager "github.com/DataDog/datadog-agent/test/new-e2e/tests/agent-platform/common/file-manager"
	helpers "github.com/DataDog/datadog-agent/test/new-e2e/tests/agent-platform/common/helper"
	"github.com/DataDog/datadog-agent/test/new-e2e/tests/agent-platform/platforms"
	"github.com/DataDog/datadog-agent/test/new-e2e/tests/installer/host"

	e2eos "github.com/DataDog/datadog-agent/test/e2e-framework/components/os"
	"github.com/DataDog/datadog-agent/test/e2e-framework/scenarios/aws/ec2"

	"github.com/stretchr/testify/require"
)

type ddotInstallSuite struct {
	e2e.BaseSuite[environments.Host]
	host *host.Host

	osVersion float64
	osDesc    e2eos.Descriptor
}

func ExecuteWithoutError(_ *testing.T, client *common.TestClient, cmd string, args ...any) {
	var finalCmd string
	if len(args) > 0 {
		finalCmd = fmt.Sprintf(cmd, args...)
	} else {
		finalCmd = cmd
	}
	client.Host.MustExecute(finalCmd)
}

func TestDDOTInstallScript(t *testing.T) {
	osDescriptors, err := platforms.ParseOSDescriptors(*osDescriptors)
	if err != nil {
		t.Fatalf("failed to parse os descriptors: %v", err)
	}
	if len(osDescriptors) == 0 {
		t.Fatal("expecting some value to be passed for --osdescriptors on test invocation, got none")
	}

	for _, osDesc := range osDescriptors {
		osDesc := osDesc

		vmOpts := []ec2.VMOption{}
		if instanceType, ok := os.LookupEnv("E2E_OVERRIDE_INSTANCE_TYPE"); ok {
			vmOpts = append(vmOpts, ec2.WithInstanceType(instanceType))
		}

		t.Run("test ddot install on "+osDesc.String(), func(tt *testing.T) {
			tt.Parallel()
			if osDesc.Flavor == e2eos.Ubuntu && strings.Contains(osDesc.Version, "16-04") {
				// Quarantine Xenial because its EOL apt mirrors are unreliable (incident 60253).
				flake.Mark(tt)
			}
			tt.Logf("Testing %s", osDesc.Version)
			slice := strings.Split(strings.TrimSuffix(osDesc.Version, "-e2e"), "-")
			var version float64
			if len(slice) == 2 {
				version, err = strconv.ParseFloat(slice[1], 64)
				require.NoError(tt, err)
			} else if len(slice) == 3 {
				version, err = strconv.ParseFloat(slice[1]+"."+slice[2], 64)
				require.NoError(tt, err)
			} else {
				version = 0
			}

			vmOpts = append(vmOpts, ec2.WithOS(osDesc))
			// CentOS 7 is EOL (base repos only on the public centos-vault mirrors) and
			// RHEL needs the public RHUI mirrors; both are unreachable without
			// internet access.
			if osDesc.Flavor == e2eos.CentOS || osDesc.Flavor == e2eos.RedHat {
				vmOpts = append(vmOpts, ec2.WithInternetAccess())
			}

			e2e.Run(tt,
				&ddotInstallSuite{osVersion: version, osDesc: osDesc},
				e2e.WithProvisioner(awshost.ProvisionerNoAgentNoFakeIntake(
					awshost.WithRunOptions(ec2.WithEC2InstanceOptions(vmOpts...)),
				)),
				e2e.WithStackName(fmt.Sprintf("ddot-install-test-%v-%s", osDesc.Version, osDesc.Architecture)),
			)
		})
	}
}

func (is *ddotInstallSuite) SetupSuite() {
	is.BaseSuite.SetupSuite()
	// SetupSuite needs to defer is.CleanupOnSetupFailure() if what comes after BaseSuite.SetupSuite() can fail.
	defer is.CleanupOnSetupFailure()

	is.host = host.New(is.T, is.Env().RemoteHost, is.osDesc, is.osDesc.Architecture)
	// Harden apt against Ubuntu/Debian package-mirror outages before the ddot install runs
	// "apt-get install apt-transport-https ...". This bounds apt's timeout/retries and adds the
	// global archive.ubuntu.com / ports.ubuntu.com fallbacks so a 503/slow regional EC2 mirror
	// fails fast instead of hanging until the 2h CI timeout. Without it the
	// new-e2e-agent-platform-ddot-ubuntu-a7-arm64 job flakes on mirror outages (incident 59571).
	// No-op on non-apt flavors. Same helper already used by the installer suites.
	is.host.ConfigureAptMirrors()
	// CentOS 7 is EOL and its stock vault path 403s; repoint yum at the working vault
	// archive/mirrors before the ddot RPM install refreshes CentOS base metadata. No-op on
	// non-CentOS-7 flavors (e.g. the RedHat descriptor this job also runs).
	is.host.ConfigureYumMirrors()
}

func (is *ddotInstallSuite) TestDDOTInstall() {
	fileManager := filemanager.NewUnix(is.Env().RemoteHost)
	unixHelper := helpers.NewUnix()
	agentClient, err := client.NewHostAgentClient(is, is.Env().RemoteHost.HostOutput, false)
	require.NoError(is.T(), err)
	VMclient := common.NewTestClient(is.Env().RemoteHost, agentClient, fileManager, unixHelper)

	if is.osDesc.Flavor == e2eos.Debian || is.osDesc.Flavor == e2eos.Ubuntu {
		is.ddotDebianTest(VMclient)
	} else if is.osDesc.Flavor == e2eos.CentOS || is.osDesc.Flavor == e2eos.AmazonLinux || is.osDesc.Flavor == e2eos.Fedora || is.osDesc.Flavor == e2eos.RedHat {
		is.ddotRhelTest(VMclient)
	} else {
		require.Equal(is.T(), is.osDesc.Flavor, e2eos.Suse, "NonSupportedPlatformError : %s isn't supported !", is.osDesc.Flavor)
		is.ddotSuseTest(VMclient)
	}
	is.ConfigureAndRunAgentService(VMclient)
	is.CheckDDOTInstallation(VMclient)
}

func (is *ddotInstallSuite) ConfigureAndRunAgentService(VMclient *common.TestClient) {
	is.T().Run("add config file", func(t *testing.T) {
		ExecuteWithoutError(t, VMclient, "sudo sh -c \"sed 's/api_key:.*/api_key: aaaaaaaaaaaaaaaa/' /etc/datadog-agent/datadog.yaml.example > /etc/datadog-agent/datadog.yaml\"")
		ExecuteWithoutError(t, VMclient, "sudo sh -c \"printf 'otelcollector:\\n  enabled: true\\n' >> /etc/datadog-agent/datadog.yaml\"")
		ExecuteWithoutError(t, VMclient, "sudo sh -c \"sed -e 's/\\${env:DD_API_KEY}/aaaaaaaaaaaaaaaa/' -e 's/\\${env:DD_SITE}/datadoghq.com/' /etc/datadog-agent/otel-config.yaml.example > /etc/datadog-agent/otel-config.yaml\"")
		ExecuteWithoutError(t, VMclient, "sudo sh -c \"chown dd-agent:dd-agent /etc/datadog-agent/datadog.yaml && chmod 640 /etc/datadog-agent/datadog.yaml\"")
		ExecuteWithoutError(t, VMclient, "sudo sh -c \"chown dd-agent:dd-agent /etc/datadog-agent/otel-config.yaml && chmod 640 /etc/datadog-agent/otel-config.yaml\"")
		if (is.osDesc.Flavor == e2eos.Ubuntu && is.osVersion == 14.04) || (is.osDesc.Flavor == e2eos.CentOS && is.osVersion == 6.10) {
			ExecuteWithoutError(t, VMclient, "sudo initctl start datadog-agent")
		} else {
			ExecuteWithoutError(t, VMclient, "sudo systemctl restart datadog-agent.service")
		}

		// Reset systemd failure state and start ddot service
		ExecuteWithoutError(t, VMclient, "sudo systemctl reset-failed datadog-agent-ddot.service")
		ExecuteWithoutError(t, VMclient, "sudo systemctl start datadog-agent-ddot.service")
	})

	is.T().Run("check ddot systemd units are running", func(t *testing.T) {
		ddotUnit := is.host.State().Units["datadog-agent-ddot.service"]
		require.NotNil(t, ddotUnit, "DDOT unit should be present after installation")
		require.Equal(t, "datadog-agent-ddot.service", ddotUnit.Name, "DDOT unit name should be datadog-agent-ddot.service")
		require.Equal(t, "active", ddotUnit.Active, "DDOT unit should be active because of dependency on datadog-agent")
		require.Equal(t, "enabled", ddotUnit.Enabled, "DDOT unit should be enabled when running")
		require.Equal(t, host.Loaded, ddotUnit.LoadState, "DDOT unit should be loaded")
		require.Equal(t, host.Running, ddotUnit.SubState, "DDOT unit should be started when datadog-agent is started")
	})
}

func (is *ddotInstallSuite) CheckDDOTInstallation(VMclient *common.TestClient) {
	is.T().Run("check otel-agent binary exists", func(tt *testing.T) {
		_, err := VMclient.FileManager.FileExists("/opt/datadog-agent/embedded/bin/otel-agent")
		require.NoError(tt, err, "otel-agent binary should be present")
	})

	is.T().Run("check otel-agent example config exists", func(tt *testing.T) {
		_, err := VMclient.FileManager.FileExists("/etc/datadog-agent/otel-config.yaml.example")
		require.NoError(tt, err, "otel-agent example config file should be present")
	})
}

func (is *ddotInstallSuite) ddotDebianTest(VMclient *common.TestClient) {
	aptTrustedDKeyring := "/etc/apt/trusted.gpg.d/datadog-archive-keyring.gpg"
	aptUsrShareKeyring := "/usr/share/keyrings/datadog-archive-keyring.gpg"
	aptrepo := fmt.Sprintf("[signed-by=/usr/share/keyrings/datadog-archive-keyring.gpg] http://s3.amazonaws.com/apttesting.datad0g.com/datadog-agent/pipeline-%s-a7", os.Getenv("E2E_PIPELINE_ID"))
	aptrepoDist := fmt.Sprintf("stable-%s", is.osDesc.Architecture)
	fileManager := VMclient.FileManager
	var err error

	is.T().Run("create /usr/share keyring and source list", func(t *testing.T) {
		tmpFileContent := fmt.Sprintf("deb %s %s 7", aptrepo, aptrepoDist)
		_, err = fileManager.WriteFile("/etc/apt/sources.list.d/datadog.list", []byte(tmpFileContent))
		require.NoError(t, err)
		ExecuteWithoutError(t, VMclient, "sudo touch %s && sudo chmod a+r %s", aptUsrShareKeyring, aptUsrShareKeyring)
		keys := []string{"DATADOG_APT_KEY_CURRENT.public", "DATADOG_APT_KEY_C0962C7D.public", "DATADOG_APT_KEY_F14F620E.public", "DATADOG_APT_KEY_382E94DE.public"}
		for _, key := range keys {
			ExecuteWithoutError(t, VMclient, "sudo curl --retry 5 -o \"/tmp/%s\" \"https://s3.amazonaws.com/apttesting.datad0g.com/test-keys/%s\"", key, key)
			ExecuteWithoutError(t, VMclient, "sudo cat \"/tmp/%s\" | sudo gpg --import --batch --no-default-keyring --keyring \"%s\"", key, aptUsrShareKeyring)
		}
	})
	if (is.osDesc.Flavor == e2eos.Ubuntu && is.osVersion < 15) || (is.osDesc.Flavor == e2eos.Debian && is.osVersion < 9) {
		is.T().Run("create /etc/apt keyring", func(t *testing.T) {
			ExecuteWithoutError(t, VMclient, "sudo cp %s %s", aptUsrShareKeyring, aptTrustedDKeyring)
		})
	}

	is.T().Run("install ddot", func(t *testing.T) {
		ExecuteWithoutError(t, VMclient, "sudo apt-get update -o Dir::Etc::sourcelist=sources.list.d/datadog.list -o Dir::Etc::sourceparts=- -o APT::Get::List-Cleanup=0")
		ExecuteWithoutError(t, VMclient, "sudo apt-get install datadog-agent-ddot -y -q")
	})

	is.T().Run("check datadog-agent is also installed and has the same version as ddot", func(t *testing.T) {
		// Check both packages are installed
		ExecuteWithoutError(t, VMclient, "dpkg-query -l datadog-agent")
		ExecuteWithoutError(t, VMclient, "dpkg-query -l datadog-agent-ddot")

		// Get versions of both packages and compare them
		agentVersion, err := VMclient.Host.Execute("dpkg-query --showformat='${Version}' --show datadog-agent")
		require.NoError(t, err, "should be able to get datadog-agent version")

		ddotVersion, err := VMclient.Host.Execute("dpkg-query --showformat='${Version}' --show datadog-agent-ddot")
		require.NoError(t, err, "should be able to get datadog-agent-ddot version")

		require.Equal(t, strings.TrimSpace(agentVersion), strings.TrimSpace(ddotVersion),
			"datadog-agent and datadog-agent-ddot should have the same version")
	})
}

func (is *ddotInstallSuite) ddotRhelTest(VMclient *common.TestClient) {
	var arch string
	if is.osDesc.Architecture == e2eos.ARM64Arch {
		arch = "aarch64"
	} else {
		arch = "x86_64"
	}
	yumrepo := fmt.Sprintf("http://s3.amazonaws.com/yumtesting.datad0g.com/testing/pipeline-%s-a7/%s/%s/",
		os.Getenv("E2E_PIPELINE_ID"), "7", arch)
	fileManager := VMclient.FileManager
	var err error

	repogpgcheck := "1"
	if is.osVersion < 8.2 {
		repogpgcheck = "0"
	}

	fileContent := fmt.Sprintf("[datadog]\n"+
		"name = Datadog, Inc.\n"+
		"baseurl = %s\n"+
		"enabled=1\n"+
		"gpgcheck=1\n"+
		"repo_gpgcheck=%s\n"+
		"gpgkey=https://s3.amazonaws.com/apttesting.datad0g.com/test-keys/DATADOG_RPM_KEY_CURRENT.public\n"+
		"\thttps://s3.amazonaws.com/apttesting.datad0g.com/test-keys/DATADOG_RPM_KEY_B01082D3.public\n"+
		"\thttps://s3.amazonaws.com/apttesting.datad0g.com/test-keys/DATADOG_RPM_KEY_FD4BF915.public\n"+
		"\thttps://s3.amazonaws.com/apttesting.datad0g.com/test-keys/DATADOG_RPM_KEY_E09422B3.public",
		yumrepo, repogpgcheck)
	_, err = fileManager.WriteFile("/etc/yum.repos.d/datadog.repo", []byte(fileContent))
	require.NoError(is.T(), err)

	is.T().Run("install ddot", func(t *testing.T) {
		ExecuteWithoutError(t, VMclient, "sudo yum makecache -y")
		ExecuteWithoutError(t, VMclient, "sudo yum install -y datadog-agent-ddot")
	})

	is.T().Run("check datadog-agent is also installed and has the same version as ddot", func(t *testing.T) {
		// Check both packages are installed
		ExecuteWithoutError(t, VMclient, "rpm -q datadog-agent")
		ExecuteWithoutError(t, VMclient, "rpm -q datadog-agent-ddot")

		// Get versions of both packages and compare them
		agentVersion, err := VMclient.Host.Execute("rpm -q --queryformat='%{VERSION}-%{RELEASE}' datadog-agent")
		require.NoError(t, err, "should be able to get datadog-agent version")

		ddotVersion, err := VMclient.Host.Execute("rpm -q --queryformat='%{VERSION}-%{RELEASE}' datadog-agent-ddot")
		require.NoError(t, err, "should be able to get datadog-agent-ddot version")

		require.Equal(t, strings.TrimSpace(agentVersion), strings.TrimSpace(ddotVersion),
			"datadog-agent and datadog-agent-ddot should have the same version")
	})
}

func (is *ddotInstallSuite) ddotSuseTest(VMclient *common.TestClient) {
	var arch string
	if is.osDesc.Architecture == "arm64" {
		arch = "aarch64"
	} else {
		arch = "x86_64"
	}

	suseRepo := fmt.Sprintf("http://s3.amazonaws.com/yumtesting.datad0g.com/suse/testing/pipeline-%s-a7/%s/%s/",
		os.Getenv("E2E_PIPELINE_ID"), "7", arch)
	fileManager := VMclient.FileManager
	var err error

	// Disable all existing non-datadog repos to avoid issues during refresh (which is hard to prevent zypper from doing spontaneously);
	// we don't need them to install the Agent anyway.
	ExecuteWithoutError(nil, VMclient, "sudo rm -f /etc/zypp/repos.d/*.repo")

	fileContent := fmt.Sprintf("[datadog]\n"+
		"name = Datadog, Inc.\n"+
		"baseurl = %s\n"+
		"enabled=1\n"+
		"gpgcheck=1\n"+
		"repo_gpgcheck=1\n"+
		"gpgkey=https://s3.amazonaws.com/apttesting.datad0g.com/test-keys/DATADOG_RPM_KEY_CURRENT.public\n"+
		"	    https://s3.amazonaws.com/apttesting.datad0g.com/test-keys/DATADOG_RPM_KEY_B01082D3.public\n"+
		"	    https://s3.amazonaws.com/apttesting.datad0g.com/test-keys/DATADOG_RPM_KEY_FD4BF915.public\n"+
		"	    https://s3.amazonaws.com/apttesting.datad0g.com/test-keys/DATADOG_RPM_KEY_E09422B3.public\n",
		suseRepo)
	_, err = fileManager.WriteFile("/etc/zypp/repos.d/datadog.repo", []byte(fileContent))
	require.NoError(is.T(), err)

	ExecuteWithoutError(nil, VMclient, "sudo curl -o /tmp/DATADOG_RPM_KEY_CURRENT.public https://s3.amazonaws.com/apttesting.datad0g.com/test-keys/DATADOG_RPM_KEY_CURRENT.public")
	ExecuteWithoutError(nil, VMclient, "sudo rpm --import /tmp/DATADOG_RPM_KEY_CURRENT.public")
	ExecuteWithoutError(nil, VMclient, "sudo curl -o /tmp/DATADOG_RPM_KEY_B01082D3.public https://s3.amazonaws.com/apttesting.datad0g.com/test-keys/DATADOG_RPM_KEY_B01082D3.public")
	ExecuteWithoutError(nil, VMclient, "sudo rpm --import /tmp/DATADOG_RPM_KEY_B01082D3.public")
	ExecuteWithoutError(nil, VMclient, "sudo curl -o /tmp/DATADOG_RPM_KEY_FD4BF915.public https://s3.amazonaws.com/apttesting.datad0g.com/test-keys/DATADOG_RPM_KEY_FD4BF915.public")
	ExecuteWithoutError(nil, VMclient, "sudo rpm --import /tmp/DATADOG_RPM_KEY_FD4BF915.public")
	ExecuteWithoutError(nil, VMclient, "sudo curl -o /tmp/DATADOG_RPM_KEY_E09422B3.public https://s3.amazonaws.com/apttesting.datad0g.com/test-keys/DATADOG_RPM_KEY_E09422B3.public")
	ExecuteWithoutError(nil, VMclient, "sudo rpm --import /tmp/DATADOG_RPM_KEY_E09422B3.public")

	is.T().Run("install ddot", func(t *testing.T) {
		ExecuteWithoutError(t, VMclient, "sudo zypper --non-interactive --no-gpg-checks refresh datadog")
		ExecuteWithoutError(t, VMclient, "sudo zypper --non-interactive --no-refresh install datadog-agent-ddot")
	})

	is.T().Run("check datadog-agent is also installed and has the same version as ddot", func(t *testing.T) {
		// Check both packages are installed
		ExecuteWithoutError(t, VMclient, "rpm -q datadog-agent")
		ExecuteWithoutError(t, VMclient, "rpm -q datadog-agent-ddot")

		// Get versions of both packages and compare them
		agentVersion, err := VMclient.Host.Execute("rpm -q --queryformat='%{VERSION}-%{RELEASE}' datadog-agent")
		require.NoError(t, err, "should be able to get datadog-agent version")

		ddotVersion, err := VMclient.Host.Execute("rpm -q --queryformat='%{VERSION}-%{RELEASE}' datadog-agent-ddot")
		require.NoError(t, err, "should be able to get datadog-agent-ddot version")

		require.Equal(t, strings.TrimSpace(agentVersion), strings.TrimSpace(ddotVersion),
			"datadog-agent and datadog-agent-ddot should have the same version")
	})
}
