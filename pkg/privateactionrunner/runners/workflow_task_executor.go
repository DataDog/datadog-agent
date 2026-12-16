// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

package runners

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"time"

	hostnameinterface "github.com/DataDog/datadog-agent/comp/core/hostname/hostnameinterface/def"
	ipc "github.com/DataDog/datadog-agent/comp/core/ipc/def"
	eventplatform "github.com/DataDog/datadog-agent/comp/forwarder/eventplatform/def"
	helmactions "github.com/DataDog/datadog-agent/comp/kubeactions/helmactions/def"
	kubeactions "github.com/DataDog/datadog-agent/comp/kubeactions/kubeactions/def"
	traceroute "github.com/DataDog/datadog-agent/comp/networkpath/traceroute/def"
	pcapuploader "github.com/DataDog/datadog-agent/comp/networkpcap/uploader/def"
	"github.com/DataDog/datadog-agent/pkg/config/model"
	"github.com/DataDog/datadog-agent/pkg/fleet/installer/telemetry"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/adapters/actions"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/adapters/config"
	log "github.com/DataDog/datadog-agent/pkg/privateactionrunner/adapters/logging"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/adapters/rcclient"
	privatebundles "github.com/DataDog/datadog-agent/pkg/privateactionrunner/bundles"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/credentials/resolver"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/libs/encryptioncontext"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/libs/privateconnection"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/libs/runnerkey"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/observability"
	taskverifier "github.com/DataDog/datadog-agent/pkg/privateactionrunner/task-verifier"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/types"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/util"
	aperrorpb "github.com/DataDog/datadog-agent/pkg/proto/pbgo/privateactionrunner/errorcode"
	httputils "github.com/DataDog/datadog-agent/pkg/util/http"
	"github.com/DataDog/datadog-go/v5/statsd"
)

type PreparedWorkflowTask struct {
	Task       *types.Task
	Credential *privateconnection.PrivateCredentials
}

type WorkflowTaskExecutor struct {
	registry      *privatebundles.Registry
	config        config.Config
	metricsClient statsd.ClientInterface
	taskVerifier  taskverifier.TaskVerifier
	resolver      resolver.PrivateCredentialResolver
	ledger        *taskLedger
}

// WorkflowTaskExecutorDeps contains the services needed to prepare and run tasks.
type WorkflowTaskExecutorDeps struct {
	EncryptionKeyring *runnerkey.Keyring
	MetricsClient     statsd.ClientInterface
	CoreConfig        model.Reader
	RCClient          rcclient.Client
	TaskVerifier      taskverifier.TaskVerifier
	Traceroute        traceroute.Component
	EventPlatform     eventplatform.Component
	PcapUploader      pcapuploader.Component
	Hostname          hostnameinterface.Component
	IPCClient         ipc.HTTPClient
	EncryptionStore   *encryptioncontext.Store
	HelmActions       helmactions.Component
	KubeActions       kubeactions.Component
}

// NewWorkflowTaskExecutor constructs a task executor using typed configuration.
func NewWorkflowTaskExecutor(configuration config.Config, deps WorkflowTaskExecutorDeps) (*WorkflowTaskExecutor, error) {
	credentialResolver, err := resolver.NewPrivateCredentialResolver(deps.CoreConfig, deps.EncryptionKeyring)
	if err != nil {
		return nil, err
	}

	registry, err := privatebundles.NewRegistry(configuration, privatebundles.RegistryDeps{
		HTTPClient:      &http.Client{Transport: httputils.CreateHTTPTransport(deps.CoreConfig)},
		RCClient:        deps.RCClient,
		Traceroute:      deps.Traceroute,
		EventPlatform:   deps.EventPlatform,
		PcapUploader:    deps.PcapUploader,
		Hostname:        deps.Hostname,
		IPCClient:       deps.IPCClient,
		EncryptionStore: deps.EncryptionStore,
		HelmActions:     deps.HelmActions,
		KubeActions:     deps.KubeActions,
	})
	if err != nil {
		return nil, fmt.Errorf("could not create private action bundle registry: %w", err)
	}

	ledgerDir := ""
	if runPath := deps.CoreConfig.GetString("run_path"); runPath != "" {
		ledgerDir = filepath.Join(runPath, "private-action-runner", "accepted-tasks")
	}

	return &WorkflowTaskExecutor{
		registry:      registry,
		config:        configuration,
		metricsClient: deps.MetricsClient,
		taskVerifier:  deps.TaskVerifier,
		resolver:      credentialResolver,
		ledger:        newTaskLedger(ledgerDir, time.Now),
	}, nil
}

