// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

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

const hostProductsAgentConfig = `sbom:
  enabled: true
  host:
    enabled: true
    analyzers: ["os", "languages"]
`

const hostProductsSBOMCheck = `ad_identifiers:
  - _sbom
init_config:
instances:
  - host_periodic_refresh_seconds: 180
`

// installProducts lays out, before the Agent starts, a Splunk forwarder deb,
// two WebLogic homes and an Oracle JDK 8 home. The deb, like Splunk's, ships no
// md5sums. An earlier version's manifest sits beside the deb's own. The Splunk
// analyzer falls back to the name of the only manifest it sees at an install's
// root, so 9.4.14 can come only from etc/splunk.version. A scan that drops the
// deb's files as the OS's sees the earlier manifest alone and reports 9.4.10.
// One WebLogic home is at a patch set update. The java launcher is a small
// program that holds the strings of the Oracle JDK 8u151 launcher in their
// order.
const installProducts = `set -e
umask 022
d=$(mktemp -d)
mkdir -p "$d/pkg/DEBIAN" "$d/pkg/opt/splunkforwarder/etc/apps/SplunkUniversalForwarder/default"
printf 'Package: splunkforwarder\nVersion: 9.4.14\nArchitecture: all\nMaintainer: Splunk Inc. <info@splunk.com>\nDescription: Splunk Universal Forwarder layout of the SBOM e2e tests\n' >"$d/pkg/DEBIAN/control"
printf 'VERSION=9.4.14\nBUILD=ef36026efe9c\nPRODUCT=splunk\nPLATFORM=Linux-x86_64\n' >"$d/pkg/opt/splunkforwarder/etc/splunk.version"
printf '[install]\nstate = enabled\n' >"$d/pkg/opt/splunkforwarder/etc/apps/SplunkUniversalForwarder/default/app.conf"
: >"$d/pkg/opt/splunkforwarder/splunkforwarder-9.4.14-ef36026efe9c-linux-amd64-manifest"
dpkg-deb --root-owner-group --build "$d/pkg" "$d/splunkforwarder.deb" >/dev/null
sudo dpkg -i "$d/splunkforwarder.deb" >/dev/null
sudo touch /opt/splunkforwarder/splunkforwarder-9.4.10-7af2a2e6a5b1-linux-amd64-manifest

sudo mkdir -p /opt/oracle/products/inventory/patches /opt/oracle/wls12214/inventory
sudo tee /opt/oracle/products/inventory/registry.xml >/dev/null <<'EOF'
<?xml version = '1.0' encoding = 'UTF-8' standalone = 'yes'?>
<registry home="/opt/oracle/products" platform="226" xmlns="http://xmlns.oracle.com/cie/gdr/rgy">
 <distributions>
  <distribution status="installed" name="Infrastructure" version="14.1.2.0.0">
   <features>
    <feature status="installed" name="wls_coreServerComp" version="14.1.2.0.0">
     <components>
      <component status="installed" name="oracle.wls.core.app.server" version="14.1.2.0.0">
       <patches>
        <patch install-date="2026-07-02T10:00:00.000Z" patch-id="38312345" status="installed"/>
       </patches>
      </component>
     </components>
    </feature>
   </features>
  </distribution>
 </distributions>
</registry>
EOF
sudo tee /opt/oracle/products/inventory/patches/38312345.xml >/dev/null <<'EOF'
<?xml version = '1.0' encoding = 'UTF-8' standalone = 'yes'?>
<patch-def unique-patch-id="1" patch-id="38312345" description="WLS PATCH SET UPDATE 14.1.2.0.260622" rollbackable="true" xmlns="http://xmlns.oracle.com/cie/gdr/pch">
 <components>
  <component name="oracle.wls.core.app.server" version="14.1.2.0.0"/>
 </components>
</patch-def>
EOF
sudo tee /opt/oracle/wls12214/inventory/registry.xml >/dev/null <<'EOF'
<?xml version = '1.0' encoding = 'UTF-8' standalone = 'yes'?>
<registry home="/opt/oracle/wls12214" platform="226" xmlns="http://xmlns.oracle.com/cie/gdr/rgy">
 <distributions>
  <distribution status="installed" name="WebLogicServer" version="12.2.1.4.0">
   <features>
    <feature status="installed" name="wls_coreServerComp" version="12.2.1.4.0"/>
   </features>
  </distribution>
 </distributions>
</registry>
EOF

sudo mkdir -p /opt/oracle/jdk1.8.0_151/bin
printf 'JAVA_VERSION="1.8.0_151"\nOS_NAME="Linux"\nOS_VERSION="2.6"\nOS_ARCH="amd64"\nBUILD_TYPE="commercial"\n' | sudo tee /opt/oracle/jdk1.8.0_151/release >/dev/null
base64 -d >"$d/java" <<'EOF'
f0VMRgIBAQAAAAAAAAAAAAIAPgABAAAAQAFAAAAAAABAAAAAAAAAANABAAAAAAAAAAAAAEAAOAAE
AEAABgAFAAEAAAAFAAAAIAEAAAAAAAAgAUAAAAAAACABQAAAAAAASAAAAAAAAABIAAAAAAAAABAA
AAAAAAAABAAAAAQAAAAgAQAAAAAAACABQAAAAAAAIAFAAAAAAAAgAAAAAAAAACAAAAAAAAAACAAA
AAAAAABT5XRkBAAAACABAAAAAAAAIAFAAAAAAAAgAUAAAAAAACAAAAAAAAAAIAAAAAAAAAAIAAAA
AAAAAFHldGQGAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAABAAAAAA
AAAABAAAABAAAAAFAAAAR05VAAIAAMAEAAAAAwAAAAAAAADzDx76uDwAAAAx/w8FwwAAADEuOAAx
LjguMF8xNTEtYjEyAGphdmEAR0NDOiAoVWJ1bnR1IDEzLjMuMC02dWJ1bnR1Mn4yNC4wNC4xKSAx
My4zLjAAAC5zaHN0cnRhYgAubm90ZS5nbnUucHJvcGVydHkALnRleHQALnJvZGF0YQAuY29tbWVu
dAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA
AAAAAAAAAAAAAAAAAAAACwAAAAcAAAACAAAAAAAAACABQAAAAAAAIAEAAAAAAAAgAAAAAAAAAAAA
AAAAAAAACAAAAAAAAAAAAAAAAAAAAB4AAAABAAAABgAAAAAAAABAAUAAAAAAAEABAAAAAAAADgAA
AAAAAAAAAAAAAAAAAAEAAAAAAAAAAAAAAAAAAAAkAAAAAQAAAAIAAAAAAAAAUAFAAAAAAABQAQAA
AAAAABgAAAAAAAAAAAAAAAAAAAAQAAAAAAAAAAAAAAAAAAAALAAAAAEAAAAwAAAAAAAAAAAAAAAA
AAAAaAEAAAAAAAAtAAAAAAAAAAAAAAAAAAAAAQAAAAAAAAABAAAAAAAAAAEAAAADAAAAAAAAAAAA
AAAAAAAAAAAAAJUBAAAAAAAANQAAAAAAAAAAAAAAAAAAAAEAAAAAAAAAAAAAAAAAAAA=
EOF
sudo install -m 0755 "$d/java" /opt/oracle/jdk1.8.0_151/bin/java
`

