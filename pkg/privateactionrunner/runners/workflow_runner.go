// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

package runners

import (
	"context"
	"errors"
	"sync"
	"time"

	hostnameinterface "github.com/DataDog/datadog-agent/comp/core/hostname/hostnameinterface/def"
	ipc "github.com/DataDog/datadog-agent/comp/core/ipc/def"
	eventplatform "github.com/DataDog/datadog-agent/comp/forwarder/eventplatform/def"
	helmactions "github.com/DataDog/datadog-agent/comp/kubeactions/helmactions/def"
	kubeactions "github.com/DataDog/datadog-agent/comp/kubeactions/kubeactions/def"
	traceroute "github.com/DataDog/datadog-agent/comp/networkpath/traceroute/def"
	pcapuploader "github.com/DataDog/datadog-agent/comp/networkpcap/uploader/def"
	"github.com/DataDog/datadog-agent/pkg/config/model"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/adapters/config"
	log "github.com/DataDog/datadog-agent/pkg/privateactionrunner/adapters/logging"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/adapters/rcclient"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/libs/encryptioncontext"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/libs/runnerkey"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/observability"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/opms"
	taskverifier "github.com/DataDog/datadog-agent/pkg/privateactionrunner/task-verifier"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/types"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/util"
	"github.com/DataDog/datadog-go/v5/statsd"
)

const (
	minBackoff               = time.Second
	maxBackoff               = 3 * time.Minute
	waitBeforeRetry          = 5 * time.Minute
	maxAttempts              = 20
	defaultPollInterval      = time.Second
	defaultHeartbeatInterval = 20 * time.Second
)

// sealedTokensPublishRetry retries a task update that returns refreshed OAuth2 tokens: the runner already spent the
// previous refresh token, so losing this update forces the user to sign in again.
var sealedTokensPublishRetry = util.RetryHTTPOptions{
	InitialInterval: time.Second,
	MaxInterval:     10 * time.Second,
	MaxElapsedTime:  time.Minute,
}

type WorkflowRunner struct {
	metricsClient     statsd.ClientInterface
	pollInterval      time.Duration
	heartbeatInterval time.Duration
	publishRetry      util.RetryHTTPOptions
	opmsClient        opms.Client
	keysManager       taskverifier.KeysManager
	taskExecutor      *WorkflowTaskExecutor
	encryptionStore   *encryptioncontext.Store
	sem               chan struct{}
	shutdownChannel   chan struct{}
	wg                sync.WaitGroup
	started           bool
}

// WorkflowRunnerDeps contains the services needed by the polling workflow runner.
type WorkflowRunnerDeps struct {
	EncryptionKeyring *runnerkey.Keyring
	MetricsClient     statsd.ClientInterface
	CoreConfig        model.Reader
	RCClient          rcclient.Client
	KeysManager       taskverifier.KeysManager
	TaskVerifier      taskverifier.TaskVerifier
	OPMSClient        opms.Client
	Traceroute        traceroute.Component
	EventPlatform     eventplatform.Component
	PcapUploader      pcapuploader.Component
	Hostname          hostnameinterface.Component
	IPCClient         ipc.HTTPClient
	HelmActions       helmactions.Component
	KubeActions       kubeactions.Component
}

// NewWorkflowRunner constructs a polling runner using typed configuration.
func NewWorkflowRunner(configuration config.Config, deps WorkflowRunnerDeps) (*WorkflowRunner, error) {
	encryptionStore := encryptioncontext.NewStore()
	encryptionStore.SetRunnerKeyring(deps.EncryptionKeyring)
	taskExecutor, err := NewWorkflowTaskExecutor(configuration, WorkflowTaskExecutorDeps{
		MetricsClient:     deps.MetricsClient,
		CoreConfig:        deps.CoreConfig,
		RCClient:          deps.RCClient,
		TaskVerifier:      deps.TaskVerifier,
		Traceroute:        deps.Traceroute,
		EventPlatform:     deps.EventPlatform,
		PcapUploader:      deps.PcapUploader,
		Hostname:          deps.Hostname,
		IPCClient:         deps.IPCClient,
		EncryptionStore:   encryptionStore,
		EncryptionKeyring: deps.EncryptionKeyring,
		HelmActions:       deps.HelmActions,
		KubeActions:       deps.KubeActions,
	})
	if err != nil {
		return nil, err
	}

	return &WorkflowRunner{
		metricsClient:     deps.MetricsClient,
		pollInterval:      defaultPollInterval,
		heartbeatInterval: defaultHeartbeatInterval,
		publishRetry:      sealedTokensPublishRetry,
		opmsClient:        deps.OPMSClient,
		keysManager:       deps.KeysManager,
		taskExecutor:      taskExecutor,
		encryptionStore:   encryptionStore,
		sem:               make(chan struct{}, configuration.TaskConcurrency()),
		shutdownChannel:   make(chan struct{}),
	}, nil
}

