// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package redact

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

//goland:noinspection ALL
var avoidOptUnstructured *unstructured.Unstructured

func BenchmarkScrubCRManifest1(b *testing.B)    { benchmarkScrubCRManifest(1, b) }
func BenchmarkScrubCRManifest10(b *testing.B)   { benchmarkScrubCRManifest(10, b) }
func BenchmarkScrubCRManifest100(b *testing.B)  { benchmarkScrubCRManifest(100, b) }
func BenchmarkScrubCRManifest1000(b *testing.B) { benchmarkScrubCRManifest(1000, b) }

func benchmarkScrubCRManifest(nbCustomResources int, b *testing.B) {
	customResourcesBenchmarks := make([]*unstructured.Unstructured, nbCustomResources)
	customResourcesToBenchmark := make([]*unstructured.Unstructured, nbCustomResources)
	c := &unstructured.Unstructured{}

	// Initialize the slices with empty maps to avoid nil pointer dereferences
	for i := range nbCustomResources {
		customResourcesBenchmarks[i] = &unstructured.Unstructured{
			Object: map[string]interface{}{},
		}
		customResourcesToBenchmark[i] = &unstructured.Unstructured{
			Object: map[string]interface{}{},
		}
	}

	scrubber := NewDefaultDataScrubber()
	for _, testCase := range getCRScrubCases() {
		customResourcesToBenchmark = append(customResourcesToBenchmark, testCase.input)
	}
	for i := 0; i < nbCustomResources; i++ {
		customResourcesBenchmarks = append(customResourcesBenchmarks, customResourcesToBenchmark...)
	}
	b.ResetTimer()

	b.Run("simplified", func(b *testing.B) {
		for n := 0; n < b.N; n++ {
			for _, c := range customResourcesBenchmarks {
				ScrubCRManifest(c, scrubber)
			}
		}
	})
	avoidOptUnstructured = c
}
func TestScrubMapWithoutParentSensitive(t *testing.T) {
	scrubber := NewDefaultDataScrubber()
	m := map[string]interface{}{
		"password": "abcdef",
		"dog":      "cat",
	}
	scrubMap(m, scrubber, false)
	assert.Equal(t, map[string]interface{}{
		"password": "********",
		"dog":      "cat",
	}, m)
}

func TestScrubMapWithParentSensitive(t *testing.T) {
	scrubber := NewDefaultDataScrubber()
	m := map[string]interface{}{
		"password": "abcdef",
		"dog":      "cat",
	}
	scrubMap(m, scrubber, true)
	assert.Equal(t, map[string]interface{}{
		"password": "********",
		"dog":      "********",
	}, m)
}

func TestScrubSliceWithoutParentSensitive(t *testing.T) {
	scrubber := NewDefaultDataScrubber()
	slice := []interface{}{
		"password=abc",
		"dog",
	}
	scrubSlice(slice, scrubber, false)
	assert.Equal(t, []interface{}{
		"********",
		"dog",
	}, slice)
}

func TestScrubSliceWithParentSensitive(t *testing.T) {
	scrubber := NewDefaultDataScrubber()
	slice := []interface{}{
		"cat",
		"dog",
	}
	scrubSlice(slice, scrubber, true)
	assert.Equal(t, []interface{}{
		"********",
		"********",
	}, slice)
}

