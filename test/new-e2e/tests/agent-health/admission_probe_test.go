// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

package agenthealth

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/DataDog/agent-payload/v5/healthplatform"

	"github.com/DataDog/datadog-agent/test/e2e-framework/common/utils"
	"github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/kubernetesagentparams"
	scenariokindvm "github.com/DataDog/datadog-agent/test/e2e-framework/scenarios/aws/kindvm"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/e2e"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/environments"
	provkindvm "github.com/DataDog/datadog-agent/test/e2e-framework/testing/provisioners/aws/kubernetes/kindvm"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/runner"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/runner/parameters"
	"github.com/DataDog/datadog-agent/test/fakeintake/aggregator"
)

//go:embed fixtures/admission_probe_helm_values.yaml
var admissionProbeHelmValues string

const (
	admissionProbeIssueID = "admission-controller-connectivity-failure"
	admissionWebhookPort  = "8000"
	disruptorPodName      = "network-disruptor"
	disruptorNamespace    = "default"
	clusterAgentNamespace = "datadog"
)

type admissionProbeSuite struct {
	e2e.BaseSuite[environments.Kubernetes]
	remotePersistenceStartup remotePersistenceStartup
}

func TestAdmissionProbeSuite(t *testing.T) {
	t.Parallel()
	e2e.Run(t, &admissionProbeSuite{},
		e2e.WithProvisioner(provkindvm.Provisioner(
			provkindvm.WithRunOptions(
				// TODO: Mirror Kubernetes component and workload images internally.
				scenariokindvm.WithInternetAccess(),
				scenariokindvm.WithPreAgentWorkloadApp(deployRemotePersistenceBackend),
				scenariokindvm.WithAgentOptions(
					kubernetesagentparams.WithHelmValues(admissionProbeHelmValues),
				),
			),
		)),
	)
}

