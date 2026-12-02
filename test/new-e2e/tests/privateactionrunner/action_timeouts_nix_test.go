// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package privateactionrunner

import (
	"bytes"
	_ "embed"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"

	"github.com/DataDog/datadog-agent/pkg/proto/pbgo/privateactionrunner/errorcode"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/e2e"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/environments"
	"github.com/DataDog/datadog-agent/test/fakeintake/api"
	"github.com/DataDog/datadog-agent/test/new-e2e/tests/agent-platform/common"
)

//go:embed fixtures/timeout-server.py
var timeoutServerScript []byte

const (
	timeoutHTTPAction         = "com.datadoghq.http.request"
	timeoutConnectivityAction = "com.datadoghq.remoteaction.networkdevices.connectivityCheck"
)

func (s *linuxPrivateActionRunnerEnabledSuite) TestActionTimeouts() {
	svc := common.GetServiceManager(s.Env().RemoteHost)
	s.Require().NotNil(svc)
	runActionTimeoutScenarios(&s.BaseSuite, func(config string) {
		_, err := svc.Stop(privateActionRunnerServiceName)
		s.Require().NoError(err)
		_, err = s.Env().RemoteHost.WriteFile(parConfigStaging, []byte(config))
		s.Require().NoError(err)
		s.Env().RemoteHost.MustExecute("sudo install -o root -g dd-agent -m 0640 " + parConfigStaging + " " + privateActionRunnerConfigPath)
		_, err = svc.Start(privateActionRunnerServiceName)
		s.Require().NoError(err)
	})
}

func (s *linuxPARSplitSuite) TestActionTimeouts() {
	runActionTimeoutScenarios(&s.BaseSuite, func(config string) {
		s.restartControl(config, "Running")
	})
}

