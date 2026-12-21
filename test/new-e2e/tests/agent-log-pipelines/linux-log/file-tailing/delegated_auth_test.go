// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package linuxfiletailing

import (
	"bytes"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/agentparams"
	scenec2 "github.com/DataDog/datadog-agent/test/e2e-framework/scenarios/aws/ec2"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/e2e"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/environments"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/provisioners"
	awshost "github.com/DataDog/datadog-agent/test/e2e-framework/testing/provisioners/aws/host"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/runner"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/runner/parameters"
	"github.com/DataDog/datadog-agent/test/fakeintake/aggregator"
	"github.com/DataDog/datadog-agent/test/new-e2e/tests/agent-log-pipelines/utils"
)

const (
	delegatedAuthAPIHost = "api.datadoghq.com"
	delegatedLogsHost    = "agent-http-intake.logs.datadoghq.com"
	// The OIDC run adds a second org on a second site, with its own token file.
	delegatedEUAPIHost   = "api.datadoghq.eu"
	delegatedEULogsHost  = "agent-http-intake.logs.datadoghq.eu"
	delegatedEUOrgUUID   = "00000000-0000-0000-0000-000000000002"
	delegatedEUTokenFile = "/etc/datadog-agent/dela-oidc-token-eu"
	delegatedLogFile     = "dela-dual-shipping.log"
	delegatedLogPath     = utils.LinuxLogsFolderPath + "/" + delegatedLogFile
	delegatedLogMessage  = "delegated-auth-log-delivered"
	delegatedServerPath  = "/tmp/dela_auth_server.py"
	delegatedOrgUUID     = "00000000-0000-0000-0000-000000000001"
	delegatedTokenFile   = "/etc/datadog-agent/dela-oidc-token"
	delegatedTrustedCert = "dela-auth-e2e.crt"
	delegatedLogConfig   = `logs:
  - type: file
    path: ` + delegatedLogPath + `
    service: dela-dual-shipping`
)

// The OIDC run also adds a third org whose token file never exists, so only its fallback key ships.
const (
	delegatedFallbackLogsHost  = "agent-http-intake.logs.us3.datadoghq.com"
	delegatedFallbackOrgUUID   = "00000000-0000-0000-0000-000000000003"
	delegatedFallbackTokenFile = "/etc/datadog-agent/dela-oidc-token-missing"
	delegatedFallbackAPIKey    = "dela-e2e-fallback-api-key"
)

//go:embed fixtures/delegated_auth_server.py
var delegatedAuthServer string

var safeHostname = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.-]*$`)

type delegatedAuthDualShippingSuite struct {
	e2e.BaseSuite[environments.Host]
	provider string
}

func TestDelegatedAuthDualShipping(t *testing.T) {
	t.Parallel()
	e2e.Run(t, &delegatedAuthDualShippingSuite{provider: "aws"}, e2e.WithProvisioner(delegatedAuthProvisioner("")))
}

// A distinct type gives the OIDC run its own stack, which is named after the suite type.
type delegatedAuthOIDCDualShippingSuite struct {
	delegatedAuthDualShippingSuite
}

// Two orgs on two sites each read their own token file, and a third ships with its fallback key. The
// exchange must verify the fake API's certificate even though skip_ssl_validation stays on for the logs hosts.
func TestDelegatedAuthOIDCDualShipping(t *testing.T) {
	t.Parallel()
	e2e.Run(t, &delegatedAuthOIDCDualShippingSuite{delegatedAuthDualShippingSuite{provider: "oidc"}}, e2e.WithProvisioner(delegatedAuthProvisioner("")))
}

func delegatedAuthProvisioner(agentConfig string) provisioners.TypedProvisioner[environments.Host] {
	options := []func(*agentparams.Params) error{
		agentparams.WithLogs(),
		agentparams.WithIntegration("custom_logs.d", delegatedLogConfig),
		agentparams.WithFile(delegatedServerPath, delegatedAuthServer, false),
	}
	if agentConfig != "" {
		options = append(options, agentparams.WithAgentConfig(agentConfig))
	}
	return awshost.Provisioner(awshost.WithRunOptions(scenec2.WithAgentOptions(options...)))
}

func (s *delegatedAuthDualShippingSuite) TearDownSuite() {
	defer s.BaseSuite.TearDownSuite()

	// Preserve the tested process's counters before the restart resets them.
	coverageEnabled, _ := runner.GetProfile().ParamStore().GetBoolWithDefault(parameters.CoveragePipeline, false)
	coverageDir, _ := runner.GetProfile().ParamStore().GetWithDefault(parameters.CoverageOutDir, "")
	if coverageEnabled && coverageDir != "" {
		assert.NoError(s.T(), s.SaveCoverage(coverageDir), "save coverage before stopping the Agent")
	}

	_, stopErr := s.Env().RemoteHost.Execute("sudo service datadog-agent stop")
	s.Env().RemoteHost.Execute("test ! -f /tmp/dela-auth-server.pid || sudo kill $(cat /tmp/dela-auth-server.pid)")
	if assert.NoError(s.T(), stopErr, "stop the Agent before removing the delegated auth hostname pin") {
		s.Env().RemoteHost.Execute("sudo sed -i '/# dela-dual-shipping-e2e$/d' /etc/hosts")
	}
	if s.provider == "oidc" {
		_, err := s.Env().RemoteHost.Execute("sudo rm -f " + delegatedTokenFile + " " + delegatedEUTokenFile)
		assert.NoError(s.T(), err, "remove the OIDC token files")
		_, err = s.Env().RemoteHost.Execute(trustStoreCommand("sudo rm -f %s"))
		assert.NoError(s.T(), err, "remove the test CA and refresh the trust store")
	}

	// The base teardown needs a running Agent to collect coverage.
	_, startErr := s.Env().RemoteHost.Execute("sudo service datadog-agent start")
	if assert.NoError(s.T(), startErr, "start the Agent before collecting coverage") {
		s.Eventually(s.Env().Agent.Client.IsReady, time.Minute, time.Second, "Agent should be ready before collecting coverage")
	}
}

func (s *delegatedAuthDualShippingSuite) TestResolvedCredentialShipsLogs() {
	t := s.T()
	fakeIntakeURL, err := url.Parse(s.Env().FakeIntake.Client().URL())
	require.NoError(t, err)
	require.NotEmpty(t, fakeIntakeURL.Hostname())

	port := fakeIntakeURL.Port()
	if port == "" {
		if fakeIntakeURL.Scheme == "https" {
			port = "443"
		} else {
			port = "80"
		}
	}
	useSSL := fakeIntakeURL.Scheme == "https"

	s.setupDelegatedAuthServer(fakeIntakeURL.Hostname())
	endpoint := func(directive, host string) string {
		return fmt.Sprintf(`    - api_key: "%s"
      host: %s
      port: %s
      use_ssl: %t
      use_compression: false
