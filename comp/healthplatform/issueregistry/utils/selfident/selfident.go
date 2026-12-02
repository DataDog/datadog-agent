// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

//go:build kubeapiserver

package selfident

import (
	"context"
	"os"
	"sync"
	"sync/atomic"
	"time"

	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	"github.com/DataDog/datadog-agent/pkg/config/env"
	containermetrics "github.com/DataDog/datadog-agent/pkg/util/containers/metrics/provider"
	// Register the cgroup-based self-container collector without pulling in every runtime collector.
	_ "github.com/DataDog/datadog-agent/pkg/util/containers/metrics/system"
	"github.com/DataDog/datadog-agent/pkg/util/flavor"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes/apiserver"
	apiservercommon "github.com/DataDog/datadog-agent/pkg/util/kubernetes/apiserver/common"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes/apiserver/common/namespace"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes/clustername"
	"github.com/DataDog/datadog-agent/pkg/util/log"
	"github.com/DataDog/datadog-agent/pkg/util/option"
)

const (
	podNameEnvVar      = "DD_POD_NAME"
	daemonSetOwnerKind = "DaemonSet"

	// Bound the default wait and background deployment resolution.
	defaultResolveTimeout    = time.Second
	defaultResolveRetryDelay = 200 * time.Millisecond
)

// SelfIdent resolves and caches the agent's own DaemonSet UID (deployment_id)
// and cluster id, for use as health-issue identity discriminators.
type SelfIdent struct {
	wmeta           workloadmeta.Component
	selfContainerID func() (string, error)

	resolveMu    sync.Mutex
	deploymentID atomic.Pointer[string]

	deploymentResolveMu sync.Mutex
	deploymentResolving bool

	resolveTimeout    time.Duration
	resolveRetryDelay time.Duration

	// Concurrent callers share one in-flight cluster lookup.
	clusterResolveMu sync.Mutex
	clusterResolving chan struct{}
	clusterID        atomic.Pointer[string]
	// clusterRetryAfter is set after a failed cluster lookup and prevents
	// immediately hammering the Cluster Agent on each non-blocking call.
	clusterRetryAfter time.Time
	// clusterBackoff is the wait after the last failed lookup; it doubles on
	// each failure up to maxClusterBackoff.
	clusterBackoff time.Duration
}

// New creates a SelfIdent. Outside Kubernetes it returns a no-op instance that
// never touches workloadmeta or the Cluster Agent, since deployment_id/cluster
// id only make sense there. wmeta is nil only in tests that don't care about
// deployment_id resolution, in which case DeploymentID resolves to empty.
func New(wmeta workloadmeta.Component) *SelfIdent {
	s := &SelfIdent{
		wmeta: wmeta,
		selfContainerID: func() (string, error) {
			return containermetrics.GetProvider(option.New(wmeta)).GetMetaCollector().GetSelfContainerID()
		},
		resolveTimeout:    defaultResolveTimeout,
		resolveRetryDelay: defaultResolveRetryDelay,
	}
	if !env.IsFeaturePresent(env.Kubernetes) {
		empty := ""
		s.deploymentID.Store(&empty)
		s.clusterID.Store(&empty)
	}
	return s
}

// DeploymentID resolves the owning DaemonSet UID using the default wait.
func (s *SelfIdent) DeploymentID() string {
	if cached := s.deploymentID.Load(); cached != nil {
		return *cached
	}
	ctx, cancel := context.WithTimeout(context.Background(), s.resolveTimeout)
	defer cancel()
	return s.DeploymentIDWithContext(ctx)
}

// DeploymentIDNonBlocking returns the cached DaemonSet UID and starts resolution on a cache miss.
func (s *SelfIdent) DeploymentIDNonBlocking() string {
	if cached := s.deploymentID.Load(); cached != nil {
		return *cached
	}
	s.triggerDeploymentResolve()
	return ""
}

func (s *SelfIdent) triggerDeploymentResolve() {
	s.deploymentResolveMu.Lock()
	defer s.deploymentResolveMu.Unlock()
	if s.deploymentResolving || s.deploymentID.Load() != nil {
		return
	}
	s.deploymentResolving = true
	go func() {
		defer func() {
			s.deploymentResolveMu.Lock()
			s.deploymentResolving = false
			s.deploymentResolveMu.Unlock()
		}()
		ctx, cancel := context.WithTimeout(context.Background(), s.resolveTimeout)
		defer cancel()
		s.DeploymentIDWithContext(ctx)
	}()
}

