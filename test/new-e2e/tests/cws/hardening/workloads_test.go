// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package hardening

import (
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"

	"github.com/DataDog/datadog-agent/test/e2e-framework/common/utils"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/runner"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/runner/parameters"
)

const (
	ready = "touch /tmp/ready && exec sleep infinity"
	// needsChown fails without CAP_CHOWN, so capabilities breaks its startup.
	needsChown = "touch /tmp/f && chown 1234 /tmp/f && " + ready
)

// The suite's Deployments, created at once in SetupSuite, one or two per test.
const (
	capsBreaks     = "caps-breaks"
	nonRootRefused = "non-root-refused"
	noProbe        = "no-probe"
	recreate       = "recreate"
	longDeadline   = "deadline-3600"
	undo           = "undo"
	optOut         = "opt-out"
	newImage       = "new-image"
	applyReplace   = "apply-replace"
	copied         = "copied"
	injected       = "injected"
	restartRevert  = "restart-revert"
	restartOptOut  = "restart-opt-out"
	manyReplicas   = "many-replicas"
	excepted       = "excepted"
	stopped        = "stopped"
)

type images struct {
	busybox string
	// pullSecret is the framework's image pull secret, needed for the ECR cache.
	pullSecret string
}

// imagePullRegistry returns the ECR pull-through cache, or "" outside CI.
func imagePullRegistry() string {
	reg, _ := runner.GetProfile().ParamStore().GetWithDefault(parameters.ImagePullRegistry, "")
	return strings.SplitN(reg, ",", 2)[0]
}

func newImages() images {
	reg := imagePullRegistry()
	if reg == "" {
		return images{busybox: "busybox:1.37.0"}
	}
	return images{busybox: reg + "/dockerhub/library/busybox:1.37.0", pullSecret: utils.DefaultImagePullSecretName}
}

// workload describes a Deployment: 2 replicas that roll out one pod at a time
// and keep every old pod until its replacement is ready.
type workload struct {
	name        string
	replicas    int32
	command     string
	root        bool
	noProbe     bool
	recreate    bool
	deadline    int32
	readyDelay  int32
	labels      map[string]string
	annotations map[string]string
}

func (s *hardeningSuite) deployment(namespace string, w workload) *appsv1.Deployment {
	labels := map[string]string{"app": w.name}
	for k, v := range w.labels {
		labels[k] = v
	}
	d := &appsv1.Deployment{
		TypeMeta:   metav1.TypeMeta{APIVersion: "apps/v1", Kind: "Deployment"},
		ObjectMeta: metav1.ObjectMeta{Name: w.name, Namespace: namespace},
		Spec: appsv1.DeploymentSpec{
			Replicas: pointer(cmpOr(w.replicas, 2)),
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": w.name}},
			Strategy: rollingOneAtATime(),
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels, Annotations: w.annotations},
				Spec:       s.podSpec(w),
			},
		},
	}
	if w.recreate {
		d.Spec.Strategy = appsv1.DeploymentStrategy{Type: appsv1.RecreateDeploymentStrategyType}
	}
	if w.deadline != 0 {
		d.Spec.ProgressDeadlineSeconds = pointer(w.deadline)
	}
	return d
}

func rollingOneAtATime() appsv1.DeploymentStrategy {
	return appsv1.DeploymentStrategy{
		Type: appsv1.RollingUpdateDeploymentStrategyType,
		RollingUpdate: &appsv1.RollingUpdateDeployment{
			MaxUnavailable: pointer(intstr.FromInt32(0)),
			MaxSurge:       pointer(intstr.FromInt32(1)),
		},
	}
}

func (s *hardeningSuite) podSpec(w workload) corev1.PodSpec {
	ctr := corev1.Container{
		Name:    "main",
		Image:   s.images.busybox,
		Command: []string{"sh", "-c", cmpOr(w.command, ready)},
	}
	if !w.noProbe {
		ctr.ReadinessProbe = &corev1.Probe{
			ProbeHandler:        corev1.ProbeHandler{Exec: &corev1.ExecAction{Command: []string{"cat", "/tmp/ready"}}},
			InitialDelaySeconds: w.readyDelay,
			PeriodSeconds:       2,
		}
	}
	spec := corev1.PodSpec{TerminationGracePeriodSeconds: pointer[int64](1), Containers: []corev1.Container{ctr}}
	if !w.root {
		spec.SecurityContext = &corev1.PodSecurityContext{RunAsUser: pointer[int64](1000)}
	}
	if s.images.pullSecret != "" {
		spec.ImagePullSecrets = []corev1.LocalObjectReference{{Name: s.images.pullSecret}}
	}
	return spec
}