func (n *WorkflowRunner) Start(ctx context.Context) error {
	log.FromContext(ctx).Info("Starting Workflow runner")
	if n.started {
		log.FromContext(ctx).Warn("WorkflowRunner already started")
		return nil
	}
	n.started = true
	startTime := time.Now()
	go n.encryptionStore.Start()
	n.keysManager.Start(ctx)
	go func() {
		log.FromContext(ctx).Info("Waiting for KeysManager to be ready")
		n.keysManager.WaitForReady()
		observability.ReportKeysManagerReady(n.metricsClient, log.FromContext(ctx), startTime)
		n.run(ctx)
	}()
	return nil
}

func (n *WorkflowRunner) Stop(ctx context.Context) error {
	log.FromContext(ctx).Info("Stopping Workflow runner")

	close(n.shutdownChannel)
	done := make(chan struct{})
	go func() {
		n.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		log.FromContext(ctx).Info("Workflow runner stopped gracefully.")
	case <-ctx.Done():
		log.FromContext(ctx).Warn("Workflow runner timeout reached. Forcing shutdown.")
	}

	n.encryptionStore.Stop()
	return nil
}

func (n *WorkflowRunner) run(parentCtx context.Context) {
	// taskCtx is detached from the parent and NOT cancelled when this loop
	// returns, so in-flight tasks drain gracefully on shutdown (Stop waits via n.wg).
	taskCtx := context.WithoutCancel(parentCtx)
	// pollCtx is cancelled on loop exit to abort any in-flight poll/prepare.
	pollCtx, cancelPoll := context.WithCancel(taskCtx)
	defer cancelPoll()
	logger := log.FromContext(pollCtx)
	n.wg.Add(1)
	defer n.wg.Done()

	logger.Info("Starting loop")

	breaker := util.NewCircuitBreaker(
		"wf-par-polling",
		minBackoff,
		maxBackoff,
		waitBeforeRetry,
		maxAttempts,
	)

	for {
		select {
		case <-n.shutdownChannel:
			logger.Info("Stopping loop")
			return
		default:
		}

		var task *types.Task
		var retryAfterDuration time.Duration
		breaker.Do(
			pollCtx,
			func() error {
				dequeuedTask, retryAfter, err := n.opmsClient.DequeueTask(pollCtx)
				if err != nil {
					logger.Error("failed to dequeue task", log.ErrorField(err))
					return err
				}

				task = dequeuedTask
				retryAfterDuration = retryAfter
				return nil
			},
		)

		if task == nil {
			sleepDuration := n.pollInterval
			if retryAfterDuration > 0 {
				sleepDuration = retryAfterDuration
			}
			select {
			case <-n.shutdownChannel:
				logger.Info("Stopping loop")
				return
			case <-time.After(sleepDuration):
			}
			continue
		}

		preparedTask, failureTask, err := n.taskExecutor.PrepareTask(pollCtx, task)
		if err != nil {
			n.publishFailure(taskCtx, failureTask, err)
			continue
		}

		n.sem <- struct{}{}
		n.wg.Go(func() {
			defer func() { <-n.sem }()
			n.handleTask(taskCtx, preparedTask)
		})
	}
}