// TestAdmissionProbeIssueLifecycle tests the full lifecycle:
//  1. Probe is healthy (no issue)
//  2. Block port 8000 with iptables → probe fails → health issue reported to fakeintake
//  3. Unblock port → probe succeeds → health issue absent from subsequent reports
func (suite *admissionProbeSuite) TestAdmissionProbeIssueLifecycle() {
	ctx := suite.T().Context()
	fakeIntake := suite.Env().FakeIntake.Client()

	clusterAgentPod := suite.findLeaderClusterAgentPod(ctx)
	nodeName := clusterAgentPod.Spec.NodeName
	suite.T().Logf("Cluster agent leader pod %s is on node %s", clusterAgentPod.Name, nodeName)

	suite.deployDisruptorPod(ctx, nodeName)
	defer suite.cleanupDisruptorPod(ctx)

	// =========================================================================
	// Phase 1: Verify probe is healthy
	// =========================================================================
	require.EventuallyWithT(suite.T(), func(ct *assert.CollectT) {
		stdout, _, err := suite.Env().KubernetesCluster.KubernetesClient.PodExec(
			clusterAgentNamespace, clusterAgentPod.Name, "cluster-agent",
			[]string{"env", "DD_LOG_LEVEL=off", "datadog-cluster-agent", "status", "--json"},
		)
		assert.NoError(ct, err)

		var status map[string]any
		assert.NoError(ct, json.Unmarshal([]byte(stdout), &status))

		webhook, ok := status["admissionWebhook"].(map[string]any)
		if !assert.True(ct, ok, "admissionWebhook section not found in status") {
			return
		}
		probeSection, ok := webhook["Probe"].(map[string]any)
		if !assert.True(ct, ok, "Probe section not found in admissionWebhook status") {
			return
		}
		assert.Equal(ct, true, probeSection["LastExecutionSuccess"])
	}, 3*time.Minute, 15*time.Second, "Probe has not completed a successful execution")

	suite.T().Run("IssueDetection", func(t *testing.T) {
		suite.blockWebhookFromAPIServer(t)

		require.NoError(t, fakeIntake.FlushServerAndResetAggregators())

		var detectedIssue *healthplatform.Issue
		require.EventuallyWithT(t, func(ct *assert.CollectT) {
			payloads, err := fakeIntake.GetAgentHealth()
			assert.NoError(ct, err)
			for _, p := range payloads {
				for _, iss := range findIssuesByID(t, p, admissionProbeIssueID) {
					if iss.PersistedIssue != nil &&
						(iss.PersistedIssue.State == healthplatform.IssueState_ISSUE_STATE_ACTIVE) {
						detectedIssue = iss
						return
					}
				}
			}
			assert.Fail(ct, "admission probe issue not found as ACTIVE in fakeintake")
		}, defaultIssueTimeout, defaultIssuePollInterval, "admission probe issue not detected in fakeintake")

		require.NotNil(t, detectedIssue)
		assert.Equal(t, admissionProbeIssueID, detectedIssue.Id)
		assert.Equal(t, "Admission Controller Unreachable", detectedIssue.IssueName)
		assert.Equal(t, "admission_controller_unreachable", detectedIssue.IssueType)
		assert.Equal(t, "availability", detectedIssue.Category)
		assert.Equal(t, healthplatform.IssueSeverity_ISSUE_SEVERITY_HIGH, detectedIssue.Severity)
		assert.Equal(t, "cluster-agent", detectedIssue.Source)
		assert.NotNil(t, detectedIssue.Remediation)
		assert.NotEmpty(t, detectedIssue.Remediation.Steps)
		require.NotNil(t, detectedIssue.PersistedIssue)
		assert.Equal(t, healthplatform.IssueState_ISSUE_STATE_ACTIVE, detectedIssue.PersistedIssue.State)
	})

	suite.unblockWebhookFromAPIServer(suite.T())

	suite.T().Run("Resolution", func(t *testing.T) {
		require.EventuallyWithT(t, func(ct *assert.CollectT) {
			payloads, err := fakeIntake.GetAgentHealth()
			assert.NoError(ct, err)
			for _, p := range payloads {
				for _, iss := range findIssuesByID(t, p, admissionProbeIssueID) {
					if iss.PersistedIssue != nil && iss.PersistedIssue.State == healthplatform.IssueState_ISSUE_STATE_RESOLVED {
						return
					}
				}
			}
			assert.Fail(ct, "no payload found with the issue in RESOLVED state")
		}, defaultIssueTimeout, defaultIssuePollInterval, "admission probe issue never transitioned to RESOLVED")
	})

}