func pointer[T any](v T) *T {
	return &v
}

func cmpOr[T comparable](v, fallback T) T {
	var zero T
	if v == zero {
		return fallback
	}
	return v
}

// fixtures are the Deployments the tests watch, each test its own.
func fixtures() []workload {
	return []workload{
		{name: capsBreaks, root: true, command: needsChown},
		{name: nonRootRefused, root: true},
		{name: noProbe, noProbe: true},
		{name: recreate, recreate: true},
		{name: longDeadline, deadline: 3600},
		{name: undo},
		{name: optOut},
		{name: newImage},
		{name: applyReplace},
		{name: copied, labels: map[string]string{enabledLabel: "true"}, annotations: map[string]string{
			policiesAnnotation: `{"` + policyCaps + `":["main"],"` + policyElsewhere + `":["main"],"` + policyUnknown + `":["main"]}`,
		}},
		{name: injected, labels: map[string]string{"admission.datadoghq.com/enabled": "true"}, annotations: map[string]string{
			"admission.datadoghq.com/python-lib.version": "v3",
		}},
		{name: restartRevert, root: true, command: needsChown},
		{name: restartOptOut},
		{name: manyReplicas, replicas: 6},
		{name: excepted},
		{name: stopped},
	}
}

// createFixtures creates every fixture, with the exceptions that keep each one
// to the control its test is about.
func (s *hardeningSuite) createFixtures() map[string]*appsv1.Deployment {
	s.updateSuiteExceptions()
	created := map[string]*appsv1.Deployment{}
	for _, w := range fixtures() {
		d := s.deployment(s.namespace, w)
		_, err := s.client.AppsV1().Deployments(s.namespace).Create(s.T().Context(), d, metav1.CreateOptions{})
		require.NoError(s.T(), err)
		created[w.name] = d
	}
	return created
}

// updateSuiteExceptions keeps non_root off the Deployments that test a
// capabilities revert, and capabilities off the one that tests a non_root one.
func (s *hardeningSuite) updateSuiteExceptions() {
	s.configs.policy(policyNonRoot).exempt = []string{capsBreaks, restartRevert}
	s.configs.policy(policyCaps).exempt = []string{nonRootRefused}
	s.writeConfigs()
}

func (s *hardeningSuite) get(c require.TestingT, name string) *appsv1.Deployment {
	d, err := s.client.AppsV1().Deployments(s.namespace).Get(s.T().Context(), name, metav1.GetOptions{})
	require.NoError(c, err)
	return d
}

// marks returns the policies the template of d marks, and their containers.
func marks(d *appsv1.Deployment) map[string][]string {
	m := map[string][]string{}
	if v := d.Spec.Template.Annotations[policiesAnnotation]; v != "" {
		_ = json.Unmarshal([]byte(v), &m)
	}
	return m
}

type exclusion struct {
	Policy     string    `json:"policy"`
	Containers []string  `json:"containers"`
	Reason     string    `json:"reason"`
	At         time.Time `json:"at"`
}

func exclusions(d *appsv1.Deployment) []exclusion {
	var list []exclusion
	if v := d.Annotations[excludedAnnotation]; v != "" {
		_ = json.Unmarshal([]byte(v), &list)
	}
	return list
}

func excluded(d *appsv1.Deployment, policy, reason string) *exclusion {
	list := exclusions(d)
	i := slices.IndexFunc(list, func(e exclusion) bool { return e.Policy == policy && e.Reason == reason })
	if i < 0 {
		return nil
	}
	return &list[i]
}

