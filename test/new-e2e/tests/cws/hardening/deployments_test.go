// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package hardening

import (
	"context"
	"encoding/json"
	"slices"
	"strconv"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/strategicpatch"
)

// lastAppliedAnnotation holds the manifest kubectl apply last applied.
const lastAppliedAnnotation = "kubectl.kubernetes.io/last-applied-configuration"

func (s *hardeningSuite) get(c require.TestingT, name string) *appsv1.Deployment {
	return s.getIn(c, s.namespace, name)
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

func excluded(d *appsv1.Deployment, policy, reason string) *exclusion {
	var list []exclusion
	if v := d.Annotations[excludedAnnotation]; v != "" {
		_ = json.Unmarshal([]byte(v), &list)
	}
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
	st := d.Status
	return st.ObservedGeneration < d.Generation || st.UpdatedReplicas < replicas(d) ||
		st.Replicas > st.UpdatedReplicas || st.AvailableReplicas < st.UpdatedReplicas
}

func replicas(d *appsv1.Deployment) int32 {
	if d.Spec.Replicas == nil {
		return 1
	}
	return *d.Spec.Replicas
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
	rs := s.replicaSet(c, d, func(rs *appsv1.ReplicaSet) bool { return sameRevision(rs, d) })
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

func sameRevision(rs *appsv1.ReplicaSet, d *appsv1.Deployment) bool {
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

// hasControl reports whether sc applies control, as the webhook sets it.
func hasControl(control string, sc *corev1.SecurityContext) bool {
	if sc == nil {
		return false
	}
	switch control {
	case controlCaps:
		return sc.Capabilities != nil && slices.Contains(sc.Capabilities.Drop, "ALL")
	case controlNoRoot:
		return sc.RunAsNonRoot != nil && *sc.RunAsNonRoot
	case controlNoPE:
		return sc.AllowPrivilegeEscalation != nil && !*sc.AllowPrivilegeEscalation
	}
	return false
}

// requireHardened checks that every pod of d's template runs main with each
// policy's control, as the webhook recorded and as the pod spec says.
func (s *hardeningSuite) requireHardened(c require.TestingT, d *appsv1.Deployment, policies ...string) {
	pods := s.pods(c, d)
	require.Len(c, pods, int(replicas(d)), "%s does not run all its pods", d.Name)
	for _, pod := range pods {
		for _, p := range policies {
			require.Equal(c, appliedOK, applied(&pod)[p+"/main"], "pod %s lacks %s", pod.Name, p)
			require.True(c, hasControl(s.configs.policy(p).control, pod.Spec.Containers[0].SecurityContext),
				"pod %s says %s applied, but main runs without it: %+v", pod.Name, p, pod.Spec.Containers[0].SecurityContext)
		}
	}
}

// waitHardened waits until name's template marks every policy on main, its
// rollout finished, and each of its pods runs with every control.
func (s *hardeningSuite) waitHardened(name string, policies ...string) *appsv1.Deployment {
	s.T().Helper()
	var d *appsv1.Deployment
	s.eventually(func(c *assert.CollectT) {
		d = s.get(c, name)
		for _, p := range policies {
			require.Equal(c, []string{"main"}, marks(d)[p], "%s is not marked with %s", name, p)
		}
		require.False(c, rolloutInProgress(d), "%s is still rolling out", name)
		s.requireHardened(c, d, policies...)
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
	s.patch(name, types.JSONPatchType, patch, metav1.PatchOptions{})
}

// serverSideApply applies the manifest name was created from, with change, as
// kubectl apply --server-side does.
func (s *hardeningSuite) serverSideApply(name string, change func(*appsv1.Deployment)) {
	s.T().Helper()
	d := s.fixtures[name].DeepCopy()
	change(d)
	s.patch(name, types.ApplyPatchType, manifest(s.T(), d), metav1.PatchOptions{FieldManager: "kubectl", Force: pointer(true)})
}

// clientSideApply applies the manifest name was created from, with change, as
// kubectl apply does: a three-way merge of the manifest it last applied, the
// new one, and the live object.
func (s *hardeningSuite) clientSideApply(name string, change func(*appsv1.Deployment)) {
	s.T().Helper()
	live := s.get(s.T(), name)
	original := live.Annotations[lastAppliedAnnotation]
	require.NotEmpty(s.T(), original, "%s was not created by kubectl apply", name)
	d := s.fixtures[name].DeepCopy()
	change(d)
	current, err := json.Marshal(live)
	require.NoError(s.T(), err)
	schema, err := strategicpatch.NewPatchMetaFromStruct(&appsv1.Deployment{})
	require.NoError(s.T(), err)
	patch, err := strategicpatch.CreateThreeWayMergePatch([]byte(original), manifest(s.T(), withLastApplied(s.T(), d)), current, schema, true)
	require.NoError(s.T(), err)
	s.patch(name, types.StrategicMergePatchType, patch, metav1.PatchOptions{FieldManager: "kubectl-client-side-apply"})
}

// withLastApplied records d as the manifest kubectl last applied, as kubectl
// apply does on the objects it writes.
func withLastApplied(t require.TestingT, d *appsv1.Deployment) *appsv1.Deployment {
	d = d.DeepCopy()
	delete(d.Annotations, lastAppliedAnnotation)
	last := string(manifest(t, d))
	if d.Annotations == nil {
		d.Annotations = map[string]string{}
	}
	d.Annotations[lastAppliedAnnotation] = last
	return d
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

// manifest returns d as a manifest file holds it: without status or creation time.
func manifest(t require.TestingT, d *appsv1.Deployment) []byte {
	raw, err := json.Marshal(d)
	require.NoError(t, err)
	var m map[string]any
	require.NoError(t, json.Unmarshal(raw, &m))
	delete(m, "status")
	delete(m["metadata"].(map[string]any), "creationTimestamp")
	raw, err = json.Marshal(m)
	require.NoError(t, err)
	return raw
}

func (s *hardeningSuite) annotate(name, key, value string) {
	s.T().Helper()
	patch, err := json.Marshal(map[string]any{"metadata": map[string]any{"annotations": map[string]string{key: value}}})
	require.NoError(s.T(), err)
	s.patch(name, types.MergePatchType, patch, metav1.PatchOptions{})
}

func (s *hardeningSuite) patch(name string, pt types.PatchType, body []byte, opts metav1.PatchOptions) {
	s.T().Helper()
	_, err := s.client.AppsV1().Deployments(s.namespace).Patch(s.T().Context(), name, pt, body, opts)
	require.NoError(s.T(), err)
}

func withEnv(name, value string) func(*appsv1.Deployment) {
	return func(d *appsv1.Deployment) {
		ctr := &d.Spec.Template.Spec.Containers[0]
		ctr.Env = append(ctr.Env, corev1.EnvVar{Name: name, Value: value})
	}
}

// neverMarkedAgain checks that the leader leaves name unmarked for three
// passes. Never may still run a check after it returns, once the test ended,
// so the check neither uses the test's context nor fails it.
func (s *hardeningSuite) neverMarkedAgain(name string) {
	s.T().Helper()
	s.Never(func() bool {
		d, err := s.client.AppsV1().Deployments(s.namespace).Get(context.Background(), name, metav1.GetOptions{})
		if err != nil {
			return false
		}
		for _, containers := range marks(d) {
			if len(containers) > 0 {
				return true
			}
		}
		return false
	}, 90*time.Second, 10*time.Second, "the leader marked %s again", name)
}
