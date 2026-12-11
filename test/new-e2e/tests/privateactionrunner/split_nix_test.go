// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package privateactionrunner

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"

	"github.com/DataDog/datadog-agent/pkg/proto/pbgo/privateactionrunner/errorcode"
	"github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/agentparams"
	scenec2 "github.com/DataDog/datadog-agent/test/e2e-framework/scenarios/aws/ec2"
	awsfakeintake "github.com/DataDog/datadog-agent/test/e2e-framework/scenarios/aws/fakeintake"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/e2e"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/environments"
	awshost "github.com/DataDog/datadog-agent/test/e2e-framework/testing/provisioners/aws/host"
	"github.com/DataDog/datadog-agent/test/fakeintake/api"
)

const (
	parControlProcess  = "datadog-agent-par-control"
	parExecutorProcess = "datadog-agent-action-executor"
	procmgrCLI         = "/opt/datadog-agent/embedded/bin/dd-procmgr"
	procmgrSocket      = "/var/run/datadog-procmgrd/dd-procmgrd.sock"
	parIdentityPath    = "/etc/datadog-agent/privateactionrunner_private_identity.json"
	parConfigStaging   = "/tmp/par-e2e-datadog.yaml"
	parLogFile         = "/var/log/datadog/private-action-runner.log"
	// Lowers PAR's 60s shutdown drain through DD_INTERNAL_PAR_DRAIN_TIMEOUT_SECONDS.
	parDrainTimeout = 10 * time.Second
)

//go:embed fixtures/self-enroll.yaml.tmpl
var selfEnrollConfigTemplate string

type linuxPARSplitSuite struct {
	e2e.BaseSuite[environments.Host]

	baselineConfig string
	inlineURN      string
	inlineKey      string
	persistedURN   string
	persistedKey   string
	signingKey1    testSigningKey
	signingKey2    testSigningKey

	provisionedConfig string
	configBase        map[string]interface{} // provisionedConfig without private_action_runner
}

func (s *linuxPARSplitSuite) SetupSuite() {
	s.BaseSuite.SetupSuite()
	s.provisionedConfig = s.Env().RemoteHost.MustExecute("sudo cat " + privateActionRunnerConfigPath)
	s.Require().NoError(yaml.Unmarshal([]byte(s.provisionedConfig), &s.configBase))
	s.Require().Contains(s.configBase, "dd_url", "provisioned datadog.yaml should point at fakeintake")
	delete(s.configBase, "private_action_runner")
}

// BeforeTest resets host state that tests change over SSH, which the framework does not track.
func (s *linuxPARSplitSuite) BeforeTest(suiteName, testName string) {
	s.BaseSuite.BeforeTest(suiteName, testName)
	host := s.Env().RemoteHost

	_, _ = host.Execute("sudo systemctl kill --kill-who=main --signal=SIGCONT " + coreAgentServiceName)
	_, _ = host.Execute("sudo systemctl stop " + privateActionRunnerServiceName)
	_ = s.runProcmgr("stop", parControlProcess)
	s.waitForProcessInactive(parControlProcess, 90*time.Second)
	_ = s.runProcmgr("stop", parExecutorProcess)
	s.waitForProcessInactive(parExecutorProcess, 90*time.Second)

	s.Require().NoError(s.installConfig(s.provisionedConfig))
	host.MustExecute("sudo rm -f " + parIdentityPath)
	s.Require().NoError(s.Env().FakeIntake.Client().FlushPAR())
	s.resetSigningKeyState()

	s.startControl()
	s.waitForProcessState(parControlProcess, "Running", 2*time.Minute)
}

func TestLinuxPARSplitSuite(t *testing.T) {
	t.Parallel()
	inlineURN, inlineKey := GenerateTestRunnerIdentity(t)
	persistedURN, persistedKey := GenerateTestRunnerIdentity(t)
	config := splitConfig(inlineURN, inlineKey)
	suite := &linuxPARSplitSuite{
		baselineConfig: config,
		inlineURN:      inlineURN,
		inlineKey:      inlineKey,
		persistedURN:   persistedURN,
		persistedKey:   persistedKey,
		signingKey1:    generateTestSigningKey(t, "runner-key-1"),
		signingKey2:    generateTestSigningKey(t, "runner-key-2"),
	}

	e2e.Run(t, suite, e2e.WithProvisioner(
		awshost.Provisioner(
			awshost.WithRunOptions(
				scenec2.WithFakeIntakeOptions(awsfakeintake.WithLoadBalancer()),
				scenec2.WithAgentOptions(
					agentparams.WithAgentConfig(config),
					agentparams.WithFile("/etc/datadog-agent/environment", fmt.Sprintf(
						"DD_INTERNAL_PAR_USE_DD_URL_FOR_OPMS=true\nDD_INTERNAL_PAR_DRAIN_TIMEOUT_SECONDS=%d\n",
						int(parDrainTimeout.Seconds()),
					), true),
				),
			),
		),
	))
}

