// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package redact

import (
	"testing"

	"github.com/google/go-cmp/cmp"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	batchv1beta1 "k8s.io/api/batch/v1beta1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
)

// TestScrubObject checks that pods, the pod templates of the workloads and the content of unstructured objects are
// scrubbed, and that the other kinds are unchanged. The ReplicationController reaches its template through a pointer.
func TestScrubObject(t *testing.T) {
	containers := func(value string) []corev1.Container {
		return []corev1.Container{{Name: "app", Env: []corev1.EnvVar{{Name: "DB_PASSWORD", Value: value}}}}
	}
	podTemplate := func(value string) corev1.PodTemplateSpec {
		return corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: containers(value)}}
	}
	cronJobV1 := func(value string) *batchv1.CronJob {
		c := &batchv1.CronJob{}
		c.Spec.JobTemplate.Spec.Template = podTemplate(value)
		return c
	}
	cronJobV1Beta1 := func(value string) *batchv1beta1.CronJob {
		c := &batchv1beta1.CronJob{}
		c.Spec.JobTemplate.Spec.Template = podTemplate(value)
		return c
	}
	replicationController := func(value string) *corev1.ReplicationController {
		template := podTemplate(value)
		return &corev1.ReplicationController{Spec: corev1.ReplicationControllerSpec{Template: &template}}
	}
	const redacted = "********"
	for name, objects := range map[string]func(value string) runtime.Object{
		"pod": func(v string) runtime.Object { return &corev1.Pod{Spec: corev1.PodSpec{Containers: containers(v)}} },
		"daemonset": func(v string) runtime.Object {
			return &appsv1.DaemonSet{Spec: appsv1.DaemonSetSpec{Template: podTemplate(v)}}
		},
		"deployment": func(v string) runtime.Object {
			return &appsv1.Deployment{Spec: appsv1.DeploymentSpec{Template: podTemplate(v)}}
		},
		"replicaset": func(v string) runtime.Object {
			return &appsv1.ReplicaSet{Spec: appsv1.ReplicaSetSpec{Template: podTemplate(v)}}
		},
		"statefulset": func(v string) runtime.Object {
			return &appsv1.StatefulSet{Spec: appsv1.StatefulSetSpec{Template: podTemplate(v)}}
		},
		"job":             func(v string) runtime.Object { return &batchv1.Job{Spec: batchv1.JobSpec{Template: podTemplate(v)}} },
		"cronjob v1":      func(v string) runtime.Object { return cronJobV1(v) },
		"cronjob v1beta1": func(v string) runtime.Object { return cronJobV1Beta1(v) },
		"custom resource": func(v string) runtime.Object {
			return &unstructured.Unstructured{Object: map[string]interface{}{"spec": map[string]interface{}{"password": v}}}
		},
		"replicationcontroller":              func(v string) runtime.Object { return replicationController(v) },
		"replicationcontroller, no template": func(string) runtime.Object { return &corev1.ReplicationController{} },
		// A ConfigMap has no pod template, so its data is not scrubbed.
		"configmap": func(string) runtime.Object { return &corev1.ConfigMap{Data: map[string]string{"password": "secret"}} },
	} {
		t.Run(name, func(t *testing.T) {
			resource := objects("secret")
			ScrubObject(resource, NewDefaultDataScrubber())
			if diff := cmp.Diff(objects(redacted), resource); diff != "" {
				t.Errorf("scrubbed resource mismatch (-want +got):\n%s", diff)
			}
		})
	}
}
