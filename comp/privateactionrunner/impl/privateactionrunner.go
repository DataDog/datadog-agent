// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

// Package privateactionrunnerimpl implements the privateactionrunner component interface
package privateactionrunnerimpl

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/DataDog/datadog-agent/comp/core/config"
	delegatedauth "github.com/DataDog/datadog-agent/comp/core/delegatedauth/def"
	"github.com/DataDog/datadog-agent/comp/core/hostname"
	hostnameinterface "github.com/DataDog/datadog-agent/comp/core/hostname/hostnameinterface/def"
	ipc "github.com/DataDog/datadog-agent/comp/core/ipc/def"
	log "github.com/DataDog/datadog-agent/comp/core/log/def"
	tagger "github.com/DataDog/datadog-agent/comp/core/tagger/def"
	compdef "github.com/DataDog/datadog-agent/comp/def"
	statsdcomp "github.com/DataDog/datadog-agent/comp/dogstatsd/statsd/def"
	eventplatform "github.com/DataDog/datadog-agent/comp/forwarder/eventplatform/def"
	helmactions "github.com/DataDog/datadog-agent/comp/kubeactions/helmactions/def"
	kubeactions "github.com/DataDog/datadog-agent/comp/kubeactions/kubeactions/def"
	traceroute "github.com/DataDog/datadog-agent/comp/networkpath/traceroute/def"
	pcapuploader "github.com/DataDog/datadog-agent/comp/networkpcap/uploader/def"
	privateactionrunner "github.com/DataDog/datadog-agent/comp/privateactionrunner/def"
	rcclient "github.com/DataDog/datadog-agent/comp/remote-config/rcclient/def"
	"github.com/DataDog/datadog-agent/pkg/config/model"
	configutils "github.com/DataDog/datadog-agent/pkg/config/utils"
	"github.com/DataDog/datadog-agent/pkg/fleet/installer/telemetry"
	par "github.com/DataDog/datadog-agent/pkg/privateactionrunner"
	parconfig "github.com/DataDog/datadog-agent/pkg/privateactionrunner/adapters/config"
	parconstants "github.com/DataDog/datadog-agent/pkg/privateactionrunner/adapters/constants"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/adapters/modes"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/adapters/parversion"
	pkgrcclient "github.com/DataDog/datadog-agent/pkg/privateactionrunner/adapters/rcclient"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/autoconnections"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/deployment"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/enrollment"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/executor"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/libs/encryptioncontext"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/libs/runnerkey"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/observability"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/opms"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/runners"
	taskverifier "github.com/DataDog/datadog-agent/pkg/privateactionrunner/task-verifier"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/util"
	executorpb "github.com/DataDog/datadog-agent/pkg/proto/pbgo/privateactionrunner/executor"
	"github.com/DataDog/datadog-agent/pkg/util/flavor"
	httputils "github.com/DataDog/datadog-agent/pkg/util/http"
	"github.com/DataDog/datadog-agent/pkg/version"
	statsdclient "github.com/DataDog/datadog-go/v5/statsd"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
)

const (
	maxStartupWaitTimeout = 15 * time.Second
)

// isEnabled checks if the private action runner is enabled in the configuration
func isEnabled(cfg config.Component) bool {
	return cfg.GetBool(par.Enabled)
}

// Requires defines the dependencies for the privateactionrunner component
type Requires struct {
	Config        config.Component
	DelegatedAuth delegatedauth.Component
	Log           log.Component
	Lifecycle     compdef.Lifecycle
	Shutdowner    compdef.Shutdowner
	RcClient      rcclient.Component
	KeysManager   taskverifier.KeysManager
	Hostname      hostname.Component
	Tagger        tagger.Component
	Traceroute    traceroute.Component
	EventPlatform eventplatform.Component
	PcapUploader  pcapuploader.Component
	IPC           ipc.Component
	Statsd        statsdcomp.Component
}

// Provides defines the output of the privateactionrunner component
type Provides struct {
	Comp privateactionrunner.Component
}