func TestScrubEnv(t *testing.T) {
	scrubber := NewDefaultDataScrubber()
	env := []interface{}{
		map[string]interface{}{
			"name":  "name",
			"value": "cat",
		},
		map[string]interface{}{
			"name":  "API_KEY",
			"value": "secret1",
		},
		map[string]interface{}{
			"name":  "HF_TOKEN",
			"value": "secret2",
		},
		map[string]interface{}{
			"name":  "MAX_TOKENS",
			"value": "1024",
		},
		map[string]interface{}{
			"name":  "DD_AUTH_TOKEN_FILE_PATH",
			"value": "/var/run/datadog/token",
		},
	}
	scrubEnv(env, scrubber, false)
	assert.Equal(t, []interface{}{
		map[string]interface{}{
			"name":  "name",
			"value": "cat",
		},
		map[string]interface{}{
			"name":  "API_KEY",
			"value": "********",
		},
		map[string]interface{}{
			"name":  "HF_TOKEN",
			"value": "********",
		},
		map[string]interface{}{
			"name":  "MAX_TOKENS",
			"value": "1024",
		},
		map[string]interface{}{
			"name":  "DD_AUTH_TOKEN_FILE_PATH",
			"value": "/var/run/datadog/token",
		},
	}, env)
}

func TestScrubEnvMap(t *testing.T) {
	scrubber := NewDefaultDataScrubber()
	env := map[string]interface{}{
		"MODEL_NAME":              "model",
		"API_KEY":                 "secret1",
		"HF_TOKEN":                "secret2",
		"MAX_TOKENS":              "1024",
		"DD_AUTH_TOKEN_FILE_PATH": "/var/run/datadog/token",
	}
	scrubEnvMap(env, scrubber, false)
	assert.Equal(t, map[string]interface{}{
		"MODEL_NAME":              "model",
		"API_KEY":                 "********",
		"HF_TOKEN":                "********",
		"MAX_TOKENS":              "1024",
		"DD_AUTH_TOKEN_FILE_PATH": "/var/run/datadog/token",
	}, env)
}

func TestScrubCRManifest(t *testing.T) {
	scrubber := NewDefaultDataScrubber()
	tests := getCRScrubCases()
	scrubber.AddCustomSensitiveWords([]string{"color"})

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			ScrubCRManifest(tc.input, scrubber)
			assert.Equal(t, tc.expected, tc.input)
		})
	}
}

func TestScrubCRManifestTopLevelFields(t *testing.T) {
	scrubber := NewDefaultDataScrubber()
	scrubber.AddCustomSensitiveWords([]string{"private_value"})
	r := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "configuration.konghq.com/v1",
		"kind":       "KongPlugin",
		"metadata":   map[string]interface{}{"name": "secret-plugin"},
		"plugin":     "openid-connect",
		"config": map[string]interface{}{
			"client_secret": []interface{}{"inline-secret"},
			"issuer":        "https://example.com",
			"nested":        map[string]interface{}{"private_value": "custom-secret"},
		},
		"password": "top-level-secret",
		"status":   map[string]interface{}{"client_secret": "status-secret"},
	}}
	expected := r.DeepCopy()
	expected.Object["config"] = map[string]interface{}{
		"client_secret": []interface{}{"********"},
		"issuer":        "https://example.com",
		"nested":        map[string]interface{}{"private_value": "********"},
	}
	expected.Object["password"] = "********"
	expected.Object["status"] = map[string]interface{}{"client_secret": "********"}

	ScrubCRManifest(r, scrubber)
	assert.Equal(t, expected, r)
}

