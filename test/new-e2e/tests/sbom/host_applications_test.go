// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package sbom

import (
	"strings"
	"testing"
	"time"

	"github.com/DataDog/agent-payload/v5/cyclonedx_v1_4"
	"github.com/pulumi/pulumi/sdk/v3/go/pulumi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/test/e2e-framework/components/command"
	"github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/agentparams"
	e2eos "github.com/DataDog/datadog-agent/test/e2e-framework/components/os"
	"github.com/DataDog/datadog-agent/test/e2e-framework/components/remote"
	"github.com/DataDog/datadog-agent/test/e2e-framework/resources/aws"
	scenec2 "github.com/DataDog/datadog-agent/test/e2e-framework/scenarios/aws/ec2"
	"github.com/DataDog/datadog-agent/test/e2e-framework/scenarios/aws/fakeintake"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/e2e"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/environments"
	awshost "github.com/DataDog/datadog-agent/test/e2e-framework/testing/provisioners/aws/host"
)

// hostApplicationsAgentConfig turns on the host SBOM with the languages
// analyzer.
const hostApplicationsAgentConfig = `sbom:
  enabled: true
  host:
    enabled: true
    analyzers: ["os", "languages"]
`

// hostApplicationsSBOMCheck scans the host every three minutes.
const hostApplicationsSBOMCheck = `ad_identifiers:
  - _sbom
init_config:
instances:
  - host_periodic_refresh_seconds: 180
`

// The jars writeJars puts on the host. The manifest of the section jar names
// its artifact in an individual section alone, as axis-1.4.jar does, and the
// pom jar has a pom.properties. dd-agent cannot open the private jar, of mode
// 0600, beside them. The hidden jar lies in oracleHome, which belongs to the
// oracle user and which dd-agent cannot list, as it cannot list an Oracle home.
const (
	pomJarArtifact     = "sbom-pom"
	sectionJarArtifact = "sbom-section"
	sectionJar         = "/opt/sbom-app/lib/sbom-section-1.4.jar"
	privateJarArtifact = "sbom-private"
	privateJar         = "/opt/sbom-app/lib/sbom-private-1.0.jar"
	hiddenJarArtifact  = "sbom-hidden"
	oracleHome         = "/opt/oracle"
)

// writeJarsScript writes the jars of the suite with the zipfile module of
// python3, makes the private jar mode 0600, then hands oracleHome to the
// oracle user, mode 0750.
const writeJarsScript = `set -e
umask 022
cloud-init status --wait >/dev/null 2>&1 || true
id -u oracle >/dev/null 2>&1 || sudo useradd --system --no-create-home --shell /usr/sbin/nologin oracle
sudo python3 - <<'EOF'
import os
import zipfile

def jar(path, entries):
    os.makedirs(os.path.dirname(path), exist_ok=True)
    with zipfile.ZipFile(path, "w") as z:
        for name, data in entries.items():
            z.writestr(name, data)

def pom(artifact):
    return {
        "META-INF/MANIFEST.MF": "Manifest-Version: 1.0\n",
        "META-INF/maven/com.datadoghq.sbom/%s/pom.properties" % artifact:
            "groupId=com.datadoghq.sbom\nartifactId=%s\nversion=1.0\n" % artifact,
    }

jar("/opt/sbom-app/lib/sbom-pom-1.0.jar", pom("sbom-pom"))
jar("/opt/sbom-app/lib/sbom-section-1.4.jar", {
    "META-INF/MANIFEST.MF": "Manifest-Version: 1.0\n\nName: com/datadoghq/sbom/section/\n"
        "Implementation-Title: SBOM Section\nImplementation-Version: 1.4 1855 April 22 2006\n"
        "Implementation-Vendor: Datadog\n",
})
jar("/opt/sbom-app/lib/sbom-private-1.0.jar", pom("sbom-private"))
jar("/opt/oracle/domains/base_domain/lib/sbom-hidden-1.0.jar", pom("sbom-hidden"))
EOF
sudo chmod 0600 /opt/sbom-app/lib/sbom-private-1.0.jar
sudo chown -R oracle:oracle /opt/oracle
sudo chmod 0750 /opt/oracle`