type PrivateActionRunner struct {
	coreConfig     model.ReaderWriter
	delegatedAuth  delegatedauth.Component
	hostnameGetter hostnameinterface.Component
	rcClient       pkgrcclient.Client
	logger         log.Component
	tagger         tagger.Component
	traceroute     traceroute.Component
	eventPlatform  eventplatform.Component
	pcapUploader   pcapuploader.Component
	ipc            ipc.Component
	// metricsClient is the resolved metrics sink: a DogStatsD client built from
	// config (standalone runner) or an in-process adapter (Cluster Agent).
	metricsClient     statsdclient.ClientInterface
	ownsMetricsClient bool
	ha                helmactions.Component
	ka                kubeactions.Component
	identityStorage   enrollment.IdentityStorage

	workflowRunner *runners.WorkflowRunner
	commonRunner   *runners.CommonRunner

	executorServer  *executor.Server
	encryptionStore *encryptioncontext.Store
	executorDone    chan struct{}
	shutdowner      compdef.Shutdowner

	telemetry   *telemetry.Telemetry
	keysManager taskverifier.KeysManager

	started     bool
	startOnce   sync.Once
	startChan   chan struct{}
	cancelStart context.CancelFunc
}

// NewComponent creates a new privateactionrunner component
func NewComponent(reqs Requires) (Provides, error) {
	ctx := context.Background()
	if !isEnabled(reqs.Config) {
		reqs.Log.Info("private-action-runner is not enabled. Set private_action_runner.enabled: true in your datadog.yaml file or set the environment variable DD_PRIVATE_ACTION_RUNNER_ENABLED=true.")
		reqs.Log.Flush()
		return Provides{}, privateactionrunner.ErrNotEnabled
	}
	mode, err := deployment.Resolve(reqs.Config)
	if err != nil {
		if errors.Is(err, deployment.ErrFIPSUnsupported) {
			reqs.Log.Error("private-action-runner is enabled but not supported in FIPS mode; it will not start. Set private_action_runner.enabled: false to disable this message.")
			reqs.Log.Flush()
		}
		return Provides{}, err
	}
	if mode == deployment.Split {
		reqs.Log.Info("Split deployment is enabled; the monolithic PAR is standing down")
		reqs.Log.Flush()
		return Provides{}, privateactionrunner.ErrSplitDeployment
	}
	if deployment.Requested(reqs.Config) {
		reqs.Log.Warn("Split deployment is not supported in this environment; continuing with the monolithic PAR")
	}

	// The standalone runner sends metrics over a DogStatsD socket/UDP, built from
	// the Agent's configured endpoint (it runs alongside a node Agent listener).
	metricsClient, err := parconfig.NewMetricsClient(reqs.Config, reqs.Statsd)
	if err != nil {
		reqs.Log.Errorf("Private action runner metrics disabled: %v", err)
	}
	// The standalone/executor runner has no kubeactions provider (it is
	// cluster-agent-only, wired via the cluster-agent start command), so pass nil.
	runner, err := NewPrivateActionRunner(ctx, reqs.Config, reqs.DelegatedAuth, reqs.Hostname, pkgrcclient.NewAdapter(reqs.RcClient), reqs.Log, reqs.Tagger, reqs.Traceroute, reqs.EventPlatform, reqs.PcapUploader, reqs.IPC, metricsClient, nil, nil, enrollment.NewIdentityStorage(reqs.Config, nil))
	if err != nil {
		return Provides{}, err
	}
	taskverifier.SetProofProvider(reqs.KeysManager, runner.rcClient)
	runner.keysManager = reqs.KeysManager
	runner.ownsMetricsClient = true
	runner.shutdowner = reqs.Shutdowner
	reqs.Lifecycle.Append(compdef.Hook{
		OnStart: runner.Start,
		OnStop:  runner.Stop,
	})
	return Provides{Comp: runner}, nil
}