// DeploymentIDWithContext waits for the owning DaemonSet UID until ctx expires.
func (s *SelfIdent) DeploymentIDWithContext(ctx context.Context) string {
	podNamespace := namespace.GetMyNamespace()
	for ctx.Err() == nil {
		s.resolveMu.Lock()
		if cached := s.deploymentID.Load(); cached != nil {
			s.resolveMu.Unlock()
			return *cached
		}
		id, definitive := s.resolveDeploymentID(podNamespace)
		// A transient miss must remain retryable by later callers.
		if definitive {
			s.deploymentID.Store(&id)
		}
		s.resolveMu.Unlock()
		if definitive {
			return id
		}
		select {
		case <-ctx.Done():
			return ""
		case <-time.After(s.resolveRetryDelay):
		}
	}
	return ""
}

// IssueDiscriminator returns DeploymentID(), so all agents in the same
// DaemonSet emit identical issue ids for the same template-induced problem.
// It is empty when this agent is not owned by a DaemonSet; callers apply the
// per-host fallback on that empty result — see issues.IssueDiscriminator.
func (s *SelfIdent) IssueDiscriminator() string {
	return s.DeploymentID()
}

// ClusterID resolves the Kubernetes cluster ID using the default wait.
func (s *SelfIdent) ClusterID() string {
	if cached := s.clusterID.Load(); cached != nil {
		return *cached
	}
	ctx, cancel := context.WithTimeout(context.Background(), s.resolveTimeout)
	defer cancel()
	return s.ClusterIDWithContext(ctx)
}

// ClusterIDNonBlocking returns the cached cluster ID and starts resolution on a cache miss.
func (s *SelfIdent) ClusterIDNonBlocking() string {
	if cached := s.clusterID.Load(); cached != nil {
		return *cached
	}
	s.startClusterResolve(true)
	return ""
}

// ClusterIDWithContext waits for the Kubernetes cluster ID until ctx expires.
func (s *SelfIdent) ClusterIDWithContext(ctx context.Context) string {
	for ctx.Err() == nil {
		if cached := s.clusterID.Load(); cached != nil {
			return *cached
		}
		select {
		case <-s.startClusterResolve(false):
		case <-ctx.Done():
			return ""
		}
		if cached := s.clusterID.Load(); cached != nil {
			return *cached
		}
		select {
		case <-ctx.Done():
			return ""
		case <-time.After(s.resolveRetryDelay):
		}
	}
	return ""
}

// minClusterBackoff and maxClusterBackoff bound the wait between non-blocking
// cluster ID lookups after failures. The cap is also how long non-blocking
// callers can still miss the cluster ID once the Cluster Agent recovers, so it
// stays short: one lookup a minute doesn't hammer an unreachable Cluster Agent.
const (
	minClusterBackoff = time.Second
	maxClusterBackoff = time.Minute
)

// closedChan is returned when no lookup starts, so a non-blocking call on every event allocates nothing.
var closedChan = func() chan struct{} {
	c := make(chan struct{})
	close(c)
	return c
}()

// The lookup has no context, so callers share a goroutine and bound their own wait.
// honorBackoff skips the lookup while a previous failure's backoff is running.
// Only non-blocking callers set it: they can be called on every hot-path event,
// whereas blocking callers already pace retries with resolveRetryDelay and stop
// when their context expires.
func (s *SelfIdent) startClusterResolve(honorBackoff bool) <-chan struct{} {
	s.clusterResolveMu.Lock()
	defer s.clusterResolveMu.Unlock()
	if s.clusterResolving != nil {
		return s.clusterResolving
	}
	// Re-check under the lock: another resolver may have populated the cache
	// since the caller's Load. Return an already-closed channel so the caller
	// reads it immediately instead of waiting out the timeout behind a
	// redundant lookup.
	if s.clusterID.Load() != nil {
		return closedChan
	}
	// Honor the backoff set after a previous failed lookup to avoid hammering
	// the Cluster Agent on every non-blocking call.
	if honorBackoff && !s.clusterRetryAfter.IsZero() && time.Now().Before(s.clusterRetryAfter) {
		return closedChan
	}
	done := make(chan struct{})
	// Only an attempt starting once the backoff expired moves it on a failure. Blocking callers start attempts during
	// the backoff, at their own pace: counting their failures would push it to maxClusterBackoff within seconds, and
	// non-blocking callers would then miss the cluster ID long after the Cluster Agent recovers.
	advanceBackoff := !time.Now().Before(s.clusterRetryAfter)
	s.clusterResolving = done
	go func() {
		// Clear clusterResolving before closing done so a caller woken by the
		// close sees no in-flight resolver and can start a fresh attempt after a
		// failure.
		defer close(done)
		defer func() {
			s.clusterResolveMu.Lock()
			if s.clusterID.Load() == nil && advanceBackoff {
				// Lookup failed; back off, doubling the wait up to
				// maxClusterBackoff while the Cluster Agent stays unreachable.
				s.clusterBackoff = min(max(2*s.clusterBackoff, minClusterBackoff), maxClusterBackoff)
				s.clusterRetryAfter = time.Now().Add(s.clusterBackoff)
			}
			s.clusterResolving = nil
			s.clusterResolveMu.Unlock()
		}()
		s.resolveClusterID()
	}()
	return done
}

