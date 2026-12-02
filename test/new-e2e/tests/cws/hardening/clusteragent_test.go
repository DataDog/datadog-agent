// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package hardening

import (
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
)

const (
	hardeningWebhook = "datadog.webhook.hardening"
	leaderRBACName   = "datadog-cluster-agent-hardening-e2e"
)

// clusterAgent is the Cluster Agent Deployment the framework installed.
type clusterAgent struct {
	namespace      string
	deployment     string
	selector       string
	serviceAccount string
}

func (s *hardeningSuite) findClusterAgent() clusterAgent {
	ref := s.Env().Agent.LinuxClusterAgent
	dca := clusterAgent{namespace: ref.Namespace, selector: labels.SelectorFromSet(ref.LabelSelectors).String()}
	s.eventually(func(c *assert.CollectT) {
		pods := s.clusterAgentPods(c)
		pod, err := s.client.CoreV1().Pods(dca.namespace).Get(s.T().Context(), pods[0], metav1.GetOptions{})
		require.NoError(c, err)
		dca.serviceAccount = pod.Spec.ServiceAccountName
		owner := metav1.GetControllerOf(pod)
		require.NotNil(c, owner, "Cluster Agent pod %s has no ReplicaSet", pod.Name)
		dca.deployment = owner.Name[:strings.LastIndex(owner.Name, "-")]
	}, 5*time.Minute, "no Cluster Agent pod")
	return dca
}

// clusterAgentPods returns the names of the running Cluster Agent pods.
func (s *hardeningSuite) clusterAgentPods(c require.TestingT) []string {
	namespace, selector := s.Env().Agent.LinuxClusterAgent.Namespace, labels.SelectorFromSet(s.Env().Agent.LinuxClusterAgent.LabelSelectors).String()
	list, err := s.client.CoreV1().Pods(namespace).List(s.T().Context(), metav1.ListOptions{LabelSelector: selector})
	require.NoError(c, err)
	var names []string
	for _, pod := range list.Items {
		if pod.DeletionTimestamp == nil && podReady(&pod) {
			names = append(names, pod.Name)
		}
	}
	require.NotEmpty(c, names, "no ready Cluster Agent pod")
	return names
}

// clusterAgentReplicas returns how many replicas the Cluster Agent Deployment runs.
func (s *hardeningSuite) clusterAgentReplicas(c require.TestingT) int {
	d, err := s.client.AppsV1().Deployments(s.dca.namespace).Get(s.T().Context(), s.dca.deployment, metav1.GetOptions{})
	require.NoError(c, err)
	return int(replicas(d))
}

// grantLeaderRBAC grants the leader what the Helm chart doesn't yet:
// patching Deployments and listing ReplicaSets.
func (s *hardeningSuite) grantLeaderRBAC() {
	ctx := s.T().Context()
	role := &rbacv1.ClusterRole{
		ObjectMeta: metav1.ObjectMeta{Name: leaderRBACName},
		Rules: []rbacv1.PolicyRule{
			{APIGroups: []string{"apps"}, Resources: []string{"deployments"}, Verbs: []string{"get", "list", "watch", "patch"}},
			{APIGroups: []string{"apps"}, Resources: []string{"replicasets"}, Verbs: []string{"list"}},
			{APIGroups: []string{""}, Resources: []string{"pods"}, Verbs: []string{"list", "watch"}},
		},
	}
	binding := &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: leaderRBACName},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: leaderRBACName},
		Subjects:   []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Name: s.dca.serviceAccount, Namespace: s.dca.namespace}},
	}
	_, err := s.client.RbacV1().ClusterRoles().Create(ctx, role, metav1.CreateOptions{})
	if !apierrors.IsAlreadyExists(err) {
		require.NoError(s.T(), err)
	}
	_, err = s.client.RbacV1().ClusterRoleBindings().Create(ctx, binding, metav1.CreateOptions{})
	if !apierrors.IsAlreadyExists(err) {
		require.NoError(s.T(), err)
	}
}

func (s *hardeningSuite) waitForWebhook() {
	s.eventually(func(c *assert.CollectT) { s.hardeningWebhookConfig(c) }, 5*time.Minute, "the hardening webhook is not registered")
}

// clusterID returns the ID the Cluster Agent reports for the cluster, which
// policies list.
func (s *hardeningSuite) clusterID() string {
	var id string
	s.eventually(func(c *assert.CollectT) {
		cm, err := s.client.CoreV1().ConfigMaps(s.dca.namespace).Get(s.T().Context(), "datadog-cluster-id", metav1.GetOptions{})
		require.NoError(c, err)
		id = cm.Data["id"]
		require.NotEmpty(c, id)
	}, 2*time.Minute, "the Cluster Agent did not create its cluster ID")
	return id
}

// existingNamespaces lists the namespaces that exist before the suite creates
// its own, which the policies leave alone.
func (s *hardeningSuite) existingNamespaces() []string {
	list, err := s.client.CoreV1().Namespaces().List(s.T().Context(), metav1.ListOptions{})
	require.NoError(s.T(), err)
	var names []string
	for _, ns := range list.Items {
		if ns.Name != s.namespace {
			names = append(names, ns.Name)
		}
	}
	return names
}

