// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package runners

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/DataDog/datadog-go/v5/statsd"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/util/sets"

	ipc "github.com/DataDog/datadog-agent/comp/core/ipc/def"
	par "github.com/DataDog/datadog-agent/pkg/privateactionrunner"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/adapters/config"
	parconfigmock "github.com/DataDog/datadog-agent/pkg/privateactionrunner/adapters/config/mock"
	log "github.com/DataDog/datadog-agent/pkg/privateactionrunner/adapters/logging"
	privatebundles "github.com/DataDog/datadog-agent/pkg/privateactionrunner/bundles"
	networkdevices "github.com/DataDog/datadog-agent/pkg/privateactionrunner/bundles/remoteaction/networkdevices"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/libs/encryptioncontext"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/libs/privateconnection"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/opms"
	testopms "github.com/DataDog/datadog-agent/pkg/privateactionrunner/opms/testing"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/types"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/util"
	actionsclientpb "github.com/DataDog/datadog-agent/pkg/proto/pbgo/privateactionrunner/actionsclient"
	aperrorpb "github.com/DataDog/datadog-agent/pkg/proto/pbgo/privateactionrunner/errorcode"
	privateactionspb "github.com/DataDog/datadog-agent/pkg/proto/pbgo/privateactionrunner/privateactions"
)

type fakeTaskVerifier struct {
	unwrappedTask *types.Task
	err           error
	gotTask       *types.Task
}

func (f *fakeTaskVerifier) UnwrapTask(task *types.Task) (*types.Task, error) {
	f.gotTask = task
	return f.unwrappedTask, f.err
}

type fakeCredentialResolver struct {
	credential *privateconnection.PrivateCredentials
	err        error
	gotTask    *types.Task
}

type fakeBundle struct {
	action        types.Action
	gotActionName string
}

func (b *fakeBundle) GetAction(actionName string) types.Action {
	b.gotActionName = actionName
	return b.action
}

type recordingAction struct {
	report func(context.Context)
	called bool
	task   *types.Task
}

func (a *recordingAction) Run(ctx context.Context, task *types.Task, _ *privateconnection.PrivateCredentials) (interface{}, error) {
	a.called = true
	a.task = task
	if a.report != nil {
		a.report(ctx)
	}
	return "executed", nil
}

func (f *fakeCredentialResolver) ResolveCredentials(_ context.Context, task *types.Task) (*privateconnection.PrivateCredentials, error) {
	f.gotTask = task
	return f.credential, f.err
}

func TestWorkflowTaskExecutorPrepareTaskPreservesDequeueMetadataAndResolvesCredentials(t *testing.T) {
	dequeuedTask := newWorkflowTask("wrapper-task", "wrapper-bundle", "wrapper-action", "job-id")
	dequeuedTask.Data.Attributes.TraceId = 123
	dequeuedTask.Data.Attributes.SpanId = 456
	envelope := &privateactionspb.RemoteConfigSignatureEnvelope{Data: []byte("signed")}
	dequeuedTask.Data.Attributes.SignedEnvelope = envelope

	connectionInfo := &privateactionspb.ConnectionInfo{RunnerId: "runner-id"}
	unwrappedTask := newWorkflowTask("signed-task", "signed-bundle", "signed-action", "")
	unwrappedTask.Data.Attributes.ConnectionInfo = connectionInfo
	dequeuedTask.Data.Attributes.Inputs = map[string]interface{}{"url": "https://unsigned.example.com"}
	unwrappedTask.Data.Attributes.Inputs = map[string]interface{}{"url": "https://signed.example.com"}
	credential := &privateconnection.PrivateCredentials{
		Type: privateconnection.TokenAuthType,
		Tokens: []privateconnection.PrivateCredentialsToken{
			{Name: "token", Value: "value"},
		},
	}
	verifier := &fakeTaskVerifier{unwrappedTask: unwrappedTask}
	credentialResolver := &fakeCredentialResolver{credential: credential}
	executor := &WorkflowTaskExecutor{
		registry:     &privatebundles.Registry{Bundles: map[string]types.Bundle{"signed-bundle": &fakeBundle{action: &recordingAction{}}}},
		config:       newTaskConfig(t, map[string]sets.Set[string]{"signed-bundle": sets.New("signed-action")}, 0),
		taskVerifier: verifier,
		resolver:     credentialResolver,
		ledger:       newTaskLedger("", nil),
	}

	got, failureTask, err := executor.PrepareTask(context.Background(), dequeuedTask)

	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Nil(t, failureTask)
	assert.Same(t, dequeuedTask, verifier.gotTask)
	assert.Same(t, unwrappedTask, credentialResolver.gotTask)
	assert.Same(t, unwrappedTask, got.Task)
	assert.Same(t, credential, got.Credential)
	assert.Equal(t, "job-id", got.Task.Data.Attributes.JobId)
	assert.Equal(t, uint64(123), got.Task.Data.Attributes.TraceId)
	assert.Equal(t, uint64(456), got.Task.Data.Attributes.SpanId)
	assert.Same(t, envelope, got.Task.Data.Attributes.SignedEnvelope)
}

