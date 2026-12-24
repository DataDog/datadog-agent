// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package sbom

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/DataDog/agent-payload/v5/cyclonedx_v1_4"
	"github.com/DataDog/agent-payload/v5/sbom"
	"github.com/DataDog/datadog-api-client-go/v2/api/datadog"
	"github.com/DataDog/datadog-api-client-go/v2/api/datadogV2"
	"github.com/google/uuid"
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
	"github.com/DataDog/datadog-agent/test/fakeintake/aggregator"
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

// hostWindowsSBOMCheck scans the host every minute, so heartbeats follow the
// first host SBOM within the test.
const hostWindowsSBOMCheck = `ad_identifiers:
  - _sbom
init_config:
instances:
  - host_periodic_refresh_seconds: 60
`

// findingsPageLimit is the most findings one page of the findings search
// returns.
const findingsPageLimit = 150

// maxFindingsPages bounds the pages one findings search reads.
const maxFindingsPages = 500

// findingsSearchTimeout bounds one findings search, all its pages included.
const findingsSearchTimeout = 5 * time.Minute

// novemberCumulativeUpdate is the Windows Server 2025 cumulative update of
// November 2026, which windowsServer2025AMI predates.
const novemberCumulativeUpdate = "KB5131080"

// kbPattern matches the name of a Windows update.
var kbPattern = regexp.MustCompile(`^KB\d+$`)

type hostWindowsSuite struct {
	baseSuite[environments.Host]
}