// writeJars writes the jars of the suite before the Agent is installed, so its
// first host scans find them.
func writeJars(_ *aws.Environment, host *remote.Host) (pulumi.Resource, error) {
	return host.OS.Runner().Command("write-jars", &command.Args{
		Create: pulumi.String(writeJarsScript),
	})
}

type hostApplicationsSuite struct {
	baseSuite[environments.Host]
}

// TestSBOMHostApplicationsSuite installs the Agent package on an Ubuntu 22.04
// host with the languages analyzer of the host SBOM. The Agent scans as
// dd-agent, as every host install does.
func TestSBOMHostApplicationsSuite(t *testing.T) {
	e2e.Run(t, &hostApplicationsSuite{}, e2e.WithProvisioner(awshost.Provisioner(
		awshost.WithRunOptions(
			scenec2.WithEC2InstanceOptions(scenec2.WithOS(e2eos.Ubuntu2204)),
			scenec2.WithFakeIntakeOptions(fakeintake.WithRetentionPeriod(sbomHostRetentionPeriod)),
			scenec2.WithPreAgentInstallHook(writeJars),
			scenec2.WithAgentOptions(
				agentparams.WithAgentConfig(hostApplicationsAgentConfig),
				agentparams.WithIntegration("sbom.d", hostApplicationsSBOMCheck),
			),
		),
	)))
}

func (s *hostApplicationsSuite) SetupSuite() {
	s.baseSuite.SetupSuite()
	s.Fakeintake = s.Env().FakeIntake.Client()
}

// TestJars checks the jars of the host SBOM. The pom jar shows that the scan
// read the application packages. The section jar comes under the name and
// version of its file, with the SHA-1 that identifies it, and the private and
// hidden jars stay out.
func (s *hostApplicationsSuite) TestJars() {
	sum := strings.Fields(s.Env().RemoteHost.MustExecute("sha1sum " + sectionJar))[0]

	s.EventuallyWithTf(func(c *assert.CollectT) {
		comps := newestHostSBOM(c, s.Fakeintake, time.Time{})
		pom := findComponent(comps, pomJarArtifact)
		require.NotNilf(c, pom, "no %s in the host SBOM, so no application scan yet", pomJarArtifact)
		assert.Equal(c, "com.datadoghq.sbom", pom.GetGroup())
		section := findComponent(comps, sectionJarArtifact)
		require.NotNilf(c, section, "no %s in the host SBOM", sectionJarArtifact)
		assert.Equal(c, "1.4", section.GetVersion())
		assert.Equal(c, "pkg:maven/sbom-section@1.4", section.GetPurl())
		assert.Equal(c, []string{sum}, sha1Hashes(section))
		assert.Nilf(c, findComponent(comps, privateJarArtifact), "%s in the host SBOM, from a jar dd-agent cannot open", privateJarArtifact)
		assert.Nilf(c, findComponent(comps, hiddenJarArtifact), "%s in the host SBOM, from a tree dd-agent cannot list", hiddenJarArtifact)
	}, 10*time.Minute, 15*time.Second, "the host SBOM never listed the jars")
}

// TestUnreadablePaths checks that the Agent logs oracleHome and the private
// jar among the paths its host scan could not read.
func (s *hostApplicationsSuite) TestUnreadablePaths() {
	host := s.Env().RemoteHost
	s.EventuallyWithTf(func(c *assert.CollectT) {
		out, err := host.Execute("sudo grep -h 'SBOM scan of / could not read' /var/log/datadog/agent.log")
		require.NoError(c, err, "the Agent logged no unreadable path yet")
		assert.Contains(c, out, oracleHome)
		assert.Contains(c, out, privateJar)
	}, 10*time.Minute, 15*time.Second, "the Agent never logged %s and %s as unreadable", oracleHome, privateJar)
}

// sha1Hashes returns the SHA-1 hashes of comp.
func sha1Hashes(comp *cyclonedx_v1_4.Component) []string {
	var sums []string
	for _, h := range comp.GetHashes() {
		if h.GetAlg() == cyclonedx_v1_4.HashAlg_HASH_ALG_SHA_1 {
			sums = append(sums, h.GetValue())
		}
	}
	return sums
}