// Exercise the installed runner and Core Agent in both deployment modes. Small
// configured budgets keep this test quick; the built-in connectivity budget is
// unchanged, and there is no per-action timeout override in the configuration.
func runActionTimeoutScenarios(s *e2e.BaseSuite[environments.Host], restart func(string)) {
	host := s.Env().RemoteHost
	client := s.Env().FakeIntake.Client()
	original, err := host.ReadFilePrivileged(privateActionRunnerConfigPath)
	s.Require().NoError(err)
	dir := "/tmp/par-timeouts-" + uuid.NewString()
	host.MustExecute("mkdir -m 0700 " + dir)
	key := generateTestSigningKey(s.T(), "timeout-key-"+uuid.NewString())
	var serverPID int
	s.T().Cleanup(func() {
		// Keep fixture cleanup separate so a failed service restoration cannot
		// leave the workload process behind on a same-host retry.
		if serverPID > 1 {
			_, _ = host.Execute(fmt.Sprintf("kill %d", serverPID))
		}
		_, _ = host.Execute("rm -rf " + dir)
		_, _ = host.Execute("rm -f " + parConfigStaging)
		s.Require().NoError(client.FlushPAR())
		configs, listErr := client.RCListConfigs()
		s.Require().NoError(listErr)
		for _, config := range configs {
			if config.Product == runnerKeysRCProduct && config.ConfigID == key.id {
				s.Require().NoError(client.RCDeleteConfig(fmt.Sprintf("%s/%s/%s/%s", config.OrgID, config.Product, config.ConfigID, config.ConfigName)))
			}
		}
	})
	s.T().Cleanup(func() {
		if s.T().Failed() {
			logs, readErr := host.ReadFilePrivileged(privateActionRunnerLogFile)
			if readErr == nil {
				_ = os.WriteFile(filepath.Join(s.SessionOutputDir(), "action-timeouts-runner.log"), logs, 0o600)
			}
		}
		restart(string(original))
	})

	// The complete Agent configuration can include credentials. Existing file
	// permissions survive SFTP truncation in both restart helpers.
	host.MustExecute("install -m 0600 /dev/null " + parConfigStaging)
	_, err = host.WriteFile(dir+"/server.py", timeoutServerScript)
	s.Require().NoError(err)
	pid := strings.TrimSpace(host.MustExecute(fmt.Sprintf(
		`sh -c 'nohup /opt/datadog-agent/embedded/bin/python3 %s/server.py %s/port </dev/null >%s/server.log 2>&1 & echo $!'`, dir, dir, dir)))
	serverPID, err = strconv.Atoi(pid)
	s.Require().NoError(err)
	s.Require().Greater(serverPID, 1)
	var port int
	s.Require().True(s.EventuallyWithT(func(c *assert.CollectT) {
		value := strings.TrimSpace(host.MustExecuteOn(c, "cat "+dir+"/port"))
		var parseErr error
		port, parseErr = strconv.Atoi(value)
		require.NoError(c, parseErr)
		require.Positive(c, port)
	}, 30*time.Second, time.Second), "HTTP workload should publish its listening port")
	url := fmt.Sprintf("http://127.0.0.1:%d/", port)

	runTask := func(action string, inputs map[string]interface{}) *api.PARTaskResult {
		taskID := uuid.NewString()
		s.Require().NoError(client.EnqueuePARTask(taskID, action, inputs))
		result, resultErr := client.GetPARTaskResult(taskID, 45*time.Second)
		s.Require().NoError(resultErr, "no result for %s (%s)", taskID, action)
		return result
	}
	connectivityInputs := func(count, timeout int) map[string]interface{} {
		return map[string]interface{}{
			"targetIPs": []string{"127.0.0.1"}, "checks": []string{"ping"}, "workers": 1,
			"timeout": timeout,
			"pingOptions": map[string]interface{}{
				"count": count, "intervalMs": 1000, "timeoutMs": 25000, "useRawSocket": false,
			},
		}
	}
	assertExecutorTimeout := func(action string, inputs map[string]interface{}, seconds int) {
		before, readErr := host.ReadFilePrivileged(privateActionRunnerLogFile)
		s.Require().NoError(readErr)
		result := runTask(action, inputs)
		s.Require().False(result.Success, "expected executor timeout: %+v", result)
		s.Require().Equal(int(errorcode.ActionPlatformErrorCode_INTERNAL_ERROR), result.ErrorCode)
		s.Require().Contains(result.ErrorDetails, fmt.Sprintf("task execution exceeded timeout of %d seconds", seconds))
		s.Require().True(s.EventuallyWithT(func(c *assert.CollectT) {
			logs, logErr := host.ReadFilePrivileged(privateActionRunnerLogFile)
			require.NoError(c, logErr)
			logs = bytes.TrimPrefix(logs, before)
			for _, line := range strings.Split(string(logs), "\n") {
				if strings.Contains(line, "task execution timed out") {
					compact := strings.ReplaceAll(line, " ", "")
					require.Contains(c, compact, "|WARN|")
					fields := strings.FieldsFunc(compact, func(r rune) bool { return r == '|' || r == ',' })
					require.Contains(c, fields, fmt.Sprintf("timeout_seconds:%d", seconds))
					return
				}
			}
			require.Fail(c, "missing executor timeout warning")
		}, 15*time.Second, time.Second), "executor timeout warning should contain the selected budget")
	}

	for _, phase := range []struct {
		name    string
		ceiling int
	}{{"PositiveCeiling", 12}, {"ZeroCeiling", 0}, {"NegativeCeiling", -1}} {
		s.Run(phase.name, func() {
			var config map[string]interface{}
			s.Require().NoError(yaml.Unmarshal(original, &config))
			par, ok := config["private_action_runner"].(map[string]interface{})
			s.Require().True(ok, "provisioned PAR configuration is missing")
			par["par_dd_url"] = strings.TrimRight(client.URL(), "/")
			par["actions_allowlist"] = []string{timeoutHTTPAction, timeoutConnectivityAction}
			par["http_allowlist"] = []string{"127.0.0.1"}
			par["http_timeout_seconds"] = 30
			par["task_timeout_seconds"] = 3
			par["max_task_timeout_seconds"] = phase.ceiling
			encoded, marshalErr := yaml.Marshal(config)
			s.Require().NoError(marshalErr)
			s.Require().NoError(client.FlushPAR())
			restart(string(encoded))
			setPARTaskSigningKey(s.T(), client, key)

			// A successful signed task proves this freshly configured runner has
			// received its RC signing key before any timed workload starts.
			s.Require().True(s.EventuallyWithT(func(c *assert.CollectT) {
				require.NoError(c, client.RCAddConfig("", runnerKeysRCProduct, key.id, key.id, key.config))
				id := uuid.NewString()
				require.NoError(c, client.EnqueuePARTask(id, timeoutHTTPAction, map[string]interface{}{"url": url + "0", "verb": "GET"}))
				result, resultErr := client.GetPARTaskResult(id, 5*time.Second)
				require.NoError(c, resultErr)
				require.True(c, result.Success, "signed readiness task failed: %+v", result)
			}, 2*time.Minute, 2*time.Second), "runner should accept a signed readiness task")

			httpInputs := map[string]interface{}{"url": url + "6", "verb": "GET"}
			if phase.ceiling <= 0 {
				result := runTask(timeoutHTTPAction, httpInputs)
				s.Require().True(result.Success, "disabled ceiling must allow six seconds of ordinary work: %+v", result)
				s.Require().EqualValues(200, result.Outputs["status"])
				s.Require().Contains(fmt.Sprint(result.Outputs["body"]), "par-timeout-response after 6 seconds")
				return
			}

			assertExecutorTimeout(timeoutHTTPAction, httpInputs, 3)
			started := time.Now()
			result := runTask(timeoutConnectivityAction, connectivityInputs(7, 60))
			s.Require().True(result.Success, "six-second connectivity check must outlive the ordinary default: %+v", result)
			s.Require().GreaterOrEqual(time.Since(started), 5*time.Second)
			devices, ok := result.Outputs["devices"].([]interface{})
			s.Require().True(ok)
			s.Require().Len(devices, 1)
			device, ok := devices[0].(map[string]interface{})
			s.Require().True(ok)
			ping, ok := device["pingResult"].(map[string]interface{})
			s.Require().True(ok)
			s.Require().Equal(true, ping["success"])
			assertExecutorTimeout(timeoutConnectivityAction, connectivityInputs(21, 60), 12)

			result = runTask(timeoutConnectivityAction, connectivityInputs(10, 2))
			s.Require().False(result.Success)
			s.Require().Equal(int(errorcode.ActionPlatformErrorCode_ACTION_ERROR), result.ErrorCode)
			s.Require().Contains(result.ErrorDetails, "context deadline exceeded")
			s.Require().NotContains(result.ErrorDetails, "task execution exceeded timeout")
		})
	}
}
