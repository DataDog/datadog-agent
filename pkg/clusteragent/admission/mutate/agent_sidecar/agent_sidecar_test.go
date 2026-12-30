// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

package agentsidecar

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"

	mutatecommon "github.com/DataDog/datadog-agent/pkg/clusteragent/admission/mutate/common"
	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	"github.com/DataDog/datadog-agent/pkg/config/model"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes/apiserver/common/namespace"
)

const commonRegistry = "gcr.io/datadoghq"
const testNamespace = "test-namespace"

func TestInjectAgentSidecar(t *testing.T) {
	mockConfig := configmock.New(t)
	mockConfig.SetInTest("admission_controller.agent_sidecar.container_registry", commonRegistry)
	tests := []struct {
		Name                      string
		Pod                       *corev1.Pod
		provider                  string
		profilesJSON              string
		ExpectError               bool
		ExpectInjection           bool
		KubernetesAPILogging      bool
		TLSEnabled                bool
		TLSCopyCAConfigMap        bool
		DryRun                    *bool
		ExpectedPodAfterInjection func() *corev1.Pod
	}{
		{
			Name:                      "should return error for nil pod",
			Pod:                       nil,
			provider:                  "",
			profilesJSON:              "",
			ExpectError:               true,
			ExpectInjection:           false,
			KubernetesAPILogging:      false,
			ExpectedPodAfterInjection: func() *corev1.Pod { return nil },
		},
		{
			Name: "should inject sidecar if no sidecar present, no provider set",
			Pod: &corev1.Pod{
				Name: "pod-name",
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{Name: "container-name"},
					},
				},
			},
			provider: "",
			profilesJSON: `[{
				"securityContext": {
					"readOnlyRootFilesystem": true
				}
			}]`,
			ExpectError:     false,
			ExpectInjection: true,
			ExpectedPodAfterInjection: func() *corev1.Pod {
				webhook := NewWebhook(mockConfig)
				sidecar := webhook.getDefaultSidecarTemplate()
				sidecar.VolumeMounts = readOnlyRootFilesystemVolumeMounts

				webhook.addSecurityConfigToAgent(sidecar)
				return &corev1.Pod{
					Name: "pod-name",
					Spec: corev1.PodSpec{
						InitContainers: []corev1.Container{*webhook.getSecurityInitTemplate()},
						Containers: []corev1.Container{
							{Name: "container-name"},
							*sidecar,
						},
						Volumes: readOnlyRootFilesystemVolumes,
					},
				}
			},
		},
		{
			Name: "should inject sidecar, no security features if default overridden to false",
			Pod: &corev1.Pod{
				Name: "pod-name",
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{Name: "container-name"},
					},
				},
			},
			provider: "",
			profilesJSON: `[{
				"securityContext": {
					"readOnlyRootFilesystem": false
				}
			}]`,
			ExpectError:     false,
			ExpectInjection: true,
			ExpectedPodAfterInjection: func() *corev1.Pod {
				sidecar := *NewWebhook(mockConfig).getDefaultSidecarTemplate()
				// Records the false readOnlyRootFilesystem but doesn't add the initContainers, volumes and mounts
				sidecar.SecurityContext = &corev1.SecurityContext{
					ReadOnlyRootFilesystem: new(false),
				}
				return &corev1.Pod{
					Name: "pod-name",
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{Name: "container-name"},
							sidecar,
						},
					},
				}
			},
		},
		{
			Name: "should inject sidecar, no security features if default overridden to false and eks logging enabled",
			Pod: &corev1.Pod{
				Name: "pod-name",
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{Name: "container-name"},
					},
				},
			},
			provider: "",
			profilesJSON: `[{
				"securityContext": {
					"readOnlyRootFilesystem": false
				}
			}]`,
			ExpectError:          false,
			KubernetesAPILogging: true,
			ExpectInjection:      true,
			ExpectedPodAfterInjection: func() *corev1.Pod {
				sidecar := *NewWebhook(mockConfig).getDefaultSidecarTemplate()
				// Records the false readOnlyRootFilesystem but doesn't add the initContainers, volumes and mounts
				sidecar.SecurityContext = &corev1.SecurityContext{
					ReadOnlyRootFilesystem: new(false),
				}
				sidecar.VolumeMounts = kubernetesAPILoggingVolumeMounts
				return &corev1.Pod{
					Name: "pod-name",
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{Name: "container-name"},
							sidecar,
						},
						Volumes: kubernetesAPILoggingVolumes,
					},
				}
			},
		},
		{
			Name: "should inject sidecar, security features enabled and eks logging enabled",
			Pod: &corev1.Pod{
				Name: "pod-name",
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{Name: "container-name"},
					},
				},
			},
			provider: "",
			profilesJSON: `[{
				"securityContext": {
					"readOnlyRootFilesystem": true
				}
			}]`,
			ExpectError:          false,
			KubernetesAPILogging: true,
			ExpectInjection:      true,
			ExpectedPodAfterInjection: func() *corev1.Pod {
				webhook := NewWebhook(mockConfig)
				sidecar := webhook.getDefaultSidecarTemplate()
				// Records the false readOnlyRootFilesystem but doesn't add the initContainers, volumes and mounts
				sidecar.SecurityContext = &corev1.SecurityContext{
					ReadOnlyRootFilesystem: new(false),
				}
				sidecar.VolumeMounts = readOnlyRootFilesystemVolumeMounts
				webhook.addSecurityConfigToAgent(sidecar)
				return &corev1.Pod{
					Name: "pod-name",
					Spec: corev1.PodSpec{
						InitContainers: []corev1.Container{*webhook.getSecurityInitTemplate()},
						Containers: []corev1.Container{
							{Name: "container-name"},
							*sidecar,
						},
						Volumes: readOnlyRootFilesystemVolumes,
					},
				}
			},
		},
		{
			Name: "idempotency test: should not inject sidecar if sidecar already exists",
			Pod: &corev1.Pod{
				Name: "pod-name",
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{Name: "container-name"},
						{Name: agentSidecarContainerName},
					},
				},
			},
			provider:        "",
			profilesJSON:    "[]",
			ExpectError:     false,
			ExpectInjection: false,
			ExpectedPodAfterInjection: func() *corev1.Pod {
				return &corev1.Pod{
					Name: "pod-name",
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{Name: "container-name"},
							{Name: agentSidecarContainerName},
						},
					},
				}
			},
		},
		{
			Name: "should skip injecting sidecar when sidecar already exists",
			Pod: &corev1.Pod{
				Name: "pod-name",
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{Name: "container-name"},
						*NewWebhook(mockConfig).getDefaultSidecarTemplate(),
					},
				},
			},
			provider:        "",
			profilesJSON:    "[]",
			ExpectError:     false,
			ExpectInjection: false,
			ExpectedPodAfterInjection: func() *corev1.Pod {
				return &corev1.Pod{
					Name: "pod-name",
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{Name: "container-name"},
							*NewWebhook(mockConfig).getDefaultSidecarTemplate(),
						},
					},
				}
			},
		},
		{
			Name: "should inject sidecar if no sidecar present, no provider set, owned by Job",
			Pod: &corev1.Pod{
				Name: "pod-name",
				OwnerReferences: []metav1.OwnerReference{
					{
						APIVersion: "batch/v1",
						Kind:       "Job",
					},
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{Name: "container-name"},
					},
				},
			},
			provider: "",
			profilesJSON: `[{
				"securityContext": {
					"readOnlyRootFilesystem": false
				}
			}]`,
			ExpectError:     false,
			ExpectInjection: true,
			ExpectedPodAfterInjection: func() *corev1.Pod {
				defaultContainer := *NewWebhook(mockConfig).getDefaultSidecarTemplate()
				// Update envvar when pod owned by Job
				defaultContainer.Env = append(defaultContainer.Env, corev1.EnvVar{
					Name:  "DD_AUTO_EXIT_NOPROCESS_ENABLED",
					Value: "true",
				})
				defaultContainer.SecurityContext = &corev1.SecurityContext{
					ReadOnlyRootFilesystem: new(false),
				}
				return &corev1.Pod{
					Name: "pod-name",
					OwnerReferences: []metav1.OwnerReference{
						{
							APIVersion: "batch/v1",
							Kind:       "Job",
						},
					},
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{Name: "container-name"},
							defaultContainer,
						},
					},
				}
			},
		},
		{
			Name: "should inject sidecar if no sidecar present, with supported provider",
			Pod: &corev1.Pod{
				Name: "pod-name",
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{Name: "container-name"},
					},
				},
			},
			provider: "fargate",
			profilesJSON: `[{
				"securityContext": {
					"readOnlyRootFilesystem": true
				}
			}]`,
			ExpectError:     false,
			ExpectInjection: true,
			ExpectedPodAfterInjection: func() *corev1.Pod {
				webhook := NewWebhook(mockConfig)
				sidecar := webhook.getDefaultSidecarTemplate()
				sidecar.VolumeMounts = readOnlyRootFilesystemVolumeMounts
				webhook.addSecurityConfigToAgent(sidecar)
				_, _ = withEnvOverrides(
					sidecar,
					corev1.EnvVar{
						Name:  "DD_EKS_FARGATE",
						Value: "true",
					},
					corev1.EnvVar{
						Name:  "DD_APM_RECEIVER_SOCKET",
						Value: "/var/run/datadog/apm.socket",
					},
					corev1.EnvVar{
						Name:  "DD_DOGSTATSD_SOCKET",
						Value: "/var/run/datadog/dsd.socket",
					},
				)

				sidecar.VolumeMounts = append(sidecar.VolumeMounts, []corev1.VolumeMount{
					{
						Name:      "ddsockets",
						MountPath: "/var/run/datadog",
						ReadOnly:  false,
					},
				}...)

				return &corev1.Pod{
					Name: "pod-name",
					Annotations: map[string]string{
						mutatecommon.K8sAutoscalerSafeToEvictVolumesAnnotation: "ddsockets",
					},
					Spec: corev1.PodSpec{
						ShareProcessNamespace: new(true),
						InitContainers:        []corev1.Container{*webhook.getSecurityInitTemplate()},
						Containers: []corev1.Container{
							{
								Name: "container-name",
								Env: []corev1.EnvVar{
									{
										Name:  "DD_TRACE_AGENT_URL",
										Value: "unix:///var/run/datadog/apm.socket",
									},
									{
										Name:  "DD_DOGSTATSD_URL",
										Value: "unix:///var/run/datadog/dsd.socket",
									},
								},
								VolumeMounts: []corev1.VolumeMount{
									{
										Name:      "ddsockets",
										MountPath: "/var/run/datadog",
										ReadOnly:  false,
									},
								},
							},
							*sidecar,
						},
						Volumes: append(readOnlyRootFilesystemVolumes,
							corev1.Volume{
								Name:     "ddsockets",
								EmptyDir: &corev1.EmptyDirVolumeSource{},
							},
						),
					},
				}
			},
		},
		{
			Name: "should inject sidecar if no sidecar present, with supported provider, and profile overrides should apply",
			Pod: &corev1.Pod{
				Name: "pod-name",
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{Name: "container-name"},
					},
				},
			},
			provider: "fargate",
			profilesJSON: `[{
		    "env": [
		        {"name": "ENV_VAR_1", "valueFrom": {"secretKeyRef": {"name": "my-secret", "key": "secret-key"}}},
		        {"name": "ENV_VAR_2", "value": "value2"}
		    ],
		    "resources": {
		        "limits": {
		            "cpu": "1",
		            "memory": "512Mi"
		        },
		        "requests": {
		            "cpu": "0.5",
		            "memory": "256Mi"
		        }
		    },
			"securityContext": {
				"readOnlyRootFilesystem": true
			}
		}]`,
			ExpectError:     false,
			ExpectInjection: true,
			ExpectedPodAfterInjection: func() *corev1.Pod {
				webhook := NewWebhook(mockConfig)
				sidecar := webhook.getDefaultSidecarTemplate()
				sidecar.VolumeMounts = readOnlyRootFilesystemVolumeMounts
				webhook.addSecurityConfigToAgent(sidecar)

				_, _ = withEnvOverrides(
					sidecar,
					corev1.EnvVar{
						Name:  "DD_EKS_FARGATE",
						Value: "true",
					},
					corev1.EnvVar{
						Name:  "DD_APM_RECEIVER_SOCKET",
						Value: "/var/run/datadog/apm.socket",
					},
					corev1.EnvVar{
						Name:  "DD_DOGSTATSD_SOCKET",
						Value: "/var/run/datadog/dsd.socket",
					},
					corev1.EnvVar{
						Name: "ENV_VAR_1",
						ValueFrom: &corev1.EnvVarSource{
							SecretKeyRef: &corev1.SecretKeySelector{
								Key:  "secret-key",
								Name: "my-secret",
							},
						},
					},
					corev1.EnvVar{
						Name:  "ENV_VAR_2",
						Value: "value2",
					},
				)

				_ = withResourceLimits(sidecar, corev1.ResourceRequirements{
					Limits:   corev1.ResourceList{"cpu": resource.MustParse("1"), "memory": resource.MustParse("512Mi")},
					Requests: corev1.ResourceList{"cpu": resource.MustParse("0.5"), "memory": resource.MustParse("256Mi")},
				})

				sidecar.VolumeMounts = append(sidecar.VolumeMounts, []corev1.VolumeMount{
					{
						Name:      "ddsockets",
						MountPath: "/var/run/datadog",
						ReadOnly:  false,
					},
				}...)

				return &corev1.Pod{
					Name: "pod-name",
					Annotations: map[string]string{
						mutatecommon.K8sAutoscalerSafeToEvictVolumesAnnotation: "ddsockets",
					},
					Spec: corev1.PodSpec{
						ShareProcessNamespace: new(true),
						InitContainers:        []corev1.Container{*webhook.getSecurityInitTemplate()},
						Containers: []corev1.Container{
							{
								Name: "container-name",
								Env: []corev1.EnvVar{
									{
										Name:  "DD_TRACE_AGENT_URL",
										Value: "unix:///var/run/datadog/apm.socket",
									},
									{
										Name:  "DD_DOGSTATSD_URL",
										Value: "unix:///var/run/datadog/dsd.socket",
									},
								},
								VolumeMounts: []corev1.VolumeMount{
									{
										Name:      "ddsockets",
										MountPath: "/var/run/datadog",
										ReadOnly:  false,
									},
								},
							},
							*sidecar,
						},
						Volumes: append(readOnlyRootFilesystemVolumes,
							corev1.Volume{
								Name:     "ddsockets",
								EmptyDir: &corev1.EmptyDirVolumeSource{},
							},
						),
					},
				}
			},
		},
		{
			Name: "should inject sidecar with TLS volume mounts and env vars when TLS enabled (self-managed)",
			Pod: &corev1.Pod{
				Name: "pod-name",
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{Name: "container-name"},
					},
				},
			},
			provider:           "",
			profilesJSON:       "[]",
			TLSEnabled:         true,
			TLSCopyCAConfigMap: false,
			ExpectError:        false,
			ExpectInjection:    true,
			ExpectedPodAfterInjection: func() *corev1.Pod {
				sidecar := *NewWebhook(mockConfig).getDefaultSidecarTemplate()

				// TLS env vars should be added
				sidecar.Env = append(sidecar.Env, []corev1.EnvVar{
					{Name: "DD_CLUSTER_TRUST_CHAIN_ENABLE_TLS_VERIFICATION", Value: "true"},
					{Name: "DD_CLUSTER_TRUST_CHAIN_CA_CERT_FILE_PATH", Value: caCertDirPath + "/ca.crt"},
				}...)
				// TLS volume mount should be added
				sidecar.VolumeMounts = append(sidecar.VolumeMounts, clusterCACertVolumeMount)

				return &corev1.Pod{
					Name: "pod-name",
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{Name: "container-name"},
							sidecar,
						},
						// TLS volume should be added
						Volumes: []corev1.Volume{clusterCACertVolume},
					},
				}
			},
		},
		{
			Name: "should inject sidecar with TLS env vars in dry-run mode",
			Pod: &corev1.Pod{
				Name: "pod-name",
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{Name: "container-name"},
					},
				},
			},
			provider:           "",
			profilesJSON:       "[]",
			TLSEnabled:         true,
			TLSCopyCAConfigMap: true,
			DryRun:             new(true),
			ExpectError:        false,
			ExpectInjection:    true,
			ExpectedPodAfterInjection: func() *corev1.Pod {
				sidecar := *NewWebhook(mockConfig).getDefaultSidecarTemplate()

				// TLS env vars should be added in dry-run mode
				sidecar.Env = append(sidecar.Env, []corev1.EnvVar{
					{Name: "DD_CLUSTER_TRUST_CHAIN_ENABLE_TLS_VERIFICATION", Value: "true"},
					{Name: "DD_CLUSTER_TRUST_CHAIN_CA_CERT_FILE_PATH", Value: caCertDirPath + "/ca.crt"},
				}...)
				// TLS volume mount should be added in dry-run mode
				sidecar.VolumeMounts = append(sidecar.VolumeMounts, clusterCACertVolumeMount)

				return &corev1.Pod{
					Name: "pod-name",
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{Name: "container-name"},
							sidecar,
						},
						// TLS volume should be added in dry-run mode
						Volumes: []corev1.Volume{clusterCACertVolume},
					},
				}
			},
		},
	}

	for _, test := range tests {
		t.Run(test.Name, func(tt *testing.T) {
			mockConfig := configmock.New(t)
			mockConfig.SetInTest("admission_controller.agent_sidecar.provider", test.provider)
			mockConfig.SetInTest("admission_controller.agent_sidecar.kubelet_api_logging.enabled", test.KubernetesAPILogging)
			mockConfig.SetInTest("admission_controller.agent_sidecar.profiles", test.profilesJSON)
			mockConfig.SetInTest("admission_controller.agent_sidecar.cluster_agent.tls_verification.enabled", test.TLSEnabled)
			mockConfig.SetInTest("admission_controller.agent_sidecar.cluster_agent.tls_verification.copy_ca_configmap", test.TLSCopyCAConfigMap)

			webhook := NewWebhook(mockConfig)

			apiClient := fake.NewSimpleClientset(&corev1.Secret{
				Name: agentSidecarSecretName, Namespace: testNamespace,
				Data: map[string][]byte{
					"api-key": []byte("api-key"),
					"token":   []byte("token"),
				},
			})
			injected, err := webhook.injectAgentSidecar(tt.Context(), test.Pod, testNamespace, nil, apiClient, test.DryRun)

			if test.ExpectError {
				assert.Error(tt, err, "expected non-nil error to be returned")
			} else {
				assert.NoError(tt, err, "expected returned error to be nil")
			}

			if test.ExpectInjection {
				assert.True(tt, injected)
			} else {
				assert.False(tt, injected)
			}

			expectedPod := test.ExpectedPodAfterInjection()
			if expectedPod == nil {
				assert.Nil(tt, test.Pod)
			} else {
				assert.NotNil(tt, test.Pod)
				assertJSONEqual(tt, normalizePod(expectedPod), normalizePod(test.Pod))
			}

		})
	}

}

