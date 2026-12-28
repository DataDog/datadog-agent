// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package testing

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	apiextensions "github.com/DataDog/datadog-agent/pkg/privateactionrunner/bundles/kubernetes/apiextensions"
	apps "github.com/DataDog/datadog-agent/pkg/privateactionrunner/bundles/kubernetes/apps"
	autoscaling "github.com/DataDog/datadog-agent/pkg/privateactionrunner/bundles/kubernetes/autoscaling"
	batch "github.com/DataDog/datadog-agent/pkg/privateactionrunner/bundles/kubernetes/batch"
	core "github.com/DataDog/datadog-agent/pkg/privateactionrunner/bundles/kubernetes/core"
	customresources "github.com/DataDog/datadog-agent/pkg/privateactionrunner/bundles/kubernetes/customresources"
	wpa "github.com/DataDog/datadog-agent/pkg/privateactionrunner/bundles/kubernetes/watermarkpodautoscaler"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/types"
)

func TestWorkloadActionsRedactResponses(t *testing.T) {
	for _, tt := range []struct {
		name   string
		action types.Action
		inputs map[string]interface{}
	}{
		{name: "scale deployment", action: apps.NewScaleDeploymentHandler(), inputs: map[string]interface{}{"replicas": 3}},
		{name: "scale deployment vertically", action: apps.NewScaleDeploymentVerticallyHandler(), inputs: map[string]interface{}{
			"containerUpdates": []map[string]interface{}{{"containerName": "app", "requests": map[string]string{"cpu": "100m"}}},
		}},
		{name: "scale stateful set", action: apps.NewScaleStatefulSetHorizontallyHandler(), inputs: map[string]interface{}{"replicas": 3}},
		{name: "scale stateful set vertically", action: apps.NewScaleStatefulSetVerticallyHandler(), inputs: map[string]interface{}{
			"containerUpdates": []map[string]interface{}{{"containerName": "app", "requests": map[string]string{"cpu": "100m"}}},
		}},
		{name: "restart deployment", action: apps.NewRestartDeploymentHandler()},
		{name: "update cron job", action: batch.NewUpdateCronJobScheduleHandler(), inputs: map[string]interface{}{"schedule": "0 * * * *"}},
		{name: "update HPA", action: autoscaling.NewUpdateAutoscalerLimitsHandler(), inputs: map[string]interface{}{"minReplicas": 2, "maxReplicas": 10}},
		{name: "update WPA", action: wpa.NewUpdateWatermarkAutoscalerLimitsHandler(), inputs: map[string]interface{}{"minReplicas": 2, "maxReplicas": 10}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			credentials := redactionTestCredentials(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				// Typed actions need no kind; the dynamic WPA client does.
				_, _ = io.WriteString(w, `{`)
				if strings.Contains(r.URL.Path, "watermarkpodautoscalers") {
					_, _ = io.WriteString(w, `"apiVersion":"datadoghq.com/v1alpha1","kind":"WatermarkPodAutoscaler",`)
				}
				_, _ = io.WriteString(w, `
					"metadata": {
						"name": "password-app", "namespace": "default",
						"labels": {"app": "public-value"},
						"annotations": {"settings": "{\"password\":\"sensitive-value\"}"}
					},
					"spec": {
						"minReplicas": 2, "maxReplicas": 10,
						"template": {"spec": {"containers": [{"name": "app"}]}}
					}
				}`)
			})
			inputs := map[string]interface{}{"namespace": "default", "name": "password-app"}
			for key, value := range tt.inputs {
				inputs[key] = value
			}

			output, err := tt.action.Run(t.Context(), generatedActionTask(inputs), credentials)
			require.NoError(t, err)
			encoded, err := json.Marshal(output)
			require.NoError(t, err)
			require.NotContains(t, string(encoded), "sensitive-value")
			require.Contains(t, string(encoded), "********")
			require.Contains(t, string(encoded), "public-value")
			require.Contains(t, string(encoded), `"name":"password-app"`)
		})
	}
}

