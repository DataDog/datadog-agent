// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build kubeapiserver && test

package common

import (
	"testing"

	"github.com/google/go-cmp/cmp"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	batchv1beta1 "k8s.io/api/batch/v1beta1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/DataDog/datadog-agent/pkg/redact"
)

// TestRedactSpec checks that the pod templates of the workloads and the content of unstructured objects are redacted,
// and that the other kinds are unchanged. The ReplicationController, which the check does not collect, shows that the
// workloads come from the client-go scheme, through a pointer to the template.
func TestRedactSpec(t *testing.T) {
	podTemplate := func(value string) corev1.PodTemplateSpec {
		return corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{
			{Name: "app", Env: []corev1.EnvVar{{Name: "DB_PASSWORD", Value: value}}},
		}}}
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
	custom := func(value string) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]interface{}{"spec": map[string]interface{}{"password": value}}}
	}
	replicationController := func(value string) *corev1.ReplicationController {
		template := podTemplate(value)
		return &corev1.ReplicationController{Spec: corev1.ReplicationControllerSpec{Template: &template}}
	}
	configMap := func(string) *corev1.ConfigMap {
		return &corev1.ConfigMap{Data: map[string]string{"password": "secret"}}
	}
	const redacted = "********"
	for name, objects := range map[string]func(value string) interface{}{
		"daemonset": func(v string) interface{} {
			return &appsv1.DaemonSet{Spec: appsv1.DaemonSetSpec{Template: podTemplate(v)}}
		},
		"deployment": func(v string) interface{} {
			return &appsv1.Deployment{Spec: appsv1.DeploymentSpec{Template: podTemplate(v)}}
		},
		"replicaset": func(v string) interface{} {
			return &appsv1.ReplicaSet{Spec: appsv1.ReplicaSetSpec{Template: podTemplate(v)}}
		},
		"statefulset": func(v string) interface{} {
			return &appsv1.StatefulSet{Spec: appsv1.StatefulSetSpec{Template: podTemplate(v)}}
		},
		"job":                                func(v string) interface{} { return &batchv1.Job{Spec: batchv1.JobSpec{Template: podTemplate(v)}} },
		"cronjob v1":                         func(v string) interface{} { return cronJobV1(v) },
		"cronjob v1beta1":                    func(v string) interface{} { return cronJobV1Beta1(v) },
		"custom resource":                    func(v string) interface{} { return custom(v) },
		"replicationcontroller":              func(v string) interface{} { return replicationController(v) },
		"replicationcontroller, no template": func(string) interface{} { return &corev1.ReplicationController{} },
		// A ConfigMap has no pod template, so its data is not redacted.
		"configmap": func(v string) interface{} { return configMap(v) },
	} {
		t.Run(name, func(t *testing.T) {
			resource := objects("secret")
			RedactSpec(resource, redact.NewDefaultDataScrubber())
			if diff := cmp.Diff(objects(redacted), resource); diff != "" {
				t.Errorf("redacted resource mismatch (-want +got):\n%s", diff)
			}
		})
	}
}