func (e *WorkflowTaskExecutor) PrepareTask(
	ctx context.Context,
	task *types.Task,
) (*PreparedWorkflowTask, *types.Task, error) {
	logger := log.FromContext(ctx)

	if err := task.Validate(); err != nil {
		logger.Error("could not validate workflow task", log.ErrorField(err))
		return nil, task, err
	}
	unwrappedTask, err := e.taskVerifier.UnwrapTask(task)
	if err != nil {
		logger.Error("could not verify workflow task", log.ErrorField(err))
		return nil, task, err
	}
	logger.Info("task verified successfully", log.String(observability.TaskIDTagName, unwrappedTask.Data.ID))
	// The privileged helper independently verifies the original envelope. Keep
	// it attached after successful PAR verification; never reconstruct signed
	// bytes from the decoded task.
	unwrappedTask.Data.Attributes.SignedEnvelope = task.Data.Attributes.SignedEnvelope

	// JobId is generated on dequeue so its not part of the signature, it will be checked by the backend when publishing the result
	unwrappedTask.Data.Attributes.JobId = task.Data.Attributes.JobId
	// TraceId/SpanId are dequeue-time observability metadata, not part of the signed task
	unwrappedTask.Data.Attributes.TraceId = task.Data.Attributes.TraceId
	unwrappedTask.Data.Attributes.SpanId = task.Data.Attributes.SpanId

	// Reject unknown or disabled actions before exposing any credentials.
	if _, err := e.getAllowedAction(unwrappedTask); err != nil {
		return nil, unwrappedTask, err
	}
	credential, err := e.resolver.ResolveCredentials(ctx, unwrappedTask)
	if err != nil {
		logger.Error("could not resolve connection", log.String(observability.TaskIDTagName, unwrappedTask.Data.ID), log.ErrorField(err))
		return nil, unwrappedTask, err
	}

	// Record the task last so that a task refused by an earlier check can still be accepted later.
	if err := e.ledger.accept(unwrappedTask.Data.ID, unwrappedTask.Data.Attributes.ExpirationTime); err != nil {
		logger.Error("could not accept workflow task", log.String(observability.TaskIDTagName, unwrappedTask.Data.ID), log.ErrorField(err))
		return nil, unwrappedTask, err
	}

	return &PreparedWorkflowTask{
		Task:       unwrappedTask,
		Credential: credential,
	}, nil, nil
}