func TestAgentSidecarSecretPrecheck(t *testing.T) {
	tests := []struct {
		name                string
		clusterAgentEnabled bool
		profilesJSON        string
		secret              *corev1.Secret
		apiError            error
		expectInjection     bool
		expectedReason      string
		expectedError       error
	}{
		{
			name:                "injects when required keys are present",
			clusterAgentEnabled: true,
			secret: &corev1.Secret{
				Name: agentSidecarSecretName, Namespace: testNamespace,
				Data: map[string][]byte{"api-key": []byte("api-key"), "token": []byte("token")},
			},
			expectInjection: true,
		},
		{
			name:                "injects without checking credentials overridden by a profile",
			clusterAgentEnabled: true,
			profilesJSON: `[{
                "env": [
					{"name": "DD_API_KEY", "valueFrom": {"secretKeyRef": {"name": "custom-api-key", "key": "key"}}},
					{"name": "DD_CLUSTER_AGENT_AUTH_TOKEN", "valueFrom": {"secretKeyRef": {"name": "custom-token", "key": "auth-token"}}}
                ]
            }]`,
			expectInjection: true,
		},
		{
			name:                "checks only credentials not overridden by a profile",
			clusterAgentEnabled: true,
			profilesJSON: `[{
                "env": [
					{"name": "DD_API_KEY", "value": "api-key"}
                ]
            }]`,
			secret: &corev1.Secret{
				Name: agentSidecarSecretName, Namespace: testNamespace,
				Data: map[string][]byte{"token": []byte("token")},
			},
			expectInjection: true,
		},
		{
			name:                "skips when a credential not overridden by a profile is missing",
			clusterAgentEnabled: true,
			profilesJSON: `[{
                "env": [
					{"name": "DD_API_KEY", "value": "api-key"}
                ]
            }]`,
			secret: &corev1.Secret{
				Name: agentSidecarSecretName, Namespace: testNamespace,
				Data: map[string][]byte{},
			},
			expectedReason: agentSidecarSkipReasonTokenNotFound,
			expectedError:  errAgentSidecarTokenNotFound,
		},
		{
			name:                "skips when Secret is missing",
			clusterAgentEnabled: true,
			expectedReason:      agentSidecarSkipReasonSecretNotFound,
			expectedError:       errAgentSidecarSecretNotFound,
		},
		{
			name:                "skips when API key is missing",
			clusterAgentEnabled: true,
			secret: &corev1.Secret{
				Name: agentSidecarSecretName, Namespace: testNamespace,
				Data: map[string][]byte{"token": []byte("token")},
			},
			expectedReason: agentSidecarSkipReasonAPIKeyNotFound,
			expectedError:  errAgentSidecarAPIKeyNotFound,
		},
		{
			name:                "skips when Cluster Agent token is missing",
			clusterAgentEnabled: true,
			secret: &corev1.Secret{
				Name: agentSidecarSecretName, Namespace: testNamespace,
				Data: map[string][]byte{"api-key": []byte("api-key")},
			},
			expectedReason: agentSidecarSkipReasonTokenNotFound,
			expectedError:  errAgentSidecarTokenNotFound,
		},
		{
			name:                "does not require token when Cluster Agent communication is disabled",
			clusterAgentEnabled: false,
			secret: &corev1.Secret{
				Name: agentSidecarSecretName, Namespace: testNamespace,
				Data: map[string][]byte{"api-key": []byte("api-key")},
			},
			expectInjection: true,
		},
		{
			name:                "preserves injection when Secret cannot be checked",
			clusterAgentEnabled: true,
			apiError:            apierrors.NewForbidden(corev1.Resource("secrets"), agentSidecarSecretName, errors.New("forbidden")),
			expectInjection:     true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			mockConfig := configmock.New(t)
			mockConfig.SetInTest("admission_controller.agent_sidecar.container_registry", commonRegistry)
			mockConfig.SetInTest("admission_controller.agent_sidecar.cluster_agent.enabled", test.clusterAgentEnabled)
			profilesJSON := test.profilesJSON
			if profilesJSON == "" {
				profilesJSON = "[]"
			}
			mockConfig.SetInTest("admission_controller.agent_sidecar.profiles", profilesJSON)

			objects := []runtime.Object{}
			if test.secret != nil {
				objects = append(objects, test.secret)
			}
			apiClient := fake.NewSimpleClientset(objects...)
			if test.apiError != nil {
				apiClient.PrependReactor("get", "secrets", func(ktesting.Action) (bool, runtime.Object, error) {
					return true, nil, test.apiError
				})
			}

			pod := &corev1.Pod{
				Name: "pod-name", Namespace: testNamespace,
				Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "app"}}},
			}
			injected, err := NewWebhook(mockConfig).injectAgentSidecar(t.Context(), pod, testNamespace, nil, apiClient, nil)

			assert.NoError(t, err)
			assert.Equal(t, test.expectInjection, injected)
			if test.expectInjection {
				assert.Len(t, pod.Spec.Containers, 2)
				assert.NotContains(t, pod.Annotations, agentSidecarInjectionStatusAnnotation)
				assert.NotContains(t, pod.Annotations, agentSidecarInjectionErrorAnnotation)
				return
			}

			assert.Len(t, pod.Spec.Containers, 1)
			assert.Equal(t, agentSidecarInjectionStatusSkipped, pod.Annotations[agentSidecarInjectionStatusAnnotation])
			assert.Equal(t, test.expectedError.Error(), pod.Annotations[agentSidecarInjectionErrorAnnotation])
			assert.Equal(t, test.expectedReason, agentSidecarSecretSkipReason(test.expectedError))
		})
	}
}