func TestScrubCRManifestSNMPCredentials(t *testing.T) {
	r := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "datadoghq.com/v1alpha1",
		"kind":       "DatadogInstrumentation",
		"metadata":   map[string]interface{}{"name": "snmp-device"},
		"spec": map[string]interface{}{
			"config": map[string]interface{}{
				"checks": []interface{}{
					map[string]interface{}{
						"integration": "snmp",
						"instances": []interface{}{
							map[string]interface{}{
								"ip_address":         "10.0.0.1",
								"port":               int64(161),
								"user":               "monitor",
								"community_name":     "public-name",
								"community_string":   "canary-community",
								"community_strings":  []interface{}{"canary-community-1", "canary-community-2"},
								"authKey":            "canary-auth-key",
								"auth_key":           "canary-auth-key",
								"privKey":            "canary-priv-key",
								"priv_key":           "canary-priv-key",
								"authentication_key": "canary-auth-key",
								"privacy_key":        "canary-priv-key",
							},
						},
					},
				},
			},
		},
	}}
	expected := r.DeepCopy()
	expected.Object["spec"] = map[string]interface{}{
		"config": map[string]interface{}{
			"checks": []interface{}{
				map[string]interface{}{
					"integration": "snmp",
					"instances": []interface{}{
						map[string]interface{}{
							"ip_address":         "10.0.0.1",
							"port":               int64(161),
							"user":               "monitor",
							"community_name":     "public-name",
							"community_string":   "********",
							"community_strings":  []interface{}{"********", "********"},
							"authKey":            "********",
							"auth_key":           "********",
							"privKey":            "********",
							"priv_key":           "********",
							"authentication_key": "********",
							"privacy_key":        "********",
						},
					},
				},
			},
		},
	}

	ScrubCRManifest(r, NewDefaultDataScrubber())
	assert.Equal(t, expected, r)
}