// TestAdmissionProbeLeadershipHandoff checks that a former leader stops reporting
// the issue after a leadership handoff (CONTP-2363):
//  1. Block port 8000 → the leader reports the issue as ACTIVE
//  2. Hand the lease to the follower without restarting the former leader
//  3. Unblock port 8000 → no Cluster Agent keeps reporting the issue as ACTIVE
func (suite *admissionProbeSuite) TestAdmissionProbeLeadershipHandoff() {
	ctx := suite.T().Context()
	fakeIntake := suite.Env().FakeIntake.Client()

	formerLeader := suite.findLeaderClusterAgentPod(ctx)
	newLeader := suite.findFollowerClusterAgentPod(ctx, formerLeader.Name)
	suite.T().Logf("Handing leadership from %s to %s", formerLeader.Name, newLeader.Name)

	suite.deployDisruptorPod(ctx, formerLeader.Spec.NodeName)
	defer suite.cleanupDisruptorPod(ctx)

	suite.blockWebhookFromAPIServer(suite.T())
	unblocked := false
	defer func() {
		if !unblocked {
			suite.unblockWebhookFromAPIServer(suite.T())
		}
	}()

	require.NoError(suite.T(), fakeIntake.FlushServerAndResetAggregators())
	require.EventuallyWithT(suite.T(), func(ct *assert.CollectT) {
		payloads, err := fakeIntake.GetAgentHealth()
		require.NoError(ct, err)
		assert.True(ct, hasIssueInState(payloads, admissionProbeIssueID, healthplatform.IssueState_ISSUE_STATE_ACTIVE),
			"admission probe issue not reported as ACTIVE")
	}, defaultIssueTimeout, defaultIssuePollInterval, "leader did not report the admission probe issue")

	handoffTime := metav1.Now()
	suite.handOffLeadership(ctx, newLeader.Name)

	// The former leader must step down while still running.
	require.EventuallyWithT(suite.T(), func(ct *assert.CollectT) {
		logs, err := suite.Env().KubernetesCluster.Client().CoreV1().Pods(clusterAgentNamespace).
			GetLogs(formerLeader.Name, &corev1.PodLogOptions{Container: "cluster-agent", SinceTime: &handoffTime}).
			Do(ctx).Raw()
		require.NoError(ct, err)
		assert.Contains(ct, string(logs), fmt.Sprintf("Stopped leading %q", formerLeader.Name))
	}, defaultIssueTimeout, defaultIssuePollInterval, "former leader did not step down")
	suite.requireNoRestart(ctx, formerLeader)

	suite.unblockWebhookFromAPIServer(suite.T())
	unblocked = true

	// Without the fix, the former leader re-sends the issue as ACTIVE every 5s.
	// Its egress must be alive, or an empty window proves nothing.
	require.EventuallyWithT(suite.T(), func(ct *assert.CollectT) {
		hp := suite.healthPlatformStatus(ct, formerLeader.Name)
		require.Equal(ct, true, hp["egressHealthy"], "former leader health egress is not sending")
		payloads, err := fakeIntake.GetAgentHealth()
		require.NoError(ct, err)
		require.NoError(ct, fakeIntake.FlushServerAndResetAggregators())
		assert.False(ct, hasIssueInState(payloads, admissionProbeIssueID, healthplatform.IssueState_ISSUE_STATE_ACTIVE),
			"admission probe issue still reported as ACTIVE")
	}, 3*time.Minute, 20*time.Second, "admission probe issue still reported as ACTIVE after the leadership handoff")

	suite.requireNoRestart(ctx, formerLeader)
}

// ============================================================================
// Helpers
// ============================================================================

// findLeaderClusterAgentPod returns the running Cluster Agent pod holding the leader lease.
func (suite *admissionProbeSuite) findLeaderClusterAgentPod(ctx context.Context) corev1.Pod {
	var leader corev1.Pod
	require.EventuallyWithT(suite.T(), func(ct *assert.CollectT) {
		lease := suite.findLeaderLease(ctx, ct)
		require.NotNil(ct, lease.Spec.HolderIdentity)
		for _, pod := range suite.listClusterAgentPods(ctx, ct) {
			if pod.Name == *lease.Spec.HolderIdentity {
				leader = pod
				return
			}
		}
		assert.Fail(ct, "leader lease holder is not a running Cluster Agent pod")
	}, 3*time.Minute, 10*time.Second, "Cluster Agent leader not found")
	return leader
}

// findFollowerClusterAgentPod returns a running Cluster Agent pod other than leaderName.
func (suite *admissionProbeSuite) findFollowerClusterAgentPod(ctx context.Context, leaderName string) corev1.Pod {
	var follower corev1.Pod
	require.EventuallyWithT(suite.T(), func(ct *assert.CollectT) {
		for _, pod := range suite.listClusterAgentPods(ctx, ct) {
			if pod.Name != leaderName {
				follower = pod
				return
			}
		}
		assert.Fail(ct, "no running Cluster Agent follower")
	}, 3*time.Minute, 10*time.Second, "Cluster Agent follower not found")
	return follower
}

func (suite *admissionProbeSuite) listClusterAgentPods(ctx context.Context, ct *assert.CollectT) []corev1.Pod {
	pods, err := suite.Env().KubernetesCluster.Client().CoreV1().Pods(clusterAgentNamespace).List(ctx, metav1.ListOptions{})
	require.NoError(ct, err)
	var running []corev1.Pod
	for _, pod := range pods.Items {
		if strings.Contains(pod.Name, "cluster-agent") && pod.Status.Phase == corev1.PodRunning {
			running = append(running, pod)
		}
	}
	return running
}