func TestAgentSidecarSecretPrecheckCleansFargateConfigVolumes(t *testing.T) {
	mockConfig := configmock.New(t)
	mockConfig.SetInTest("admission_controller.agent_sidecar.container_registry", commonRegistry)
	mockConfig.SetInTest("admission_controller.agent_sidecar.cluster_agent.enabled", true)
	mockConfig.SetInTest("admission_controller.agent_sidecar.profiles", "[]")
	mockConfig.SetInTest("admission_controller.agent_sidecar.provider", providerFargate)

	configVolumeName := volumeNamesInjectedByConfigWebhook[0]
	pod := &corev1.Pod{
		Name: "pod-name", Namespace: testNamespace,
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{
				Name: "app",
				VolumeMounts: []corev1.VolumeMount{{
					Name:      configVolumeName,
					MountPath: socketDir,
				}},
			}},
			Volumes: []corev1.Volume{{
				Name: configVolumeName,
				HostPath: &corev1.HostPathVolumeSource{
					Path: socketDir,
				},
			}},
		},
	}

	injected, err := NewWebhook(mockConfig).injectAgentSidecar(
		t.Context(),
		pod,
		testNamespace,
		nil,
		fake.NewSimpleClientset(),
		nil,
	)

	assert.NoError(t, err)
	assert.False(t, injected)
	assert.Empty(t, pod.Spec.Volumes)
	assert.Empty(t, pod.Spec.Containers[0].VolumeMounts)
	assert.Nil(t, pod.Spec.ShareProcessNamespace)
	assert.Equal(t, agentSidecarInjectionStatusSkipped, pod.Annotations[agentSidecarInjectionStatusAnnotation])
}