func getCRScrubCases() map[string]struct {
	input    *unstructured.Unstructured
	expected *unstructured.Unstructured
} {
	tests := map[string]struct {
		input    *unstructured.Unstructured
		expected *unstructured.Unstructured
	}{
		"custom sensitive word": {
			input: &unstructured.Unstructured{
				Object: map[string]interface{}{
					"spec": map[string]interface{}{
						"color": "red",
					},
				},
			},
			expected: &unstructured.Unstructured{
				Object: map[string]interface{}{
					"spec": map[string]interface{}{
						"color": "********",
					},
				},
			},
		},
		"sensitive slice": {
			input: &unstructured.Unstructured{
				Object: map[string]interface{}{
					"spec": map[string]interface{}{
						"password": []interface{}{"mypassword", "supersecret", "afztyerbzio1234"},
					},
				},
			},
			expected: &unstructured.Unstructured{
				Object: map[string]interface{}{
					"spec": map[string]interface{}{
						"password": []interface{}{"********", "********", "********"},
					},
				},
			},
		},
		"sensitive map": {
			input: &unstructured.Unstructured{
				Object: map[string]interface{}{
					"spec": map[string]interface{}{
						"password": "mypassword",
					},
				},
			},
			expected: &unstructured.Unstructured{
				Object: map[string]interface{}{
					"spec": map[string]interface{}{
						"password": "********",
					},
				},
			},
		},
		"sensitive env": {
			input: &unstructured.Unstructured{
				Object: map[string]interface{}{
					"spec": map[string]interface{}{
						"env": []interface{}{
							map[string]interface{}{
								"name":  "password",
								"value": "mypassword",
							},
							map[string]interface{}{
								"name":  "API_KEY",
								"value": "secret1",
							},
						},
					},
				},
			},
			expected: &unstructured.Unstructured{
				Object: map[string]interface{}{
					"spec": map[string]interface{}{
						"env": []interface{}{
							map[string]interface{}{
								"name":  "password",
								"value": "********",
							},
							map[string]interface{}{
								"name":  "API_KEY",
								"value": "********",
							},
						},
					},
				},
			},
		},
		"sensitive map-form env": {
			input: &unstructured.Unstructured{
				Object: map[string]interface{}{
					"spec": map[string]interface{}{
						"env": map[string]interface{}{
							"MODEL_NAME": "model",
							"API_KEY":    "secret1",
							"HF_TOKEN":   "secret2",
						},
					},
				},
			},
			expected: &unstructured.Unstructured{
				Object: map[string]interface{}{
					"spec": map[string]interface{}{
						"env": map[string]interface{}{
							"MODEL_NAME": "model",
							"API_KEY":    "********",
							"HF_TOKEN":   "********",
						},
					},
				},
			},
		},
		"sensitive parent with nested map": {
			input: &unstructured.Unstructured{
				Object: map[string]interface{}{
					"spec": map[string]interface{}{
						"credentials": map[string]interface{}{
							"map": map[string]interface{}{
								"val": "mypassword",
							},
						},
					},
				},
			},
			expected: &unstructured.Unstructured{
				Object: map[string]interface{}{
					"spec": map[string]interface{}{
						"credentials": map[string]interface{}{
							"map": map[string]interface{}{
								"val": "********",
							},
						},
					},
				},
			},
		},
		"sensitive parent with nested slice": {
			input: &unstructured.Unstructured{
				Object: map[string]interface{}{
					"spec": map[string]interface{}{
						"credentials": map[string]interface{}{
							"slice": []interface{}{
								"item",
								"item2",
							},
						},
					},
				},
			},
			expected: &unstructured.Unstructured{
				Object: map[string]interface{}{
					"spec": map[string]interface{}{
						"credentials": map[string]interface{}{
							"slice": []interface{}{
								"********",
								"********",
							},
						},
					},
				},
			},
		},
		"sensitive parent with nested env": {
			input: &unstructured.Unstructured{
				Object: map[string]interface{}{
					"spec": map[string]interface{}{
						"credentials": map[string]interface{}{
							"env": []interface{}{
								map[string]interface{}{
									"name":  "name",
									"value": "cat",
								},
								map[string]interface{}{
									"name":  "DD_NAME",
									"value": "dog",
								},
							},
						},
					},
				},
			},
			expected: &unstructured.Unstructured{
				Object: map[string]interface{}{
					"spec": map[string]interface{}{
						"credentials": map[string]interface{}{
							"env": []interface{}{
								map[string]interface{}{
									"name":  "name",
									"value": "********",
								},
								map[string]interface{}{
									"name":  "DD_NAME",
									"value": "********",
								},
							},
						},
					},
				},
			},
		},
		"unexcepted env type": {
			input: &unstructured.Unstructured{
				Object: map[string]interface{}{
					"spec": map[string]interface{}{
						"env": []interface{}{"cat", "dog"},
					},
				},
			},
			expected: &unstructured.Unstructured{
				Object: map[string]interface{}{
					"spec": map[string]interface{}{
						"env": []interface{}{"cat", "dog"},
					},
				},
			},
		},
		"env missing value or name": {
			input: &unstructured.Unstructured{
				Object: map[string]interface{}{
					"spec": map[string]interface{}{
						"env": []interface{}{
							map[string]interface{}{
								"name": "password",
							},
							map[string]interface{}{
								"value": "cat",
							},
						},
					},
				},
			},
			expected: &unstructured.Unstructured{
				Object: map[string]interface{}{
					"spec": map[string]interface{}{
						"env": []interface{}{
							map[string]interface{}{
								"name": "password",
							},
							map[string]interface{}{
								"value": "cat",
							},
						},
					},
				},
			},
		},
		"interger value": {
			input: &unstructured.Unstructured{
				Object: map[string]interface{}{
					"spec": map[string]interface{}{
						"password": 123,
					},
				},
			},
			expected: &unstructured.Unstructured{
				Object: map[string]interface{}{
					"spec": map[string]interface{}{
						"password": 123,
					},
				},
			},
		},
	}
	return tests
}

func TestScrubUnstructured(t *testing.T) {
	r := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "example.com/v1",
		"kind":       "Widget",
		"metadata": map[string]interface{}{
			"name": "app",
			"annotations": map[string]interface{}{
				kubectlLastAppliedConfigAnnotation: "applied",
				"settings":                         `{"password":"sensitive-value"}`,
			},
			"labels": map[string]interface{}{consulOriginalPodAnnotation: "original", "app": "web"},
		},
		"spec": map[string]interface{}{"password": "sensitive-value", "port": "8080"},
	}}
	ScrubUnstructured(r, NewDefaultDataScrubber())
	assert.Equal(t, "app", r.GetName())
	assert.Equal(t, "Widget", r.GetKind())
	assert.Equal(t, map[string]string{
		kubectlLastAppliedConfigAnnotation: redactedAnnotationValue,
		"settings":                         `{"password":"********"}`,
	}, r.GetAnnotations())
	assert.Equal(t, map[string]string{consulOriginalPodAnnotation: redactedAnnotationValue, "app": "web"}, r.GetLabels())
	assert.Equal(t, map[string]interface{}{"password": redactedSecret, "port": "8080"}, r.Object["spec"])
}

