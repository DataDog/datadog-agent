// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package infra implements utilities to interact with a Pulumi infrastructure
package infra

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/utils/common"

	"github.com/DataDog/datadog-api-client-go/v2/api/datadogV1"
	"github.com/pulumi/pulumi/sdk/v3/go/auto"
	"github.com/pulumi/pulumi/sdk/v3/go/pulumi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestMain sets up, under the test's TEST_TMPDIR, what the BUILD file's env can't, as it depends on that
// path: the home dir the runner reads its config file from, which Bazel only sets on Unix (HOME), and a
// writable Pulumi home and local backend, with the CLI Bazel gives (PULUMI_CLI) in the bin dir where the
// stack manager looks for it.
func TestMain(m *testing.M) {
	tmp, cli := os.Getenv("TEST_TMPDIR"), os.Getenv("PULUMI_CLI")
	if tmp == "" || cli == "" {
		fmt.Fprintln(os.Stderr, "TEST_TMPDIR or PULUMI_CLI is not set: run with `bazel test`")
		os.Exit(1)
	}
	pulumiHome := filepath.Join(tmp, "pulumi")
	backend := filepath.Join(tmp, "backend")
	if err := os.MkdirAll(backend, 0o700); err != nil {
		panic(err)
	}
	// Runfiles are enabled on every OS (.bazelrc), so the runfile is under RUNFILES_DIR.
	linkedCLI, err := linkCLI(filepath.Join(os.Getenv("RUNFILES_DIR"), filepath.FromSlash(cli)), filepath.Join(pulumiHome, "bin"))
	if err != nil {
		panic(err)
	}
	for key, value := range map[string]string{
		"USERPROFILE":        tmp, // os.UserHomeDir on Windows, where Bazel sets no home dir
		"TMPDIR":             tmp,
		"TMP":                tmp,
		"PULUMI_HOME":        pulumiHome,
		"PULUMI_BACKEND_URL": "file://" + filepath.ToSlash(backend),
	} {
		if err := os.Setenv(key, value); err != nil {
			panic(err)
		}
	}
	// Initialize the local backend (.pulumi/meta.yaml and credentials.json) serially so parallel
	// subtests don't race to create meta.yaml via rename, which fails with Access Denied on Windows.
	loginCmd := exec.Command(linkedCLI, "login")
	loginCmd.Env = append(os.Environ(), "PULUMI_SKIP_UPDATE_CHECK=true")
	if out, err := loginCmd.CombinedOutput(); err != nil {
		panic(fmt.Sprintf("pulumi login failed: %v\n%s", err, out))
	}
	os.Exit(m.Run())
}

// linkCLI hard-links cli into bin, as Pulumi fails to run through a symbolic link on Windows, or
// copies it across volumes. It follows the symbolic links with os.Readlink rather than
// filepath.EvalSymlinks, which fails on Windows across the junction Bazel makes of external repositories.
func linkCLI(cli, bin string) (string, error) {
	target := cli
	for {
		t, err := os.Readlink(target)
		if err != nil {
			break
		}
		// A relative target is relative to its link's directory, not the working directory.
		if !filepath.IsAbs(t) {
			t = filepath.Join(filepath.Dir(target), t)
		}
		target = t
	}
	if err := os.MkdirAll(bin, 0o700); err != nil {
		return "", err
	}
	link := filepath.Join(bin, filepath.Base(cli))
	if err := os.Link(target, link); err == nil {
		return link, nil
	}
	content, err := os.ReadFile(target)
	if err != nil {
		return "", err
	}
	return link, os.WriteFile(link, content, 0o755)
}

type mockWriter struct {
	logs []string
}

var _ io.Writer = &mockWriter{}

func (m *mockWriter) Write(p []byte) (n int, err error) {
	m.logs = append(m.logs, string(p))
	return len(p), nil
}

type mockDatadogEventSender struct {
	events []datadogV1.EventCreateRequest
}

var _ datadogEventSender = &mockDatadogEventSender{}

func (m *mockDatadogEventSender) SendEvent(body datadogV1.EventCreateRequest) {
	m.events = append(m.events, body)
}