// NewExecutorComponent creates a privateactionrunner component in on-demand executor mode.
func NewExecutorComponent(reqs Requires) (Provides, error) {
	ctx := context.Background()

	metricsClient, err := parconfig.NewMetricsClient(reqs.Config, reqs.Statsd)
	if err != nil {
		reqs.Log.Errorf("Private action runner metrics disabled: %v", err)
	}
	// The standalone/executor runner has no kubeactions provider (it is
	// cluster-agent-only, wired via the cluster-agent start command), so pass nil.
	runner, err := NewPrivateActionRunner(ctx, reqs.Config, reqs.DelegatedAuth, reqs.Hostname, pkgrcclient.NewAdapter(reqs.RcClient), reqs.Log, reqs.Tagger, reqs.Traceroute, reqs.EventPlatform, reqs.PcapUploader, reqs.IPC, metricsClient, nil, nil, enrollment.NewIdentityStorage(reqs.Config, nil))
	if err != nil {
		return Provides{}, err
	}
	taskverifier.SetProofProvider(reqs.KeysManager, runner.rcClient)
	runner.keysManager = reqs.KeysManager
	runner.ownsMetricsClient = true
	runner.shutdowner = reqs.Shutdowner
	reqs.Lifecycle.Append(compdef.Hook{
		OnStart: runner.StartExecutor,
		OnStop:  runner.StopExecutor,
	})
	return Provides{Comp: runner}, nil
}

func NewPrivateActionRunner(
	_ context.Context,
	coreConfig model.ReaderWriter,
	delegatedAuth delegatedauth.Component,
	hostnameGetter hostnameinterface.Component,
	rcClient pkgrcclient.Client,
	logger log.Component,
	taggerComp tagger.Component,
	tracerouteComp traceroute.Component,
	eventPlatform eventplatform.Component,
	pcapUploader pcapuploader.Component,
	ipcComp ipc.Component,
	metricsClient statsdclient.ClientInterface,
	ha helmactions.Component,
	ka kubeactions.Component,
	identityStorage enrollment.IdentityStorage,
) (*PrivateActionRunner, error) {
	if metricsClient == nil {
		metricsClient = &statsdclient.NoOpClient{}
	}
	return &PrivateActionRunner{
		coreConfig:      coreConfig,
		delegatedAuth:   delegatedAuth,
		hostnameGetter:  hostnameGetter,
		rcClient:        rcClient,
		logger:          logger,
		tagger:          taggerComp,
		traceroute:      tracerouteComp,
		eventPlatform:   eventPlatform,
		pcapUploader:    pcapUploader,
		ipc:             ipcComp,
		metricsClient:   metricsClient,
		startChan:       make(chan struct{}),
		ha:              ha,
		ka:              ka,
		identityStorage: identityStorage,
	}, nil
}

func (p *PrivateActionRunner) getRunnerIdentity(ctx context.Context) (*runnerIdentity, error) {
	if err := parconfig.Validate(p.coreConfig); err != nil {
		return nil, err
	}
	agentIdentifier, err := enrollment.GetAgentIdentifier(ctx, p.hostnameGetter)
	if err != nil {
		return nil, fmt.Errorf("failed to get agent identifier: %w", err)
	}

	persistedIdentity, err := p.identityStorage.Load(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get identity: %w", err)
	}
	// Replace a saved runner when its enrollment does not match the configured WIF org/site,
	// leaving the old identity file untouched until enrollment succeeds.
	// Shared-Secret Cluster Agents coordinate replacement while loading the identity.
	if p.wifEnrollmentEnabled() && p.coreConfig.GetBool(par.SelfEnroll) &&
		(flavor.GetFlavor() != flavor.ClusterAgent || !p.coreConfig.GetBool(par.IdentityUseK8sSecret)) &&
		persistedIdentity != nil && !persistedIdentity.MatchesWIFConfig(p.coreConfig) {
		persistedIdentity = nil
	}
	if persistedIdentity != nil && !persistedIdentity.MatchesPAROverrides(p.coreConfig) {
		persistedIdentity = nil
	}
	if enrollment.ShouldReenroll(agentIdentifier, persistedIdentity, par.EnrollmentAPIKey(p.coreConfig)) {
		persistedIdentity = nil
	}
	// Only identities the runner stores itself carry an encryption key: one set in
	// config has nowhere to keep it.
	ownsIdentity := persistedIdentity != nil
	var storedEncryptionKey string
	if persistedIdentity != nil {
		p.coreConfig.Set(par.PrivateKey, persistedIdentity.PrivateKey, model.SourceAgentRuntime)
		p.coreConfig.Set(par.URN, persistedIdentity.URN, model.SourceAgentRuntime)
		storedEncryptionKey = persistedIdentity.EncryptionPrivateKey
	}

	identity, err := readRunnerIdentity(p.coreConfig)
	if err != nil {
		return nil, err
	}

	canSelfEnroll := p.coreConfig.GetBool(par.SelfEnroll)
	if identity.incomplete() && canSelfEnroll {
		p.logger.Info("Identity not found and self-enrollment enabled. Self-enrolling private action runner")
		enrolledIdentity, err := p.performSelfEnrollment(ctx, identity, agentIdentifier)
		if err != nil {
			return nil, fmt.Errorf("self-enrollment failed: %w", err)
		}
		p.coreConfig.Set(par.PrivateKey, enrolledIdentity.privateKey, model.SourceAgentRuntime)
		p.coreConfig.Set(par.URN, enrolledIdentity.urn, model.SourceAgentRuntime)
		identity = enrolledIdentity
		ownsIdentity = true
	} else if identity.incomplete() {
		return nil, errors.New("identity not found and self-enrollment disabled. Please provide a valid URN and private key")
	}
	if ownsIdentity && identity.encryptionKeyring == nil {
		p.setupEncryptionKeyring(ctx, identity, storedEncryptionKey)
	}
	return identity, nil
}