func (s *linuxPARSplitSuite) TestMonolithToSplitMigration() {
	host := s.Env().RemoteHost
	client := s.Env().FakeIntake.Client()

	_ = s.runProcmgr("stop", parControlProcess)
	s.waitForProcessInactive(parControlProcess, 30*time.Second)
	_ = s.runProcmgr("stop", parExecutorProcess)
	s.waitForProcessInactive(parExecutorProcess, 30*time.Second)
	s.Require().NoError(s.writeConfig(selfEnrollConfig(client.URL(), false)))
	host.MustExecute("sudo systemctl restart " + privateActionRunnerServiceName)
	s.waitForSystemdState(privateActionRunnerServiceName, "active", 2*time.Minute)
	s.Require().EventuallyWithT(func(c *assert.CollectT) {
		count, err := client.GetPAREnrollmentCount()
		require.NoError(c, err)
		require.Equal(c, 1, count, "monolith should enroll once")
		_, err = host.Execute("sudo test -s " + parIdentityPath)
		require.NoError(c, err, "enrollment must be persisted before migration")
	}, 2*time.Minute, 2*time.Second)

	host.MustExecute("sudo systemctl stop " + privateActionRunnerServiceName)
	identityHash := host.MustExecute("sudo sha256sum " + parIdentityPath)
	s.Require().NoError(s.writeConfig(selfEnrollConfig(client.URL(), true)))
	s.startControl()
	s.waitForProcessState(parControlProcess, "Running", 2*time.Minute)

	// Fakeintake's first enrollment returns org 42 / fake-runner-1. A signed
	// action proves the executor also adopts that identity after migration.
	s.Require().NoError(client.SetPARSigningKey(s.signingKey1.id, s.signingKey1.privateKey,
		42, "fake-runner-1", "connection:execgroup_ddagent:par-migration"))
	taskID := uuid.New().String()
	s.Require().NoError(client.EnqueuePARTask(taskID, runCommandAction, map[string]interface{}{
		"command":         "echo identity-preserved",
		"allowedCommands": []string{"rshell:echo"},
	}))
	s.Require().EventuallyWithT(func(c *assert.CollectT) {
		require.NoError(c, client.RCAddConfig("", runnerKeysRCProduct, s.signingKey1.id, s.signingKey1.id, s.signingKey1.config))
		result, err := client.GetPARTaskResult(taskID, 2*time.Second)
		require.NoError(c, err)
		require.True(c, result.Success, "migrated runner action failed: %+v", result)
		require.Contains(c, result.Outputs["stdout"], "identity-preserved")
	}, 2*time.Minute, 2*time.Second)

	s.Require().Equal(identityHash, host.MustExecute("sudo sha256sum "+parIdentityPath))
	count, err := client.GetPAREnrollmentCount()
	s.Require().NoError(err)
	s.Require().Equal(1, count, "control and executor must reuse the monolith's identity")
}