func TestWorkflowTaskExecutorPrepareTaskReturnsOriginalTaskWhenVerificationFails(t *testing.T) {
	verifyErr := errors.New("verification failed")
	dequeuedTask := newWorkflowTask("wrapper-task", "wrapper-bundle", "wrapper-action", "job-id")
	verifier := &fakeTaskVerifier{err: verifyErr}
	credentialResolver := &fakeCredentialResolver{}
	executor := &WorkflowTaskExecutor{
		taskVerifier: verifier,
		resolver:     credentialResolver,
	}

	got, failureTask, err := executor.PrepareTask(context.Background(), dequeuedTask)

	require.ErrorIs(t, err, verifyErr)
	assert.Nil(t, got)
	assert.Same(t, dequeuedTask, failureTask)
	assert.Nil(t, credentialResolver.gotTask)
}

func TestWorkflowTaskExecutorPrepareTaskReturnsUnwrappedTaskWhenCredentialResolutionFails(t *testing.T) {
	resolveErr := errors.New("credential resolution failed")
	dequeuedTask := newWorkflowTask("wrapper-task", "wrapper-bundle", "wrapper-action", "job-id")
	dequeuedTask.Data.Attributes.TraceId = 123
	dequeuedTask.Data.Attributes.SpanId = 456
	unwrappedTask := newWorkflowTask("signed-task", "signed-bundle", "signed-action", "")
	verifier := &fakeTaskVerifier{unwrappedTask: unwrappedTask}
	executor := &WorkflowTaskExecutor{
		registry:     &privatebundles.Registry{Bundles: map[string]types.Bundle{"signed-bundle": &fakeBundle{action: &recordingAction{}}}},
		config:       newTaskConfig(t, map[string]sets.Set[string]{"signed-bundle": sets.New("signed-action")}, 0),
		taskVerifier: verifier,
		resolver:     &fakeCredentialResolver{err: resolveErr},
	}

	got, failureTask, err := executor.PrepareTask(context.Background(), dequeuedTask)

	require.ErrorIs(t, err, resolveErr)
	assert.Nil(t, got)
	assert.Same(t, unwrappedTask, failureTask)
	assert.Equal(t, "job-id", failureTask.Data.Attributes.JobId)
	assert.Equal(t, uint64(123), failureTask.Data.Attributes.TraceId)
	assert.Equal(t, uint64(456), failureTask.Data.Attributes.SpanId)
}

func TestWorkflowTaskExecutorPrepareTaskRefusesAlreadyAcceptedTask(t *testing.T) {
	ledgerDir := t.TempDir()
	newExecutor := func(taskID string) *WorkflowTaskExecutor {
		unwrappedTask := newWorkflowTask(taskID, "signed-bundle", "signed-action", "")
		unwrappedTask.Data.Attributes.ExpirationTime = time.Now().Add(time.Hour)
		return &WorkflowTaskExecutor{
			registry:     &privatebundles.Registry{Bundles: map[string]types.Bundle{"signed-bundle": &fakeBundle{action: &recordingAction{}}}},
			config:       newTaskConfig(t, map[string]sets.Set[string]{"signed-bundle": sets.New("signed-action")}, 0),
			taskVerifier: &fakeTaskVerifier{unwrappedTask: unwrappedTask},
			resolver:     &fakeCredentialResolver{},
			ledger:       newTaskLedger(ledgerDir, nil),
		}
	}
	executor := newExecutor("signed-task")

	_, _, err := executor.PrepareTask(context.Background(), newWorkflowTask("wrapper-task", "b", "a", "job-1"))
	require.NoError(t, err)

	got, failureTask, err := executor.PrepareTask(context.Background(), newWorkflowTask("wrapper-task", "b", "a", "job-2"))
	require.ErrorContains(t, err, errTaskAlreadyAccepted.Error())
	assert.Nil(t, got)
	require.NotNil(t, failureTask)
	assert.Equal(t, "job-2", failureTask.Data.Attributes.JobId)

	// A new process sharing the ledger directory still refuses the task.
	_, _, err = newExecutor("signed-task").PrepareTask(context.Background(), newWorkflowTask("wrapper-task", "b", "a", "job-3"))
	require.ErrorContains(t, err, errTaskAlreadyAccepted.Error())

	_, _, err = newExecutor("other-signed-task").PrepareTask(context.Background(), newWorkflowTask("wrapper-task", "b", "a", "job-4"))
	require.NoError(t, err)
}