// changed returns when the leader last changed d's template for each policy.
func changed(d *appsv1.Deployment) map[string]time.Time {
	m := map[string]time.Time{}
	if v := d.Annotations[changedAnnotation]; v != "" {
		_ = json.Unmarshal([]byte(v), &m)
	}
	return m
}

// rolloutInProgress mirrors the leader's: d has not finished rolling out its
// current template.
func rolloutInProgress(d *appsv1.Deployment) bool {
	replicas := int32(1)
	if d.Spec.Replicas != nil {
		replicas = *d.Spec.Replicas
	}
	st := d.Status
	return st.ObservedGeneration < d.Generation || st.UpdatedReplicas < replicas ||
		st.Replicas > st.UpdatedReplicas || st.AvailableReplicas < st.UpdatedReplicas
}

// pods returns the pods of d that run its current template.
func (s *hardeningSuite) pods(c require.TestingT, d *appsv1.Deployment) []corev1.Pod {
	rs := s.currentReplicaSet(c, d)
	list, err := s.client.CoreV1().Pods(d.Namespace).List(s.T().Context(), metav1.ListOptions{
		LabelSelector: appsv1.DefaultDeploymentUniqueLabelKey + "=" + rs.Labels[appsv1.DefaultDeploymentUniqueLabelKey],
	})
	require.NoError(c, err)
	return slices.DeleteFunc(list.Items, func(p corev1.Pod) bool { return p.DeletionTimestamp != nil })
}

// replicaSet returns the first of d's ReplicaSets that match.
func (s *hardeningSuite) replicaSet(c require.TestingT, d *appsv1.Deployment, match func(*appsv1.ReplicaSet) bool) *appsv1.ReplicaSet {
	list, err := s.client.AppsV1().ReplicaSets(d.Namespace).List(s.T().Context(), metav1.ListOptions{LabelSelector: "app=" + d.Name})
	require.NoError(c, err)
	for i := range list.Items {
		if owner := metav1.GetControllerOf(&list.Items[i]); owner != nil && owner.UID == d.UID && match(&list.Items[i]) {
			return &list.Items[i]
		}
	}
	return nil
}

func (s *hardeningSuite) currentReplicaSet(c require.TestingT, d *appsv1.Deployment) *appsv1.ReplicaSet {
	rs := s.replicaSet(c, d, func(rs *appsv1.ReplicaSet) bool { return sameTemplate(rs, d) })
	require.NotNil(c, rs, "%s has no ReplicaSet for its template yet", d.Name)
	return rs
}

// oldestReplicaSet returns the ReplicaSet of d's first template: a rollback
// gives it the newest revision number, but not a new creation time.
func (s *hardeningSuite) oldestReplicaSet(c require.TestingT, d *appsv1.Deployment) *appsv1.ReplicaSet {
	var oldest *appsv1.ReplicaSet
	s.replicaSet(c, d, func(rs *appsv1.ReplicaSet) bool {
		if oldest == nil || rs.CreationTimestamp.Before(&oldest.CreationTimestamp) {
			oldest = rs.DeepCopy()
		}
		return false
	})
	require.NotNil(c, oldest, "%s has no ReplicaSet", d.Name)
	return oldest
}

func sameTemplate(rs *appsv1.ReplicaSet, d *appsv1.Deployment) bool {
	return rs.Annotations["deployment.kubernetes.io/revision"] == d.Annotations["deployment.kubernetes.io/revision"]
}

func revision(n int) func(*appsv1.ReplicaSet) bool {
	return func(rs *appsv1.ReplicaSet) bool {
		return rs.Annotations["deployment.kubernetes.io/revision"] == strconv.Itoa(n)
	}
}

func applied(pod *corev1.Pod) map[string]string {
	m := map[string]string{}
	if v := pod.Annotations[appliedAnnotation]; v != "" {
		_ = json.Unmarshal([]byte(v), &m)
	}
	return m
}