// RunPrepared runs a prepared task under its effective per-task timeout. It is the single
// run+timeout seam shared by the OPMS loop and the executor gRPC handler.
func (e *WorkflowTaskExecutor) RunPrepared(
	ctx context.Context,
	preparedTask *PreparedWorkflowTask,
) (interface{}, error) {
	logger := log.FromContext(ctx)
	action, err := e.getAllowedAction(preparedTask.Task)
	if err != nil {
		return nil, err
	}
	timeout := e.config.TaskTimeout()
	if action, ok := action.(types.WithCustomTimeout); ok {
		if actionTimeout := action.CustomTimeoutSeconds(); actionTimeout > 0 {
			timeout = time.Duration(actionTimeout) * time.Second
		}
	}
	if ceiling := e.config.MaxTaskTimeout(); ceiling <= 0 {
		timeout = 0
	} else if timeout <= 0 || ceiling < timeout {
		timeout = ceiling
	}

	timeoutCtx, timeoutCancel := util.CreateTimeoutContext(ctx, timeout)
	defer timeoutCancel()

	output, err := e.RunTask(timeoutCtx, preparedTask)
	deadline, hasDeadline := timeoutCtx.Deadline()
	parentDeadline, hasParentDeadline := ctx.Deadline()
	// Attribute the timeout to this executor only when it supplied the effective deadline.
	if hasDeadline && (!hasParentDeadline || deadline.Before(parentDeadline)) {
		if isTimeout, timeoutErr := util.HandleTimeoutError(timeoutCtx, err, timeout, logger); isTimeout {
			return nil, timeoutErr
		}
	}
	return output, err
}

func (e *WorkflowTaskExecutor) RunTask(
	ctx context.Context,
	preparedTask *PreparedWorkflowTask,
) (output interface{}, err error) {
	task := preparedTask.Task
	fqn := task.GetFQN()
	action, err := e.getAllowedAction(task)
	if err != nil {
		return nil, err
	}

	logger := log.FromContext(ctx)

	ctx = telemetry.WithService(ctx, observability.ParService)
	span, ctx := telemetry.StartSpanFromUint64IDs(ctx, observability.ActionRunOperation, task.Data.Attributes.TraceId, task.Data.Attributes.SpanId)
	span.SetResourceName(fqn)
	span.SetTag("task_id", task.Data.ID)
	defer func() { span.Finish(err) }()

	startTime := observability.ReportExecutionStart(e.metricsClient, task.Data.Attributes.Client, fqn, task.Data.ID, logger)
	output, err = action.Run(ctx, task, preparedTask.Credential)
	observability.ReportExecutionCompleted(e.metricsClient, task.Data.Attributes.Client, fqn, task.Data.ID, startTime, loggableError(action, err), logger)

	if err != nil {
		return nil, util.DefaultActionError(err)
	}

	return output, nil
}

var errSensitiveErrorOmitted = errors.New("error omitted from the log because it may contain sensitive data")

// loggableError returns the error to write to the Agent log, replacing errors of
// actions that report sensitive errors. It never turns a failure into a success.
func loggableError(action types.Action, err error) error {
	if err == nil {
		return nil
	}
	if sensitive, ok := action.(types.WithSensitiveErrors); ok && sensitive.HasSensitiveErrors() {
		return errSensitiveErrorOmitted
	}
	return err
}

// getAllowedAction is shared by preparation and execution so both apply the
// same dispatch and authorization rules.
func (e *WorkflowTaskExecutor) getAllowedAction(task *types.Task) (types.Action, error) {
	fqn := task.GetFQN()
	bundleName, actionName := actions.SplitFQN(fqn)
	executionFQN := task.GetExecutionFQN()
	executionBundle, executionAction := actions.SplitFQN(executionFQN)
	bundle := e.registry.GetBundle(executionBundle)
	if bundle == nil {
		return nil, util.NewPARError(
			aperrorpb.ActionPlatformErrorCode_INTERNAL_ERROR,
			fmt.Errorf("could not find bundle for %s", executionBundle),
		)
	}
	action := bundle.GetAction(executionAction)
	if action == nil {
		return nil, util.NewPARError(
			aperrorpb.ActionPlatformErrorCode_INTERNAL_ERROR,
			fmt.Errorf("could not find action for %s", executionAction),
		)
	}
	if !e.config.IsActionAllowed(bundleName, actionName) {
		return nil, util.DefaultActionError(fmt.Errorf(
			"action %s is not allowlisted in the private action runner config. Update the agent config `actionsAllowlist` or the environment variable `DD_PRIVATE_ACTION_RUNNER_ACTIONS_ALLOWLIST`",
			fqn,
		))
	}

	return action, nil
}