func TestWorkflowTaskExecutorPrepareTaskDoesNotRecordTaskRefusedEarlier(t *testing.T) {
	unwrappedTask := newWorkflowTask("signed-task", "signed-bundle", "signed-action", "")
	unwrappedTask.Data.Attributes.ExpirationTime = time.Now().Add(time.Hour)
	resolver := &fakeCredentialResolver{err: errors.New("credential resolution failed")}
	executor := &WorkflowTaskExecutor{
		registry:     &privatebundles.Registry{Bundles: map[string]types.Bundle{"signed-bundle": &fakeBundle{action: &recordingAction{}}}},
		config:       newTaskConfig(t, map[string]sets.Set[string]{"signed-bundle": sets.New("signed-action")}, 0),
		taskVerifier: &fakeTaskVerifier{unwrappedTask: unwrappedTask},
		resolver:     resolver,
		ledger:       newTaskLedger(t.TempDir(), nil),
	}

	_, _, err := executor.PrepareTask(context.Background(), newWorkflowTask("wrapper-task", "b", "a", "job-1"))
	require.Error(t, err)

	resolver.err = nil
	_, _, err = executor.PrepareTask(context.Background(), newWorkflowTask("wrapper-task", "b", "a", "job-2"))
	require.NoError(t, err)
}

func TestWorkflowTaskExecutorEnforcesAuthoredScriptAllowlist(t *testing.T) {
	const (
		bundleID   = "com.datadoghq.authoredscripts"
		actionName = "echo"
	)
	action := &recordingAction{}
	executor := &WorkflowTaskExecutor{
		registry: &privatebundles.Registry{Bundles: map[string]types.Bundle{
			bundleID: &fakeBundle{action: action},
		}},
		config:        newTaskConfig(t, nil, 0),
		metricsClient: &statsd.NoOpClient{},
	}
	task := newWorkflowTask("task-id", bundleID, actionName, "job-id")
	prepared := &PreparedWorkflowTask{Task: task}

	_, err := executor.RunTask(context.Background(), prepared)
	require.ErrorContains(t, err, "not allowlisted")
	assert.False(t, action.called)

	executor.config = newTaskConfig(t, map[string]sets.Set[string]{bundleID: sets.New(actionName)}, 0)
	output, err := executor.RunTask(context.Background(), prepared)
	require.NoError(t, err)
	assert.Equal(t, "executed", output)
	assert.True(t, action.called)
}

func TestWorkflowTaskExecutorRoutesNativeExecutionFQN(t *testing.T) {
	const (
		publicBundle = "com.datadoghq.helm"
		actionName   = "addRepo"
		publicFQN    = publicBundle + "." + actionName
	)

	tests := []struct {
		name         string
		executionFQN string
		wantError    string
	}{
		{
			name: "native action uses public FQN when execution FQN is absent",
		},
		{
			name:         "native action uses public FQN when execution FQN matches it",
			executionFQN: publicFQN,
		},
		{
			name:         "unknown execution FQN fails closed",
			executionFQN: "com.datadoghq.unknown.action",
			wantError:    "could not find bundle for com.datadoghq.unknown",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			nativeAction := &recordingAction{}
			nativeBundle := &fakeBundle{action: nativeAction}
			executor := &WorkflowTaskExecutor{
				registry: &privatebundles.Registry{Bundles: map[string]types.Bundle{
					publicBundle: nativeBundle,
				}},
				config:        newTaskConfig(t, map[string]sets.Set[string]{publicBundle: sets.New(actionName)}, 0),
				metricsClient: &statsd.NoOpClient{},
			}
			task := newWorkflowTask("task-id", publicBundle, actionName, "job-id")
			task.Data.Attributes.ExecutionFQN = tt.executionFQN

			output, err := executor.RunTask(context.Background(), &PreparedWorkflowTask{Task: task})
			if tt.wantError != "" {
				require.ErrorContains(t, err, tt.wantError)
				assert.Nil(t, output)
			} else {
				require.NoError(t, err)
				assert.Equal(t, "executed", output)
			}
			assert.Equal(t, tt.wantError == "", nativeAction.called)
			if tt.wantError == "" {
				assert.Equal(t, actionName, nativeBundle.gotActionName)
			} else {
				assert.Empty(t, nativeBundle.gotActionName)
			}
		})
	}
}