func (n *WorkflowRunner) handleTask(ctx context.Context, preparedTask *PreparedWorkflowTask) {
	task := preparedTask.Task
	logger := log.FromContext(ctx).With(
		log.String(observability.TaskIDTagName, task.Data.ID),
		log.String(observability.ActionFqnTagName, task.GetFQN()),
	)
	taskCtx, taskCtxCancel := context.WithCancel(log.ContextWithLogger(ctx, logger))
	defer taskCtxCancel()

	heartbeatCtx, heartbeatCancel := context.WithCancel(ctx)
	defer heartbeatCancel()
	go n.startHeartbeat(heartbeatCtx, task, logger)

	task.EnableOAuth2TokenSink()

	output, err := n.taskExecutor.RunPrepared(taskCtx, preparedTask)

	if err == nil {
		n.publishSuccess(ctx, task, output)
	} else {
		// The error text can carry credentials, so it is only published to OPMS.
		logger.Warn("task execution failed", log.Int32("error_code", int32(util.DefaultPARError(err).ErrorCode)))
		n.publishFailure(ctx, task, err)
	}
}

func (n *WorkflowRunner) startHeartbeat(ctx context.Context, task *types.Task, logger log.Logger) {
	ticker := time.NewTicker(n.heartbeatInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			// task_id is already bound on logger's context fields (set by the caller
			// in handleTask), so it is not passed again here.
			logger.Info("Heartbeat stopped for task")
			return
		case <-ticker.C:
			err := n.opmsClient.Heartbeat(ctx, task.Data.Attributes.Client, task.Data.ID, task.GetFQN(), task.Data.Attributes.JobId)

			logger := log.FromContext(ctx).With(
				log.String(observability.TaskIDTagName, task.Data.ID),
				log.String(observability.ActionFqnTagName, task.GetFQN()),
				log.String(observability.JobIDTagName, task.Data.Attributes.JobId))

			if err != nil {
				if errors.Is(err, opms.ErrJobNotFound) {
					logger.Info("Task no longer exists remotely; stopping heartbeat")
					return
				}
				logger.Error("Failed to send heartbeat", log.ErrorField(err))
			} else {
				logger.Info("Heartbeat sent successfully")
			}
		}
	}
}

func (n *WorkflowRunner) publishFailure(ctx context.Context, task *types.Task, e error) {
	logger := log.FromContext(ctx)
	if task == nil || task.Data.Attributes == nil || task.Data.Attributes.JobId == "" {
		logger.Error("publish failure error: no job id was provided")
		return
	}
	inputError := util.DefaultPARError(e)
	err := n.publish(ctx, task, func() error {
		return n.opmsClient.PublishFailure(
			ctx,
			task.Data.Attributes.Client,
			task.Data.ID,
			task.Data.Attributes.JobId,
			task.GetFQN(),
			inputError.ErrorCode,
			inputError.Message,
			inputError.ExternalMessage,
			opms.NewSystemsOutput(task.SealedOAuth2Tokens()),
		)
	})
	if err != nil {
		logger.Error("publish failure error: unable to publish workflow task failure", log.ErrorField(err))
	}
}

func (n *WorkflowRunner) publishSuccess(ctx context.Context, task *types.Task, output interface{}) {
	logger := log.FromContext(ctx)
	if task.Data.Attributes.JobId == "" {
		logger.Error("publish success error: no job id was provided")
		return
	}
	err := n.publish(ctx, task, func() error {
		return n.opmsClient.PublishSuccess(
			ctx,
			task.Data.Attributes.Client,
			task.Data.ID,
			task.Data.Attributes.JobId,
			task.GetFQN(),
			output,
			"",
			opms.NewSystemsOutput(task.SealedOAuth2Tokens()),
		)
	})
	if err != nil {
		logger.Error("publish success error: unable to publish workflow task success", log.ErrorField(err))
	}
}

// publish sends a task update once, or with retries when it returns refreshed OAuth2 tokens.
func (n *WorkflowRunner) publish(ctx context.Context, task *types.Task, update func() error) error {
	if len(task.SealedOAuth2Tokens()) == 0 {
		return update()
	}
	_, err := util.RetryHTTPRequest(ctx, func() (struct{}, int, error) {
		err := update()
		var httpErr *opms.HTTPError
		if errors.As(err, &httpErr) {
			return struct{}{}, httpErr.StatusCode, err
		}
		return struct{}{}, 0, err
	}, n.publishRetry)
	if err != nil {
		log.FromContext(ctx).Error("Dropped the refreshed OAuth2 tokens of the task: the connection must be signed in again", log.ErrorField(err))
	}
	return err
}