func TestStackManager(t *testing.T) {
	stackManager := GetStackManager()
	ctx := context.Background()

	t.Run("should-succeed-on-successful-run-function", func(t *testing.T) {
		t.Parallel()
		t.Log("Should succeed on successful run function")
		mockWriter := &mockWriter{
			logs: []string{},
		}
		mockDatadogEventSender := &mockDatadogEventSender{
			events: []datadogV1.EventCreateRequest{},
		}
		stackName := "test-successful"
		stack, result, err := stackManager.GetStackNoDeleteOnFailure(
			ctx,
			stackName,
			func(*pulumi.Context) error {
				return nil
			},
			WithLogWriter(mockWriter),
			WithDatadogEventSender(mockDatadogEventSender),
		)
		require.NoError(t, err)
		require.NotNil(t, stack)
		defer func() {
			err := stackManager.DeleteStack(ctx, stackName, mockWriter)
			require.NoError(t, err)
		}()
		require.NotNil(t, result)
		retryOnErrorLogs := filterRetryOnErrorLogs(mockWriter.logs)
		assert.Empty(t, retryOnErrorLogs)
		assert.Len(t, mockDatadogEventSender.events, 1)
		assert.Contains(t, mockDatadogEventSender.events[0].Title, fmt.Sprintf("[E2E] Stack %s : success on Pulumi stack up", stackName))
	})

	t.Run("should-retry-and-succeed", func(t *testing.T) {
		for errCount := 0; errCount < stackUpMaxRetry; errCount++ {
			errCount := errCount
			t.Run(fmt.Sprintf("should-retry-and-succeed-%d", errCount), func(t *testing.T) {
				t.Parallel()
				t.Log("Should retry on failing run function and eventually succeed")
				mockWriter := &mockWriter{
					logs: []string{},
				}
				mockDatadogEventSender := &mockDatadogEventSender{
					events: []datadogV1.EventCreateRequest{},
				}
				stackUpCounter := 0
				stackName := fmt.Sprintf("test-retry-%d", errCount)
				stack, result, err := stackManager.GetStackNoDeleteOnFailure(
					ctx,
					stackName,
					func(*pulumi.Context) error {
						stackUpCounter++
						if stackUpCounter > errCount {
							return nil
						}
						return fmt.Errorf("error %d", stackUpCounter)
					},
					WithLogWriter(mockWriter),
					WithDatadogEventSender(mockDatadogEventSender),
				)
				require.NoError(t, err)
				require.NotNil(t, stack)
				defer func() {
					err := stackManager.DeleteStack(ctx, stackName, mockWriter)
					require.NoError(t, err)
				}()
				require.NotNil(t, result)
				retryOnErrorLogs := filterRetryOnErrorLogs(mockWriter.logs)
				assert.Len(t, retryOnErrorLogs, errCount, fmt.Sprintf("should have %d error logs", errCount))
				for i := 0; i < errCount; i++ {
					assert.Contains(t, retryOnErrorLogs[i], "Retrying stack on error during stack up")
					assert.Contains(t, retryOnErrorLogs[i], fmt.Sprintf("error %d", i+1))
				}
				assert.Len(t, mockDatadogEventSender.events, errCount+1)
				for i := 0; i < errCount; i++ {
					assert.Contains(t, mockDatadogEventSender.events[i].Title, fmt.Sprintf("[E2E] Stack %s : error on Pulumi stack up", stackName))
				}
				assert.Contains(t, mockDatadogEventSender.events[len(mockDatadogEventSender.events)-1].Title, fmt.Sprintf("[E2E] Stack %s : success on Pulumi stack up", stackName))
			})
		}
	})

	t.Run("should-eventually-fail", func(t *testing.T) {
		t.Parallel()
		t.Log("Should retry on failing run function and eventually fail")
		mockWriter := &mockWriter{
			logs: []string{},
		}
		mockDatadogEventSender := &mockDatadogEventSender{
			events: []datadogV1.EventCreateRequest{},
		}
		stackUpCounter := 0
		stackName := "test-retry-failure"
		stack, result, err := stackManager.GetStackNoDeleteOnFailure(
			ctx,
			stackName,
			func(*pulumi.Context) error {
				stackUpCounter++
				return fmt.Errorf("error %d", stackUpCounter)
			},
			WithLogWriter(mockWriter),
			WithDatadogEventSender(mockDatadogEventSender),
		)
		assert.Error(t, err)
		assert.ErrorIs(t, err, common.InternalError{}, "should be an internal error")
		require.NotNil(t, stack)
		defer func() {
			err := stackManager.DeleteStack(ctx, stackName, mockWriter)
			require.NoError(t, err)
		}()
		assert.Equal(t, auto.UpResult{}, result)

		retryOnErrorLogs := filterRetryOnErrorLogs(mockWriter.logs)
		assert.Len(t, retryOnErrorLogs, stackUpMaxRetry, fmt.Sprintf("should have %d logs", stackUpMaxRetry+1))
		for i := 0; i < stackUpMaxRetry; i++ {
			assert.Contains(t, retryOnErrorLogs[i], "Retrying stack on error during stack up")
			assert.Contains(t, retryOnErrorLogs[i], fmt.Sprintf("error %d", i+1))
		}
		assert.Len(t, mockDatadogEventSender.events, stackUpMaxRetry+1, fmt.Sprintf("should have %d events", stackUpMaxRetry+1))
		for i := 0; i < stackUpMaxRetry+1; i++ {
			assert.Contains(t, mockDatadogEventSender.events[i].Title, fmt.Sprintf("[E2E] Stack %s : error on Pulumi stack up", stackName))
		}
		assert.Contains(t, mockDatadogEventSender.events[len(mockDatadogEventSender.events)-1].Tags, "retry:NoRetry")
	})

	t.Run("should-cancel-and-retry-on-timeout", func(t *testing.T) {
		t.Parallel()

		mockWriter := &mockWriter{
			logs: []string{},
		}
		mockDatadogEventSender := &mockDatadogEventSender{
			events: []datadogV1.EventCreateRequest{},
		}
		stackUpCounter := 0
		stackName := "test-cancel-retry-timeout"
		// override stackUpTimeout to 10s
		// average up time with an dummy run function is 5s
		stackUpTimeout := 10 * time.Second
		stack, result, err := stackManager.GetStackNoDeleteOnFailure(
			ctx,
			stackName,
			func(*pulumi.Context) error {
				if stackUpCounter == 0 {
					// sleep only first time to ensure context is cancelled
					// on timeout
					t.Logf("Sleeping for %f", 2*stackUpTimeout.Seconds())
					time.Sleep(2 * stackUpTimeout)
				}
				stackUpCounter++
				return nil
			},
			WithLogWriter(mockWriter),
			WithDatadogEventSender(mockDatadogEventSender),
			WithUpTimeout(stackUpTimeout),
		)

		assert.NoError(t, err)
		require.NotNil(t, stack)
		assert.NotNil(t, result)
		defer func() {
			err := stackManager.DeleteStack(ctx, stackName, mockWriter)
			require.NoError(t, err)
		}()
		// filter timeout logs
		timeoutLogs := []string{}
		for _, log := range mockWriter.logs {
			if strings.Contains(log, "Timeout during stack up, trying to cancel stack's operation") {
				timeoutLogs = append(timeoutLogs, log)
			}
		}
		assert.Len(t, timeoutLogs, 1)
		retryOnErrorLogs := filterRetryOnErrorLogs(mockWriter.logs)
		assert.Len(t, retryOnErrorLogs, 1)
		assert.Len(t, mockDatadogEventSender.events, 3)
		assert.Contains(t, mockDatadogEventSender.events[0].Title, fmt.Sprintf("[E2E] Stack %s : timeout on Pulumi stack up", stackName))
		assert.Contains(t, mockDatadogEventSender.events[1].Title, fmt.Sprintf("[E2E] Stack %s : error on Pulumi stack up", stackName))
		assert.Contains(t, mockDatadogEventSender.events[2].Title, fmt.Sprintf("[E2E] Stack %s : success on Pulumi stack up", stackName))
	})

	t.Run("should-cancel-and-give-up-on-parent-timeout", func(t *testing.T) {
		mockWriter := &mockWriter{
			logs: []string{},
		}
		mockDatadogEventSender := &mockDatadogEventSender{
			events: []datadogV1.EventCreateRequest{},
		}
		stackName := "test-cancel-give-up-parent-timeout"
		// the parent deadline carries its own cause, like the go test timeout of e2e suites
		parentTimeout := 20 * time.Second
		parentCtx, cancel := context.WithTimeoutCause(ctx, parentTimeout, errors.New("parent deadline reached"))
		defer cancel()
		stack, _, err := stackManager.GetStackNoDeleteOnFailure(
			parentCtx,
			stackName,
			func(*pulumi.Context) error {
				<-parentCtx.Done()
				return nil
			},
			WithLogWriter(mockWriter),
			WithDatadogEventSender(mockDatadogEventSender),
		)

		assert.Error(t, err)
		require.NotNil(t, stack)
		defer func() {
			err := stackManager.DeleteStack(ctx, stackName, mockWriter)
			require.NoError(t, err)
		}()
		timeoutLogs := []string{}
		for _, log := range mockWriter.logs {
			if strings.Contains(log, "Timeout during stack up, trying to cancel stack's operation") {
				timeoutLogs = append(timeoutLogs, log)
			}
		}
		assert.Len(t, timeoutLogs, 1)
		assert.Empty(t, filterRetryOnErrorLogs(mockWriter.logs))
		require.Len(t, mockDatadogEventSender.events, 2)
		assert.Contains(t, mockDatadogEventSender.events[0].Title, fmt.Sprintf("[E2E] Stack %s : timeout on Pulumi stack up", stackName))
		assert.Contains(t, mockDatadogEventSender.events[1].Title, fmt.Sprintf("[E2E] Stack %s : error on Pulumi stack up", stackName))
	})

	t.Run("should-retry-good-number-of-times", func(t *testing.T) {
		t.Parallel()
		t.Log("Should retry good number of times")
		mockWriter := &mockWriter{
			logs: []string{},
		}
		mockDatadogEventSender := &mockDatadogEventSender{
			events: []datadogV1.EventCreateRequest{},
		}
		stackName := "test-retry-good-number-of-times"
		stackUpCounter := 0
		stack, result, err := stackManager.GetStackNoDeleteOnFailure(
			ctx,
			stackName,
			func(*pulumi.Context) error {
				stackUpCounter++
				if stackUpCounter > 3 {
					return nil
				}
				return errors.New("error during container init: error setting cgroup config for procHooks process: unable to freeze: unknown")
			},
			WithLogWriter(mockWriter),
			WithDatadogEventSender(mockDatadogEventSender),
		)
		assert.NoError(t, err)
		require.NotNil(t, stack)
		assert.NotNil(t, result)
		defer func() {
			err := stackManager.DeleteStack(ctx, stackName, mockWriter)
			require.NoError(t, err)
		}()
	})

	t.Run("should-retry-default-number-of-times", func(t *testing.T) {
		t.Parallel()
		t.Log("Should retry default number of times")
		mockWriter := &mockWriter{
			logs: []string{},
		}
		mockDatadogEventSender := &mockDatadogEventSender{
			events: []datadogV1.EventCreateRequest{},
		}
		stackName := "test-retry-default-number-of-times"
		stackUpCounter := 0
		_, _, err := stackManager.GetStackNoDeleteOnFailure(
			ctx,
			stackName,
			func(*pulumi.Context) error {
				stackUpCounter++
				if stackUpCounter > 3 {
					return nil
				}
				return errors.New("random error")
			},
			WithLogWriter(mockWriter),
			WithDatadogEventSender(mockDatadogEventSender),
		)
		assert.Error(t, err)
		defer func() {
			err := stackManager.DeleteStack(ctx, stackName, mockWriter)
			require.NoError(t, err)
		}()
	})

	t.Run("should-return-retry-strategy-on-retriable-errors", func(t *testing.T) {
		t.Parallel()

		type testError struct {
			name              string
			errMessage        string
			expectedRetryType RetryType
		}

		testErrors := []testError{
			{
				name:              "timeout",
				errMessage:        "i/o timeout",
				expectedRetryType: ReCreate,
			},
			{
				name:              "connection-refused",
				errMessage:        "failed attempts: dial tcp :22: connect: connection refused",
				expectedRetryType: ReCreate,
			},
			{
				name:              "resource-not-exist",
				errMessage:        "Resource provider reported that the resource did not exist while updating",
				expectedRetryType: ReCreate,
			},
			{
				name:              "cloud-init-timeout",
				errMessage:        "Process exited with status 2: running \" sudo cloud-init status --wait\"",
				expectedRetryType: ReCreate,
			},
			{
				name:              "cloud-init-timeout",
				errMessage:        "Process exited with status 6: running \" sudo cloud-init status --wait\"",
				expectedRetryType: ReCreate,
			},
			{
				name:              "ecs-fakeintake-timeout",
				errMessage:        "waiting for ECS Service (arn:aws:ecs:us-east-1:669783387624:service/fakeintake-ecs/ci-633219896-4670-e2e-dockersuite-80f62edf7bcc6194-aws-fakeintake-dockervm-srv) create: timeout while waiting for state to become 'tfSTABLE' (last state: 'tfPENDING', timeout: 20m0s)",
				expectedRetryType: ReCreate,
			},
			{
				name:              "azure-aks-route-table-not-found",
				errMessage:        "Failed to get route table object aks-agentpool-11552782-routetable from resource group MC_dd-agent-qa_ci-1610150873-4670-e2e-ssisuite-3ee33dbd6447d70c-aks-aks_westus2.",
				expectedRetryType: ReCreate,
			},
		}

		for _, te := range testErrors {
			err := errors.New(te.errMessage)
			retryType, _ := stackManager.getRetryStrategyFrom(err, 0)
			assert.Equal(t, te.expectedRetryType, retryType, te.name)
		}
	})
}

func filterRetryOnErrorLogs(logs []string) []string {
	retryOnErrorLogs := []string{}
	for _, log := range logs {
		if strings.Contains(log, "Retrying stack on error during stack up") {
			retryOnErrorLogs = append(retryOnErrorLogs, log)
		}
	}
	return retryOnErrorLogs
}

func TestRecordStackName(t *testing.T) {
	outputDir := filepath.Join(t.TempDir(), "e2e-output")

	require.NoError(t, recordStackName(outputDir, "ci-init-1-14-stack-a"))
	require.NoError(t, recordStackName(outputDir, "ci-init-1-14-stack-b"))

	content, err := os.ReadFile(filepath.Join(outputDir, StacksFileName))
	require.NoError(t, err)
	assert.Equal(t, "ci-init-1-14-stack-a\nci-init-1-14-stack-b\n", string(content))
}