func TestWorkflowTaskExecutorRoutesNewPublicActionToAuthoredScript(t *testing.T) {
	const (
		publicBundle = "com.datadoghq.hosts"
		actionName   = "diskUtilization"
		scriptBundle = "com.datadoghq.authoredscripts"
		executionFQN = scriptBundle + ".hosts." + actionName
	)

	tests := []struct {
		name      string
		allowlist map[string]sets.Set[string]
		wantError string
	}{
		{
			name:      "public FQN is allowlisted",
			allowlist: map[string]sets.Set[string]{publicBundle: sets.New(actionName)},
		},
		{
			name:      "execution FQN cannot authorize public action",
			allowlist: map[string]sets.Set[string]{scriptBundle + ".hosts": sets.New(actionName)},
			wantError: "not allowlisted",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			scriptAction := &recordingAction{}
			scriptHandler := &fakeBundle{action: scriptAction}
			// Use an exact fake bundle here; the node-only registry fallback has its own test.
			registry := &privatebundles.Registry{Bundles: map[string]types.Bundle{
				scriptBundle + ".hosts": scriptHandler,
			}}
			require.Nil(t, registry.GetBundle(publicBundle))
			executor := &WorkflowTaskExecutor{
				registry:      registry,
				config:        newTaskConfig(t, tt.allowlist, 0),
				metricsClient: &statsd.NoOpClient{},
			}
			task := newWorkflowTask("task-id", publicBundle, actionName, "job-id")
			task.Data.Attributes.ExecutionFQN = executionFQN

			output, err := executor.RunTask(context.Background(), &PreparedWorkflowTask{Task: task})
			if tt.wantError != "" {
				require.ErrorContains(t, err, tt.wantError)
				assert.Nil(t, output)
				assert.False(t, scriptAction.called)
			} else {
				require.NoError(t, err)
				assert.Equal(t, "executed", output)
				assert.True(t, scriptAction.called)
				require.Same(t, task, scriptAction.task)
				assert.Equal(t, publicBundle+"."+actionName, scriptAction.task.GetFQN())
			}
			assert.Equal(t, actionName, scriptHandler.gotActionName)
		})
	}
}

func TestWorkflowRunnerPublishesFailureWhenTaskPreparationFails(t *testing.T) {
	verifyErr := errors.New("verification failed")
	dequeuedTask := newWorkflowTask("wrapper-task", "wrapper-bundle", "wrapper-action", "job-id")
	published := make(chan struct{}, 1)
	shutdown := make(chan struct{})
	opmsClient := &testopms.FakeOpmsClient{
		DequeueTaskFn: func(_ context.Context) (*types.Task, time.Duration, error) {
			return dequeuedTask, 0, nil
		},
		PublishFailureFn: func(_ context.Context, _ actionsclientpb.Client, taskID, jobID, actionFQN string, errorCode aperrorpb.ActionPlatformErrorCode, _, _ string, _ *opms.SystemsOutput) error {
			assert.Equal(t, "wrapper-task", taskID)
			assert.Equal(t, "job-id", jobID)
			assert.Equal(t, "wrapper-bundle.wrapper-action", actionFQN)
			assert.Equal(t, aperrorpb.ActionPlatformErrorCode_INTERNAL_ERROR, errorCode)
			close(shutdown)
			published <- struct{}{}
			return nil
		},
	}
	runner := &WorkflowRunner{
		pollInterval:    time.Hour,
		opmsClient:      opmsClient,
		taskExecutor:    &WorkflowTaskExecutor{taskVerifier: &fakeTaskVerifier{err: verifyErr}},
		shutdownChannel: shutdown,
	}
	done := make(chan struct{})
	go func() {
		runner.run(context.Background())
		close(done)
	}()

	select {
	case <-published:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for publish failure")
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for runner loop to stop")
	}
}

func TestWorkflowRunner_StartHeartbeat_StopsOnJobNotFound(t *testing.T) {
	runner := &WorkflowRunner{
		heartbeatInterval: 10 * time.Millisecond,
		opmsClient: &testopms.FakeOpmsClient{
			HeartbeatFn: func(_ context.Context, _ actionsclientpb.Client, _, _, _ string) error {
				return opms.ErrJobNotFound
			},
		},
	}
	task := newWorkflowTask("task-id", "com.datadoghq.test", "action", "job-id")

	done := make(chan struct{})
	go func() {
		runner.startHeartbeat(context.Background(), task, log.FromContext(context.Background()))
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("heartbeat did not stop after job not found")
	}
}