func (s *linuxPARSplitSuite) TestSplitControlPlaneEndToEnd() {
	client := s.Env().FakeIntake.Client()
	s.Require().NoError(client.RCAddConfig("", runnerKeysRCProduct, s.signingKey1.id, s.signingKey1.id, s.signingKey1.config))

	s.waitForStableProcessState(parControlProcess, "Running", 5*time.Second, 2*time.Minute)
	// Confirm the monolith exits.
	s.Env().RemoteHost.MustExecute("sudo systemctl start " + privateActionRunnerServiceName)
	s.waitForSystemdState(privateActionRunnerServiceName, "inactive", 2*time.Minute)
	s.Require().EventuallyWithT(func(c *assert.CollectT) {
		count, err := client.GetPARDequeueCount()
		require.NoError(c, err)
		require.Greater(c, count, 0, "par-control should poll OPMS")
	}, 2*time.Minute, 2*time.Second)
	s.Require().EventuallyWithT(func(c *assert.CollectT) {
		count, err := client.GetPARHealthCheckCount()
		require.NoError(c, err)
		require.Greater(c, count, 0, "par-control should report runner liveness")
	}, 90*time.Second, 5*time.Second)

	// Startup boots Go to resolve configuration. It must return to idle before
	// work arrives, even if its action-signing keys have not arrived yet.
	s.waitForProcessState(parExecutorProcess, "Exited", 3*time.Minute)

	setPARTaskSigningKey(s.T(), client, s.signingKey1)
	taskID := uuid.New().String()
	s.Require().NoError(client.EnqueuePARTask(taskID, runCommandAction, map[string]interface{}{
		"command":         "echo par-split-e2e",
		"allowedCommands": []string{"rshell:echo"},
	}))
	s.waitForProcessState(parExecutorProcess, "Running", 2*time.Minute)
	// Deliver the key asynchronously while the cold executor registers its subscription.
	s.deliverSigningKeyAfterSubscription(s.signingKey1)
	result, err := client.GetPARTaskResult(taskID, 2*time.Minute)
	s.Require().NoError(err)
	s.Require().True(result.Success, "split PAR action failed: %+v", result)
	s.Require().Equal(0, rshellExitCode(s.T(), result), "unexpected rshell result: %+v", result)
	s.Require().Contains(result.Outputs["stdout"], "par-split-e2e")

	s.testCoreAgentUnavailableRecovery()
	s.testSigningKeyLifecycle()

	// Successful execution proves the cold executor was started on demand.
	s.waitForProcessState(parExecutorProcess, "Exited", 3*time.Minute)

	// Exercise bootstrap and identity selection through the installed process
	// definition. These transitions share one ordered test because they mutate
	// datadog.yaml and the persisted identity file.
	s.testBootstrapIdentityScenarios()

}

// TestStopInterruptsRunningAction stops par-control while an action runs and checks that par-control
// reports it as interrupted and that the executor stops running it.
func (s *linuxPARSplitSuite) TestStopInterruptsRunningAction() {
	client := s.Env().FakeIntake.Client()
	// par-control's startup also boots the executor; wait until it is idle so the next run is ours.
	s.waitForProcessState(parExecutorProcess, "Exited", 3*time.Minute)

	logOffset := s.parLogSize()
	setPARTaskSigningKey(s.T(), client, s.signingKey1)
	taskID := uuid.New().String()
	s.Require().NoError(client.EnqueuePARTask(taskID, runCommandAction, map[string]interface{}{
		"command":         "while true; do true; done",
		"allowedCommands": []string{"rshell:true"},
	}))
	s.Require().EventuallyWithT(func(c *assert.CollectT) {
		output, err := s.Env().RemoteHost.Execute("sudo journalctl -u datadog-agent-procmgr.service --no-pager --output=cat --since=-10min")
		require.NoError(c, err)
		require.Contains(c, output, "dequeued task "+taskID)
	}, 2*time.Minute, 2*time.Second, "par-control should dequeue the task")
	s.waitForProcessState(parExecutorProcess, "Running", 2*time.Minute)
	s.deliverSigningKeyAfterSubscription(s.signingKey1)
	s.waitForPARLog(logOffset, "Running private action")
	_, err := client.GetPARTaskResult(taskID, time.Second)
	s.Require().Error(err, "the action must still be running")

	start := time.Now()
	s.Require().NoError(s.runProcmgr("stop", parControlProcess))
	s.waitForProcessInactive(parControlProcess, 90*time.Second)
	// par-control exits on its own after its drain, well before procmgr's 70s stop_timeout.
	elapsed := time.Since(start)
	s.Require().GreaterOrEqual(elapsed, parDrainTimeout, "par-control did not wait for its drain")
	s.Require().Less(elapsed, parDrainTimeout+20*time.Second, "par-control did not exit after its drain")

	result, err := client.GetPARTaskResult(taskID, 30*time.Second)
	s.Require().NoError(err)
	s.Require().False(result.Success, "interrupted action reported as successful: %+v", result)
	s.Require().Equal("runner stopped before the action completed", result.ErrorDetails)

	// Logged only once the action itself returns, so the cancellation reached it.
	s.waitForPARLog(logOffset, "Private actions completed with failure")
}