// TestSBOMHostWindowsSuite runs the Agent with the host SBOM on Windows Server
// 2025 and checks the SBOM and its heartbeats in fake intake.
func TestSBOMHostWindowsSuite(t *testing.T) {
	e2e.Run(t, &hostWindowsSuite{}, e2e.WithProvisioner(awshost.Provisioner(
		awshost.WithRunOptions(
			scenec2.WithEC2InstanceOptions(scenec2.WithOS(e2eos.WindowsServer2025)),
			scenec2.WithFakeIntakeOptions(fakeintake.WithRetentionPeriod(sbomHostRetentionPeriod)),
			scenec2.WithAgentOptions(
				agentparams.WithAgentConfig(hostWindowsAgentConfig),
				agentparams.WithIntegration("sbom.d", hostWindowsSBOMCheck),
			),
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
	require.NotEmpty(s.T(), kbs, "Win32_QuickFixEngineering lists no update")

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
		assert.Equal(c, kbs, files, "the host SBOM updates differ from Win32_QuickFixEngineering")
	}, 10*time.Minute, 30*time.Second, "no host SBOM described the host")
}

// Test01HostHeartbeat checks that, after the newest full host SBOM, two or
// more scans of the unchanged host send heartbeats in place of the SBOM.
func (s *hostWindowsSuite) Test01HostHeartbeat() {
	s.EventuallyWithTf(func(c *assert.CollectT) {
		agg := fetchSBOMs(c, s.Fakeintake)
		var host []*aggregator.SBOMPayload
		for _, id := range agg.GetNames() {
			for _, p := range agg.GetPayloadsByName(id) {
				if p.GetType() == sbom.SBOMSourceType_HOST_FILE_SYSTEM && p.Status == sbom.SBOMStatus_SUCCESS {
					host = append(host, p)
				}
			}
		}
		// The Agent's clock orders the scans and tells them apart, whatever
		// order their payloads reach fake intake in and however often they
		// were sent.
		slices.SortFunc(host, func(a, b *aggregator.SBOMPayload) int {
			return a.GetGeneratedAt().AsTime().Compare(b.GetGeneratedAt().AsTime())
		})
		host = slices.CompactFunc(host, func(a, b *aggregator.SBOMPayload) bool {
			return a.GetGeneratedAt().AsTime().Equal(b.GetGeneratedAt().AsTime()) && a.GetHeartbeat() == b.GetHeartbeat()
		})
		full, heartbeats := 0, 0
		for _, p := range host {
			switch {
			case p.GetHeartbeat():
				assert.Nil(c, p.GetCyclonedx(), "a host heartbeat carries an SBOM")
				heartbeats++
			case p.GetCyclonedx() != nil:
				full++
				heartbeats = 0
			}
		}
		require.Positive(c, full, "fake intake holds no full host SBOM")
		assert.GreaterOrEqualf(c, heartbeats, 2, "%d host heartbeats follow the newest of %d full host SBOMs", heartbeats, full)
	}, 5*time.Minute, 30*time.Second, "the host heartbeats failed the checks")
}

type hostWindowsVulnerabilitiesSuite struct {
	baseSuite[environments.Host]
	hostname string
}

// TestSBOMHostWindowsVulnerabilitiesSuite ships the host SBOM of Windows Server
// 2025 to the e2e org, under a hostname of this run alone, and checks the
// findings the backend matches there.
func TestSBOMHostWindowsVulnerabilitiesSuite(t *testing.T) {
	hostname := "sbom-e2e-win2025-" + uuid.NewString()[:8]
	e2e.Run(t, &hostWindowsVulnerabilitiesSuite{hostname: hostname}, e2e.WithProvisioner(awshost.ProvisionerNoFakeIntake(
		awshost.WithRunOptions(
			scenec2.WithEC2InstanceOptions(
				scenec2.WithAMI(windowsServer2025AMI, e2eos.WindowsServer2025, e2eos.AMD64Arch),
				scenec2.WithInternetAccess(),
			),
			// The hostname goes in the base config, whose changes restart the Agent.
			scenec2.WithAgentOptions(agentparams.WithAgentConfig(hostWindowsAgentConfig+"hostname: "+hostname+"\n")),
		),
	)))
}

// Test00HostVulnerabilities checks that the open findings of the host are on
// build 26100 and name KBs outside the Win32_QuickFixEngineering list,
// KB5131080 among them, once two polls in a row count the same findings per KB.
func (s *hostWindowsVulnerabilitiesSuite) Test00HostVulnerabilities() {
	hostname := s.hostname
	require.Equal(s.T(), hostname, s.Env().Agent.Client.Hostname(), "the Agent runs under another hostname")
	installed := installedKBs(s.Env().RemoteHost)
	require.NotEmpty(s.T(), installed, "Win32_QuickFixEngineering lists no update")

	client := newFindingsClient(s.T())
	filter := "@finding_type:host_and_container_vulnerability @status:open @origin:agent @host.name:" + hostname
	s.Require().EventuallyWithTf(func(c *assert.CollectT) {
		_, err := client.search(filter)
		assert.NoError(c, err)
	}, findingsSearchTimeout+time.Minute, 10*time.Second, "the findings search of the e2e org fails")

	// The last poll publishes its results for the log below, since a poll can
	// still run when EventuallyWithTf returns. The findings of a host reach
	// the index over time, so a poll passes only when its counts match those
	// of the poll before.
	type pollResult struct {
		byKB     map[string]int
		findings int
		took     time.Duration
	}
	var result atomic.Pointer[pollResult]
	var previous map[string]int
	s.EventuallyWithTf(func(c *assert.CollectT) {
		last := previous
		previous = nil
		start := time.Now()
		findings, err := client.search(filter)
		took := time.Since(start)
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
		result.Store(&pollResult{byKB: counts, findings: len(findings), took: took})
		previous = counts
		assert.Containsf(c, counts, novemberCumulativeUpdate, "no finding names %s, the November 2026 cumulative update", novemberCumulativeUpdate)
		assert.Equalf(c, last, counts, "the open vulnerabilities on %s changed since the previous poll", hostname)
	}, 20*time.Minute, time.Minute, "the open vulnerabilities on %s failed the checks", hostname)
	if r := result.Load(); r != nil {
		s.T().Logf("open vulnerabilities on %s by KB: %v (%d findings read in %s)", hostname, r.byKB, r.findings, r.took)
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
	return kbs
}

// attribute returns the string at path in the attributes of a finding, or the
// empty string.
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
	cfg := datadog.NewConfiguration()
	cfg.RetryConfiguration.EnableRetry = true
	return &findingsClient{
		api: datadogV2.NewSecurityMonitoringApi(datadog.NewAPIClient(cfg)),
		ctx: ctx,
	}
}

// search returns every finding filter selects. filter follows the log search
// syntax.
func (c *findingsClient) search(filter string) ([]datadogV2.SecurityFindingsData, error) {
	ctx, cancel := context.WithTimeout(c.ctx, findingsSearchTimeout)
	defer cancel()
	var findings []datadogV2.SecurityFindingsData
	seen := map[string]bool{}
	page := datadogV2.SecurityFindingsSearchRequestPage{Limit: datadog.PtrInt64(findingsPageLimit)}
	for range maxFindingsPages {
		req := datadogV2.SecurityFindingsSearchRequest{
			Data: &datadogV2.SecurityFindingsSearchRequestData{
				Attributes: &datadogV2.SecurityFindingsSearchRequestDataAttributes{
					Filter: &filter,
					Page:   &page,
				},
			},
		}
		resp, _, err := c.api.SearchSecurityFindings(ctx, req)
		if err != nil {
			var apiErr datadog.GenericOpenAPIError
			if errors.As(err, &apiErr) {
				return nil, fmt.Errorf("search findings %q: %w: %s", filter, err, apiErr.Body())
			}
			return nil, fmt.Errorf("search findings %q: %w", filter, err)
		}
		if resp.UnparsedObject != nil {
			return nil, fmt.Errorf("search findings %q: undecodable response, meta %v", filter, resp.UnparsedObject["meta"])
		}
		if resp.Meta.GetStatus() == datadogV2.SECURITYFINDINGSSTATUS_TIMEOUT {
			return nil, fmt.Errorf("search findings %q: the search timed out", filter)
		}
		for _, f := range resp.Data {
			if seen[f.GetId()] {
				return nil, fmt.Errorf("search findings %q: finding %s came back twice", filter, f.GetId())
			}
			seen[f.GetId()] = true
		}
		findings = append(findings, resp.Data...)
		if len(resp.Data) == 0 || resp.Meta == nil || resp.Meta.Page == nil || resp.Meta.Page.GetAfter() == "" {
			return findings, nil
		}
		page.Cursor = resp.Meta.Page.After
	}
	return nil, fmt.Errorf("search findings %q: more than %d pages", filter, maxFindingsPages)
}