func newWorkflowTask(taskID, bundleID, actionName, jobID string) *types.Task {
	task := &types.Task{}
	task.Data.ID = taskID
	task.Data.Attributes = &types.Attributes{
		BundleID: bundleID,
		Name:     actionName,
		JobId:    jobID,
	}
	return task
}

func TestPrepareTaskRejectsActionBeforeResolvingCredentials(t *testing.T) {
	for _, test := range []struct {
		name      string
		bundle    types.Bundle
		allowed   bool
		wantError string
	}{
		{name: "unknown bundle", allowed: true, wantError: "could not find bundle"},
		{name: "unknown action", bundle: &fakeBundle{}, allowed: true, wantError: "could not find action"},
		{name: "disabled action", bundle: &fakeBundle{action: &recordingAction{}}, wantError: "not allowlisted"},
	} {
		t.Run(test.name, func(t *testing.T) {
			credentialResolver := &fakeCredentialResolver{}
			unwrapped := newWorkflowTask("signed-task", "com.datadoghq.mongodb", "find", "")
			executor := &WorkflowTaskExecutor{
				registry:     &privatebundles.Registry{Bundles: map[string]types.Bundle{"com.datadoghq.mongodb": test.bundle}},
				config:       newTaskConfig(t, map[string]sets.Set[string]{"com.datadoghq.http": sets.New("sendRequest")}, 0),
				taskVerifier: &fakeTaskVerifier{unwrappedTask: unwrapped},
				resolver:     credentialResolver,
			}
			if test.allowed {
				executor.config = newTaskConfig(t, map[string]sets.Set[string]{"com.datadoghq.http": sets.New("sendRequest"), "com.datadoghq.mongodb": sets.New("find")}, 0)
			}
			prepared, failureTask, err := executor.PrepareTask(context.Background(), newWorkflowTask("wrapper", "com.datadoghq.http", "sendRequest", "job-id"))
			require.ErrorContains(t, err, test.wantError)
			assert.Nil(t, prepared)
			assert.Same(t, unwrapped, failureTask)
			assert.Equal(t, "job-id", failureTask.Data.Attributes.JobId)
			assert.Nil(t, credentialResolver.gotTask)
		})
	}
}

// executionLogger captures the shared executor's lifecycle records.
type executionLogger struct {
	log.Logger
	entries []executionLogEntry
}

type executionLogEntry struct {
	level   string
	message string
	fields  map[string]interface{}
}

func (l *executionLogger) With(...log.Field) log.Logger { return l }
func (l *executionLogger) Info(message string, fields ...log.Field) {
	l.record("info", message, fields)
}
func (l *executionLogger) Warn(message string, fields ...log.Field) {
	l.record("warn", message, fields)
}
func (l *executionLogger) record(level, message string, fields []log.Field) {
	entry := map[string]interface{}{}
	for _, field := range fields {
		entry[field.Key] = field.Value
	}
	l.entries = append(l.entries, executionLogEntry{level: level, message: message, fields: entry})
}