// parLogSize returns the size of the PAR log, so later reads only see new lines.
func (s *linuxPARSplitSuite) parLogSize() int {
	output := s.Env().RemoteHost.MustExecute("sudo stat -c %s " + parLogFile + " 2>/dev/null || echo 0")
	size, err := strconv.Atoi(strings.TrimSpace(output))
	s.Require().NoError(err, output)
	return size
}

// waitForPARLog waits for message in the PAR log after offset.
func (s *linuxPARSplitSuite) waitForPARLog(offset int, message string) {
	s.T().Helper()
	s.Require().EventuallyWithT(func(c *assert.CollectT) {
		output, err := s.Env().RemoteHost.Execute(fmt.Sprintf("sudo tail -c +%d %s", offset+1, parLogFile))
		require.NoError(c, err)
		require.Contains(c, output, message)
	}, 2*time.Minute, 2*time.Second, "%s should log %q", parExecutorProcess, message)
}

func (s *linuxPARSplitSuite) testCoreAgentUnavailableRecovery() {
	client := s.Env().FakeIntake.Client()
	s.waitForProcessState(parExecutorProcess, "Exited", 3*time.Minute)

	host := s.Env().RemoteHost
	// Stopping the service also stops procmgr through systemd's BindsTo relationship.
	pauseAgent := "sudo systemctl kill --kill-who=main --signal=SIGSTOP " + coreAgentServiceName
	resumeAgent := "sudo systemctl kill --kill-who=main --signal=SIGCONT " + coreAgentServiceName
	_, err := host.Execute(pauseAgent)
	s.Require().NoError(err)
	s.T().Cleanup(func() { _, _ = host.Execute(resumeAgent) })

	setPARTaskSigningKey(s.T(), client, s.signingKey1)
	taskID := uuid.New().String()
	s.Require().NoError(client.EnqueuePARTask(taskID, runCommandAction, map[string]interface{}{
		"command":         "echo core-agent-recovered",
		"allowedCommands": []string{"rshell:echo"},
	}))
	s.waitForProcessState(parExecutorProcess, "Running", 2*time.Minute)
	_, err = client.GetPARTaskResult(taskID, 5*time.Second)
	s.Require().Error(err, "task should remain queued while the Core Agent is unavailable")

	_, err = host.Execute(resumeAgent)
	s.Require().NoError(err)
	s.Require().EventuallyWithT(func(c *assert.CollectT) {
		_, statusErr := host.Execute("sudo datadog-agent status")
		require.NoError(c, statusErr)
	}, 2*time.Minute, 5*time.Second, "core Agent should recover")
	// This is a fresh executor; deliver the key as an RC update
	// after its subscription can reach the resumed Core Agent.
	s.deliverSigningKeyAfterSubscription(s.signingKey1)

	result, err := client.GetPARTaskResult(taskID, 2*time.Minute)
	s.Require().NoError(err)
	s.Require().True(result.Success, "task queued during Core Agent outage should execute after recovery: %+v", result)
	s.Require().Contains(result.Outputs["stdout"], "core-agent-recovered")
}

func (s *linuxPARSplitSuite) testSigningKeyLifecycle() {
	client := s.Env().FakeIntake.Client()
	executorPID := strings.TrimSpace(s.Env().RemoteHost.MustExecute(
		`pgrep -fo '[/]opt/datadog-agent/embedded/bin/privateactionrunner run-executor'`,
	))
	s.Require().NotEmpty(executorPID)

	// Delete key 1 before adding key 2 so a successful key-2 task proves that
	// this executor consumed the complete replacement snapshot.
	s.deleteSigningKey(s.signingKey1.id)
	s.Require().NoError(client.RCAddConfig("", runnerKeysRCProduct, s.signingKey2.id, s.signingKey2.id, s.signingKey2.config))
	setPARTaskSigningKey(s.T(), client, s.signingKey2)
	s.Require().EventuallyWithT(func(c *assert.CollectT) {
		taskID := uuid.New().String()
		require.NoError(c, client.EnqueuePARTask(taskID, runCommandAction, map[string]interface{}{
			"command":         "echo rotated-key",
			"allowedCommands": []string{"rshell:echo"},
		}))
		result, err := client.GetPARTaskResult(taskID, 20*time.Second)
		require.NoError(c, err)
		require.True(c, result.Success, "rotated signing key should execute: %+v", result)
	}, time.Minute, 2*time.Second)

	revoked := s.runSignedTask(s.signingKey1, "revoked-key")
	s.Require().False(revoked.Success, "revoked signing key should be rejected")
	s.Require().Equal(int(errorcode.ActionPlatformErrorCode_SIGNATURE_KEY_NOT_FOUND), revoked.ErrorCode)
	s.Require().Equal(executorPID, strings.TrimSpace(s.Env().RemoteHost.MustExecute(
		`pgrep -fo '[/]opt/datadog-agent/embedded/bin/privateactionrunner run-executor'`,
	)), "key rotation and revocation must happen in the same executor process")
}