func (p *PrivateActionRunner) Start(ctx context.Context) error {
	var err error
	p.started = true
	p.startOnce.Do(func() {
		defer close(p.startChan)
		err = p.start(ctx)
	})
	return err
}

func (p *PrivateActionRunner) StartAsync(ctx context.Context) <-chan error {
	errChan := make(chan error, 1)
	go func() {
		errChan <- p.Start(ctx)
		close(errChan)
	}()
	return errChan
}

// StartExecutor starts the on-demand executor gRPC server. Idempotent via startOnce.
func (p *PrivateActionRunner) StartExecutor(ctx context.Context) error {
	var err error
	p.started = true
	p.startOnce.Do(func() {
		defer close(p.startChan)
		err = p.startExecutor(ctx)
	})
	return err
}

func (p *PrivateActionRunner) startExecutor(ctx context.Context) error {
	// Detached from ctx's deadline: the server must run until Stop(), not until the fx start timeout.
	runCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	p.cancelStart = cancel
	defer p.logger.Flush()

	runCtx, identity, err := p.configureExecutor(ctx, runCtx)
	if err != nil {
		cancel()
		return err
	}
	snapshot, err := p.controlPlaneConfig(identity)
	if err != nil {
		cancel()
		return err
	}
	tlsConfig := p.ipc.GetTLSServerConfig().Clone()
	if len(tlsConfig.Certificates) == 0 || len(tlsConfig.Certificates[0].Certificate) == 0 {
		cancel()
		return errors.New("shared IPC certificate is missing")
	}
	p.executorServer.SetControlPlaneConfig(snapshot, tlsConfig.Certificates[0].Certificate[0])

	socketPath := p.coreConfig.GetString(par.ExecutorSocketPath)
	lis, err := executor.Listen(socketPath)
	if err != nil {
		cancel()
		return fmt.Errorf("failed to listen on executor socket %q: %w", socketPath, err)
	}
	p.logger.Info("Private action runner executor listening on " + socketPath)

	p.executorDone = make(chan struct{})
	drainTimeout := executorDrainTimeout(os.Getenv(parconstants.InternalDrainTimeoutSecondsEnvVar))
	idleTimeout := executorIdleTimeout(p.coreConfig.GetInt(par.IdleTimeoutSeconds))
	if identity == nil {
		idleTimeout = time.Minute
	}
	serveOpts := executor.ServeOptions{
		DrainTimeout: drainTimeout,
		IdleTimeout:  idleTimeout,
		OnIdleTimeout: func() {
			p.logger.Info("Private action runner executor idle timeout elapsed; shutting down")
			if err := p.shutdowner.Shutdown(); err != nil {
				p.logger.Errorf("Private action runner executor failed to initiate shutdown: %v", err)
			}
		},
	}
	// mTLS via the agent IPC cert: only a client with a CA-signed cert can dispatch.
	tlsConfig.ClientAuth = tls.RequireAndVerifyClientCert
	creds := grpc.Creds(credentials.NewTLS(tlsConfig))

	// The executor has its own span buffer; start its sender only after setup succeeds.
	if identity != nil {
		p.startTelemetry()
	}

	go func() {
		defer close(p.executorDone)
		if serveErr := executor.Serve(runCtx, lis, p.executorServer, serveOpts, creds); serveErr != nil {
			p.logger.Errorf("Private action runner executor server stopped with error: %v", serveErr)
		}
	}()
	return nil
}