func TestScrubUnstructuredWithoutMetadata(t *testing.T) {
	r := &unstructured.Unstructured{Object: map[string]interface{}{"spec": map[string]interface{}{"port": "8080"}}}
	ScrubUnstructured(r, NewDefaultDataScrubber())
	assert.Equal(t, map[string]interface{}{"spec": map[string]interface{}{"port": "8080"}}, r.Object)
}

func TestScrubUnstructuredCronJobTemplateMetadata(t *testing.T) {
	for _, withPodSpec := range []bool{false, true} {
		name := "without pod spec"
		if withPodSpec {
			name = "with pod spec"
		}
		t.Run(name, func(t *testing.T) {
			jobTemplate := map[string]interface{}{
				"metadata": map[string]interface{}{
					"name": "job",
					"annotations": map[string]interface{}{
						kubectlLastAppliedConfigAnnotation: "annotation-canary",
						"settings":                         `{"password":"annotation-canary"}`,
					},
					"labels":  map[string]interface{}{consulOriginalPodAnnotation: "label-canary", "app": "web"},
					"unknown": "preserved",
				},
			}
			if withPodSpec {
				jobTemplate["spec"] = map[string]interface{}{"template": map[string]interface{}{"spec": map[string]interface{}{}}}
			}
			r := &unstructured.Unstructured{Object: map[string]interface{}{
				"apiVersion": "batch/v1",
				"kind":       "CronJob",
				"spec":       map[string]interface{}{"jobTemplate": jobTemplate},
			}}

			ScrubUnstructured(r, NewDefaultDataScrubber())

			assert.Equal(t, map[string]interface{}{
				"name": "job",
				"annotations": map[string]interface{}{
					kubectlLastAppliedConfigAnnotation: redactedAnnotationValue,
					"settings":                         `{"password":"********"}`,
				},
				"labels":  map[string]interface{}{consulOriginalPodAnnotation: redactedAnnotationValue, "app": "web"},
				"unknown": "preserved",
			}, jobTemplate["metadata"])
		})
	}
}

func TestScrubUnstructuredPodSpecs(t *testing.T) {
	for _, tc := range []struct {
		apiVersion string
		kind       string
		path       []string
	}{
		{"v1", "Pod", nil},
		{"v1", "PodTemplate", []string{"template"}},
		{"v1", "ReplicationController", []string{"spec", "template"}},
		{"apps/v1", "Deployment", []string{"spec", "template"}},
		{"apps/v1", "DaemonSet", []string{"spec", "template"}},
		{"apps/v1", "StatefulSet", []string{"spec", "template"}},
		{"apps/v1", "ReplicaSet", []string{"spec", "template"}},
		{"batch/v1", "Job", []string{"spec", "template"}},
		{"batch/v1", "CronJob", []string{"spec", "jobTemplate", "spec", "template"}},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			header := map[string]interface{}{"name": "X-API-Key", "value": "header-canary"}
			object := map[string]interface{}{"spec": map[string]interface{}{
				"containers": []interface{}{map[string]interface{}{
					"name":    "app",
					"command": []interface{}{"app", "--password", "command-canary"},
					"livenessProbe": map[string]interface{}{"httpGet": map[string]interface{}{
						"httpHeaders": []interface{}{header},
					}},
				}},
			}}
			for i := len(tc.path) - 1; i >= 0; i-- {
				object = map[string]interface{}{tc.path[i]: object}
			}
			r := &unstructured.Unstructured{Object: object}
			r.SetAPIVersion(tc.apiVersion)
			r.SetKind(tc.kind)

			scrubber := NewDefaultDataScrubber()
			scrubber.AddCustomSensitiveWords([]string{"api-key"})
			ScrubUnstructured(r, scrubber)

			containers, _, err := unstructured.NestedSlice(r.Object, append(tc.path, "spec", "containers")...)
			if !assert.NoError(t, err) || !assert.Len(t, containers, 1) {
				return
			}
			container := containers[0].(map[string]interface{})
			assert.Equal(t, []interface{}{"app", redactedSecret, redactedSecret}, container["command"])
			headers, _, err := unstructured.NestedSlice(container, "livenessProbe", "httpGet", "httpHeaders")
			assert.NoError(t, err)
			assert.Equal(t, []interface{}{map[string]interface{}{"name": "X-API-Key", "value": redactedSecret}}, headers)
		})
	}
}