`, directive, host, port, useSSL)
	}
	endpoints := endpoint("DELA["+delegatedOrgUUID+", aws, region=us-east-1]", delegatedLogsHost)
	providerConfig := ""
	wantAPIKeys := []string{"dela-e2e-api-key"}
	if s.provider == "oidc" {
		s.writeOIDCToken(delegatedOrgUUID, delegatedTokenFile)
		s.writeOIDCToken(delegatedEUOrgUUID, delegatedEUTokenFile)
		endpoints = endpoint("DELA["+delegatedOrgUUID+", oidc]", delegatedLogsHost) +
			endpoint("DELA["+delegatedEUOrgUUID+", oidc]", delegatedEULogsHost) +
			endpoint("DELA["+delegatedFallbackOrgUUID+", oidc]", delegatedFallbackLogsHost)
		// The US org falls back to token_file; the EU org has its own entry in token_files.
		providerConfig = fmt.Sprintf("  provider: oidc\n  oidc:\n    token_file: %s\n    token_files:\n      %q: %s\n      %q: %s\n  fallback_api_keys:\n    %q: %s\n",
			delegatedTokenFile, delegatedEUOrgUUID, delegatedEUTokenFile, delegatedFallbackOrgUUID, delegatedFallbackTokenFile,
			delegatedFallbackOrgUUID, delegatedFallbackAPIKey)
		wantAPIKeys = []string{"dela-e2e-oidc-api-key", "dela-e2e-oidc-eu-api-key", delegatedFallbackAPIKey}
	}
	config := fmt.Sprintf(`skip_ssl_validation: true
delegated_auth:
  startup_timeout_secs: 30
%slogs_config:
  use_http: true
  force_use_http: true
  additional_endpoints:
%s`, providerConfig, endpoints)
	s.UpdateEnv(delegatedAuthProvisioner(config))
	require.NoError(t, s.Env().FakeIntake.Client().FlushServerAndResetAggregators())

	s.Env().RemoteHost.MustExecute("sudo mkdir -p " + utils.LinuxLogsFolderPath)
	s.Env().RemoteHost.MustExecute("sudo touch " + delegatedLogPath)
	s.Env().RemoteHost.MustExecute("sudo chmod +r " + delegatedLogPath)
	utils.AppendLog(s, delegatedLogFile, delegatedLogMessage, 1)

	s.EventuallyWithT(func(c *assert.CollectT) {
		exchange, exchangeErr := s.Env().RemoteHost.Execute("grep -qx " + s.provider + " /tmp/dela-auth-requests.log")
		assert.NoError(c, exchangeErr, "delegated credential exchange did not reach the local test server: %s", exchange)

		payloads, payloadsErr := s.Env().FakeIntake.Client().GetRawPayloads("/api/v2/logs")
		require.NoError(c, payloadsErr)
		delivered := map[string]bool{}
		for _, payload := range payloads {
			data, inflateErr := aggregator.Inflate(payload.Data, payload.Encoding)
			require.NoError(c, inflateErr)
			if bytes.Contains(data, []byte(delegatedLogMessage)) {
				delivered[payload.APIKey] = true
			}
		}
		for _, apiKey := range wantAPIKeys {
			assert.True(c, delivered[apiKey], "API key %q did not deliver logs", apiKey)
		}
	}, 5*time.Minute, 10*time.Second)
}

func (s *delegatedAuthDualShippingSuite) setupDelegatedAuthServer(fakeIntakeHost string) {
	host := s.Env().RemoteHost
	require.True(s.T(), safeHostname.MatchString(fakeIntakeHost), "unsafe Fake Intake hostname %q", fakeIntakeHost)
	fakeIntakeIP := strings.TrimSpace(host.MustExecute(fmt.Sprintf("getent ahostsv4 %s | awk 'NR == 1 { print $1 }'", fakeIntakeHost)))
	require.NotNil(s.T(), net.ParseIP(fakeIntakeIP), "invalid Fake Intake address %q", fakeIntakeIP)
	pin := func(ip, hostname string) {
		host.MustExecute(fmt.Sprintf("grep -Fqx '%s %s # dela-dual-shipping-e2e' /etc/hosts || echo '%s %s # dela-dual-shipping-e2e' | sudo tee -a /etc/hosts", ip, hostname, ip, hostname))
	}
	pin("127.0.0.1", delegatedAuthAPIHost)
	pin(fakeIntakeIP, delegatedLogsHost)
	pin("127.0.0.1", delegatedEUAPIHost)
	pin(fakeIntakeIP, delegatedEULogsHost)
	pin(fakeIntakeIP, delegatedFallbackLogsHost)
	host.MustExecute(fmt.Sprintf("sudo openssl req -x509 -newkey rsa:2048 -nodes -keyout /tmp/dela-auth.key -out /tmp/dela-auth.crt -days 1 -subj /CN=%s -addext subjectAltName=DNS:%s,DNS:%s", delegatedAuthAPIHost, delegatedAuthAPIHost, delegatedEUAPIHost))
	if s.provider == "oidc" {
		host.MustExecute(trustStoreCommand("sudo cp /tmp/dela-auth.crt %s"))
	}
	host.MustExecute("test ! -f /tmp/dela-auth-server.pid || sudo kill $(cat /tmp/dela-auth-server.pid) || true")
	host.MustExecute("sudo rm -f /tmp/dela-auth-requests.log")
	host.MustExecute("sudo sh -c 'nohup python3 " + delegatedServerPath + " >/tmp/dela-auth-server.log 2>&1 & echo $! >/tmp/dela-auth-server.pid'")

	s.EventuallyWithT(func(c *assert.CollectT) {
		_, err := host.Execute("curl -ksS -o /dev/null https://api.datadoghq.com/api/v2/intake-key -X POST")
		assert.NoError(c, err)
	}, time.Minute, 2*time.Second)
	host.MustExecute("sudo rm -f /tmp/dela-auth-requests.log")
}

// trustStoreCommand runs action (with %s for the anchor path) and refreshes the Debian or RHEL trust store.
func trustStoreCommand(action string) string {
	debian := fmt.Sprintf(action, "/usr/local/share/ca-certificates/"+delegatedTrustedCert) + " && sudo update-ca-certificates --fresh"
	rhel := fmt.Sprintf(action, "/etc/pki/ca-trust/source/anchors/"+delegatedTrustedCert) + " && sudo update-ca-trust"
	return "if command -v update-ca-certificates >/dev/null; then " + debian + "; else " + rhel + "; fi"
}

// writeOIDCToken installs an unsigned workload token: the Agent only checks its Datadog scope, the fake API checks the rest.
func (s *delegatedAuthDualShippingSuite) writeOIDCToken(orgUUID, path string) {
	encode := func(v any) string {
		b, err := json.Marshal(v)
		require.NoError(s.T(), err)
		return base64.RawURLEncoding.EncodeToString(b)
	}
	claims := map[string]any{"aud": "datadog/" + orgUUID, "exp": time.Now().Add(6 * time.Hour).Unix()}
	token := encode(map[string]string{"alg": "RS256", "typ": "JWT"}) + "." + encode(claims) + ".c2lnbmF0dXJl"
	s.Env().RemoteHost.MustExecute(fmt.Sprintf("printf %%s '%s' | sudo tee %s >/dev/null", token, path))
	s.Env().RemoteHost.MustExecute("sudo chown dd-agent:dd-agent " + path + " && sudo chmod 600 " + path)
}
