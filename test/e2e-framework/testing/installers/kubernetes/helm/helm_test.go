// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package helm

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"helm.sh/helm/v4/pkg/kube"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/DataDog/datadog-agent/test/e2e-framework/common/utils"
	"github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/fakeintake"
	compkube "github.com/DataDog/datadog-agent/test/e2e-framework/components/kubernetes"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/components"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/environments"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/utils/e2e/client"
)

func testKubeconfig(server string) string {
	return fmt.Sprintf(`apiVersion: v1
kind: Config
clusters:
- name: test
  cluster:
    server: %s
contexts:
- name: test
  context:
    cluster: test
    user: test
current-context: test
users:
- name: test
  user: {}
`, server)
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestActionConfigFieldManager(t *testing.T) {
	// Independent clients may be active together; neither changes Helm's global manager.
	for _, caller := range []string{"first-caller", "second-caller"} {
		t.Run(caller, func(t *testing.T) {
			t.Parallel()
			previousManager := kube.ManagedFieldsManager
			cfg, cleanup, err := newActionConfig(testKubeconfig("http://kubernetes.invalid"), "test")
			require.NoError(t, err)
			t.Cleanup(cleanup)
			config, err := cfg.RESTClientGetter.ToRESTConfig()
			require.NoError(t, err)
			var requests []*http.Request
			config.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				requests = append(requests, r)
				assert.Equal(t, previousManager, kube.ManagedFieldsManager)
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"test"}}`)),
				}, nil
			})
			k8s, err := kubernetes.NewForConfig(config)
			require.NoError(t, err)
			_, err = k8s.CoreV1().ConfigMaps("test").Create(t.Context(), &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: "test"},
			}, metav1.CreateOptions{FieldManager: caller})
			require.NoError(t, err)
			_, err = k8s.CoreV1().ConfigMaps("test").Get(t.Context(), "test", metav1.GetOptions{})
			require.NoError(t, err)
			require.Len(t, requests, 2)
			assert.Equal(t, fieldManager, requests[0].URL.Query().Get("fieldManager"))
			assert.False(t, requests[1].URL.Query().Has("fieldManager"), "reads must remain unchanged")
			assert.Equal(t, previousManager, kube.ManagedFieldsManager)
		})
	}
}

func TestFieldManagerTransportPreservesRequest(t *testing.T) {
	request, err := http.NewRequestWithContext(t.Context(), http.MethodPatch, "http://kubernetes.invalid?fieldManager=caller&force=true", nil)
	require.NoError(t, err)
	transport := fieldManagerTransport{roundTripFunc(func(r *http.Request) (*http.Response, error) {
		assert.Equal(t, fieldManager, r.URL.Query().Get("fieldManager"))
		assert.Equal(t, "true", r.URL.Query().Get("force"))
		return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
	})}
	response, err := transport.RoundTrip(request)
	require.NoError(t, err)
	require.NoError(t, response.Body.Close())
	assert.Equal(t, "caller", request.URL.Query().Get("fieldManager"), "the caller may reuse the request")
}

func TestUninstallPreservesSharedImagePullSecret(t *testing.T) {
	for _, releaseExists := range []bool{false, true} {
		t.Run(fmt.Sprintf("releaseExists=%t", releaseExists), func(t *testing.T) {
			const namespace = "test"
			// A retained, already-uninstalled release exercises Helm's real history/purge path
			// without requiring workload discovery or a Kubernetes control plane.
			releaseSecret := corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "sh.helm.release.v1.dda-linux.v1", Namespace: namespace},
				Data: map[string][]byte{"release": []byte(base64.StdEncoding.EncodeToString([]byte(
					`{"name":"dda-linux","namespace":"test","version":1,"info":{"status":"uninstalled"}}`)))},
			}
			purged := false
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				var result interface{}
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/version":
					result = map[string]string{"gitVersion": "v1.35.0"}
				case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/test/secrets":
					list := corev1.SecretList{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "SecretList"}}
					if releaseExists {
						list.Items = []corev1.Secret{releaseSecret}
					}
					result = list
				case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/test/secrets/"+releaseSecret.Name:
					result = releaseSecret
				case r.Method == http.MethodDelete && r.URL.Path == "/api/v1/namespaces/test/secrets/"+releaseSecret.Name:
					purged = true
					result = metav1.Status{Status: "Success"}
				default:
					t.Errorf("unexpected Kubernetes request: %s %s", r.Method, r.URL)
					http.Error(w, "unexpected request", http.StatusInternalServerError)
					return
				}
				assert.NoError(t, json.NewEncoder(w).Encode(result))
			}))
			t.Cleanup(server.Close)
			sharedSecret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: utils.DefaultImagePullSecretName, Namespace: namespace},
				Data:       map[string][]byte{"credentials": []byte("shared-with-another-release")},
			}
			k8s := fake.NewClientset(sharedSecret)
			env := &environments.Kubernetes{KubernetesCluster: &components.KubernetesCluster{
				ClusterOutput:    compkube.ClusterOutput{KubeConfig: testKubeconfig(server.URL)},
				KubernetesClient: &client.KubernetesClient{K8sClient: k8s},
			}}

			require.NoError(t, Uninstall(context.Background(), env, namespace))
			assert.Equal(t, releaseExists, purged, "the release itself must still be removed")
			secret, err := k8s.CoreV1().Secrets(namespace).Get(t.Context(), sharedSecret.Name, metav1.GetOptions{})
			require.NoError(t, err, "other releases still need the registry credentials")
			assert.Equal(t, sharedSecret.Data, secret.Data)
		})
	}
}

func TestMergeMaps(t *testing.T) {
	dst := map[string]interface{}{
		"agents": map[string]interface{}{
			"useHostNetwork": true,
			"image":          map[string]interface{}{"tag": "latest"},
		},
		"datadog": map[string]interface{}{"apiKey": "abc"},
	}
	src := map[string]interface{}{
		"agents": map[string]interface{}{
			"useHostNetwork": false,
		},
		"newTopLevel": "value",
	}

	MergeValues(dst, src)

	assert.Equal(t, false, dst["agents"].(map[string]interface{})["useHostNetwork"])
	assert.Equal(t, "latest", dst["agents"].(map[string]interface{})["image"].(map[string]interface{})["tag"])
	assert.Equal(t, "abc", dst["datadog"].(map[string]interface{})["apiKey"])
	assert.Equal(t, "value", dst["newTopLevel"])
}

func TestMergeMapsOverridesMapWithNonMap(t *testing.T) {
	dst := map[string]interface{}{"agents": map[string]interface{}{"image": map[string]interface{}{"tag": "latest"}}}
	src := map[string]interface{}{"agents": "disabled"}

	MergeValues(dst, src)

	assert.Equal(t, "disabled", dst["agents"])
}

func TestBuildValuesConfiguresFakeintakeRemoteConfig(t *testing.T) {
	values := buildValues(
		chartParams{RCRootJSON: "root-json"},
		"kind-cluster",
		&fakeintake.FakeintakeOutput{URL: "http://fakeintake"},
		"cluster-agent-token",
	)

	expected := []interface{}{
		map[string]interface{}{"name": "DD_REMOTE_CONFIGURATION_RC_DD_URL", "value": "http://fakeintake"},
		map[string]interface{}{"name": "DD_REMOTE_CONFIGURATION_NO_TLS", "value": "true"},
		map[string]interface{}{"name": "DD_REMOTE_CONFIGURATION_NO_TLS_VALIDATION", "value": "true"},
		map[string]interface{}{"name": "DD_REMOTE_CONFIGURATION_CONFIG_ROOT", "value": "root-json"},
		map[string]interface{}{"name": "DD_REMOTE_CONFIGURATION_DIRECTOR_ROOT", "value": "root-json"},
		map[string]interface{}{"name": "DD_REMOTE_CONFIGURATION_REFRESH_INTERVAL", "value": "5s"},
	}

	assert.Subset(t, values["datadog"].(map[string]interface{})["env"], expected)
	assert.Subset(t, values["clusterAgent"].(map[string]interface{})["env"], expected)
}

func TestBuildValuesPointsEveryProductAtFakeintake(t *testing.T) {
	values := buildValues(chartParams{}, "kind-cluster", &fakeintake.FakeintakeOutput{URL: "http://fakeintake"}, "cluster-agent-token")

	// Logs fall back to the real intake over TCP unless they get their own URL and HTTP.
	expected := []interface{}{
		map[string]interface{}{"name": "DD_LOGS_CONFIG_LOGS_DD_URL", "value": "http://fakeintake"},
		map[string]interface{}{"name": "DD_LOGS_CONFIG_USE_HTTP", "value": "true"},
		map[string]interface{}{"name": "DD_APM_DD_URL", "value": "http://fakeintake"},
		map[string]interface{}{"name": "DD_PROCESS_CONFIG_PROCESS_DD_URL", "value": "http://fakeintake"},
		map[string]interface{}{"name": "DD_ORCHESTRATOR_EXPLORER_ORCHESTRATOR_DD_URL", "value": "http://fakeintake"},
	}
	assert.Subset(t, values["datadog"].(map[string]interface{})["env"], expected)
	assert.Equal(t, "http://fakeintake", values["datadog"].(map[string]interface{})["dd_url"])
}

func TestMergeMapsAddsToEnv(t *testing.T) {
	dst := map[string]interface{}{"datadog": map[string]interface{}{"env": []interface{}{
		map[string]interface{}{"name": "DD_LOGS_CONFIG_LOGS_DD_URL", "value": "http://fakeintake"},
		map[string]interface{}{"name": "DD_LOG_LEVEL", "value": "info"},
	}}}
	src := map[string]interface{}{"datadog": map[string]interface{}{"env": []interface{}{
		map[string]interface{}{"name": "DD_LOG_LEVEL", "value": "debug"},
	}}}

	MergeValues(dst, src)

	// The fakeintake routing stays, and the caller's value wins for a variable set on both sides.
	assert.Equal(t, []interface{}{
		map[string]interface{}{"name": "DD_LOGS_CONFIG_LOGS_DD_URL", "value": "http://fakeintake"},
		map[string]interface{}{"name": "DD_LOG_LEVEL", "value": "debug"},
	}, dst["datadog"].(map[string]interface{})["env"])
}

func TestBuildValuesPullSecret(t *testing.T) {
	values := buildValues(chartParams{PullSecret: "registry-credentials"}, "c", nil, "token")
	want := []interface{}{map[string]interface{}{"name": "registry-credentials"}}
	for _, section := range []string{"agents", "clusterAgent", "clusterChecksRunner", "otelAgentGateway"} {
		image := values[section].(map[string]interface{})["image"].(map[string]interface{})
		assert.Equal(t, want, image["pullSecrets"], section)
	}

	values = buildValues(chartParams{}, "c", nil, "token")
	assert.NotContains(t, values["agents"].(map[string]interface{})["image"], "pullSecrets", "no Secret without credentials")
}