func TestDefaultSidecarTemplateAgentImage(t *testing.T) {
	tests := []struct {
		name              string
		setConfig         func() model.Config
		containerRegistry string
		expectedImage     string
	}{
		{
			name:              "no configuration set",
			setConfig:         func() model.Config { return configmock.New(t) },
			containerRegistry: commonRegistry,
			expectedImage:     commonRegistry + "/agent:latest",
		},
		{
			name:              "setting custom registry, image and tag",
			containerRegistry: "my-registry",
			setConfig: func() model.Config {
				mockConfig := configmock.New(t)
				mockConfig.SetInTest("admission_controller.agent_sidecar.container_registry", "my-registry")
				mockConfig.SetInTest("admission_controller.agent_sidecar.image_name", "my-image")
				mockConfig.SetInTest("admission_controller.agent_sidecar.image_tag", "my-tag")
				return mockConfig
			},
			expectedImage: "my-registry/my-image:my-tag",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(tt *testing.T) {
			mockConfig := test.setConfig()
			sidecar := NewWebhook(mockConfig).getDefaultSidecarTemplate()
			assert.Equal(tt, test.expectedImage, sidecar.Image)
		})
	}
}

func TestDefaultSidecarTemplateClusterAgentEnvVars(t *testing.T) {

	tests := []struct {
		name              string
		setConfig         func() model.Config
		expectedEnvVars   []corev1.EnvVar
		unexpectedEnvVars []string
	}{
		{
			name: "cluster agent not enabled",
			setConfig: func() model.Config {
				mockConfig := configmock.New(t)
				mockConfig.SetInTest("admission_controller.agent_sidecar.cluster_agent.enabled", false)
				mockConfig.SetInTest("admission_controller.agent_sidecar.container_registry", commonRegistry)
				return mockConfig
			},
			expectedEnvVars: []corev1.EnvVar{
				{
					Name:  "DD_LANGUAGE_DETECTION_ENABLED",
					Value: "false",
				},
			},
			unexpectedEnvVars: []string{
				"DD_CLUSTER_AGENT_ENABLED",
				"DD_CLUSTER_AGENT_AUTH_TOKEN",
				"DD_CLUSTER_AGENT_URL",
				"DD_ORCHESTRATOR_EXPLORER_ENABLED",
			},
		},
		{
			name: "cluster agent enabled with default values",
			setConfig: func() model.Config {
				mockConfig := configmock.New(t)
				mockConfig.SetInTest("admission_controller.agent_sidecar.cluster_agent.enabled", true)
				mockConfig.SetInTest("admission_controller.agent_sidecar.container_registry", commonRegistry)
				return mockConfig
			},
			expectedEnvVars: []corev1.EnvVar{
				{
					Name:  "DD_CLUSTER_AGENT_ENABLED",
					Value: "true",
				},
				{
					Name: "DD_CLUSTER_AGENT_AUTH_TOKEN",
					ValueFrom: &corev1.EnvVarSource{
						SecretKeyRef: &corev1.SecretKeySelector{
							Key:  "token",
							Name: "datadog-secret",
						},
					},
				},
				{
					Name:  "DD_CLUSTER_AGENT_URL",
					Value: fmt.Sprintf("https://datadog-cluster-agent.%s.svc.cluster.local:5005", namespace.GetMyNamespace()),
				},
				{
					Name:  "DD_ORCHESTRATOR_EXPLORER_ENABLED",
					Value: "true",
				},
				{
					Name:  "DD_LANGUAGE_DETECTION_ENABLED",
					Value: "false",
				},
			},
		},
		{
			name: "cluster agent enabled with language derection enabled",
			setConfig: func() model.Config {
				mockConfig := configmock.New(t)
				mockConfig.SetInTest("admission_controller.agent_sidecar.cluster_agent.enabled", true)
				mockConfig.SetInTest("admission_controller.agent_sidecar.container_registry", commonRegistry)
				mockConfig.SetInTest("language_detection.enabled", true)
				return mockConfig
			},
			expectedEnvVars: []corev1.EnvVar{
				{
					Name:  "DD_CLUSTER_AGENT_ENABLED",
					Value: "true",
				},
				{
					Name: "DD_CLUSTER_AGENT_AUTH_TOKEN",
					ValueFrom: &corev1.EnvVarSource{
						SecretKeyRef: &corev1.SecretKeySelector{
							Key:  "token",
							Name: "datadog-secret",
						},
					},
				},
				{
					Name:  "DD_CLUSTER_AGENT_URL",
					Value: fmt.Sprintf("https://datadog-cluster-agent.%s.svc.cluster.local:5005", namespace.GetMyNamespace()),
				},
				{
					Name:  "DD_ORCHESTRATOR_EXPLORER_ENABLED",
					Value: "true",
				},
				{
					Name:  "DD_LANGUAGE_DETECTION_ENABLED",
					Value: "true",
				},
			},
		},
		{
			name: "cluster agent enabled with custom values",
			setConfig: func() model.Config {
				mockConfig := configmock.New(t)
				mockConfig.SetInTest("admission_controller.agent_sidecar.cluster_agent.enabled", true)
				mockConfig.SetInTest("admission_controller.agent_sidecar.container_registry", commonRegistry)
				mockConfig.SetInTest("cluster_agent.cmd_port", 12345)
				mockConfig.SetInTest("cluster_agent.kubernetes_service_name", "test-service-name")
				mockConfig.SetInTest("language_detection.enabled", false)
				return mockConfig
			},
			expectedEnvVars: []corev1.EnvVar{
				{
					Name:  "DD_CLUSTER_AGENT_ENABLED",
					Value: "true",
				},
				{
					Name: "DD_CLUSTER_AGENT_AUTH_TOKEN",
					ValueFrom: &corev1.EnvVarSource{
						SecretKeyRef: &corev1.SecretKeySelector{
							Key:  "token",
							Name: "datadog-secret",
						},
					},
				},
				{
					Name:  "DD_CLUSTER_AGENT_URL",
					Value: fmt.Sprintf("https://test-service-name.%s.svc.cluster.local:12345", namespace.GetMyNamespace()),
				},
				{
					Name:  "DD_ORCHESTRATOR_EXPLORER_ENABLED",
					Value: "true",
				},
				{
					Name:  "DD_LANGUAGE_DETECTION_ENABLED",
					Value: "false",
				},
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(tt *testing.T) {
			mockConfig := test.setConfig()
			sidecar := NewWebhook(mockConfig).getDefaultSidecarTemplate()
			envVarsMap := make(map[string]corev1.EnvVar)
			for _, envVar := range sidecar.Env {
				envVarsMap[envVar.Name] = envVar
			}

			for _, expectedVar := range test.expectedEnvVars {
				_, exist := envVarsMap[expectedVar.Name]
				assert.True(t, exist)
				assert.Equal(tt, expectedVar, envVarsMap[expectedVar.Name])
			}

			for _, unexpectedVar := range test.unexpectedEnvVars {
				_, exist := envVarsMap[unexpectedVar]
				assert.False(t, exist)
			}
		})
	}
}

func TestIsReadOnlyRootFilesystem(t *testing.T) {
	tests := []struct {
		name     string
		profile  string
		expected bool
	}{
		{
			name:     "no profile",
			profile:  "",
			expected: false,
		},
		{
			name:     "empty or default profile",
			profile:  "[]",
			expected: false,
		},
		{
			name: "profile without security context",
			profile: `[{
				"env": [
					{"name": "ENV_VAR_2", "value": "value2"}
				],
			}]`,
			expected: false,
		},
		{
			name: "profile with security context, readOnlyRootFilesystem empty",
			profile: `[{
				"securityContext": {}
			}]`,
			expected: false,
		},
		{
			name: "profile with security context, readOnlyRootFilesystem true",
			profile: `[{
				"securityContext": {
					"readOnlyRootFilesystem": true
				}
			}]`,
			expected: true,
		},
		{
			name: "profile with security context, readOnlyRootFilesystem false",
			profile: `[{
				"securityContext": {
					"readOnlyRootFilesystem": false
				}
			}]`,
			expected: false,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(tt *testing.T) {
			mockConfig := configmock.New(t)
			mockConfig.SetInTest("admission_controller.agent_sidecar.profiles", test.profile)
			webhook := NewWebhook(mockConfig)
			sidecar := webhook.getDefaultSidecarTemplate()

			// Webhook properly parses profile config
			assert.Equal(tt, test.expected, webhook.isReadOnlyRootFilesystem())

			if test.expected {
				// Webhook properly applies the security context to the sidecar
				webhook.addSecurityConfigToAgent(sidecar)
				assert.NotNil(t, sidecar.SecurityContext)
				assert.NotNil(t, sidecar.SecurityContext.ReadOnlyRootFilesystem)
				assert.Equal(t, test.expected, *sidecar.SecurityContext.ReadOnlyRootFilesystem)
			} else {
				assert.Nil(t, sidecar.SecurityContext)
				profile, _ := loadSidecarProfiles(test.profile)
				applyProfileOverrides(sidecar, profile)
			}
		})
	}
}

func TestAttachVolume(t *testing.T) {
	emptyDir := corev1.Volume{
		Name:     "volume",
		EmptyDir: &corev1.EmptyDirVolumeSource{},
	}

	tests := []struct {
		name     string
		vol      corev1.Volume
		base     *corev1.Pod
		expected *corev1.Pod
		wantErr  bool
	}{
		{
			name: "volume is successfully attached to pod",
			base: &corev1.Pod{},
			vol:  emptyDir,
			expected: &corev1.Pod{
				Spec: corev1.PodSpec{
					Volumes: []corev1.Volume{emptyDir},
				},
			},
		},
		{
			name: "volume already attached error",
			base: &corev1.Pod{
				Spec: corev1.PodSpec{
					Volumes: []corev1.Volume{emptyDir},
				},
			},
			vol: emptyDir,
			expected: &corev1.Pod{
				Spec: corev1.PodSpec{
					Volumes: []corev1.Volume{emptyDir},
				},
			},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// attach the volume
			err := attachVolume(tt.base, tt.vol)
			if (err != nil) != tt.wantErr {
				t.Errorf("unexpected error: %v", err)
			}
			// check the error type
			if tt.wantErr {
				assert.IsType(t, &VolumeAlreadyAttached{}, err)
			}
			// volume slices are equal
			assert.ElementsMatch(t, tt.base.Spec.Volumes, tt.expected.Spec.Volumes)
		})
	}
}

