// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package cws

import (
	_ "embed"

	"errors"
	"fmt"
	"net/http"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/xeipuuv/gojsonschema"
	"golang.org/x/crypto/ssh"

	"github.com/DataDog/datadog-agent/pkg/security/secl/schemas"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/e2e"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/environments"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/runner"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/runner/parameters"
	"github.com/DataDog/datadog-agent/test/new-e2e/tests/cws/api"
)

const (
	// systemProbePath is the path of the system-probe binary
	systemProbePath = "/opt/datadog-agent/embedded/bin/system-probe"

	// policiesPath is the path of the default runtime security policies
	policiesPath = "/etc/datadog-agent/runtime-security.d/test.policy"

	// reexecPolicyPath is the path of the policy used by the systemd re-exec test
	reexecPolicyPath = "/etc/datadog-agent/runtime-security.d/reexec.policy"
)

type agentSuite struct {
	e2e.BaseSuite[environments.Host]
	apiClient *api.Client
	testID    string
}

//go:embed config/e2e-system-probe.yaml
var systemProbeConfig string

//go:embed config/e2e-security-agent.yaml
var securityAgentConfig string

func (a *agentSuite) SetupSuite() {
	a.BaseSuite.SetupSuite()
	a.apiClient = api.NewClient()
}

func (a *agentSuite) Hostname() string {
	return a.Env().Agent.Client.Hostname()
}

func (a *agentSuite) InstanceID() string {
	return ""
}

func (a *agentSuite) Client() *api.Client {
	return a.apiClient
}

func (a *agentSuite) Test00RulesetLoadedDefaultFile() {
	assert.EventuallyWithT(a.T(), func(c *assert.CollectT) {
		testRulesetLoaded(c, a, "file", "default.policy")
	}, 4*time.Minute, 10*time.Second)
}

func (a *agentSuite) Test01RulesetLoadedDefaultRC() {
	assert.EventuallyWithT(a.T(), func(c *assert.CollectT) {
		testRulesetLoaded(c, a, "remote-config", "threat-detection.policy")
	}, 4*time.Minute, 10*time.Second)
}

func (a *agentSuite) Test02Selftests() {
	assert.EventuallyWithT(a.T(), func(c *assert.CollectT) {
		testSelftestsEvent(c, a, func(event *api.SelftestsEvent) {
			assert.Contains(c, event.SucceededTests, "datadog_agent_cws_self_test_rule_open", "missing selftest result")
			assert.Contains(c, event.SucceededTests, "datadog_agent_cws_self_test_rule_chmod", "missing selftest result")
			assert.Contains(c, event.SucceededTests, "datadog_agent_cws_self_test_rule_chown", "missing selftest result")
			validateEventSchema(c, &event.Event, "self_test.schema.json")
		})
	}, 4*time.Minute, 10*time.Second)
}

