// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package sbom

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/DataDog/agent-payload/v5/cyclonedx_v1_4"
	"github.com/DataDog/datadog-api-client-go/v2/api/datadog"
	"github.com/DataDog/datadog-api-client-go/v2/api/datadogV2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/agentparams"
	e2eos "github.com/DataDog/datadog-agent/test/e2e-framework/components/os"
	scenec2 "github.com/DataDog/datadog-agent/test/e2e-framework/scenarios/aws/ec2"
	"github.com/DataDog/datadog-agent/test/e2e-framework/scenarios/aws/fakeintake"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/components"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/e2e"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/environments"
	awshost "github.com/DataDog/datadog-agent/test/e2e-framework/testing/provisioners/aws/host"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/runner"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/runner/parameters"
)

// windowsServer2025AMI is the Windows Server 2025 e2e image built on
// 2026-10-19 from the AWS image of 2026-10-14, so its host misses the
// November 2026 cumulative update.
const windowsServer2025AMI = "ami-0828f4241887f7d2d" // https://gitlab.ddbuild.io/ddoghq/ami-builder/-/jobs/2150104708

// hostWindowsAgentConfig turns on the host SBOM.
const hostWindowsAgentConfig = `sbom:
  enabled: true
  host:
    enabled: true
`

// findingsPageLimit is the most findings one page of the findings search
// returns.
const findingsPageLimit = 150

// novemberCumulativeUpdate is the Windows Server 2025 cumulative update of
// November 2026, which windowsServer2025AMI predates.
const novemberCumulativeUpdate = "KB5131080"

// kbPattern matches the name of a Windows update.
var kbPattern = regexp.MustCompile(`^KB\d+$`)

type hostWindowsSuite struct {
	baseSuite[environments.Host]
}

// TestSBOMHostWindowsSuite runs the Agent with the host SBOM on Windows Server
// 2025 and checks the SBOM in fakeintake.
func TestSBOMHostWindowsSuite(t *testing.T) {
	e2e.Run(t, &hostWindowsSuite{}, e2e.WithProvisioner(awshost.Provisioner(
		awshost.WithRunOptions(
			scenec2.WithEC2InstanceOptions(scenec2.WithOS(e2eos.WindowsServer2025)),
			scenec2.WithFakeIntakeOptions(fakeintake.WithRetentionPeriod(sbomHostRetentionPeriod)),
			scenec2.WithAgentOptions(agentparams.WithAgentConfig(hostWindowsAgentConfig)),
		),
	)))
}

func (s *hostWindowsSuite) SetupSuite() {
	s.baseSuite.SetupSuite()
	s.Fakeintake = s.Env().FakeIntake.Client()
}

// Test00HostSBOM checks that the host SBOM names the OS and lists the updates
// Windows reports as installed.
func (s *hostWindowsSuite) Test00HostSBOM() {
	ubr := strings.TrimSpace(s.Env().RemoteHost.MustExecute(`(Get-ItemProperty 'HKLM:\SOFTWARE\Microsoft\Windows NT\CurrentVersion').UBR`))
	kbs := installedKBs(s.Env().RemoteHost)

	s.EventuallyWithTf(func(c *assert.CollectT) {
		bom := newestHostBOM(c, s.Fakeintake, time.Time{})
		var osComponent *cyclonedx_v1_4.Component
		var files []string
		for _, comp := range bom.GetComponents() {
			switch comp.GetType() {
			case cyclonedx_v1_4.Classification_CLASSIFICATION_OPERATING_SYSTEM:
				osComponent = comp
			case cyclonedx_v1_4.Classification_CLASSIFICATION_FILE:
				files = append(files, comp.GetName())
			}
		}
		require.NotNil(c, osComponent, "the host SBOM has no operating system component")
		assert.Equal(c, "windows", osComponent.GetName())
		assert.Equal(c, "10.0 Build 26100", osComponent.GetVersion())
		props := map[string]string{}
		for _, p := range osComponent.GetProperties() {
			props[p.GetName()] = p.GetValue()
		}
		assert.Truef(c, strings.HasPrefix(props["Platform"], "Microsoft Windows Server 2025"), "Platform is %q", props["Platform"])
		assert.Equal(c, "Server", props["Family"])
		assert.Equal(c, fmt.Sprintf("10.0.26100.%s Build 26100.%s", ubr, ubr), props["Build"])
		assert.Equal(c, "x86_64", props["Architecture"])
		slices.Sort(files)
		assert.Equal(c, kbs, slices.Compact(files), "the host SBOM lists other updates than Windows")
	}, 10*time.Minute, 30*time.Second, "no host SBOM described the host")
}

type hostWindowsVulnerabilitiesSuite struct {
	baseSuite[environments.Host]
}

// TestSBOMHostWindowsVulnerabilitiesSuite runs the Agent with the host SBOM on
// Windows Server 2025 and checks the vulnerabilities the backend of the e2e org
// matches. Its Agent ships to the e2e org directly, since the SBOMs fakeintake
// forwards never reach the vulnerability backend.
func TestSBOMHostWindowsVulnerabilitiesSuite(t *testing.T) {
	e2e.Run(t, &hostWindowsVulnerabilitiesSuite{}, e2e.WithProvisioner(awshost.ProvisionerNoFakeIntake(
		awshost.WithRunOptions(
			scenec2.WithEC2InstanceOptions(
				scenec2.WithAMI(windowsServer2025AMI, e2eos.WindowsServer2025, e2eos.AMD64Arch),
				scenec2.WithInternetAccess(),
			),
			scenec2.WithAgentOptions(agentparams.WithAgentConfig(hostWindowsAgentConfig)),
		),
	)))
}

