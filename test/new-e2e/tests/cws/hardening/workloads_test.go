// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package hardening

import (
	"strings"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	"github.com/DataDog/datadog-agent/test/e2e-framework/common/utils"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/runner"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/runner/parameters"
)

const (
	ready = "touch /tmp/ready && exec sleep infinity"
	// needsChown exits without CAP_CHOWN, so capabilities crashes its startup.
	needsChown = "touch /tmp/f && chown 1234 /tmp/f && " + ready
	// readyWithCapabilities is a readiness check that fails once capabilities
	// drops every capability: the pod runs, but its rollout stalls.
	readyWithCapabilities = "! grep -q '^CapBnd:[[:space:]]*0000000000000000' /proc/self/status && cat /tmp/ready"
	// heldOnceHardened waits, once no_privilege_escalation applies, until the
	// test creates /tmp/ready: the test decides when the rollout finishes.
	heldOnceHardened = "grep -q '^NoNewPrivs:[[:space:]]*1' /proc/self/status || touch /tmp/ready; exec sleep infinity"
)

// The suite's Deployments, created at once in SetupSuite, one or two per test.
const (
	capsBreaks     = "caps-breaks"
	capsStalls     = "caps-stalls"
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
	restartUndo    = "restart-undo"
	manyReplicas   = "many-replicas"
	excepted       = "excepted"
	stopped        = "stopped"
)

// Images are pinned by digest: the fixtures must not change under the suite.
const (
	busybox     = "library/busybox:1.37.0@sha256:a7dbc319b1438115a207e11930dc4bb3e643dcb3ec0bdd694bb36cd8fad289ec"
	busyboxPrev = "library/busybox:1.36.1@sha256:73aaf090f3d85aa34ee199857f03fa3a95c8ede2ffd4cc2cdb5b94e566b11662"
	// The versions of the init images the library injection adds.
	pythonLibVersion = "v3.19.9"
	injectorVersion  = "0.74.1"
)

type images struct {
	busybox, busyboxPrev string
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
		return images{busybox: "docker.io/" + busybox, busyboxPrev: "docker.io/" + busyboxPrev}
	}
	hub := reg + "/dockerhub/"
	return images{busybox: hub + busybox, busyboxPrev: hub + busyboxPrev, pullSecret: utils.DefaultImagePullSecretName}
}

// workload describes a Deployment: 2 replicas that roll out one pod at a time
// and keep every old pod until its replacement is ready.
type workload struct {
	name        string
	replicas    int32
	command     string
	readiness   string
	root        bool
	noProbe     bool
	recreate    bool
	deadline    int32
	labels      map[string]string
	annotations map[string]string
	// kubectlApply creates it as kubectl apply does, with the manifest it applied.
	kubectlApply bool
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
			ProbeHandler:  corev1.ProbeHandler{Exec: &corev1.ExecAction{Command: []string{"sh", "-c", cmpOr(w.readiness, "cat /tmp/ready")}}},
			PeriodSeconds: 5,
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
		{name: capsStalls, readiness: readyWithCapabilities, deadline: 60},
		{name: nonRootRefused, root: true},
		{name: noProbe, noProbe: true},
		{name: recreate, recreate: true},
		{name: longDeadline, deadline: 3600},
		{name: undo},
		{name: optOut},
		{name: newImage},
		{name: applyReplace, kubectlApply: true},
		{name: copied, labels: map[string]string{enabledLabel: "true"}, annotations: map[string]string{
			policiesAnnotation: `{"` + policyCaps + `":["main"],"` + policyElsewhere + `":["main"],"` + policyUnknown + `":["main"]}`,
		}},
		{name: injected, labels: map[string]string{"admission.datadoghq.com/enabled": "true"}, annotations: map[string]string{
			"admission.datadoghq.com/python-lib.version": pythonLibVersion,
			"admission.datadoghq.com/apm-inject.version": injectorVersion,
		}},
		{name: restartRevert, root: true, command: needsChown},
		{name: restartUndo},
		{name: manyReplicas, replicas: 6},
		{name: excepted},
		{name: stopped},
	}
}

// createFixtures creates every fixture, with the exceptions that keep each one
// to the control its test is about.
func (s *hardeningSuite) createFixtures() map[string]*appsv1.Deployment {
	s.updateSuiteExceptions()
	manifests := map[string]*appsv1.Deployment{}
	for _, w := range fixtures() {
		d := s.deployment(s.namespace, w)
		created := d
		if w.kubectlApply {
			created = withLastApplied(s.T(), d)
		}
		_, err := s.client.AppsV1().Deployments(s.namespace).Create(s.T().Context(), created, metav1.CreateOptions{})
		require.NoError(s.T(), err)
		manifests[w.name] = d
	}
	return manifests
}

// updateSuiteExceptions keeps non_root off the Deployments that test a
// capabilities revert, and capabilities off the one that tests a non_root one.
func (s *hardeningSuite) updateSuiteExceptions() {
	s.configs.policy(policyNonRoot).exempt = []string{capsBreaks, capsStalls, restartRevert}
	s.configs.policy(policyCaps).exempt = []string{nonRootRefused}
	s.writeConfigs()
}