func TestCustomResourceActionsRedactResponses(t *testing.T) {
	for _, scope := range []string{"namespaced", "cluster", "definition"} {
		for _, verb := range []string{"get", "list", "create", "update", "patch"} {
			t.Run(scope+"/"+verb, func(t *testing.T) {
				object := map[string]interface{}{
					"apiVersion": "example.com/v1", "kind": "Widget",
					"metadata": map[string]interface{}{"name": "password-app"},
					"spec":     map[string]interface{}{"password": "sensitive-value", "port": "8080"},
				}
				bundle := types.Bundle(customresources.NewKubernetesCustomResources(nil))
				actionName := verb + "CustomObject"
				if scope == "cluster" {
					actionName = verb + "ClusterCustomObject"
				}
				if scope == "definition" {
					bundle = apiextensions.NewKubernetesApiExtensions()
					actionName = verb + "CustomResourceDefinition"
					object["apiVersion"], object["kind"] = "apiextensions.k8s.io/v1", "CustomResourceDefinition"
				}
				credentials := redactionTestCredentials(t, func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					if verb == "list" {
						_ = json.NewEncoder(w).Encode(map[string]interface{}{
							"apiVersion": object["apiVersion"], "kind": object["kind"].(string) + "List",
							"metadata": map[string]string{"continue": "next-page"},
							"items":    []interface{}{object},
						})
					} else {
						_ = json.NewEncoder(w).Encode(object)
					}
				})
				inputs := map[string]interface{}{
					"namespace": "default", "name": "password-app",
					"group": "example.com", "version": "v1", "plural": "widgets", "body": object,
				}
				if verb == "patch" {
					inputs["body"] = []map[string]interface{}{{"op": "replace", "path": "/spec/password", "value": "sensitive-value"}}
				}

				output, err := bundle.GetAction(actionName).Run(t.Context(), generatedActionTask(inputs), credentials)
				require.NoError(t, err)
				encoded, err := json.Marshal(output)
				require.NoError(t, err)
				require.NotContains(t, string(encoded), "sensitive-value")
				require.Contains(t, string(encoded), `"password":"********"`)
				require.Contains(t, string(encoded), `"port":"8080"`)
				require.Contains(t, string(encoded), `"name":"password-app"`)
				if verb == "list" {
					require.Contains(t, string(encoded), `"continue":"next-page"`)
				}
			})
		}
	}
}

func TestConnectionRedactsSensitiveUserDetails(t *testing.T) {
	credentials := redactionTestCredentials(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{
			"apiVersion":"authentication.k8s.io/v1", "kind":"SelfSubjectReview",
			"status":{"userInfo":{"username":"alice","extra":{"api_key":["sensitive-value"],"team":["platform"]}}}
		}`)
	})
	output, err := core.NewTestConnectionHandler().Run(t.Context(), generatedActionTask(nil), credentials)
	require.NoError(t, err)
	encoded, err := json.Marshal(output)
	require.NoError(t, err)
	require.NotContains(t, string(encoded), "sensitive-value")
	require.Contains(t, string(encoded), `"api_key":"********"`)
	require.Contains(t, string(encoded), `"username":"alice"`)
	require.Contains(t, string(encoded), `"team":"platform"`)
}

func TestCustomResourceActionsRedactObjectWithItemsField(t *testing.T) {
	credentials := redactionTestCredentials(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{
			"apiVersion": "example.com/v1", "kind": "Widget",
			"metadata": {"name": "password-app"},
			"items": ["first", "second"],
			"spec": {"password": "sensitive-value", "port": "8080"}
		}`)
	})
	inputs := map[string]interface{}{"namespace": "default", "name": "password-app", "group": "example.com", "version": "v1", "plural": "widgets"}

	output, err := customresources.NewKubernetesCustomResources(nil).GetAction("getCustomObject").Run(t.Context(), generatedActionTask(inputs), credentials)
	require.NoError(t, err)
	encoded, err := json.Marshal(output)
	require.NoError(t, err)
	require.NotContains(t, string(encoded), "sensitive-value")
	require.Contains(t, string(encoded), `"password":"********"`)
	require.Contains(t, string(encoded), `"items":["first","second"]`)
}