// findLeaderLease returns the lease held by a Cluster Agent pod.
func (suite *admissionProbeSuite) findLeaderLease(ctx context.Context, ct *assert.CollectT) *coordinationv1.Lease {
	leases, err := suite.Env().KubernetesCluster.Client().CoordinationV1().Leases(clusterAgentNamespace).List(ctx, metav1.ListOptions{})
	require.NoError(ct, err)
	for i := range leases.Items {
		holder := leases.Items[i].Spec.HolderIdentity
		if holder != nil && strings.Contains(*holder, "cluster-agent") {
			return &leases.Items[i]
		}
	}
	require.Fail(ct, "Cluster Agent leader lease not found")
	return nil
}

// handOffLeadership moves the leader lease to newLeader. The former leader
// fails to renew it and steps down without restarting.
func (suite *admissionProbeSuite) handOffLeadership(ctx context.Context, newLeader string) {
	leases := suite.Env().KubernetesCluster.Client().CoordinationV1().Leases(clusterAgentNamespace)
	require.EventuallyWithT(suite.T(), func(ct *assert.CollectT) {
		lease := suite.findLeaderLease(ctx, ct)
		now := metav1.NewMicroTime(time.Now())
		transitions := int32(1)
		if lease.Spec.LeaseTransitions != nil {
			transitions = *lease.Spec.LeaseTransitions + 1
		}
		lease.Spec.HolderIdentity = &newLeader
		lease.Spec.AcquireTime = &now
		lease.Spec.RenewTime = &now
		lease.Spec.LeaseTransitions = &transitions
		_, err := leases.Update(ctx, lease, metav1.UpdateOptions{})
		require.NoError(ct, err)
	}, time.Minute, 5*time.Second, "failed to hand off the leader lease")

	require.EventuallyWithT(suite.T(), func(ct *assert.CollectT) {
		lease := suite.findLeaderLease(ctx, ct)
		assert.Equal(ct, newLeader, *lease.Spec.HolderIdentity)
	}, defaultIssueTimeout, defaultIssuePollInterval, "new leader did not keep the lease")
}

// healthPlatformStatus returns the healthPlatform section of a Cluster Agent's status.
func (suite *admissionProbeSuite) healthPlatformStatus(ct *assert.CollectT, podName string) map[string]any {
	stdout, _, err := suite.Env().KubernetesCluster.KubernetesClient.PodExec(
		clusterAgentNamespace, podName, "cluster-agent",
		[]string{"env", "DD_LOG_LEVEL=off", "datadog-cluster-agent", "status", "--json"},
	)
	require.NoError(ct, err)
	var status map[string]any
	require.NoError(ct, json.Unmarshal([]byte(stdout), &status))
	hp, ok := status["healthPlatform"].(map[string]any)
	require.True(ct, ok, "healthPlatform section not found in status")
	return hp
}

// requireNoRestart fails if the pod's containers restarted since before.
func (suite *admissionProbeSuite) requireNoRestart(ctx context.Context, before corev1.Pod) {
	pod, err := suite.Env().KubernetesCluster.Client().CoreV1().Pods(clusterAgentNamespace).Get(ctx, before.Name, metav1.GetOptions{})
	require.NoError(suite.T(), err)
	require.Equal(suite.T(), restartCount(before), restartCount(*pod), "Cluster Agent pod %s restarted", before.Name)
}

func restartCount(pod corev1.Pod) int32 {
	var count int32
	for _, status := range pod.Status.ContainerStatuses {
		count += status.RestartCount
	}
	return count
}

// hasIssueInState reports whether any payload carries issueID in state.
func hasIssueInState(payloads []*aggregator.AgentHealthPayload, issueID string, state healthplatform.IssueState) bool {
	for _, p := range payloads {
		if p == nil || p.HealthReport == nil {
			continue
		}
		if iss, ok := p.Issues[issueID]; ok && iss.GetPersistedIssue().GetState() == state {
			return true
		}
	}
	return false
}