func (s *linuxPARSplitSuite) runSignedTask(key testSigningKey, output string) *api.PARTaskResult {
	client := s.Env().FakeIntake.Client()
	setPARTaskSigningKey(s.T(), client, key)
	taskID := uuid.New().String()
	err := client.EnqueuePARTask(taskID, runCommandAction, map[string]interface{}{
		"command":         "echo " + output,
		"allowedCommands": []string{"rshell:echo"},
	})
	s.Require().NoError(err)
	result, err := s.Env().FakeIntake.Client().GetPARTaskResult(taskID, 2*time.Minute)
	s.Require().NoError(err)
	return result
}

func (s *linuxPARSplitSuite) resetSigningKeyState() {
	client := s.Env().FakeIntake.Client()
	s.Require().NoError(client.RCSetExpiration(time.Now().Add(24 * time.Hour)))
	configs, err := client.RCListConfigs()
	s.Require().NoError(err)
	for _, config := range configs {
		if config.Product == runnerKeysRCProduct {
			key := fmt.Sprintf("%s/%s/%s/%s", config.OrgID, config.Product, config.ConfigID, config.ConfigName)
			s.Require().NoError(client.RCDeleteConfig(key))
		}
	}
}

// deliverSigningKeyAfterSubscription simulates an asynchronous RC update.
// Repeated versions tolerate the absence of a subscription-readiness signal.
func (s *linuxPARSplitSuite) deliverSigningKeyAfterSubscription(key testSigningKey) {
	client := s.Env().FakeIntake.Client()
	for range 5 {
		s.Require().NoError(client.RCAddConfig("", runnerKeysRCProduct, key.id, key.id, key.config))
		time.Sleep(2 * time.Second)
	}
}

func (s *linuxPARSplitSuite) deleteSigningKey(id string) {
	configs, err := s.Env().FakeIntake.Client().RCListConfigs()
	s.Require().NoError(err)
	for _, config := range configs {
		if config.Product == runnerKeysRCProduct && config.ConfigID == id {
			key := fmt.Sprintf("%s/%s/%s/%s", config.OrgID, config.Product, config.ConfigID, config.ConfigName)
			s.Require().NoError(s.Env().FakeIntake.Client().RCDeleteConfig(key))
			return
		}
	}
	s.Fail("signing-key config not found", id)
}