func TestCustomResourceActionsPreserveLargeIntegers(t *testing.T) {
	const object = `{
		"apiVersion": "example.com/v1", "kind": "Widget",
		"metadata": {"name": "password-app"},
		"spec": {"generation": 9007199254740993, "ratio": 1.5}
	}`
	for _, verb := range []string{"get", "list"} {
		t.Run(verb, func(t *testing.T) {
			credentials := redactionTestCredentials(t, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if verb == "list" {
					_, _ = io.WriteString(w, `{"apiVersion": "example.com/v1", "kind": "WidgetList", "metadata": {}, "items": [`+object+`]}`)
				} else {
					_, _ = io.WriteString(w, object)
				}
			})
			inputs := map[string]interface{}{"namespace": "default", "name": "password-app", "group": "example.com", "version": "v1", "plural": "widgets"}

			bundle := types.Bundle(customresources.NewKubernetesCustomResources(nil))
			output, err := bundle.GetAction(verb+"CustomObject").Run(t.Context(), generatedActionTask(inputs), credentials)
			require.NoError(t, err)
			encoded, err := json.Marshal(output)
			require.NoError(t, err)
			require.Contains(t, string(encoded), `"generation":9007199254740993`)
			require.Contains(t, string(encoded), `"ratio":1.5`)
		})
	}
}

func TestActionsRedactEquivalentPodContent(t *testing.T) {
	for _, fixture := range []struct {
		name            string
		containerFields string
	}{
		{name: "token env", containerFields: `"env":[{"name":"TOKEN","value":"hunter2"}]`},
		{name: "inline args only", containerFields: `"args":["--password=hunter2"]`},
		{name: "separate args only", containerFields: `"args":["--password","hunter2"]`},
		{name: "separate command", containerFields: `"command":["app","--password","hunter2"]`},
		{name: "probe header", containerFields: `"livenessProbe":{"httpGet":{"path":"/","port":80,"httpHeaders":[{"name":"X-API_KEY","value":"hunter2"}]}}`},
	} {
		for _, adapter := range []struct {
			name          string
			action        types.Action
			group, plural string
			embedded      bool
		}{
			{name: "typed Pod", action: core.NewGetPodHandler(), plural: "pods"},
			{
				name:   "unstructured Pod",
				action: customresources.NewKubernetesCustomResources([]string{"v1/pods"}).GetAction("getCustomObject"),
				plural: "pods",
			},
			{
				name:     "custom resource pod template",
				action:   customresources.NewKubernetesCustomResources(nil).GetAction("getCustomObject"),
				group:    "example.com",
				plural:   "widgets",
				embedded: true,
			},
		} {
			t.Run(fixture.name+"/"+adapter.name, func(t *testing.T) {
				// Use identical container content for typed Pods, dynamic Pods, and
				// Pod templates embedded in otherwise unknown custom resource kinds.
				spec := `{"containers":[{"name":"app","image":"example.com/app:latest",` + fixture.containerFields + `}]}`
				response := `{"apiVersion":"v1","kind":"Pod","metadata":{"name":"app","namespace":"default"},"spec":` + spec + `}`
				if adapter.embedded {
					response = `{"apiVersion":"example.com/v1","kind":"Widget","metadata":{"name":"app","namespace":"default"},"spec":{"template":{"spec":` + spec + `}}}`
				}
				credentials := redactionTestCredentials(t, func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, response)
				})
				inputs := map[string]interface{}{
					"namespace": "default", "name": "app",
					"group": adapter.group, "version": "v1", "plural": adapter.plural,
				}

				output, err := adapter.action.Run(t.Context(), generatedActionTask(inputs), credentials)
				require.NoError(t, err)
				encoded, err := json.Marshal(output)
				require.NoError(t, err)
				require.NotContains(t, string(encoded), "hunter2", "action output must redact the credential")
				require.Contains(t, string(encoded), "********")
				require.Contains(t, string(encoded), `"image":"example.com/app:latest"`)
			})
		}
	}
}