func (a *agentSuite) Test03OpenSignal() {
	var agentRuleID, signalRuleID, dirname string
	// Cleanup function
	defer func() {
		if signalRuleID != "" {
			err := a.apiClient.DeleteSignalRule(signalRuleID)
			assert.NoErrorf(a.T(), err, "failed to delete signal rule %s", signalRuleID)
		}
		if agentRuleID != "" {
			err := a.apiClient.DeleteAgentRule(agentRuleID)
			assert.NoErrorf(a.T(), err, "failed to delete agent rule %s", agentRuleID)
		}
		if dirname != "" {
			a.Env().RemoteHost.MustExecute("rm -r " + dirname)
		}
	}()

	// Create temporary directory
	tempDir := a.Env().RemoteHost.MustExecute("mktemp -d")
	dirname = strings.TrimSuffix(tempDir, "\n")
	filepath := dirname + "/secret"
	desc := "e2e test rule " + a.testID
	agentRuleName := "new_e2e_agent_rule_" + a.testID

	// Create CWS Agent rule
	rule := fmt.Sprintf("open.file.path == \"%s\"", filepath)
	res, err := a.apiClient.CreateCWSAgentRule(agentRuleName, desc, rule, []string{`os == "linux"`})
	require.NoError(a.T(), err, "Agent rule creation failed")
	agentRuleID = res.Data.GetId()

	// Create Signal Rule (backend)
	res2, err := a.apiClient.CreateCwsSignalRule(desc, "signal rule for e2e testing", agentRuleName, []string{})
	require.NoError(a.T(), err, "Signal rule creation failed")
	signalRuleID = *res2.SecurityMonitoringStandardRuleResponse.Id

	// Check if the agent is ready
	isReady := a.Env().Agent.Client.IsReady()
	assert.Equal(a.T(), isReady, true, "Agent should be ready")

	// Download policies
	apiKey, err := runner.GetProfile().SecretStore().Get(parameters.APIKey)
	require.NoError(a.T(), err, "Could not get API KEY")

	appKey, err := runner.GetProfile().SecretStore().Get(parameters.APPKey)
	require.NoError(a.T(), err, "Could not get APP KEY")

	var policies string
	require.EventuallyWithT(a.T(), func(c *assert.CollectT) {
		policies = a.Env().RemoteHost.MustExecute(fmt.Sprintf("DD_APP_KEY=%s DD_API_KEY=%s %s runtime policy download >| temp.txt && cat temp.txt", appKey, apiKey, systemProbePath))
		assert.NotEmpty(c, policies, "should not be empty")
	}, 1*time.Minute, 1*time.Second)

	// Check that the newly created rule is in the policies
	require.Contains(a.T(), policies, desc, "The policies should contain the created rule")

	// Push policies
	a.Env().RemoteHost.MustExecute(fmt.Sprintf("sudo cp temp.txt %s && rm temp.txt", policiesPath))
	policiesFile := a.Env().RemoteHost.MustExecute("cat " + policiesPath)
	require.Contains(a.T(), policiesFile, desc, "The policies file should contain the created rule")

	// Reload policies
	a.Env().RemoteHost.MustExecute(fmt.Sprintf("sudo %s runtime policy reload", systemProbePath))

	// Check if the policy is loaded
	policyName := path.Base(policiesPath)
	require.EventuallyWithT(a.T(), func(c *assert.CollectT) {
		testRulesetLoaded(c, a, "file", policyName)
	}, 4*time.Minute, 5*time.Second)

	// Check 'datadog.security_agent.runtime.running' metric
	assert.EventuallyWithT(a.T(), func(c *assert.CollectT) {
		testMetricExists(c, a, "datadog.security_agent.runtime.running", map[string]string{"host": a.Hostname()})
	}, 4*time.Minute, 5*time.Second)

	// Check app event
	assert.EventuallyWithT(a.T(), func(c *assert.CollectT) {
		// Trigger agent event
		a.Env().RemoteHost.MustExecute("touch " + filepath)
		testRuleEvent(c, a, agentRuleName, func(e *api.RuleEvent) {
			assert.Equal(c, "open", e.Evt.Name, "event name should be open")
			assert.Equal(c, filepath, e.File.Path, "file path does not match")
			assert.Contains(c, e.Tags, "tag1", "missing event tag")
			assert.Contains(c, e.Tags, "tag2", "missing event tag")
		})
	}, 10*time.Minute, 30*time.Second)

	// Check app signal
	assert.EventuallyWithT(a.T(), func(c *assert.CollectT) {
		signal, err := a.apiClient.GetSignal(fmt.Sprintf("host:%s @workflow.rule.id:%s", a.Env().Agent.Client.Hostname(), signalRuleID))
		if !assert.NoError(c, err) {
			return
		}
		if !assert.NotNil(c, signal) {
			return
		}
		assert.Contains(c, signal.Tags, "rule_id:"+strings.ToLower(agentRuleName), "unable to find rule_id tag")
		attributes := signal.GetAttributes()
		if !assert.NotEmpty(c, attributes, "unable to find 'attributes' field in signal") {
			return
		}
		if !assert.Contains(c, attributes, "agent", "unable to find 'agent' field in signal's attributes") {
			return
		}
		agentContext := attributes["agent"].(map[string]interface{})
		if !assert.Contains(c, agentContext, "rule_id", "unable to find 'rule_id' in signal's agent context") {
			return
		}
		assert.Contains(c, agentContext["rule_id"], agentRuleName, "signal doesn't contain agent rule id")
	}, 4*time.Minute, 10*time.Second)
}

func (a *agentSuite) Test04SecurityAgentSIGTERM() {
	output := a.Env().RemoteHost.MustExecute("cat /opt/datadog-agent/run/security-agent.pid")
	pid, err := strconv.ParseInt(strings.TrimSpace(output), 10, 64)
	require.NoError(a.T(), err, "failed to parse security-agent pid")

	var start, end time.Time
	start = time.Now()
	_, err = a.Env().RemoteHost.Execute(fmt.Sprintf("sudo kill -SIGTERM %d", pid))
	require.NoError(a.T(), err, "failed to send SIGTERM to security-agent")
	exited := assert.EventuallyWithT(a.T(), func(c *assert.CollectT) {
		_, err := a.Env().RemoteHost.Execute("pgrep -x security-agent")
		if err == nil {
			c.Errorf("security-agent should not be running")
			return
		}

		// pgrep exits with 1 if no process is found
		var exitErr *ssh.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitStatus() == 1 {
			end = time.Now()
			return
		}
		assert.NoError(c, err, "failed to check the security-agent process state")
	}, 30*time.Second, 1*time.Second)

	if exited {
		a.T().Logf("security-agent exited after %s", end.Sub(start).String())
	}

	// make sure the security-agent is running after this test
	a.Env().RemoteHost.MustExecute("sudo systemctl start datadog-agent-security.service")
}