// configureExecutor resolves identity and returns the context tagged for logging.
// Disabled mode serves only the configuration/health RPCs, without enrollment or actions.
func (p *PrivateActionRunner) configureExecutor(ctx, runCtx context.Context) (context.Context, *runnerIdentity, error) {
	if !p.coreConfig.GetBool(par.Enabled) || !deployment.Requested(p.coreConfig) {
		p.executorServer = executor.NewServer(nil, parversion.RunnerVersion)
		return runCtx, nil, nil
	}
	if err := deployment.EnsureSupported(p.coreConfig); err != nil {
		return runCtx, nil, err
	}
	identity, err := p.getRunnerIdentity(ctx)
	if errors.Is(err, opms.ErrEnrollmentRejected) {
		p.logger.Warnf("Private Action Runner enrollment rejected: %v", err)
		p.executorServer = executor.NewServer(nil, parversion.RunnerVersion)
		return runCtx, nil, nil
	}
	if err != nil {
		return runCtx, nil, err
	}
	cfg := parconfig.New(p.coreConfig)
	commonTags := observability.CommonTags{
		RunnerId:      identity.runnerID,
		RunnerVersion: version.AgentVersion,
		Modes:         []modes.Mode{modes.ModePull},
	}
	runCtx = observability.AddCommonTagsToLogs(runCtx, commonTags)
	metricsClient := observability.NewTaggedMetricsClient(p.metricsClient, commonTags.AsMetricTags())
	p.logger.Info("Private action runner executor starting")
	p.logger.Info("==> Version : " + parversion.RunnerVersion)
	p.logger.Info("==> URN : " + identity.urn)
	keysManager := p.getKeysManager()
	taskVerifier := taskverifier.NewTaskVerifier(keysManager, identity.orgID, identity.runnerID)
	p.encryptionStore = encryptioncontext.NewStore()
	p.encryptionStore.SetRunnerKeyring(identity.encryptionKeyring)
	p.registerEncryptionKey(runCtx, identity)
	taskExecutor, err := runners.NewWorkflowTaskExecutor(cfg, runners.WorkflowTaskExecutorDeps{
		EncryptionKeyring: identity.encryptionKeyring,
		MetricsClient:     metricsClient,
		CoreConfig:        p.coreConfig,
		RCClient:          p.rcClient,
		TaskVerifier:      taskVerifier,
		Traceroute:        p.traceroute,
		EventPlatform:     p.eventPlatform,
		PcapUploader:      p.pcapUploader,
		Hostname:          p.hostnameGetter,
		IPCClient:         p.ipc.GetClient(),
		EncryptionStore:   p.encryptionStore,
		HelmActions:       p.ha,
		KubeActions:       p.ka,
	})
	if err != nil {
		return runCtx, nil, err
	}
	p.executorServer = executor.NewServer(taskExecutor, parversion.RunnerVersion)
	go p.encryptionStore.Start()
	keysManager.Start(runCtx)
	go func() {
		keysManager.WaitForReady()
		p.executorServer.SetReady(true)
		p.logger.Info("Private action runner executor ready to accept actions")
	}()
	return runCtx, identity, nil
}

func (p *PrivateActionRunner) getKeysManager() taskverifier.KeysManager {
	if p.keysManager == nil {
		p.keysManager = taskverifier.NewKeyManager(p.rcClient)
	}
	return p.keysManager
}

// parControlDrainTimeout matches par-control's drain timeout.
const parControlDrainTimeout = 60 * time.Second

// executorDrainMargin keeps the executor up after par-control's drain, so that par-control
// reports the remaining actions as interrupted before the executor cancels them.
const executorDrainMargin = 5 * time.Second

