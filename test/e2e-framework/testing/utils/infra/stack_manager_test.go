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

	t.Run("should-recreate-on-recreate-error", func(t *testing.T) {
		t.Parallel()
		mockWriter := &mockWriter{
			logs: []string{},
		}
		mockDatadogEventSender := &mockDatadogEventSender{
			events: []datadogV1.EventCreateRequest{},
		}
		stackName := "test-recreate"
		stackUpCounter := 0
		stack, result, err := stackManager.GetStackNoDeleteOnFailure(
			ctx,
			stackName,
			func(*pulumi.Context) error {
				stackUpCounter++
				if stackUpCounter > 1 {
					return nil
				}
				return errors.New("dial tcp 10.0.0.1:22: i/o timeout")
			},
			WithLogWriter(mockWriter),
			WithDatadogEventSender(mockDatadogEventSender),
		)
		require.NoError(t, err)
		require.NotNil(t, stack)
		assert.NotNil(t, result)
		defer func() {
			err := stackManager.DeleteStack(ctx, stackName, mockWriter)
			require.NoError(t, err)
		}()
		assert.Equal(t, 2, stackUpCounter)
		assert.Len(t, filterLogs(mockWriter.logs, "Recreating stack on error during stack up"), 1)
	})

	t.Run("should-give-up-instead-of-recreating-without-recreate", func(t *testing.T) {
		t.Parallel()
		mockWriter := &mockWriter{
			logs: []string{},
		}
		mockDatadogEventSender := &mockDatadogEventSender{
			events: []datadogV1.EventCreateRequest{},
		}
		stackName := "test-without-recreate"
		stackUpCounter := 0
		stack, _, err := stackManager.GetStackNoDeleteOnFailure(
			ctx,
			stackName,
			func(*pulumi.Context) error {
				stackUpCounter++
				if stackUpCounter > 1 {
					return nil
				}
				return errors.New("dial tcp 10.0.0.1:22: i/o timeout")
			},
			WithLogWriter(mockWriter),
			WithDatadogEventSender(mockDatadogEventSender),
			WithoutReCreate(),
		)
		assert.ErrorContains(t, err, "dial tcp 10.0.0.1:22: i/o timeout")
		require.NotNil(t, stack)
		defer func() {
			err := stackManager.DeleteStack(ctx, stackName, mockWriter)
			require.NoError(t, err)
		}()
		assert.Equal(t, 1, stackUpCounter)
		assert.Empty(t, filterLogs(mockWriter.logs, "Recreating stack on error during stack up"))
		assert.Len(t, filterLogs(mockWriter.logs, "Not recreating stack on error during stack up"), 1)
		require.Len(t, mockDatadogEventSender.events, 1)
		assert.Contains(t, mockDatadogEventSender.events[0].Tags, "retry:NoRetry")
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
			{
				name:              "azure-aks-create-timeout",
				errMessage:        aksStackUpError("error: operation timed out"),
				expectedRetryType: ReCreate,
			},
			{
				name:              "azure-aks-create-timeout-multi-error",
				errMessage:        aksStackUpError("error: 1 error occurred:\n    \t* operation timed out"),
				expectedRetryType: ReCreate,
			},
			{
				name:              "azure-aks-create-in-progress",
				errMessage:        aksStackUpError(aksOperationInProgressDiagnostic("create")),
				expectedRetryType: ReCreate,
			},
			{
				name:              "azure-aks-update-in-progress",
				errMessage:        aksStackUpError(aksOperationInProgressDiagnostic("update")),
				expectedRetryType: ReUp,
			},
			{
				name:              "azure-aks-upgrade-in-progress",
				errMessage:        aksStackUpError(aksOperationInProgressDiagnostic("upgrade")),
				expectedRetryType: ReUp,
			},
			{
				name:              "azure-aks-other-error",
				errMessage:        aksStackUpError(`error: Status=400 Code="InvalidParameter" Message="Invalid parameter."`),
				expectedRetryType: ReUp,
			},
			{
				name:              "azure-other-resource-timeout",
				errMessage:        "Diagnostics:\n  azure-native:network:VirtualNetwork (vnet):\n    error: operation timed out\n",
				expectedRetryType: ReUp,
			},
		}

		for _, te := range testErrors {
			err := errors.New(te.errMessage)
			retryType, _ := stackManager.getRetryStrategyFrom(err, 0)
			assert.Equal(t, te.expectedRetryType, retryType, te.name)
		}
	})
}

// aksStackUpError returns the error of a stack up whose AKS cluster failed with the given diagnostic.
func aksStackUpError(diagnostic string) string {
	return "failed to run update: exit status 255\n\ncode: 255\nstdout: Updating (ci-2408950187-cspm-aks):\n\n" +
		"Diagnostics:\n" +
		"  azure-native:containerservice:ManagedCluster (az-aks):\n" +
		"    " + diagnostic + "\n\n" +
		"  pulumi:pulumi:Stack (e2e-ci-2408950187-cspm-aks):\n" +
		"    error: update failed\n"
}

// aksOperationInProgressDiagnostic returns the 409 Azure sends when an operation of the given type
// is already running on the AKS cluster.
func aksOperationInProgressDiagnostic(operation string) string {
	return `error: Status=409 Code="OperationNotAllowed" Message="{
      "code": "OperationNotAllowed",
      "details": null,
      "message": "Operation is not allowed because there's an in-progress ` + operation + ` managed cluster operation (operation ID: 42755714-d374-4510-aefb-eada6e96fe89) on the managed cluster started on UTC 2026-12-01T13:29:29Z. Please wait for it to finish before starting a new operation, or check status with 'az aks operation show ...'. You may also use 'az aks operation-abort ...' to abort the ongoing operation.",
      "subcode": "AnotherOperationInProgress"
     }"`
}

func filterRetryOnErrorLogs(logs []string) []string {
	return filterLogs(logs, "Retrying stack on error during stack up")
}

func filterLogs(logs []string, substr string) []string {
	filtered := []string{}
	for _, log := range logs {
		if strings.Contains(log, substr) {
			filtered = append(filtered, log)
		}
	}
	return filtered
}

func TestRecordStackName(t *testing.T) {
	outputDir := filepath.Join(t.TempDir(), "e2e-output")

	require.NoError(t, recordStackName(outputDir, "ci-init-1-14-stack-a"))
	require.NoError(t, recordStackName(outputDir, "ci-init-1-14-stack-b"))

	content, err := os.ReadFile(filepath.Join(outputDir, StacksFileName))
	require.NoError(t, err)
	assert.Equal(t, "ci-init-1-14-stack-a\nci-init-1-14-stack-b\n", string(content))
}