func TestWorkflowTaskExecutorRunPreparedUsesDefaultTimeoutCappedByConfig(t *testing.T) {
	const (
		bundleID   = "test-bundle"
		actionName = "test-action"
	)
	int32Ptr := func(v int32) *int32 { return &v }

	tests := []struct {
		name           string
		configTimeout  *int32
		defaultTimeout int32
		taskTimeout    interface{}
		wantTimeout    time.Duration
		wantDeadline   bool
	}{
		{name: "task timeout above config is capped", configTimeout: int32Ptr(60), taskTimeout: float64(86400), wantTimeout: 60 * time.Second, wantDeadline: true},
		{name: "task timeout at int32 max is capped", configTimeout: int32Ptr(60), taskTimeout: float64(math.MaxInt32), wantTimeout: 60 * time.Second, wantDeadline: true},
		{name: "shorter input timeout belongs to the action", configTimeout: int32Ptr(60), taskTimeout: float64(5), wantTimeout: 60 * time.Second, wantDeadline: true},
		{name: "task timeout equal to config is kept", configTimeout: int32Ptr(60), taskTimeout: float64(60), wantTimeout: 60 * time.Second, wantDeadline: true},
		{name: "missing task timeout uses config", configTimeout: int32Ptr(60), wantTimeout: 60 * time.Second, wantDeadline: true},
		{name: "invalid task timeout uses config", configTimeout: int32Ptr(60), taskTimeout: "86400", wantTimeout: 60 * time.Second, wantDeadline: true},
		{name: "unset config adds no deadline", taskTimeout: float64(120)},
		{name: "negative config adds no deadline", configTimeout: int32Ptr(-1), taskTimeout: float64(120)},
		{name: "zero config adds no deadline", configTimeout: int32Ptr(0), taskTimeout: float64(120)},
		{name: "unset config and task timeout has no deadline"},
		{name: "higher ceiling preserves default", configTimeout: int32Ptr(900), defaultTimeout: 60, wantTimeout: time.Minute, wantDeadline: true},
		{name: "lower ceiling caps default", configTimeout: int32Ptr(30), defaultTimeout: 60, wantTimeout: 30 * time.Second, wantDeadline: true},
		{name: "configured default applies", configTimeout: int32Ptr(900), defaultTimeout: 120, wantTimeout: 2 * time.Minute, wantDeadline: true},
		{name: "input cannot extend default", configTimeout: int32Ptr(900), defaultTimeout: 60, taskTimeout: float64(900), wantTimeout: time.Minute, wantDeadline: true},
		{name: "unset ceiling disables default", defaultTimeout: 60},
		{name: "zero ceiling disables default", configTimeout: int32Ptr(0), defaultTimeout: 60},
		{name: "negative ceiling disables default", configTimeout: int32Ptr(-1), defaultTimeout: 60},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var deadline time.Time
			var hasDeadline bool
			action := &recordingAction{report: func(ctx context.Context) {
				deadline, hasDeadline = ctx.Deadline()
			}}
			ceiling := int32(0)
			if tc.configTimeout != nil {
				ceiling = *tc.configTimeout
			}
			executor := &WorkflowTaskExecutor{
				registry: &privatebundles.Registry{Bundles: map[string]types.Bundle{
					bundleID: &fakeBundle{action: action},
				}},
				config: config.New(parconfigmock.New(map[string]any{
					par.DefaultActionsEnabled: false,
					par.ActionsAllowlist:      []string{bundleID + "." + actionName},
					par.MaxTaskTimeoutSeconds: ceiling,
					par.TaskTimeoutSeconds:    tc.defaultTimeout,
				})),
				metricsClient: &statsd.NoOpClient{},
			}
			task := newWorkflowTask("task-id", bundleID, actionName, "job-id")
			if tc.taskTimeout != nil {
				task.Data.Attributes.Inputs = map[string]interface{}{"timeout": tc.taskTimeout}
			}

			before := time.Now()
			output, err := executor.RunPrepared(context.Background(), &PreparedWorkflowTask{Task: task})
			after := time.Now()

			require.NoError(t, err)
			assert.Equal(t, "executed", output)
			require.True(t, action.called)
			require.Equal(t, tc.wantDeadline, hasDeadline)
			if tc.wantDeadline {
				assert.False(t, deadline.Before(before.Add(tc.wantTimeout)), "deadline %v earlier than expected", deadline)
				assert.False(t, deadline.After(after.Add(tc.wantTimeout)), "deadline %v later than expected", deadline)
			}
		})
	}
}

type timeoutIPCClient struct {
	ipc.HTTPClient
}

func (timeoutIPCClient) Do(req *http.Request, _ ...ipc.RequestOption) ([]byte, error) {
	<-req.Context().Done()
	return nil, req.Context().Err()
}