func TestMountVolume(t *testing.T) {
	mount := corev1.VolumeMount{
		Name:      "volume-mount",
		MountPath: "/sys/var/log",
	}

	tests := []struct {
		name     string
		mnt      corev1.VolumeMount
		base     *corev1.Container
		expected *corev1.Container
		wantErr  bool
	}{
		{
			name: "mount is successfully mounted",
			base: &corev1.Container{},
			mnt:  mount,
			expected: &corev1.Container{
				VolumeMounts: []corev1.VolumeMount{mount},
			},
		},
		{
			name: "path already mounted on container error",
			base: &corev1.Container{
				VolumeMounts: []corev1.VolumeMount{mount},
			},
			mnt: mount,
			expected: &corev1.Container{
				VolumeMounts: []corev1.VolumeMount{mount},
			},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// mount the volume
			err := mountVolume(tt.base, tt.mnt)
			if (err != nil) != tt.wantErr {
				t.Errorf("unexpected error: %v", err)
			}
			// check the error type
			if tt.wantErr {
				assert.IsType(t, &PathAlreadyMounted{}, err)
			}
			// volume slices are equal
			assert.ElementsMatch(t, tt.base.VolumeMounts, tt.expected.VolumeMounts)
		})
	}
}

// assertJSONEqual() is a helper that outputs a human friendly
// diff of the pods
func assertJSONEqual(t *testing.T, a, b interface{}) {
	t.Helper()

	jsonA, _ := json.MarshalIndent(a, "", "  ")
	jsonB, _ := json.MarshalIndent(b, "", "  ")
	assert.JSONEq(t, string(jsonA), string(jsonB))
}