// executorDrainTimeout returns par-control's drain timeout plus executorDrainMargin.
// overrideSeconds lowers par-control's drain timeout, parsed like par-control does.
func executorDrainTimeout(overrideSeconds string) time.Duration {
	drain := parControlDrainTimeout
	if overrideSeconds != "" {
		secs, err := strconv.ParseUint(strings.TrimSpace(overrideSeconds), 10, 64)
		if err == nil && secs > 0 && secs <= uint64(parControlDrainTimeout/time.Second) {
			drain = time.Duration(secs) * time.Second
		}
	}
	return drain + executorDrainMargin
}

func executorIdleTimeout(idleSeconds int) time.Duration {
	if idleSeconds <= 0 {
		return 0
	}
	return time.Duration(idleSeconds) * time.Second
}

// StopExecutor gracefully stops the executor gRPC server and releases resources.
func (p *PrivateActionRunner) StopExecutor(ctx context.Context) error {
	if !p.started {
		return nil // Never started, nothing to stop
	}

	p.cancelStart()
	waitCtx, cancelWaitCtx := context.WithTimeout(ctx, maxStartupWaitTimeout)
	defer cancelWaitCtx()
	if err := p.waitForStartup(waitCtx); err != nil {
		p.logger.Warn("PAR executor startup did not complete in time, forcing cleanup")
	}

	if p.executorDone != nil {
		select {
		case <-p.executorDone:
			p.logger.Info("Private action runner executor stopped gracefully")
		case <-ctx.Done():
			p.logger.Warn("Private action runner executor did not stop in time")
		}
	}

	// Flush completed spans after draining, or best-effort if the stop deadline expired.
	// Actions still running after the deadline may finish after the sender stops.
	p.stopTelemetry()

	var stopErr error
	if p.encryptionStore != nil {
		p.encryptionStore.Stop()
	}
	if p.ownsMetricsClient && p.metricsClient != nil {
		if err := p.metricsClient.Flush(); err != nil {
			stopErr = errors.Join(stopErr, fmt.Errorf("failed to flush metrics client: %w", err))
		}
		if err := p.metricsClient.Close(); err != nil {
			stopErr = errors.Join(stopErr, fmt.Errorf("failed to close metrics client: %w", err))
		}
	}
	return stopErr
}

func (p *PrivateActionRunner) start(ctx context.Context) (err error) {
	// Keep the parent context's deadline for the startup phase (config, enrollment, etc.)
	// but allow Stop() to cancel as well. runCtx outlives startup for background work
	// that must run until Stop(), not until the fx start timeout.
	runCtx, cancelRun := context.WithCancel(context.WithoutCancel(ctx))
	ctx, cancelStartup := context.WithCancel(ctx)
	p.cancelStart = func() {
		cancelStartup()
		cancelRun()
	}
	defer func() {
		if err != nil {
			cancelRun()
		}
	}()
	defer p.logger.Flush()
	identity, err := p.getRunnerIdentity(ctx)
	if errors.Is(err, opms.ErrEnrollmentRejected) {
		p.logger.Warnf("Private Action Runner enrollment rejected: %v", err)
		if p.shutdowner != nil {
			go func() {
				if stopErr := p.shutdowner.Shutdown(); stopErr != nil {
					p.logger.Errorf("Failed to stop Private Action Runner: %v", stopErr)
				}
			}()
		}
		return nil
	}
	if err != nil {
		p.logger.Errorf("Private action runner failed to start: %v", err)
		return err
	}
	cfg := parconfig.New(p.coreConfig)
	commonTags := observability.CommonTags{
		RunnerId:      identity.runnerID,
		RunnerVersion: version.AgentVersion,
		Modes:         []modes.Mode{modes.ModePull},
	}
	ctx = observability.AddCommonTagsToLogs(ctx, commonTags)
	runCtx = observability.AddCommonTagsToLogs(runCtx, commonTags)
	// Stamp runner identity (runner_id, runner_version, modes) on every PAR metric so
	// executions are attributable to the runner that produced them. Done here because
	// runner_id is only finalized after enrollment.
	metricsClient := observability.NewTaggedMetricsClient(p.metricsClient, commonTags.AsMetricTags())

	p.startTelemetry()

	p.logger.Info("Private action runner starting")
	p.logger.Info("==> Version : " + parversion.RunnerVersion)
	p.logger.Info("==> Site : " + cfg.Site())
	apiBaseURL, err := cfg.APIBaseURL()
	if err != nil {
		return err
	}
	if endpoint, err := url.Parse(apiBaseURL); err == nil {
		p.logger.Info("==> API Host : " + endpoint.Host)
	}
	p.logger.Info("==> URN : " + identity.urn)

	keysManager := p.getKeysManager()
	taskVerifier := taskverifier.NewTaskVerifier(keysManager, identity.orgID, identity.runnerID)
	opmsClient := opms.NewClient(p.coreConfig, cfg, identity.orgID, identity.runnerID, identity.privateKey)

	p.registerEncryptionKey(runCtx, identity)
	p.workflowRunner, err = runners.NewWorkflowRunner(cfg, runners.WorkflowRunnerDeps{
		EncryptionKeyring: identity.encryptionKeyring,
		MetricsClient:     metricsClient,
		CoreConfig:        p.coreConfig,
		RCClient:          p.rcClient,
		KeysManager:       keysManager,
		TaskVerifier:      taskVerifier,
		OPMSClient:        opmsClient,
		Traceroute:        p.traceroute,
		EventPlatform:     p.eventPlatform,
		PcapUploader:      p.pcapUploader,
		Hostname:          p.hostnameGetter,
		IPCClient:         p.ipc.GetClient(),
		HelmActions:       p.ha,
		KubeActions:       p.ka,
	})
	if err != nil {
		return err
	}
	p.commonRunner = runners.NewCommonRunner(opmsClient, metricsClient)
	err = p.workflowRunner.Start(ctx)
	if err != nil {
		return err
	}
	return p.commonRunner.Start(ctx)
}