// copyPullSecret copies the framework's image pull secret, when there is one,
// into namespace.
func (s *hardeningSuite) copyPullSecret(namespace string) {
	if s.images.pullSecret == "" {
		return
	}
	secret, err := s.client.CoreV1().Secrets(s.dca.namespace).Get(s.T().Context(), s.images.pullSecret, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		s.images.pullSecret = ""
		return
	}
	require.NoError(s.T(), err)
	copied := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: secret.Name, Namespace: namespace}, Type: secret.Type, Data: secret.Data}
	_, err = s.client.CoreV1().Secrets(namespace).Create(s.T().Context(), copied, metav1.CreateOptions{})
	require.NoError(s.T(), err)
}

// statusPage is the hardening section of a replica's status.
type statusPage struct {
	Started, Leader, Passed bool
	Policies                []policyStatus
}

type policyStatus struct {
	ID              string
	Refused         string
	ExceptionsInUse int64
	Leader          *leaderStatus
}

type leaderStatus struct {
	Paused                     bool
	PauseReason                string
	LeftToHarden               int
	NotMarking                 string
	BatchSize, Members         int
	ChangesLastHour, HourlyCap int
}

func (p statusPage) policy(id string) *policyStatus {
	i := slices.IndexFunc(p.Policies, func(ps policyStatus) bool { return ps.ID == id })
	if i < 0 {
		return nil
	}
	return &p.Policies[i]
}

func (s *hardeningSuite) statusPage(c require.TestingT, pod string) statusPage {
	stdout, stderr, err := s.Env().KubernetesCluster.KubernetesClient.PodExec(s.dca.namespace, pod, "cluster-agent",
		[]string{"datadog-cluster-agent", "status", "workload hardening", "-j"})
	require.NoError(c, err, "status of %s: %s", pod, stderr)
	start := strings.Index(stdout, `{"workloadHardening"`)
	require.GreaterOrEqual(c, start, 0, "no hardening status from %s: %s", pod, stdout)
	var out struct{ WorkloadHardening statusPage }
	require.NoError(c, json.NewDecoder(strings.NewReader(stdout[start:])).Decode(&out))
	require.True(c, out.WorkloadHardening.Started, "hardening has not started on %s", pod)
	return out.WorkloadHardening
}

// leader returns the replica that leads and completed a pass, and its status.
func (s *hardeningSuite) leader(c require.TestingT) (string, statusPage) {
	for _, pod := range s.clusterAgentPods(c) {
		if page := s.statusPage(c, pod); page.Leader && page.Passed {
			return pod, page
		}
	}
	require.Fail(c, "no Cluster Agent replica leads and completed a pass")
	return "", statusPage{}
}

// leaderLogged reports whether a replica logged, since the suite started, the
// status line "hardening policy <policy> on <namespace>/<name>: <status>".
func (s *hardeningSuite) leaderLogged(c require.TestingT, policy, name, status string) bool {
	line := fmt.Sprintf("hardening policy %s on %s/%s: %s", policy, s.namespace, name, status)
	since := metav1.NewTime(s.suiteStart)
	for _, pod := range s.clusterAgentPods(c) {
		stream, err := s.client.CoreV1().Pods(s.dca.namespace).GetLogs(pod, &corev1.PodLogOptions{Container: "cluster-agent", SinceTime: &since}).Stream(s.T().Context())
		require.NoError(c, err)
		logs, err := io.ReadAll(stream)
		stream.Close()
		require.NoError(c, err)
		if strings.Contains(string(logs), line) {
			return true
		}
	}
	return false
}

// waitLeaderMayMark waits until a leader completed a pass in which nothing
// but the Deployments themselves could stop it from marking for policy: a new
// leader first waits a minute for the replicas to load the policy.
func (s *hardeningSuite) waitLeaderMayMark(policy string) {
	s.T().Helper()
	s.eventually(func(c *assert.CollectT) {
		_, page := s.leader(c)
		st := page.policy(policy)
		require.NotNil(c, st, "the leader has not loaded %s", policy)
		require.NotNil(c, st.Leader, "the leader has not passed over %s", policy)
		require.NotContains(c, []string{"every Cluster Agent replica to load the policy", "the Deployments to show the changes of the previous leader"},
			st.Leader.NotMarking, "the new leader is still warming up")
	}, 5*time.Minute, "the new leader did not start marking")
}

// restartClusterAgent restarts every replica, as kubectl rollout restart does.
func (s *hardeningSuite) restartClusterAgent() {
	patch := fmt.Sprintf(`{"spec":{"template":{"metadata":{"annotations":{"kubectl.kubernetes.io/restartedAt":%q}}}}}`, time.Now().Format(time.RFC3339))
	_, err := s.client.AppsV1().Deployments(s.dca.namespace).Patch(s.T().Context(), s.dca.deployment, types.StrategicMergePatchType, []byte(patch), metav1.PatchOptions{})
	require.NoError(s.T(), err)
	s.eventually(func(c *assert.CollectT) {
		d, err := s.client.AppsV1().Deployments(s.dca.namespace).Get(s.T().Context(), s.dca.deployment, metav1.GetOptions{})
		require.NoError(c, err)
		require.False(c, rolloutInProgress(d), "the Cluster Agent is still restarting")
	}, 5*time.Minute, "the Cluster Agent did not restart")
}

func podReady(pod *corev1.Pod) bool {
	return pod.Status.Phase == corev1.PodRunning && slices.ContainsFunc(pod.Status.Conditions, func(c corev1.PodCondition) bool {
		return c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue
	})
}