func TestWorkflowTaskExecutorConnectivityCheckTimeout(t *testing.T) {
	const bundleID = "com.datadoghq.remoteaction.networkdevices"
	int32Ptr := func(v int32) *int32 { return &v }
	for _, tc := range []struct {
		name                       string
		ceiling                    *int32
		inputTimeout               int
		parentTimeout              time.Duration
		want                       time.Duration
		wantExecutorTimeoutSeconds int32
	}{
		{name: "connectivity default replaces ordinary default", ceiling: int32Ptr(900), want: 600 * time.Second, wantExecutorTimeoutSeconds: 600},
		{name: "shipped ceiling allows connectivity default", ceiling: int32Ptr(600), want: 600 * time.Second, wantExecutorTimeoutSeconds: 600},
		{name: "lower operator ceiling caps connectivity default", ceiling: int32Ptr(60), want: time.Minute, wantExecutorTimeoutSeconds: 60},
		{name: "input cannot extend operator ceiling", ceiling: int32Ptr(300), inputTimeout: 900, want: 300 * time.Second, wantExecutorTimeoutSeconds: 300},
		{name: "input cannot extend connectivity default", ceiling: int32Ptr(900), inputTimeout: 1200, want: 600 * time.Second, wantExecutorTimeoutSeconds: 600},
		{name: "input can shorten timeout", ceiling: int32Ptr(900), inputTimeout: 5, want: 5 * time.Second},
		{name: "unset ceiling disables custom timeout", parentTimeout: 20 * time.Minute, want: 20 * time.Minute},
		{name: "zero ceiling disables custom timeout", ceiling: int32Ptr(0), parentTimeout: 20 * time.Minute, want: 20 * time.Minute},
		{name: "negative ceiling disables custom timeout", ceiling: int32Ptr(-1), parentTimeout: 20 * time.Minute, want: 20 * time.Minute},
		{name: "zero ceiling preserves handler input timeout", ceiling: int32Ptr(0), inputTimeout: 900, parentTimeout: 20 * time.Minute, want: 15 * time.Minute},
		{name: "parent deadline cannot be extended", ceiling: int32Ptr(900), parentTimeout: 30 * time.Second, want: 30 * time.Second},
		{name: "equal parent deadline is preserved", ceiling: int32Ptr(900), parentTimeout: 600 * time.Second, want: 600 * time.Second},
		{name: "later parent deadline preserves executor timeout", ceiling: int32Ptr(900), parentTimeout: 15 * time.Minute, want: 600 * time.Second, wantExecutorTimeoutSeconds: 600},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ceiling := int32(0)
				if tc.ceiling != nil {
					ceiling = *tc.ceiling
				}
				executor := &WorkflowTaskExecutor{
					registry: &privatebundles.Registry{Bundles: map[string]types.Bundle{
						bundleID: networkdevices.NewNetworkDevices(encryptioncontext.NewStore(), timeoutIPCClient{}),
					}},
					config: config.New(parconfigmock.New(map[string]any{
						par.DefaultActionsEnabled: false,
						par.ActionsAllowlist:      []string{bundleID + ".connectivityCheck"},
						par.TaskTimeoutSeconds:    60,
						par.MaxTaskTimeoutSeconds: ceiling,
					})),
					metricsClient: &statsd.NoOpClient{},
				}
				task := newWorkflowTask("task-id", bundleID, "connectivityCheck", "job-id")
				task.Data.Attributes.Inputs = map[string]interface{}{
					"targetIPs": []string{"127.0.0.1"},
					"checks":    []string{"ping"},
				}
				if tc.inputTimeout != 0 {
					task.Data.Attributes.Inputs["timeout"] = tc.inputTimeout
				}
				logger := &executionLogger{}
				ctx := log.ContextWithLogger(context.Background(), logger)
				if tc.parentTimeout > 0 {
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(ctx, tc.parentTimeout)
					defer cancel()
				}
				start := time.Now()
				_, err := executor.RunPrepared(ctx, &PreparedWorkflowTask{Task: task})
				require.Error(t, err)
				require.Equal(t, tc.want, time.Since(start))
				var timeoutWarnings []executionLogEntry
				for _, entry := range logger.entries {
					if entry.message == "task execution timed out" {
						timeoutWarnings = append(timeoutWarnings, entry)
					}
				}
				if tc.wantExecutorTimeoutSeconds > 0 {
					require.EqualError(t, err, fmt.Sprintf("task execution exceeded timeout of %d seconds", tc.wantExecutorTimeoutSeconds))
					require.Len(t, timeoutWarnings, 1)
					require.Equal(t, "warn", timeoutWarnings[0].level)
					require.Equal(t, tc.wantExecutorTimeoutSeconds, timeoutWarnings[0].fields["timeout_seconds"])
				} else {
					require.ErrorContains(t, err, context.DeadlineExceeded.Error())
					require.NotContains(t, err.Error(), "task execution exceeded timeout")
					require.Empty(t, timeoutWarnings, "parent and input deadlines must not be logged as executor timeouts")
				}
			})
		})
	}
}

// newTaskConfig creates typed configuration for executor tests.
func newTaskConfig(t *testing.T, allowlist map[string]sets.Set[string], timeout time.Duration) config.Config {
	t.Helper()
	fqns := []string{}
	for bundle, actions := range allowlist {
		for action := range actions {
			fqns = append(fqns, bundle+"."+action)
		}
	}
	return config.New(parconfigmock.New(map[string]any{
		par.DefaultActionsEnabled: false,
		par.ActionsAllowlist:      fqns,
		par.TaskTimeoutSeconds:    int(timeout / time.Second),
	}))
}

type failingAction struct {
	err       error
	sensitive bool
}

func (a *failingAction) Run(context.Context, *types.Task, *privateconnection.PrivateCredentials) (interface{}, error) {
	return nil, a.err
}

func (a *failingAction) HasSensitiveErrors() bool { return a.sensitive }