func (s *linuxPARSplitSuite) testBootstrapIdentityScenarios() {
	host := s.Env().RemoteHost
	client := s.Env().FakeIntake.Client()
	selfEnrollConfig := selfEnrollConfig(client.URL(), true)
	_, _ = host.Execute("sudo rm -f " + parIdentityPath)
	s.restartControl(selfEnrollConfig, "Running")
	s.Require().EventuallyWithT(func(c *assert.CollectT) {
		count, err := client.GetPAREnrollmentCount()
		require.NoError(c, err)
		require.Equal(c, 1, count, "first identity-less startup should enroll once")
	}, 2*time.Minute, 2*time.Second)
	firstIdentity := strings.TrimSpace(host.MustExecute("sudo sha256sum " + parIdentityPath + " | cut -d' ' -f1"))

	// A subsequent startup adopts the persisted identity without enrollment or
	// file rotation.
	s.restartControl(selfEnrollConfig, "Running")
	secondIdentity := strings.TrimSpace(host.MustExecute("sudo sha256sum " + parIdentityPath + " | cut -d' ' -f1"))
	s.Require().Equal(firstIdentity, secondIdentity, "valid persisted identity should not rotate")
	count, err := client.GetPAREnrollmentCount()
	s.Require().NoError(err)
	s.Require().Equal(1, count, "valid persisted identity should not enroll again")

	// A hostname mismatch makes the executor replace the stale identity.
	host.MustExecute(
		`sudo sed -i 's/"hostname":"[^"]*"/"hostname":"definitely-not-this-host"/' ` + parIdentityPath,
	)
	s.restartControl(selfEnrollConfig, "Running")
	s.Require().EventuallyWithT(func(c *assert.CollectT) {
		count, err := client.GetPAREnrollmentCount()
		require.NoError(c, err)
		require.Equal(c, 2, count, "stale hostname should trigger reenrollment")
	}, 2*time.Minute, 2*time.Second)
	reenrolledIdentity := strings.TrimSpace(host.MustExecute("sudo sha256sum " + parIdentityPath + " | cut -d' ' -f1"))
	s.Require().NotEqual(firstIdentity, reenrolledIdentity, "reenrollment should replace the identity")

	// A legacy persisted identity (without hostname) wins over even a malformed
	// inline URN, because Go resolves identity before deriving the config.
	persisted := fmt.Sprintf(`{"private_key":%q,"urn":%q}`, s.persistedKey, s.persistedURN)
	s.Require().NoError(s.writeIdentity(persisted))
	persistedConfig := splitConfig("not-a-runner-urn", s.inlineKey)
	s.restartControl(persistedConfig, "Running")

	// A stale hostname makes the executor ignore the persisted identity.
	// Invalid persisted values prove the configured inline identity wins.
	stale := `{"private_key":"invalid","urn":"not-a-runner-urn","hostname":"definitely-not-this-host"}`
	s.Require().NoError(s.writeIdentity(stale))
	s.restartControl(s.baselineConfig, "Running")

	// With enrollment disabled, no persisted or inline identity is a startup
	// error rather than an attempted enrollment.
	_, _ = host.Execute("sudo rm -f " + parIdentityPath)
	s.restartControl(splitConfig("", ""), "Failed")

	// Without a configured secret backend, an unresolved handle must fail startup
	// rather than being used or persisted as a private key.
	encConfig := splitConfig(s.inlineURN, "ENC[runner-private-key]")
	s.restartControl(encConfig, "Failed")
	host.MustExecute("sudo test ! -e " + parIdentityPath)

}

func selfEnrollConfig(fakeintakeURL string, splitEnabled bool) string {
	return fmt.Sprintf(selfEnrollConfigTemplate, fakeintakeURL, splitEnabled, runCommandAction)
}

func splitConfig(urn, privateKey string) string {
	identity := ""
	if urn != "" {
		identity += fmt.Sprintf("  urn: %s\n", urn)
	}
	if privateKey != "" {
		identity += fmt.Sprintf("  private_key: %s\n", privateKey)
	}
	return fmt.Sprintf(`private_action_runner:
  enabled: true
  split_enabled: true
  self_enroll: false
%s  idle_timeout_seconds: 120
  actions_allowlist:
    - %s
`, identity, runCommandAction)
}

func (s *linuxPARSplitSuite) restartControl(config, expectedState string) {
	_ = s.runProcmgr("stop", parControlProcess)
	s.waitForProcessInactive(parControlProcess, 10*time.Second)
	_ = s.runProcmgr("stop", parExecutorProcess)
	s.waitForProcessInactive(parExecutorProcess, 30*time.Second)
	s.Require().NoError(s.writeConfig(config))
	s.startControl()
	s.waitForProcessState(parControlProcess, expectedState, 2*time.Minute)
}

func (s *linuxPARSplitSuite) startControl() {
	err := s.runProcmgr("start", parControlProcess)
	if err != nil {
		// An on-failure restart may win the race with this explicit start.
		s.Require().ErrorContains(err, "already running")
	}
}

// writeConfig writes the provisioned datadog.yaml with override's top-level keys applied.
func (s *linuxPARSplitSuite) writeConfig(override string) error {
	var overrides map[string]interface{}
	if err := yaml.Unmarshal([]byte(override), &overrides); err != nil {
		return fmt.Errorf("parsing config override: %w", err)
	}
	merged := make(map[string]interface{}, len(s.configBase)+len(overrides))
	for k, v := range s.configBase {
		merged[k] = v
	}
	for k, v := range overrides {
		merged[k] = v
	}
	config, err := yaml.Marshal(merged)
	if err != nil {
		return err
	}
	return s.installConfig(string(config))
}