// normalizePod() sorts the nested slices where, in reality, order does not matter
// but must be ordered for reflect.DeepEqual() comparison.
func normalizePod(pod *corev1.Pod) *corev1.Pod {
	copied := pod.DeepCopy()

	copied.Spec.Containers = sortContainers(copied.Spec.Containers)
	copied.Spec.Volumes = sortVolumes(copied.Spec.Volumes)

	for i := range copied.Spec.Containers {
		copied.Spec.Containers[i].VolumeMounts = sortVolumeMounts(copied.Spec.Containers[i].VolumeMounts)
		copied.Spec.Containers[i].Env = sortEnv(copied.Spec.Containers[i].Env)
	}

	return copied
}

func sortContainers(containers []corev1.Container) []corev1.Container {
	sort.SliceStable(containers, func(i, j int) bool {
		return containers[i].Name < containers[j].Name
	})
	return containers
}

func sortVolumes(volumes []corev1.Volume) []corev1.Volume {
	sort.SliceStable(volumes, func(i, j int) bool {
		return volumes[i].Name < volumes[j].Name
	})
	return volumes
}

func sortVolumeMounts(mounts []corev1.VolumeMount) []corev1.VolumeMount {
	sort.SliceStable(mounts, func(i, j int) bool {
		return mounts[i].MountPath < mounts[j].MountPath
	})
	return mounts
}

