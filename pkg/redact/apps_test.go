// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package redact

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
)

func sensitivePodTemplateSpec() v1.PodTemplateSpec {
	return v1.PodTemplateSpec{
		ObjectMeta: sensitiveObjectMeta(),
		Spec: v1.PodSpec{
			InitContainers: []v1.Container{{Name: "init", Env: []v1.EnvVar{{Name: "API_KEY", Value: "sensitive-value"}}}},
			Containers: []v1.Container{{Name: "app", Env: []v1.EnvVar{
				{Name: "PASSWORD", Value: "sensitive-value"},
				{Name: "PORT", Value: "8080"},
			}}},
		},
	}
}

func assertScrubbedPodTemplateSpec(t *testing.T, template v1.PodTemplateSpec) {
	t.Helper()
	assertScrubbedObjectMeta(t, template.ObjectMeta)
	assert.Equal(t, []v1.EnvVar{{Name: "API_KEY", Value: redactedSecret}}, template.Spec.InitContainers[0].Env)
	assert.Equal(t, []v1.EnvVar{
		{Name: "PASSWORD", Value: redactedSecret},
		{Name: "PORT", Value: "8080"},
	}, template.Spec.Containers[0].Env)
}

func TestScrubWorkloads(t *testing.T) {
	scrubber := NewDefaultDataScrubber()

	deployment := &appsv1.Deployment{ObjectMeta: sensitiveObjectMeta(), Spec: appsv1.DeploymentSpec{Template: sensitivePodTemplateSpec()}}
	ScrubDeployment(deployment, scrubber)
	assertScrubbedObjectMeta(t, deployment.ObjectMeta)
	assertScrubbedPodTemplateSpec(t, deployment.Spec.Template)

	daemonSet := &appsv1.DaemonSet{ObjectMeta: sensitiveObjectMeta(), Spec: appsv1.DaemonSetSpec{Template: sensitivePodTemplateSpec()}}
	ScrubDaemonSet(daemonSet, scrubber)
	assertScrubbedObjectMeta(t, daemonSet.ObjectMeta)
	assertScrubbedPodTemplateSpec(t, daemonSet.Spec.Template)

	statefulSet := &appsv1.StatefulSet{ObjectMeta: sensitiveObjectMeta(), Spec: appsv1.StatefulSetSpec{Template: sensitivePodTemplateSpec()}}
	ScrubStatefulSet(statefulSet, scrubber)
	assertScrubbedObjectMeta(t, statefulSet.ObjectMeta)
	assertScrubbedPodTemplateSpec(t, statefulSet.Spec.Template)

	replicaSet := &appsv1.ReplicaSet{ObjectMeta: sensitiveObjectMeta(), Spec: appsv1.ReplicaSetSpec{Template: sensitivePodTemplateSpec()}}
	ScrubReplicaSet(replicaSet, scrubber)
	assertScrubbedObjectMeta(t, replicaSet.ObjectMeta)
	assertScrubbedPodTemplateSpec(t, replicaSet.Spec.Template)
}

func TestScrubControllerRevision(t *testing.T) {
	for name, tt := range map[string]struct {
		raw, want string
	}{
		"object":         {raw: `{"spec":{"password":"sensitive-value","port":"8080"}}`, want: `{"spec":{"password":"********","port":"8080"}}`},
		"array":          {raw: `[{"token":"public"},{"secret":"sensitive-value"}]`, want: `[{"token":"public"},{"secret":"********"}]`},
		"invalid":        {raw: `{"password":`, want: `"********"`},
		"trailing value": {raw: `{"password":"sensitive-value"} {}`, want: `"********"`},
		"invalid template": {raw: `{"spec":{"template":{"spec":{"containers":"sensitive-value"}}}}`,
			want: `"********"`},
		"numbers": {raw: `{"large":9007199254740993,"decimal":0.1234567890123456789,"exponent":1e1000,"password":"sensitive-value"}`,
			want: `{"large":9007199254740993,"decimal":0.1234567890123456789,"exponent":1e1000,"password":"********"}`},
		"empty": {raw: "", want: ""},
	} {
		t.Run(name, func(t *testing.T) {
			revision := &appsv1.ControllerRevision{ObjectMeta: sensitiveObjectMeta(), Data: runtime.RawExtension{Raw: []byte(tt.raw)}}
			ScrubControllerRevision(revision, NewDefaultDataScrubber())
			assertScrubbedObjectMeta(t, revision.ObjectMeta)
			if tt.want == "" {
				assert.Empty(t, revision.Data.Raw)
			} else {
				assert.Equal(t, decodeRevisionJSON(t, tt.want), decodeRevisionJSON(t, string(revision.Data.Raw)))
			}
			assert.Nil(t, revision.Data.Object)
		})
	}
}