func (p *PrivateActionRunner) Stop(ctx context.Context) error {
	if !p.started {
		return nil // Never started, nothing to stop
	}

	p.cancelStart()
	waitCtx, cancelWaitCtx := context.WithTimeout(ctx, maxStartupWaitTimeout)
	defer cancelWaitCtx()
	err := p.waitForStartup(waitCtx)
	if err != nil {
		p.logger.Warn("PAR startup did not complete in time, forcing cleanup")
		// Don't return - continue to cleanup what we can
	}

	var stopErr error
	if p.workflowRunner != nil {
		err := p.workflowRunner.Stop(ctx)
		if err != nil {
			err = fmt.Errorf("failed to stop workflow runner: %w", err)
		}
		stopErr = errors.Join(stopErr, err)
	}
	if p.commonRunner != nil {
		err := p.commonRunner.Stop(ctx)
		if err != nil {
			err = fmt.Errorf("failed to stop common runner: %w", err)
		}
		stopErr = errors.Join(stopErr, err)
	}
	p.stopTelemetry()
	if p.ownsMetricsClient && p.metricsClient != nil {
		if err := p.metricsClient.Flush(); err != nil {
			stopErr = errors.Join(stopErr, fmt.Errorf("failed to flush metrics client: %w", err))
		}
		if err := p.metricsClient.Close(); err != nil {
			stopErr = errors.Join(stopErr, fmt.Errorf("failed to close metrics client: %w", err))
		}
	}
	return stopErr
}

func (p *PrivateActionRunner) startTelemetry() {
	p.telemetry = telemetry.NewTelemetry(
		&http.Client{Transport: httputils.CreateHTTPTransport(p.coreConfig)},
		configutils.SanitizeAPIKey(p.coreConfig.GetString("api_key")),
		par.AgentSite(p.coreConfig),
		observability.ParService,
	)
}

func (p *PrivateActionRunner) stopTelemetry() {
	if p.telemetry != nil {
		p.telemetry.Stop()
		p.telemetry = nil
	}
}

func (p *PrivateActionRunner) waitForStartup(ctx context.Context) error {
	select {
	case <-p.startChan:
		// Startup completed normally
	case <-ctx.Done():
		return ctx.Err()
	}
	return nil
}

// wifEnrollmentEnabled follows primary intake authentication unless PAR overrides its API key.
// WIF configured only for another endpoint (for example logs) does not select PAR enrollment.
func (p *PrivateActionRunner) wifEnrollmentEnabled() bool {
	return enrollment.UsesWIF(p.coreConfig)
}