// runs after the other event tests, as the re-exec changes pid 1 for the rest of the suite
func (a *agentSuite) Test98SystemdReexec() {
	beforeFile := "/tmp/cws-e2e-reexec-before-" + a.testID
	afterFile := "/tmp/cws-e2e-reexec-after-" + a.testID
	beforeRuleID := "e2e_systemd_reexec_before_" + a.testID
	afterRuleID := "e2e_systemd_reexec_after_" + a.testID
	defer func() {
		a.Env().RemoteHost.MustExecute(fmt.Sprintf("sudo rm -f %s %s %s", beforeFile, afterFile, reexecPolicyPath))
		a.Env().RemoteHost.MustExecute(fmt.Sprintf("sudo %s runtime policy reload", systemProbePath))
	}()

	policy := fmt.Sprintf(`version: 1.0.0
rules:
  - id: %s
    expression: open.file.path == "%s"
  - id: %s
    expression: open.file.path == "%s"
`, beforeRuleID, beforeFile, afterRuleID, afterFile)
	_, err := a.Env().RemoteHost.WriteFile("/tmp/reexec.policy", []byte(policy))
	require.NoError(a.T(), err, "could not write the re-exec policy")
	a.Env().RemoteHost.MustExecute("sudo mv /tmp/reexec.policy " + reexecPolicyPath)
	a.Env().RemoteHost.MustExecute(fmt.Sprintf("sudo %s runtime policy reload", systemProbePath))
	require.EventuallyWithT(a.T(), func(c *assert.CollectT) {
		testRulesetLoaded(c, a, "file", path.Base(reexecPolicyPath))
	}, 4*time.Minute, 5*time.Second)

	// systemd-run makes pid 1 the parent of the process opening the file
	require.EventuallyWithT(a.T(), func(c *assert.CollectT) {
		_, err := a.Env().RemoteHost.Execute("sudo systemd-run --wait --quiet /usr/bin/touch " + beforeFile)
		if !assert.NoError(c, err) {
			return
		}
		testRuleEvent(c, a, beforeRuleID)
	}, 10*time.Minute, 30*time.Second)

	a.Env().RemoteHost.MustExecute("sudo systemctl daemon-reexec")

	assert.EventuallyWithT(a.T(), func(c *assert.CollectT) {
		_, err := a.Env().RemoteHost.Execute("sudo systemd-run --wait --quiet /usr/bin/touch " + afterFile)
		if !assert.NoError(c, err) {
			return
		}
		testRuleEvent(c, a, afterRuleID)
	}, 10*time.Minute, 30*time.Second)
}

// test that the detection of CWS is properly working
// this test can be quite long so run it last
func (a *agentSuite) Test99CWSEnabled() {
	assert.EventuallyWithTf(a.T(), func(c *assert.CollectT) {
		testCwsEnabled(c, a)
	}, 20*time.Minute, 30*time.Second, "cws activation test timed out for host %s", a.Env().Agent.Client.Hostname())
}

type testSuite interface {
	Hostname() string
	Client() *api.Client
	InstanceID() string
}

type eventValidationCb[T any] func(e T)

func testRulesetLoaded(t assert.TestingT, ts testSuite, policySource string, policyName string, extraValidations ...eventValidationCb[*api.RulesetLoadedEvent]) {
	query := fmt.Sprintf("rule_id:ruleset_loaded @policies.source:%s @policies.name:%s", policySource, policyName)
	if hostname := ts.Hostname(); hostname != "" {
		query = fmt.Sprintf("%s host:%s", query, hostname)
	}
	if instanceID := ts.InstanceID(); instanceID != "" {
		query = fmt.Sprintf("%s instance_id:%s", query, instanceID)
	}
	rulesetLoaded, err := api.GetAppEvent[api.RulesetLoadedEvent](ts.Client(), query)
	if !assert.NoErrorf(t, err, "could not get %s/%s ruleset_loaded event for host %s", policySource, policyName, ts.Hostname()) {
		return
	}
	if !assert.NotNil(t, rulesetLoaded, "ruleset_loaded should not be nil") {
		return
	}
	assert.Equalf(t, "ruleset_loaded", rulesetLoaded.Agent.RuleID, "found unexpected rule_id in ruleset_loaded event")
	assert.Truef(t, rulesetLoaded.ContainsPolicy(policySource, policyName), "host %s should have policy %s/%s loaded", ts.Hostname(), policySource, policyName)
	for _, extraValidation := range extraValidations {
		extraValidation(rulesetLoaded)
	}
}