func (s *SelfIdent) resolveClusterID() {
	// clustername.GetClusterID() is node-agent-only: on the Cluster Agent it
	// targets an endpoint meant for node→DCA calls, broken when the DCA calls
	// itself, so the Cluster Agent resolves its own id like
	// comp/metadata/clusteragent does.
	lookup := nodeAgentClusterIDFunc
	if flavor.GetFlavor() == flavor.ClusterAgent {
		lookup = clusterAgentClusterIDFunc
	}

	id, err := lookup()
	if err != nil {
		log.Debugf("selfident: cluster id unavailable: %v", err)
		return
	}
	s.clusterID.Store(&id)
}

// nodeAgentClusterIDFunc/clusterAgentClusterIDFunc are the per-flavor cluster
// id lookups used by ClusterID, overridable in tests so dispatch can be
// verified without a real Cluster Agent or Kubernetes API server.
var (
	nodeAgentClusterIDFunc    = clustername.GetClusterID
	clusterAgentClusterIDFunc = clusterAgentOwnClusterID
)

// clusterAgentOwnClusterID resolves the cluster id from the Cluster Agent's
// own Kubernetes API client, mirroring
// comp/metadata/clusteragent/impl/cluster_agent.go's getClusterID.
func clusterAgentOwnClusterID() (string, error) {
	cl, err := apiserver.GetAPIClient()
	if err != nil {
		return "", err
	}
	return apiservercommon.GetOrCreateClusterID(cl.Cl.CoreV1())
}

// resolveDeploymentID makes one resolution attempt. definitive is true when
// the caller can cache the result permanently (no workloadmeta or the pod was
// found); false means the pod isn't in workloadmeta yet, so the caller should
// retry rather than cache a false negative.
func (s *SelfIdent) resolveDeploymentID(podNamespace string) (id string, definitive bool) {
	if s.wmeta == nil {
		return "", true
	}
	pod, err := s.resolveSelfPod(podNamespace)
	if err != nil {
		log.Debugf("selfident: own pod not yet available in workloadmeta: %v", err)
		return "", false
	}
	for _, owner := range pod.Owners {
		if owner.Kind == daemonSetOwnerKind {
			return owner.ID, true
		}
	}
	return "", true
}

func (s *SelfIdent) resolveSelfPod(podNamespace string) (*workloadmeta.KubernetesPod, error) {
	if podName, ok := os.LookupEnv(podNameEnvVar); ok && podName != "" {
		return s.wmeta.GetKubernetesPodByName(podName, podNamespace)
	}

	containerID, err := s.selfContainerID()
	if err != nil {
		log.Debugf("selfident: own container id unavailable: %v", err)
	} else if containerID != "" {
		pod, err := s.wmeta.GetKubernetesPodForContainer(containerID)
		if err == nil {
			return pod, nil
		}
		log.Debugf("selfident: own container %q not yet linked to a pod in workloadmeta: %v", containerID, err)
	}

	// Keep the hostname fallback for manifests that do not inject DD_POD_NAME.
	// GetSelfPodName rejects it when the process shares the host UTS namespace.
	podName, err := apiservercommon.GetSelfPodName()
	if err != nil {
		return nil, err
	}
	return s.wmeta.GetKubernetesPodByName(podName, podNamespace)
}