func (suite *admissionProbeSuite) deployDisruptorPod(ctx context.Context, nodeName string) {
	client := suite.Env().KubernetesCluster.Client()
	privileged := true
	hostPID := true

	// Get the agent DaemonSet image (guaranteed to be already pulled in the cluster)
	ds, err := client.AppsV1().DaemonSets("datadog").Get(ctx, "dda-linux-datadog", metav1.GetOptions{})
	require.NoError(suite.T(), err, "Failed to get agent DaemonSet")
	agentImage := ds.Spec.Template.Spec.Containers[0].Image

	// Pass registry credentials so the disruptor pod can pull the image if it is not cached on the node.
	imagePullSecrets := suite.createImagePullSecret(ctx)

	pod := &corev1.Pod{
		Name:      disruptorPodName,
		Namespace: disruptorNamespace,
		Spec: corev1.PodSpec{
			NodeName:         nodeName,
			HostPID:          hostPID,
			HostNetwork:      true,
			ImagePullSecrets: imagePullSecrets,
			Containers: []corev1.Container{
				{
					Name:    "disruptor",
					Image:   agentImage,
					Command: []string{"sleep", "infinity"},
					// Prevent jemalloc workers from making nsenter multithreaded.
					Env: []corev1.EnvVar{
						{Name: "MALLOC_CONF", Value: "background_thread:false"},
					},
					SecurityContext: &corev1.SecurityContext{
						Privileged: &privileged,
						Capabilities: &corev1.Capabilities{
							Add: []corev1.Capability{"NET_ADMIN", "SYS_PTRACE", "SYS_ADMIN"},
						},
					},
				},
			},
			RestartPolicy: corev1.RestartPolicyNever,
			Tolerations: []corev1.Toleration{
				{Operator: corev1.TolerationOpExists},
			},
		},
	}

	// Delete any leftover disruptor pod from a previous run
	_ = client.CoreV1().Pods(disruptorNamespace).Delete(ctx, disruptorPodName, metav1.DeleteOptions{})
	time.Sleep(5 * time.Second)

	_, err = client.CoreV1().Pods(disruptorNamespace).Create(ctx, pod, metav1.CreateOptions{})
	require.NoError(suite.T(), err, "Failed to create disruptor pod")

	require.EventuallyWithT(suite.T(), func(ct *assert.CollectT) {
		p, err := client.CoreV1().Pods(disruptorNamespace).Get(ctx, disruptorPodName, metav1.GetOptions{})
		assert.NoError(ct, err)
		assert.Equal(ct, corev1.PodRunning, p.Status.Phase)
	}, 2*time.Minute, 5*time.Second, "Disruptor pod not running")

	// The agent image is Debian-based and has iptables pre-installed via the node's
	// mount namespace (hostPID gives access). Verify iptables is accessible via nsenter.
	_, stderr, err := suite.Env().KubernetesCluster.KubernetesClient.PodExec(
		disruptorNamespace, disruptorPodName, "disruptor",
		[]string{"sh", "-c", "which iptables || nsenter -t 1 -m -- which iptables"},
	)
	require.NoError(suite.T(), err, "iptables not available: %s", stderr)
}

func (suite *admissionProbeSuite) cleanupDisruptorPod(ctx context.Context) {
	client := suite.Env().KubernetesCluster.Client()
	// Best-effort: remove any iptables rule left behind
	_, _, _ = suite.Env().KubernetesCluster.KubernetesClient.PodExec(
		disruptorNamespace, disruptorPodName, "disruptor",
		[]string{"sh", "-c", "IPTABLES=$(which iptables 2>/dev/null || echo 'nsenter -t 1 -m -- iptables'); $IPTABLES -D OUTPUT -p tcp --dport 8000 -j DROP 2>/dev/null; true"},
	)
	_ = client.CoreV1().Pods(disruptorNamespace).Delete(ctx, disruptorPodName, metav1.DeleteOptions{})
	_ = client.CoreV1().Secrets(disruptorNamespace).Delete(ctx, utils.DefaultImagePullSecretName, metav1.DeleteOptions{})
}