func TestWorkflowTaskExecutorOmitsSensitiveErrorsFromCompletionLog(t *testing.T) {
	const (
		bundleID   = "com.datadoghq.test"
		actionName = "test"
	)
	scriptErr := errors.New("authored-script command failed with exit code 3; stderr: token=secret")
	tests := []struct {
		name      string
		action    types.Action
		wantLevel string
		wantError error
	}{
		{name: "sensitive error is replaced", action: &failingAction{err: scriptErr, sensitive: true}, wantLevel: "warn", wantError: errSensitiveErrorOmitted},
		{name: "other errors are logged", action: &failingAction{err: scriptErr}, wantLevel: "warn", wantError: scriptErr},
		{name: "success stays a success", action: &failingAction{sensitive: true}, wantLevel: "info"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			executor := &WorkflowTaskExecutor{
				registry: &privatebundles.Registry{Bundles: map[string]types.Bundle{
					bundleID: &fakeBundle{action: tc.action},
				}},
				config:        newTaskConfig(t, map[string]sets.Set[string]{bundleID: sets.New(actionName)}, 0),
				metricsClient: &statsd.NoOpClient{},
			}
			logger := &executionLogger{}
			task := newWorkflowTask("task-id", bundleID, actionName, "job-id")

			_, err := executor.RunTask(log.ContextWithLogger(context.Background(), logger), &PreparedWorkflowTask{Task: task})

			if tc.wantLevel == "warn" {
				require.ErrorContains(t, err, "token=secret", "the task result keeps the original error")
			} else {
				require.NoError(t, err)
			}
			require.NotEmpty(t, logger.entries)
			completion := logger.entries[len(logger.entries)-1]
			assert.Equal(t, tc.wantLevel, completion.level)
			if tc.wantError == nil {
				assert.NotContains(t, completion.fields, "error")
			} else {
				assert.Equal(t, tc.wantError, completion.fields["error"])
			}
		})
	}
}

type oauth2SinkAction struct {
	err error
}

func (a *oauth2SinkAction) Run(_ context.Context, task *types.Task, _ *privateconnection.PrivateCredentials) (interface{}, error) {
	if !task.CanReturnOAuth2Tokens() {
		return nil, errors.New("the runner must return OAuth2 tokens")
	}
	task.SetSealedOAuth2Tokens([]byte("sealed-tokens"))
	return "executed", a.err
}

func TestWorkflowRunnerPublishesSealedOAuth2Tokens(t *testing.T) {
	const bundleID, actionName = "com.datadoghq.http", "request"
	for _, test := range []struct {
		name          string
		actionErr     error
		failedPublish int
	}{
		{name: "success"},
		{name: "failure", actionErr: errors.New("request failed")},
		{name: "success after a failed publish", failedPublish: 2},
		{name: "failure after a failed publish", actionErr: errors.New("request failed"), failedPublish: 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			var successTokens, failureTokens []byte
			publishes := 0
			publishErr := func() error {
				publishes++
				if publishes <= test.failedPublish {
					return errors.New("connection reset")
				}
				return nil
			}
			runner := &WorkflowRunner{
				heartbeatInterval: time.Hour,
				publishRetry:      util.RetryHTTPOptions{InitialInterval: time.Millisecond, MaxInterval: time.Millisecond, MaxElapsedTime: time.Second},
				opmsClient: &testopms.FakeOpmsClient{
					PublishSuccessFn: func(_ context.Context, _ actionsclientpb.Client, _, _, _ string, _ interface{}, _ string, output *opms.SystemsOutput) error {
						successTokens = output.GetSealedOAuth2Tokens()
						return publishErr()
					},
					PublishFailureFn: func(_ context.Context, _ actionsclientpb.Client, _, _, _ string, _ aperrorpb.ActionPlatformErrorCode, _, _ string, output *opms.SystemsOutput) error {
						failureTokens = output.GetSealedOAuth2Tokens()
						return publishErr()
					},
				},
				taskExecutor: &WorkflowTaskExecutor{
					registry: &privatebundles.Registry{Bundles: map[string]types.Bundle{
						bundleID: &fakeBundle{action: &oauth2SinkAction{err: test.actionErr}},
					}},
					config:        newTaskConfig(t, map[string]sets.Set[string]{bundleID: sets.New(actionName)}, 0),
					metricsClient: &statsd.NoOpClient{},
				},
			}

			runner.handleTask(context.Background(), &PreparedWorkflowTask{Task: newWorkflowTask("task-id", bundleID, actionName, "job-id")})

			assert.Equal(t, test.failedPublish+1, publishes, "a task update with refreshed tokens is retried until it is published")
			if test.actionErr == nil {
				assert.Equal(t, []byte("sealed-tokens"), successTokens)
				assert.Empty(t, failureTokens)
			} else {
				assert.Empty(t, successTokens)
				assert.Equal(t, []byte("sealed-tokens"), failureTokens)
			}
		})
	}
}