func testRuleEvent(t assert.TestingT, ts testSuite, ruleID string, extraValidations ...eventValidationCb[*api.RuleEvent]) {
	query := "rule_id:" + ruleID
	if hostname := ts.Hostname(); hostname != "" {
		query = fmt.Sprintf("%s host:%s", query, hostname)
	}
	if instanceID := ts.InstanceID(); instanceID != "" {
		query = fmt.Sprintf("%s instance_id:%s", query, instanceID)
	}
	ruleEvent, err := api.GetAppEvent[api.RuleEvent](ts.Client(), query)
	if !assert.NoErrorf(t, err, "could not get %s event for host %s", ruleID, ts.Hostname()) {
		return
	}
	if !assert.NotNil(t, ruleEvent, "rule event should not be nil") {
		return
	}
	assert.Equalf(t, ruleID, ruleEvent.Agent.RuleID, "found unexpected rule_id in event")
	for _, extraValidation := range extraValidations {
		extraValidation(ruleEvent)
	}
}

func testCwsEnabled(t assert.TestingT, ts testSuite) {
	enabled, err := ts.Client().IsProductEnabled(ts.Hostname(), "cws")
	if !assert.NoErrorf(t, err, "fleet automation API request failed for host %s", ts.Hostname()) {
		return
	}
	assert.Truef(t, enabled, "cws should be enabled for host %s", ts.Hostname())
}

func testSelftestsEvent(t assert.TestingT, ts testSuite, extraValidations ...eventValidationCb[*api.SelftestsEvent]) {
	query := "rule_id:self_test"
	if hostname := ts.Hostname(); hostname != "" {
		query = fmt.Sprintf("%s host:%s", query, hostname)
	}
	if instanceID := ts.InstanceID(); instanceID != "" {
		query = fmt.Sprintf("%s instance_id:%s", query, instanceID)
	}
	selftestsEvent, err := api.GetAppEvent[api.SelftestsEvent](ts.Client(), query)
	if !assert.NoErrorf(t, err, "could not get selftests event for host %s", ts.Hostname()) {
		return
	}
	if !assert.NotNil(t, selftestsEvent, "selftests event should not be nil") {
		return
	}
	if !assert.Equalf(t, "self_test", selftestsEvent.Agent.RuleID, "found unexpected rule_id in selftests event") {
		return
	}
	assert.Empty(t, selftestsEvent.FailedTests, "selftests should not have failed tests")
	for _, extraValidation := range extraValidations {
		extraValidation(selftestsEvent)
	}
}

func validateEventSchema(t assert.TestingT, e *api.Event, schemaFileName string) {
	b, err := e.MarshalJSON()
	if !assert.NoError(t, err) {
		return
	}

	// the schemas are embedded: the tests may not run from the source tree, as with bazel run
	documentLoader := gojsonschema.NewBytesLoader(b)
	schemaLoader := gojsonschema.NewReferenceLoaderFileSystem("file:///"+schemaFileName, http.FS(schemas.AssetFS))
	result, err := gojsonschema.Validate(schemaLoader, documentLoader)
	if !assert.NoError(t, err) {
		return
	}
	if !assert.True(t, result.Valid(), "schema validation failed") {
		for _, err := range result.Errors() {
			t.Errorf("%s", err)
		}
	}
}

func testMetricExists(t assert.TestingT, ts testSuite, metricName string, metricTags ...map[string]string) {
	var tags []string
	for _, tag := range metricTags {
		for k, v := range tag {
			tags = append(tags, fmt.Sprintf("%s:%s", k, v))
		}
	}
	if len(tags) == 0 {
		tags = append(tags, "*")
	}
	query := fmt.Sprintf("%s{%s}", metricName, strings.Join(tags, ","))
	resp, err := ts.Client().QueryMetric(query)
	if !assert.NoError(t, err) {
		return
	}
	if !assert.NotNil(t, resp, "query returned a nil response") {
		return
	}
	assert.Greater(t, len(resp.Series), 0, "metric query returned empty series")
}