func TestScrubControllerRevisionPodTemplate(t *testing.T) {
	for _, containerType := range []string{"containers", "initContainers", "ephemeralContainers"} {
		t.Run(containerType, func(t *testing.T) {
			raw := `{"spec":{"template":{
				"$patch":"replace",
				"metadata":{
					"annotations":{
						"kubectl.kubernetes.io/last-applied-configuration":"stored-template",
						"settings":"{\"password\":\"sensitive-value\"}",
						"team":"platform"
					},
					"labels":{"consul.hashicorp.com/original-pod":"stored-template"}
				},
				"futureField":{"number":9007199254740993},
				"spec":{
					"terminationGracePeriodSeconds":9007199254740993,
					"` + containerType + `":[{
						"name":"app",
						"command":["app","--password","sensitive-value"],
						"args":["--secret=sensitive-value"],
						"env":[{"name":"API_KEY","value":"sensitive-value","futureField":true},{"name":"PORT","value":"8080"}],
						"livenessProbe":{"exec":{"command":["check","--password","sensitive-value"]},"futureField":1.234567890123456789},
						"readinessProbe":{"httpGet":{"port":8080,"httpHeaders":[{"name":"password","value":"sensitive-value","futureField":true}]}},
						"startupProbe":{"httpGet":{"port":"health","httpHeaders":[{"name":"api_key","value":"sensitive-value"}]}},
						"lifecycle":{"postStart":{"exec":{"command":["hook","--password","sensitive-value"]}},"preStop":{"httpGet":{"port":8080,"httpHeaders":[{"name":"Accept","value":"text/plain"},{"name":"password","value":"sensitive-value"}]}}},
						"resources":{"limits":{"cpu":"1000m"}},
						"futureField":1e1000
					}]
				}
			}},"futureField":9007199254740993}`
			want := strings.ReplaceAll(raw, "sensitive-value", redactedSecret)
			want = strings.ReplaceAll(want, "stored-template", redactedAnnotationValue)
			// The generic scrubber also removes sensitive words in string lists.
			want = strings.ReplaceAll(want, `"--password"`, `"********"`)
			want = strings.ReplaceAll(want, `"--secret=********"`, `"********"`)
			for _, representation := range []string{"raw", "object", "both"} {
				t.Run(representation, func(t *testing.T) {
					data := runtime.RawExtension{Raw: []byte(raw)}
					if representation != "raw" {
						data.Object = &unstructured.Unstructured{Object: decodeRevisionJSON(t, raw).(map[string]interface{})}
					}
					if representation == "object" {
						data.Raw = nil
					}
					revision := &appsv1.ControllerRevision{Data: data}
					ScrubControllerRevision(revision, NewDefaultDataScrubber())
					assert.Equal(t, decodeRevisionJSON(t, want), decodeRevisionJSON(t, string(revision.Data.Raw)))
					assert.Nil(t, revision.Data.Object)
				})
			}
		})
	}
}

func TestScrubControllerRevisionInvalidObject(t *testing.T) {
	revision := &appsv1.ControllerRevision{Data: runtime.RawExtension{
		Object: &runtime.Unknown{Raw: []byte(`{"password":`)},
	}}
	ScrubControllerRevision(revision, NewDefaultDataScrubber())
	assert.Equal(t, `"********"`, string(revision.Data.Raw))
	assert.Nil(t, revision.Data.Object)
}

func decodeRevisionJSON(t *testing.T, raw string) interface{} {
	t.Helper()
	var data interface{}
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.UseNumber()
	require.NoError(t, decoder.Decode(&data))
	return data
}