// Test00HostVulnerabilities checks that the backend reports the updates the
// host misses, the November 2026 cumulative update among them, and none of
// those it has installed.
func (s *hostWindowsVulnerabilitiesSuite) Test00HostVulnerabilities() {
	hostname := s.Env().Agent.Client.Hostname()
	installed := installedKBs(s.Env().RemoteHost)

	client := newFindingsClient(s.T())
	filter := "@finding_type:host_and_container_vulnerability @status:open @origin:agent @host.name:" + hostname
	s.Require().EventuallyWithTf(func(c *assert.CollectT) {
		_, err := client.search(filter)
		assert.NoError(c, err)
	}, 2*time.Minute, 10*time.Second, "the findings search of the e2e org fails")

	// The last poll publishes its counts for the log below, since a poll can
	// still run when EventuallyWithTf returns.
	var byKB atomic.Pointer[map[string]int]
	s.EventuallyWithTf(func(c *assert.CollectT) {
		findings, err := client.search(filter)
		require.NoError(c, err)
		require.NotEmptyf(c, findings, "the backend reports no open vulnerability on %s yet", hostname)
		counts := map[string]int{}
		for _, f := range findings {
			attrs := f.GetAttributes().Attributes
			assert.Equalf(c, "10.0_build_26100", attribute(attrs, "host", "os", "version"), "OS version of finding %s", f.GetId())
			kb := attribute(attrs, "package", "version")
			assert.Regexpf(c, kbPattern, kb, "finding %s names %q, not a KB", f.GetId(), kb)
			assert.NotContainsf(c, installed, kb, "finding %s names %s, which the host has installed", f.GetId(), kb)
			counts[kb]++
		}
		byKB.Store(&counts)
		assert.Containsf(c, counts, novemberCumulativeUpdate, "no finding names %s, the November 2026 cumulative update", novemberCumulativeUpdate)
	}, 20*time.Minute, time.Minute, "the backend reported no Windows vulnerability on %s", hostname)
	if counts := byKB.Load(); counts != nil {
		s.T().Logf("open vulnerabilities on %s by KB: %v", hostname, *counts)
	}
}

// installedKBs returns the sorted updates Win32_QuickFixEngineering lists on
// host, the source of the host SBOM.
func installedKBs(host *components.RemoteHost) []string {
	var kbs []string
	for _, line := range strings.Split(host.MustExecute(`(Get-CimInstance Win32_QuickFixEngineering).HotFixID`), "\n") {
		if kb := strings.TrimSpace(line); kb != "" {
			kbs = append(kbs, kb)
		}
	}
	slices.Sort(kbs)
	return slices.Compact(kbs)
}

// attribute returns the string at path in the attributes of a finding, or ""
// if there is none.
func attribute(attrs map[string]any, path ...string) string {
	var v any = attrs
	for _, k := range path {
		m, ok := v.(map[string]any)
		if !ok {
			return ""
		}
		v = m[k]
	}
	s, _ := v.(string)
	return s
}

// findingsClient searches the security findings of the e2e org.
type findingsClient struct {
	api *datadogV2.SecurityMonitoringApi
	ctx context.Context
}

// newFindingsClient returns a client with the keys of the e2e profile.
func newFindingsClient(t require.TestingT) *findingsClient {
	apiKey, err := runner.GetProfile().SecretStore().Get(parameters.APIKey)
	require.NoError(t, err)
	appKey, err := runner.GetProfile().SecretStore().Get(parameters.APPKey)
	require.NoError(t, err)
	ctx := context.WithValue(context.Background(), datadog.ContextAPIKeys, map[string]datadog.APIKey{
		"apiKeyAuth": {Key: apiKey},
		"appKeyAuth": {Key: appKey},
	})
	return &findingsClient{
		api: datadogV2.NewSecurityMonitoringApi(datadog.NewAPIClient(datadog.NewConfiguration())),
		ctx: ctx,
	}
}

// search returns every finding filter selects. filter follows the log search
// syntax.
func (c *findingsClient) search(filter string) ([]datadogV2.SecurityFindingsData, error) {
	var findings []datadogV2.SecurityFindingsData
	page := datadogV2.SecurityFindingsSearchRequestPage{Limit: datadog.PtrInt64(findingsPageLimit)}
	for {
		req := datadogV2.SecurityFindingsSearchRequest{
			Data: &datadogV2.SecurityFindingsSearchRequestData{
				Attributes: &datadogV2.SecurityFindingsSearchRequestDataAttributes{
					Filter: &filter,
					Page:   &page,
				},
			},
		}
		resp, _, err := c.api.SearchSecurityFindings(c.ctx, req)
		if err != nil {
			return nil, fmt.Errorf("search findings %q: %w", filter, err)
		}
		findings = append(findings, resp.Data...)
		if len(resp.Data) == 0 || resp.Meta == nil || resp.Meta.Page == nil || resp.Meta.Page.GetAfter() == "" {
			return findings, nil
		}
		page.Cursor = resp.Meta.Page.After
	}
}