func (s *linuxPARSplitSuite) installConfig(config string) error {
	host := s.Env().RemoteHost
	if _, err := host.WriteFile(parConfigStaging, []byte(config)); err != nil {
		return err
	}
	_, err := host.Execute(fmt.Sprintf(
		"sudo install -o root -g dd-agent -m 0640 %s %s",
		parConfigStaging,
		privateActionRunnerConfigPath,
	))
	return err
}

func (s *linuxPARSplitSuite) writeIdentity(identity string) error {
	host := s.Env().RemoteHost
	if _, err := host.WriteFile(parConfigStaging, []byte(identity)); err != nil {
		return err
	}
	_, err := host.Execute(fmt.Sprintf(
		"sudo install -o dd-agent -g dd-agent -m 0600 %s %s",
		parConfigStaging,
		parIdentityPath,
	))
	return err
}

func (s *linuxPARSplitSuite) runProcmgr(command, name string) error {
	_, err := s.Env().RemoteHost.Execute(fmt.Sprintf(
		"sudo %s --socket %s %s %s", procmgrCLI, procmgrSocket, command, name,
	))
	return err
}

func (s *linuxPARSplitSuite) waitForProcessState(name, state string, timeout time.Duration) {
	s.T().Helper()
	s.waitForStableProcessState(name, state, 0, timeout)
}

func (s *linuxPARSplitSuite) waitForProcessStates(name string, states []string, timeout time.Duration) {
	s.T().Helper()
	s.Require().EventuallyWithT(func(c *assert.CollectT) {
		output, err := s.Env().RemoteHost.Execute(fmt.Sprintf(
			"sudo %s --socket %s describe --json %s", procmgrCLI, procmgrSocket, name,
		))
		if !assert.NoError(c, err) {
			return
		}
		var process struct {
			State string `json:"state"`
		}
		if !assert.NoError(c, json.Unmarshal([]byte(output), &process)) {
			return
		}
		assert.Contains(c, states, process.State)
	}, timeout, 2*time.Second, "%s should enter one of these states: %v", name, states)
}

func (s *linuxPARSplitSuite) waitForProcessInactive(name string, timeout time.Duration) {
	s.T().Helper()
	s.waitForProcessStates(name, []string{"Created", "Skipped", "Stopped", "Exited", "Failed"}, timeout)
}

func (s *linuxPARSplitSuite) waitForStableProcessState(name, state string, stableFor, timeout time.Duration) {
	s.T().Helper()
	var lastOutput string
	var matchingSince time.Time
	ok := assert.EventuallyWithT(s.T(), func(c *assert.CollectT) {
		output, err := s.Env().RemoteHost.Execute(fmt.Sprintf(
			"sudo %s --socket %s describe %s", procmgrCLI, procmgrSocket, name,
		))
		lastOutput = output
		if !assert.NoError(c, err) {
			matchingSince = time.Time{}
			return
		}
		if !assert.Contains(c, strings.ReplaceAll(output, " ", ""), "State:"+state) {
			matchingSince = time.Time{}
			return
		}
		if matchingSince.IsZero() {
			matchingSince = time.Now()
		}
		assert.GreaterOrEqual(c, time.Since(matchingSince), stableFor)
	}, timeout, 2*time.Second, "%s should become %s and remain there for %s", name, state, stableFor)
	if !ok {
		journal, _ := s.Env().RemoteHost.Execute(
			"sudo journalctl -u datadog-agent-procmgr.service --no-pager -n 500 --output=cat",
		)
		s.Require().FailNowf("process did not reach expected state",
			"%s should become %s and remain there for %s\nlast describe output:\n%s\ndd-procmgrd journal tail:\n%s",
			name, state, stableFor, lastOutput, journal)
	}
}

func (s *linuxPARSplitSuite) waitForSystemdState(name, state string, timeout time.Duration) {
	s.T().Helper()
	s.Require().EventuallyWithT(func(c *assert.CollectT) {
		output, err := s.Env().RemoteHost.Execute(fmt.Sprintf("sudo systemctl is-active %s || true", name))
		require.NoError(c, err)
		require.Equal(c, state, strings.TrimSpace(output))
	}, timeout, 2*time.Second, "%s should become %s", name, state)
}