func sortEnv(envs []corev1.EnvVar) []corev1.EnvVar {
	sort.SliceStable(envs, func(i, j int) bool {
		return envs[i].Name < envs[j].Name
	})
	return envs
}

func TestReadOnlyRootFilesystemMountsProcmgrStaging(t *testing.T) {
	mockConfig := configmock.New(t)
	mockConfig.SetInTest("admission_controller.agent_sidecar.enabled", true)
	mockConfig.SetInTest("admission_controller.agent_sidecar.profiles", `[{"securityContext":{"readOnlyRootFilesystem":true}}]`)
	mockConfig.SetInTest("api_key", "fake-api-key")

	webhook := NewWebhook(mockConfig)
	pod := &corev1.Pod{
		Name: "pod-name",
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "app"}},
		},
	}

	apiClient := fake.NewSimpleClientset(&corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      agentSidecarSecretName,
			Namespace: "default",
		},
		Data: map[string][]byte{
			"api-key": []byte("fake-api-key"),
			"token":   []byte("fake-token"),
		},
	})

	injected, err := webhook.injectAgentSidecar(t.Context(), pod, "default", nil, apiClient, nil)
	require.NoError(t, err)
	require.True(t, injected)

	var stagingVol *corev1.Volume
	for i := range pod.Spec.Volumes {
		if pod.Spec.Volumes[i].Name == agentProcmgrStagingVolumeName {
			stagingVol = &pod.Spec.Volumes[i]
			break
		}
	}
	require.NotNil(t, stagingVol, "expected %s volume on read-only sidecar pod", agentProcmgrStagingVolumeName)
	require.NotNil(t, stagingVol.EmptyDir)
	assert.Equal(t, corev1.StorageMediumMemory, stagingVol.EmptyDir.Medium)

	var stagingMount *corev1.VolumeMount
	for _, c := range pod.Spec.Containers {
		if c.Name != agentSidecarContainerName {
			continue
		}
		for i := range c.VolumeMounts {
			if c.VolumeMounts[i].MountPath == "/var/run/datadog-procmgr-staging" {
				stagingMount = &c.VolumeMounts[i]
				break
			}
		}
	}
	require.NotNil(t, stagingMount, "expected /var/run/datadog-procmgr-staging mount on injected sidecar")
	assert.Equal(t, agentProcmgrStagingVolumeName, stagingMount.Name)
	assert.False(t, stagingMount.ReadOnly, "staging mount must be writable")

	var s6Mount *corev1.VolumeMount
	for _, c := range pod.Spec.Containers {
		if c.Name != agentSidecarContainerName {
			continue
		}
		for i := range c.VolumeMounts {
			if c.VolumeMounts[i].MountPath == "/var/run/s6" {
				s6Mount = &c.VolumeMounts[i]
				break
			}
		}
	}
	require.NotNil(t, s6Mount, "expected /var/run/s6 mount on injected sidecar")
	assert.Equal(t, agentS6VolumeName, s6Mount.Name)
	assert.False(t, s6Mount.ReadOnly, "s6 mount must be writable")

	var s6Vol *corev1.Volume
	for i := range pod.Spec.Volumes {
		if pod.Spec.Volumes[i].Name == agentS6VolumeName {
			s6Vol = &pod.Spec.Volumes[i]
			break
		}
	}
	require.NotNil(t, s6Vol, "expected %s volume on read-only sidecar pod", agentS6VolumeName)
	require.NotNil(t, s6Vol.EmptyDir)
	assert.Equal(t, corev1.StorageMediumDefault, s6Vol.EmptyDir.Medium)
}