func TestScrubUnstructuredEmbeddedContainers(t *testing.T) {
	for _, field := range []string{"containers", "initContainers", "ephemeralContainers"} {
		t.Run(field, func(t *testing.T) {
			container := map[string]interface{}{
				"name":    "app",
				"command": []interface{}{"app", "--password"},
				"args":    []interface{}{"command-canary", "--api_key=args-canary", "--port=8080"},
				"unknown": map[string]interface{}{"generation": int64(9007199254740993)},
			}
			expected := map[string]interface{}{
				"name":    "app",
				"command": []interface{}{"app", redactedSecret},
				"args":    []interface{}{redactedSecret, redactedSecret, "--port=8080"},
				"unknown": map[string]interface{}{"generation": int64(9007199254740993)},
			}
			for _, probe := range []string{"livenessProbe", "readinessProbe", "startupProbe"} {
				container[probe] = map[string]interface{}{
					"exec": map[string]interface{}{"command": []interface{}{"app", "--password", "probe-command-canary"}},
					"httpGet": map[string]interface{}{"httpHeaders": []interface{}{
						map[string]interface{}{"name": "X-API_KEY", "value": "header-canary"},
						map[string]interface{}{"name": "Accept", "value": "application/json"},
					}},
				}
				expected[probe] = map[string]interface{}{
					"exec": map[string]interface{}{"command": []interface{}{"app", redactedSecret, redactedSecret}},
					"httpGet": map[string]interface{}{"httpHeaders": []interface{}{
						map[string]interface{}{"name": "X-API_KEY", "value": redactedSecret},
						map[string]interface{}{"name": "Accept", "value": "application/json"},
					}},
				}
			}
			// Custom resources need not put their container lists under a Pod spec.
			r := &unstructured.Unstructured{Object: map[string]interface{}{
				"apiVersion": "example.com/v1", "kind": "Widget",
				"spec": map[string]interface{}{"workload": map[string]interface{}{field: []interface{}{container}}},
			}}

			ScrubUnstructured(r, NewDefaultDataScrubber())

			assert.Equal(t, expected, container)
		})
	}
}

func TestScrubUnstructuredMalformedEmbeddedContainers(t *testing.T) {
	for _, field := range []string{"containers", "initContainers", "ephemeralContainers"} {
		t.Run(field, func(t *testing.T) {
			workload := map[string]interface{}{
				field: []interface{}{map[string]interface{}{
					"args": []interface{}{"--password", "command-canary"},
					"env":  "invalid-container-env",
				}},
				"port": "8080",
			}
			r := &unstructured.Unstructured{Object: map[string]interface{}{
				"apiVersion": "example.com/v1", "kind": "Widget", "spec": workload,
			}}

			ScrubUnstructured(r, NewDefaultDataScrubber())

			assert.Equal(t, map[string]interface{}{field: redactedSecret, "port": "8080"}, workload)
		})
	}
}