type hostProductsSuite struct {
	baseSuite[environments.Host]
}

func TestSBOMHostProductsSuite(t *testing.T) {
	e2e.Run(t, &hostProductsSuite{}, e2e.WithProvisioner(awshost.Provisioner(
		awshost.WithRunOptions(
			scenec2.WithEC2InstanceOptions(scenec2.WithOS(e2eos.Ubuntu2204)),
			scenec2.WithFakeIntakeOptions(fakeintake.WithRetentionPeriod(sbomHostRetentionPeriod)),
			scenec2.WithPreAgentInstallHook(func(_ *aws.Environment, host *remote.Host) (pulumi.Resource, error) {
				return host.OS.Runner().Command("install-products", &command.Args{
					Create: pulumi.String(installProducts),
				})
			}),
			scenec2.WithAgentOptions(
				agentparams.WithAgentConfig(hostProductsAgentConfig),
				agentparams.WithIntegration("sbom.d", hostProductsSBOMCheck),
			),
		),
	)))
}

func (s *hostProductsSuite) SetupSuite() {
	s.baseSuite.SetupSuite()
	s.Fakeintake = s.Env().FakeIntake.Client()
}

// Test00DpkgListsTheForwarder checks the premise of the Splunk deb: dpkg
// lists the files of a deb that ships no md5sums, so that only the
// third-party rule for Splunk's maintainer keeps them in the host scan.
func (s *hostProductsSuite) Test00DpkgListsTheForwarder() {
	out := s.Env().RemoteHost.MustExecute("cat /var/lib/dpkg/info/splunkforwarder.md5sums")
	s.Contains(out, "opt/splunkforwarder/etc/splunk.version")
}

// productComponent returns the component of the host SBOM with purl, and the
// value of its FilePath property.
func productComponent(comps []*cyclonedx_v1_4.Component, purl string) (*cyclonedx_v1_4.Component, string) {
	for _, c := range comps {
		if c.GetPurl() == purl {
			paths := propertyValues(c.GetProperties(), "aquasecurity:trivy:FilePath")
			if len(paths) == 0 {
				return c, ""
			}
			return c, paths[0]
		}
	}
	return nil, ""
}

// TestProducts checks that the host SBOM reports the Splunk forwarder, both
// WebLogic homes and the Oracle JDK 8 launcher, with their vendors and
// install roots.
func (s *hostProductsSuite) TestProducts() {
	want := []struct {
		purl, supplier, root string
	}{
		{"pkg:generic/splunk/universal-forwarder@9.4.14", "Splunk Inc.", "opt/splunkforwarder"},
		{"pkg:generic/oracle/weblogic-server@14.1.2.0.260622", "Oracle Corporation", "opt/oracle/products"},
		{"pkg:generic/oracle/weblogic-server@12.2.1.4.0", "Oracle Corporation", "opt/oracle/wls12214"},
		{"pkg:generic/java@1.8.0_151-b12", "Oracle Corporation", "opt/oracle/jdk1.8.0_151/bin/java"},
	}
	s.EventuallyWithTf(func(c *assert.CollectT) {
		comps := newestHostSBOM(c, s.Fakeintake, time.Time{})
		for _, w := range want {
			comp, path := productComponent(comps, w.purl)
			require.NotNilf(c, comp, "no %s in the host SBOM", w.purl)
			assert.Equalf(c, w.supplier, comp.GetSupplier().GetName(), "supplier of %s", w.purl)
			assert.Truef(c, strings.HasSuffix(path, w.root), "FilePath of %s is %q, want it to end in %q", w.purl, path, w.root)
		}
	}, 10*time.Minute, 15*time.Second, "the host SBOM never reported every product")
}