// createImagePullSecret creates an image pull secret in disruptorNamespace from the
// image pull registry credentials of the runner profile, like utils.NewImagePullSecret
// does for the apps deployed by the provisioners.
// It returns nil when no registry credentials are configured.
func (suite *admissionProbeSuite) createImagePullSecret(ctx context.Context) []corev1.LocalObjectReference {
	store := runner.GetProfile().ParamStore()
	registry, err := store.GetWithDefault(parameters.ImagePullRegistry, "")
	require.NoError(suite.T(), err, "Failed to read image pull registry")
	password, err := store.GetWithDefault(parameters.ImagePullPassword, "")
	require.NoError(suite.T(), err, "Failed to read image pull password")
	if registry == "" || password == "" {
		return nil
	}
	username, err := store.GetWithDefault(parameters.ImagePullUsername, "")
	require.NoError(suite.T(), err, "Failed to read image pull username")

	dockerConfigJSON, err := utils.DockerConfigJSON(registry, username, password)
	require.NoError(suite.T(), err, "Failed to build image pull secret")

	client := suite.Env().KubernetesCluster.Client()
	name := utils.DefaultImagePullSecretName

	// Delete any leftover secret from a previous run
	_ = client.CoreV1().Secrets(disruptorNamespace).Delete(ctx, name, metav1.DeleteOptions{})

	_, err = client.CoreV1().Secrets(disruptorNamespace).Create(ctx, &corev1.Secret{
		Name:      name,
		Namespace: disruptorNamespace,
		Type:      corev1.SecretTypeDockerConfigJson,
		StringData: map[string]string{
			corev1.DockerConfigJsonKey: dockerConfigJSON,
		},
	}, metav1.CreateOptions{})
	require.NoError(suite.T(), err, "Failed to create image pull secret in namespace %s", disruptorNamespace)

	return []corev1.LocalObjectReference{{Name: name}}
}

// blockWebhookFromAPIServer applies an iptables OUTPUT rule in the node's network namespace
// (shared by the disruptor pod via hostNetwork and by the API server via hostNetwork).
// This prevents the API server from making outbound connections to the webhook on port 8000.
// Uses nsenter to access the node's iptables binary if not available directly.
func (suite *admissionProbeSuite) blockWebhookFromAPIServer(t *testing.T) {
	t.Helper()
	cmd := fmt.Sprintf(
		"IPTABLES=$(which iptables 2>/dev/null || echo 'nsenter -t 1 -m -- iptables') && "+
			"$IPTABLES -I OUTPUT -p tcp --dport %s -j DROP",
		admissionWebhookPort,
	)
	_, stderr, err := suite.Env().KubernetesCluster.KubernetesClient.PodExec(
		disruptorNamespace, disruptorPodName, "disruptor",
		[]string{"sh", "-c", cmd},
	)
	require.NoError(t, err, "Failed to block webhook port: stderr=%s", stderr)
}

// unblockWebhookFromAPIServer removes the iptables OUTPUT rule from the node's network namespace.
func (suite *admissionProbeSuite) unblockWebhookFromAPIServer(t *testing.T) {
	t.Helper()
	cmd := fmt.Sprintf(
		"IPTABLES=$(which iptables 2>/dev/null || echo 'nsenter -t 1 -m -- iptables') && "+
			"$IPTABLES -D OUTPUT -p tcp --dport %s -j DROP",
		admissionWebhookPort,
	)
	_, stderr, err := suite.Env().KubernetesCluster.KubernetesClient.PodExec(
		disruptorNamespace, disruptorPodName, "disruptor",
		[]string{"sh", "-c", cmd},
	)
	require.NoError(t, err, "Failed to unblock webhook port: stderr=%s", stderr)
}