// waitHardened waits until name's template marks every policy on main, its
// rollout finished, and the webhook applied every policy on each of its pods.
func (s *hardeningSuite) waitHardened(name string, policies ...string) *appsv1.Deployment {
	s.T().Helper()
	var d *appsv1.Deployment
	s.eventually(func(c *assert.CollectT) {
		d = s.get(c, name)
		for _, p := range policies {
			require.Equal(c, []string{"main"}, marks(d)[p], "%s is not marked with %s", name, p)
		}
		require.False(c, rolloutInProgress(d), "%s is still rolling out", name)
		for _, pod := range s.pods(c, d) {
			for _, p := range policies {
				require.Equal(c, appliedOK, applied(&pod)[p+"/main"], "pod %s lacks %s", pod.Name, p)
			}
		}
	}, 6*time.Minute, name+" was not hardened")
	return d
}

// waitExcluded waits until the leader records an exclusion of name for policy.
func (s *hardeningSuite) waitExcluded(name, policy, reason string) (*appsv1.Deployment, *exclusion) {
	s.T().Helper()
	var d *appsv1.Deployment
	var e *exclusion
	s.eventually(func(c *assert.CollectT) {
		d = s.get(c, name)
		e = excluded(d, policy, reason)
		require.NotNil(c, e, "%s has no %s exclusion for %s: %s", name, reason, policy, d.Annotations[excludedAnnotation])
	}, 6*time.Minute, name+" was not excluded")
	return d, e
}

// rolloutUndo rolls name back to the template of revision, as kubectl rollout undo does.
func (s *hardeningSuite) rolloutUndo(name string, rev int) {
	s.T().Helper()
	d := s.get(s.T(), name)
	rs := s.replicaSet(s.T(), d, revision(rev))
	require.NotNil(s.T(), rs, "%s has no revision %d", name, rev)
	template := rs.Spec.Template.DeepCopy()
	delete(template.Labels, appsv1.DefaultDeploymentUniqueLabelKey)
	patch, err := json.Marshal([]map[string]any{{"op": "replace", "path": "/spec/template", "value": template}})
	require.NoError(s.T(), err)
	_, err = s.client.AppsV1().Deployments(s.namespace).Patch(s.T().Context(), name, types.JSONPatchType, patch, metav1.PatchOptions{})
	require.NoError(s.T(), err)
}

// serverSideApply applies the manifest name was created from, with change, as
// kubectl apply --server-side does.
func (s *hardeningSuite) serverSideApply(name string, change func(*appsv1.Deployment)) {
	s.T().Helper()
	d := s.fixtures[name].DeepCopy()
	change(d)
	manifest, err := json.Marshal(d)
	require.NoError(s.T(), err)
	_, err = s.client.AppsV1().Deployments(s.namespace).Patch(s.T().Context(), name, types.ApplyPatchType, manifest,
		metav1.PatchOptions{FieldManager: "kubectl", Force: pointer(true)})
	require.NoError(s.T(), err)
}

// replace replaces name with the manifest it was created from, with change, as
// kubectl replace does.
func (s *hardeningSuite) replace(name string, change func(*appsv1.Deployment)) {
	s.T().Helper()
	d := s.fixtures[name].DeepCopy()
	change(d)
	d.ResourceVersion = s.get(s.T(), name).ResourceVersion
	_, err := s.client.AppsV1().Deployments(s.namespace).Update(s.T().Context(), d, metav1.UpdateOptions{})
	require.NoError(s.T(), err)
}

func (s *hardeningSuite) annotate(name, key, value string) {
	s.T().Helper()
	patch, err := json.Marshal(map[string]any{"metadata": map[string]any{"annotations": map[string]string{key: value}}})
	require.NoError(s.T(), err)
	_, err = s.client.AppsV1().Deployments(s.namespace).Patch(s.T().Context(), name, types.MergePatchType, patch, metav1.PatchOptions{})
	require.NoError(s.T(), err)
}

func (s *hardeningSuite) strategicPatch(name, patch string) {
	s.T().Helper()
	_, err := s.client.AppsV1().Deployments(s.namespace).Patch(s.T().Context(), name, types.StrategicMergePatchType, []byte(patch), metav1.PatchOptions{})
	require.NoError(s.T(), err)
}

func withEnv(name, value string) func(*appsv1.Deployment) {
	return func(d *appsv1.Deployment) {
		ctr := &d.Spec.Template.Spec.Containers[0]
		ctr.Env = append(ctr.Env, corev1.EnvVar{Name: name, Value: value})
	}
}