// performSelfEnrollment handles the self-registration of a private action runner.
// WIF enrollment, when enabled, uses the primary intake identity for fresh enrollment.
// Otherwise the enrollment mode is controlled by the api_key_only_enrollment flag:
//   - true:  enroll with API key only (app key ignored, no auto-connections)
//   - false: enroll with API key + app key (app key required, auto-connections created)
func (p *PrivateActionRunner) performSelfEnrollment(ctx context.Context, identity *runnerIdentity, agentIdentifier *enrollment.AgentIdentifier) (*runnerIdentity, error) {
	if p.wifEnrollmentEnabled() {
		if identity.urn != "" || identity.privateKey != nil {
			return nil, errors.New("WIF enrollment requires a fresh runner; refusing to replace a partially configured identity")
		}
		result, err := enrollment.EnrollWithWorkloadToken(ctx, p.coreConfig, p.delegatedAuth, agentIdentifier)
		if err != nil {
			return nil, err
		}
		return p.saveEnrollmentIdentity(ctx, identity, result)
	}
	apiKey := par.EnrollmentAPIKey(p.coreConfig)
	apiKeyOnlyEnrollment := p.coreConfig.GetBool(par.APIKeyOnlyEnrollment)

	if apiKeyOK, err := util.ValidateAPIKey(apiKey); err != nil {
		return nil, fmt.Errorf("invalid api_key: %w", err)
	} else if !apiKeyOK {
		p.logger.Warnf("api_key does not match the expected format; enrollment may fail")
	}

	var appKey string
	if apiKeyOnlyEnrollment {
		p.logger.Info("API-key-only enrollment enabled")
	} else {
		appKey = p.coreConfig.GetString("app_key")
		if appKey == "" {
			return nil, errors.New("app_key is required when api_key_only_enrollment is disabled")
		}
		if appKeyOK, err := util.ValidateAppKey(appKey); err != nil {
			return nil, fmt.Errorf("invalid app_key: %w", err)
		} else if !appKeyOK {
			p.logger.Warnf("app_key does not match the expected format; enrollment may fail")
		}
	}

	enrollmentResult, err := enrollment.Enroll(ctx, p.coreConfig, agentIdentifier)
	if err != nil {
		return nil, err
	}
	identity, err = p.saveEnrollmentIdentity(ctx, identity, enrollmentResult)
	if err != nil {
		return nil, err
	}

	autoconnections.CreateConnectionsIfEnabled(
		ctx, p.coreConfig, parconfig.New(p.coreConfig), apiKey, appKey, identity.runnerID,
		enrollmentResult, autoconnections.NewTagsProvider(p.tagger),
	)

	return identity, nil
}

// saveEnrollmentIdentity keeps the existing save-after-success behavior for both enrollment paths.
func (p *PrivateActionRunner) saveEnrollmentIdentity(ctx context.Context, identity *runnerIdentity, enrollmentResult *enrollment.Result) (*runnerIdentity, error) {
	p.logger.Info("Self-enrollment successful")

	if err := p.identityStorage.Persist(ctx, enrollmentResult); err != nil {
		return nil, fmt.Errorf("failed to persist enrollment identity: %w", err)
	}

	identity.urn = enrollmentResult.URN
	identity.privateKey = enrollmentResult.PrivateKey
	// Persist generated the encryption key, unless a Cluster Agent follower skipped the write.
	if enrollmentResult.EncryptionKey != nil {
		identity.encryptionKeyring = runnerkey.NewKeyring(enrollmentResult.EncryptionKey, func(ctx context.Context) (*runnerkey.Key, error) {
			return p.identityStorage.LoadEncryptionKey(ctx, enrollmentResult.URN)
		})
	}

	urnParts, err := util.ParseRunnerURN(enrollmentResult.URN)
	if err != nil {
		return nil, fmt.Errorf("failed to parse enrollment URN: %w", err)
	}
	identity.orgID = urnParts.OrgID
	identity.runnerID = urnParts.RunnerID

	return identity, nil
}

func (p *PrivateActionRunner) controlPlaneConfig(identity *runnerIdentity) (*executorpb.GetControlPlaneConfigResponse, error) {
	if identity == nil {
		return executor.ControlPlaneConfig(p.coreConfig, nil, "", nil)
	}
	return executor.ControlPlaneConfig(p.coreConfig, parconfig.New(p.coreConfig), identity.urn, identity.privateKey)
}
