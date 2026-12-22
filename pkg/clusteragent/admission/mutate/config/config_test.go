// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

package config

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admiv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/serializer"

	"github.com/DataDog/datadog-agent/cmd/cluster-agent/admission"
	"github.com/DataDog/datadog-agent/comp/core/config"
	admCommon "github.com/DataDog/datadog-agent/pkg/clusteragent/admission/common"
	mutatecommon "github.com/DataDog/datadog-agent/pkg/clusteragent/admission/mutate/common"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes/apiserver/common/namespace"
	"github.com/DataDog/datadog-agent/pkg/util/pointer"
)

func Test_injectionMode(t *testing.T) {
	tests := []struct {
		name       string
		pod        *corev1.Pod
		csiEnabled bool
		globalMode string
		want       string
	}{
		{
			name:       "nominal case",
			pod:        mutatecommon.FakePod("foo"),
			globalMode: "hostip",
			want:       "hostip",
		},
		{
			name:       "custom mode #1: service",
			pod:        mutatecommon.FakePodWithLabel("admission.datadoghq.com/config.mode", "service"),
			globalMode: "hostip",
			want:       "service",
		},
		{
			name:       "custom mode #2: socket",
			pod:        mutatecommon.FakePodWithLabel("admission.datadoghq.com/config.mode", "socket"),
			globalMode: "hostip",
			want:       "socket",
		},
		{
			name:       "custom mode #3: csi",
			pod:        mutatecommon.FakePodWithLabel("admission.datadoghq.com/config.mode", "csi"),
			csiEnabled: true,
			globalMode: "hostip",
			want:       "csi",
		},
		{
			name:       "custom mode #4: csi but csi.enabled=false, should default to socket",
			pod:        mutatecommon.FakePodWithLabel("admission.datadoghq.com/config.mode", "csi"),
			csiEnabled: false,
			globalMode: "csi",
			want:       "socket",
		},
		{
			name:       "invalid",
			pod:        mutatecommon.FakePodWithLabel("admission.datadoghq.com/config.mode", "wrong"),
			globalMode: "hostip",
			want:       "hostip",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, injectionMode(tt.pod, tt.globalMode, tt.csiEnabled))
		})
	}
}

func TestInjectHostIP(t *testing.T) {
	pod := mutatecommon.FakePodWithContainer("foo-pod", corev1.Container{})
	pod = mutatecommon.WithLabels(pod, map[string]string{"admission.datadoghq.com/enabled": "true"})
	datadogConfig := config.NewMock(t)
	filter, err := NewFilter(datadogConfig)
	require.NoError(t, err)
	mutator := NewMutator(NewMutatorConfig(datadogConfig), filter)
	webhook := NewWebhook(datadogConfig, mutator)
	injected, err := webhook.inject(pod, "", nil)
	assert.Nil(t, err)
	assert.True(t, injected)
	assert.Contains(t, pod.Spec.Containers[0].Env, mutatecommon.FakeEnvWithFieldRefValue("DD_AGENT_HOST", "status.hostIP"))
}

func TestInjectService(t *testing.T) {
	ns := namespace.GetMyNamespace()

	tests := []struct {
		name            string
		existingEnv     []corev1.EnvVar
		configOverrides map[string]interface{}
		envClusterDom   string
		expectedHost    string
	}{
		{
			name:         "default injects FQDN with trailing dot",
			expectedHost: "datadog." + ns + ".svc.cluster.local.",
		},
		{
			name: "cluster_domain without trailing dot restores previous behavior",
			configOverrides: map[string]interface{}{
				"admission_controller.inject_config.cluster_domain": "cluster.local",
			},
			expectedHost: "datadog." + ns + ".svc.cluster.local",
		},
		{
			name: "custom local service name and custom cluster domain with trailing dot",
			configOverrides: map[string]interface{}{
				"admission_controller.inject_config.local_service_name": "datadog-agent",
				"admission_controller.inject_config.cluster_domain":     "my-cluster.internal.",
			},
			expectedHost: "datadog-agent." + ns + ".svc.my-cluster.internal.",
		},
		{
			name: "custom cluster domain without trailing dot",
			configOverrides: map[string]interface{}{
				"admission_controller.inject_config.cluster_domain": "custom.local",
			},
			expectedHost: "datadog." + ns + ".svc.custom.local",
		},
		{
			name:          "configured via environment variable without trailing dot",
			envClusterDom: "cluster.local",
			expectedHost:  "datadog." + ns + ".svc.cluster.local",
		},
		{
			name: "invalid cluster domain falls back to default",
			configOverrides: map[string]interface{}{
				"admission_controller.inject_config.cluster_domain": "",
			},
			expectedHost: "datadog." + ns + ".svc.cluster.local.",
		},
		{
			name:          "invalid cluster domain via environment variable falls back to default",
			envClusterDom: "cluster..local",
			expectedHost:  "datadog." + ns + ".svc.cluster.local.",
		},
		{
			name: "cluster domain exceeding composed 253-byte hostname limit falls back to default",
			configOverrides: map[string]interface{}{
				"admission_controller.inject_config.cluster_domain": strings.Repeat("a", 63) + "." + strings.Repeat("b", 63) + "." + strings.Repeat("c", 63) + "." + strings.Repeat("d", 50),
			},
			expectedHost: "datadog." + ns + ".svc.cluster.local.",
		},
		{
			name: "preserves user-provided DD_AGENT_HOST without trailing dot",
			existingEnv: []corev1.EnvVar{
				mutatecommon.FakeEnvWithValue("DD_AGENT_HOST", "datadog."+ns+".svc.cluster.local"),
			},
			expectedHost: "datadog." + ns + ".svc.cluster.local",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("DD_ADMISSION_CONTROLLER_INJECT_CONFIG_CLUSTER_DOMAIN", tt.envClusterDom)
			pod := mutatecommon.FakePodWithContainer("foo-pod", corev1.Container{Env: tt.existingEnv})
			pod.Spec.InitContainers = []corev1.Container{{Name: "init", Env: tt.existingEnv}}
			pod = mutatecommon.WithLabels(pod, map[string]string{
				"admission.datadoghq.com/enabled":     "true",
				"admission.datadoghq.com/config.mode": "service",
			})
			datadogConfig := config.NewMockWithOverrides(t, tt.configOverrides)
			filter, err := NewFilter(datadogConfig)
			require.NoError(t, err)
			mutator := NewMutator(NewMutatorConfig(datadogConfig), filter)
			webhook := NewWebhook(datadogConfig, mutator)
			injected, err := webhook.inject(pod, "", nil)
			require.NoError(t, err)
			require.True(t, injected)
			for _, container := range append(pod.Spec.Containers, pod.Spec.InitContainers...) {
				var agentHostValues []string
				for _, env := range container.Env {
					if env.Name == "DD_AGENT_HOST" {
						agentHostValues = append(agentHostValues, env.Value)
					}
				}
				assert.Equal(t, []string{tt.expectedHost}, agentHostValues, "container %s", container.Name)
			}
		})
	}
}

func TestDefaultClusterDomainMatchesSchema(t *testing.T) {
	t.Setenv("DD_ADMISSION_CONTROLLER_INJECT_CONFIG_CLUSTER_DOMAIN", "")
	datadogConfig := config.NewMock(t)
	assert.Equal(t, defaultClusterDomain, datadogConfig.GetString("admission_controller.inject_config.cluster_domain"))
}

func TestServiceHostZeroValueClusterDomain(t *testing.T) {
	mutator := NewMutator(&MutatorConfig{
		mode:             service,
		localServiceName: "datadog",
	}, nil)
	assert.Equal(t, "datadog."+namespace.GetMyNamespace()+".svc."+defaultClusterDomain, mutator.serviceHost())
}

func TestNormalizeClusterDomain(t *testing.T) {
	prefixLen := len("datadog.default.svc.") // 20 bytes -> max cluster_domain length without trailing dot is 233
	exactMaxDomain := strings.Repeat("a", 63) + "." + strings.Repeat("b", 63) + "." + strings.Repeat("c", 63) + "." + strings.Repeat("d", 41)
	require.Equal(t, maxDNSHostnameLength-prefixLen, len(exactMaxDomain))
	overMaxDomain := strings.Repeat("a", 63) + "." + strings.Repeat("b", 63) + "." + strings.Repeat("c", 63) + "." + strings.Repeat("d", 42)
	require.Equal(t, maxDNSHostnameLength-prefixLen+1, len(overMaxDomain))

	tests := []struct {
		name string
		raw  string
		want string
	}{
		{name: "default with trailing dot", raw: "cluster.local.", want: "cluster.local."},
		{name: "without trailing dot", raw: "cluster.local", want: "cluster.local"},
		{name: "trimmed whitespace with trailing dot", raw: "  cluster.local.  ", want: "cluster.local."},
		{name: "leading dot stripped", raw: ".cluster.local", want: "cluster.local"},
		{name: "leading and trailing dot", raw: ".cluster.local.", want: "cluster.local."},
		{name: "single label", raw: "local", want: "local"},
		{name: "single label with trailing dot", raw: "local.", want: "local."},
		{name: "hyphenated labels", raw: "k8s-prod-01.corp-east.internal.", want: "k8s-prod-01.corp-east.internal."},
		{name: "uppercase preserved", raw: "Cluster.Local.", want: "Cluster.Local."},
		{name: "max label length 63", raw: strings.Repeat("a", 63) + ".local", want: strings.Repeat("a", 63) + ".local"},
		{name: "label length 64 invalid", raw: strings.Repeat("a", 64) + ".local", want: defaultClusterDomain},
		{name: "composed hostname exact max length 253", raw: exactMaxDomain, want: exactMaxDomain},
		{name: "composed hostname exact max length 253 with trailing dot", raw: exactMaxDomain + ".", want: exactMaxDomain + "."},
		{name: "composed hostname exceeds max length 253", raw: overMaxDomain, want: defaultClusterDomain},
		{name: "composed hostname exceeds max length 253 with trailing dot", raw: overMaxDomain + ".", want: defaultClusterDomain},
		{name: "empty", raw: "", want: defaultClusterDomain},
		{name: "whitespace only", raw: "   ", want: defaultClusterDomain},
		{name: "single dot", raw: ".", want: defaultClusterDomain},
		{name: "double dot", raw: "..", want: defaultClusterDomain},
		{name: "double leading dot", raw: "..cluster.local", want: defaultClusterDomain},
		{name: "double trailing dot", raw: "cluster.local..", want: defaultClusterDomain},
		{name: "internal empty label", raw: "cluster..local", want: defaultClusterDomain},
		{name: "leading hyphen", raw: "-cluster.local", want: defaultClusterDomain},
		{name: "trailing hyphen", raw: "cluster-.local", want: defaultClusterDomain},
		{name: "internal space", raw: "cluster .local", want: defaultClusterDomain},
		{name: "port suffix rejected", raw: "cluster.local:8126", want: defaultClusterDomain},
		{name: "url scheme rejected", raw: "http://cluster.local", want: defaultClusterDomain},
		{name: "path rejected", raw: "cluster.local/foo", want: defaultClusterDomain},
		{name: "exceeds max domain length", raw: strings.Repeat("a.", 127) + "a", want: defaultClusterDomain},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, normalizeClusterDomain(tt.raw, prefixLen))
		})
	}
}

func TestInjectEntityID(t *testing.T) {
	for _, tt := range []struct {
		name            string
		env             corev1.EnvVar
		configOverrides map[string]interface{}
	}{
		{
			name: "inject pod uid",
			env:  mutatecommon.FakeEnvWithFieldRefValue("DD_ENTITY_ID", "metadata.uid"),
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			pod := mutatecommon.FakePodWithContainer("foo-pod", corev1.Container{
				Name: "cont-name",
			})
			pod = mutatecommon.WithLabels(pod, map[string]string{"admission.datadoghq.com/enabled": "true"})
			datadogConfig := config.NewMockWithOverrides(t, tt.configOverrides)
			filter, err := NewFilter(datadogConfig)
			require.NoError(t, err)
			mutator := NewMutator(NewMutatorConfig(datadogConfig), filter)
			webhook := NewWebhook(datadogConfig, mutator)
			injected, err := webhook.inject(pod, "", nil)
			assert.Nil(t, err)
			assert.True(t, injected)
			assert.Contains(t, pod.Spec.Containers[0].Env, tt.env)
		})
	}
}

func TestInjectExternalDataEnvVar(t *testing.T) {
	testCases := []struct {
		name          string
		inputPod      corev1.Pod
		expectedPod   corev1.Pod
		expectedValue bool
	}{
		{
			name: "normal case",
			inputPod: corev1.Pod{
				Spec: corev1.PodSpec{
					Containers:     []corev1.Container{{Name: "cont-name"}},
					InitContainers: []corev1.Container{{Name: "init-container"}},
				},
			},
			expectedPod: corev1.Pod{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{
						Name: "cont-name",
						Env: []corev1.EnvVar{
							{Name: podUIDEnvVarName, ValueFrom: &corev1.EnvVarSource{
								FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.uid"}}},
							{Name: ddExternalDataEnvVarName, Value: "it-false,cn-cont-name,pu-$(DD_INTERNAL_POD_UID)"},
						},
					}},
					InitContainers: []corev1.Container{{
						Name: "init-container",
						Env: []corev1.EnvVar{
							{Name: podUIDEnvVarName, ValueFrom: &corev1.EnvVarSource{
								FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.uid"}}},
							{Name: ddExternalDataEnvVarName, Value: "it-true,cn-init-container,pu-$(DD_INTERNAL_POD_UID)"},
						},
					}},
				},
			},
			expectedValue: true,
		},
		{
			name: "multiple containers",
			inputPod: corev1.Pod{
				Spec: corev1.PodSpec{
					Containers:     []corev1.Container{{Name: "cont-name-1"}, {Name: "cont-name-2"}, {Name: "cont-name-3"}},
					InitContainers: []corev1.Container{{Name: "init-container-1"}, {Name: "init-container-2"}, {Name: "init-container-3"}},
				},
			},
			expectedPod: corev1.Pod{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{
						Name: "cont-name-1",
						Env: []corev1.EnvVar{
							{Name: podUIDEnvVarName, ValueFrom: &corev1.EnvVarSource{
								FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.uid"}}},
							{Name: ddExternalDataEnvVarName, Value: "it-false,cn-cont-name-1,pu-$(DD_INTERNAL_POD_UID)"},
						},
					}, {
						Name: "cont-name-2",
						Env: []corev1.EnvVar{
							{Name: podUIDEnvVarName, ValueFrom: &corev1.EnvVarSource{
								FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.uid"}}},
							{Name: ddExternalDataEnvVarName, Value: "it-false,cn-cont-name-2,pu-$(DD_INTERNAL_POD_UID)"},
						},
					}, {
						Name: "cont-name-3",
						Env: []corev1.EnvVar{
							{Name: podUIDEnvVarName, ValueFrom: &corev1.EnvVarSource{
								FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.uid"}}},
							{Name: ddExternalDataEnvVarName, Value: "it-false,cn-cont-name-3,pu-$(DD_INTERNAL_POD_UID)"},
						},
					}},
					InitContainers: []corev1.Container{{
						Name: "init-container-1",
						Env: []corev1.EnvVar{
							{Name: podUIDEnvVarName, ValueFrom: &corev1.EnvVarSource{
								FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.uid"}}},
							{Name: ddExternalDataEnvVarName, Value: "it-true,cn-init-container-1,pu-$(DD_INTERNAL_POD_UID)"},
						},
					}, {
						Name: "init-container-2",
						Env: []corev1.EnvVar{
							{Name: podUIDEnvVarName, ValueFrom: &corev1.EnvVarSource{
								FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.uid"}}},
							{Name: ddExternalDataEnvVarName, Value: "it-true,cn-init-container-2,pu-$(DD_INTERNAL_POD_UID)"},
						},
					}, {
						Name: "init-container-3",
						Env: []corev1.EnvVar{
							{Name: podUIDEnvVarName, ValueFrom: &corev1.EnvVarSource{
								FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.uid"}}},
							{Name: ddExternalDataEnvVarName, Value: "it-true,cn-init-container-3,pu-$(DD_INTERNAL_POD_UID)"},
						},
					}},
				},
			},
			expectedValue: true,
		},
		{
			name: "with only normal containers",
			inputPod: corev1.Pod{
				Spec: corev1.PodSpec{
					Containers:     []corev1.Container{{Name: "cont-name"}},
					InitContainers: []corev1.Container{},
				},
			},
			expectedPod: corev1.Pod{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{
						Name: "cont-name",
						Env: []corev1.EnvVar{
							{Name: podUIDEnvVarName, ValueFrom: &corev1.EnvVarSource{
								FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.uid"}}},
							{Name: ddExternalDataEnvVarName, Value: "it-false,cn-cont-name,pu-$(DD_INTERNAL_POD_UID)"},
						},
					}},
					InitContainers: []corev1.Container{},
				},
			},
			expectedValue: true,
		},
		{
			name: "with only init containers",
			inputPod: corev1.Pod{
				Spec: corev1.PodSpec{
					Containers:     []corev1.Container{},
					InitContainers: []corev1.Container{{Name: "init-container"}},
				},
			},
			expectedPod: corev1.Pod{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{},
					InitContainers: []corev1.Container{{
						Name: "init-container",
						Env: []corev1.EnvVar{
							{Name: podUIDEnvVarName, ValueFrom: &corev1.EnvVarSource{
								FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.uid"}}},
							{Name: ddExternalDataEnvVarName, Value: "it-true,cn-init-container,pu-$(DD_INTERNAL_POD_UID)"},
						},
					}},
				},
			},
			expectedValue: true,
		},
		{
			name: "with nil containers",
			inputPod: corev1.Pod{
				Spec: corev1.PodSpec{
					Containers:     []corev1.Container{},
					InitContainers: []corev1.Container{},
				},
			},
			expectedPod: corev1.Pod{
				Spec: corev1.PodSpec{
					Containers:     []corev1.Container{},
					InitContainers: []corev1.Container{},
				},
			},
			expectedValue: false,
		},
		{
			name:          "with nil pod",
			inputPod:      corev1.Pod{},
			expectedPod:   corev1.Pod{},
			expectedValue: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			got := injectExternalDataEnvVar(&tc.inputPod)
			assert.Equal(t, tc.expectedValue, got)
			assert.Equal(t, tc.expectedPod, tc.inputPod)
		})
	}
}

func TestInjectSocket(t *testing.T) {
	tests := []struct {
		name                    string
		withCSIDriver           bool
		TraceHostSocketPath     string
		DogStatsDHostSocketPath string
		apmSocketFilePath       string
		dsdSocketFilePath       string
		expectedVolumeMounts    []corev1.VolumeMount
		expectedVolumes         []corev1.Volume
		expectedEnvs            []corev1.EnvVar
	}{
		{
			name:                    "no csi driver (diff host dir)",
			withCSIDriver:           false,
			TraceHostSocketPath:     "/var/run/datadog-apm",
			DogStatsDHostSocketPath: "/var/run/datadog-dsd",
			apmSocketFilePath:       "/var/run/datadog/apm.sock",
			dsdSocketFilePath:       "/var/run/datadog/dsd.socket",
			expectedVolumes: []corev1.Volume{
				{
					Name: "datadog-apm",
					VolumeSource: corev1.VolumeSource{
						HostPath: &corev1.HostPathVolumeSource{
							Path: "/var/run/datadog-apm",
							Type: pointer.Ptr(corev1.HostPathDirectoryOrCreate),
						},
					},
				},
				{
					Name: "datadog-dsd",
					VolumeSource: corev1.VolumeSource{
						HostPath: &corev1.HostPathVolumeSource{
							Path: "/var/run/datadog-dsd",
							Type: pointer.Ptr(corev1.HostPathDirectoryOrCreate),
						},
					},
				},
			},
			expectedVolumeMounts: []corev1.VolumeMount{
				{
					Name:      "datadog-apm",
					MountPath: "/var/run/datadog/apm",
					ReadOnly:  true,
				},
				{
					Name:      "datadog-dsd",
					MountPath: "/var/run/datadog/dsd",
					ReadOnly:  true,
				},
			},
			expectedEnvs: []corev1.EnvVar{
				mutatecommon.FakeEnvWithValue("DD_TRACE_AGENT_URL", "unix:///var/run/datadog/apm/apm.sock"),
				mutatecommon.FakeEnvWithValue("DD_DOGSTATSD_URL", "unix:///var/run/datadog/dsd/dsd.socket"),
			},
		},
		{
			name:                    "no csi driver (same host dir)",
			withCSIDriver:           false,
			TraceHostSocketPath:     "/var/run/datadog",
			DogStatsDHostSocketPath: "/var/run/datadog",
			apmSocketFilePath:       "/var/run/datadog/apm.sock",
			dsdSocketFilePath:       "/var/run/datadog/dsd.socket",
			expectedVolumes: []corev1.Volume{
				{
					Name: "datadog",
					VolumeSource: corev1.VolumeSource{
						HostPath: &corev1.HostPathVolumeSource{
							Path: "/var/run/datadog",
							Type: pointer.Ptr(corev1.HostPathDirectoryOrCreate),
						},
					},
				},
			},
			expectedVolumeMounts: []corev1.VolumeMount{
				{
					Name:      "datadog",
					MountPath: "/var/run/datadog",
					ReadOnly:  true,
				},
			},
			expectedEnvs: []corev1.EnvVar{
				mutatecommon.FakeEnvWithValue("DD_TRACE_AGENT_URL", "unix:///var/run/datadog/apm.sock"),
				mutatecommon.FakeEnvWithValue("DD_DOGSTATSD_URL", "unix:///var/run/datadog/dsd.socket"),
			},
		},
		{
			name:              "with csi driver",
			withCSIDriver:     true,
			apmSocketFilePath: "/var/run/datadog/apm.sock",
			dsdSocketFilePath: "/var/run/datadog/dsd.socket",
			expectedVolumes: []corev1.Volume{
				{
					Name: "datadog-dsd",

					VolumeSource: corev1.VolumeSource{
						CSI: &corev1.CSIVolumeSource{
							ReadOnly: pointer.Ptr(true),
							Driver:   "k8s.csi.datadoghq.com",
							VolumeAttributes: map[string]string{
								"type": string(csiDSDSocketDirectory),
							},
						},
					},
				},
				{
					Name: "datadog-apm",

					VolumeSource: corev1.VolumeSource{
						CSI: &corev1.CSIVolumeSource{
							ReadOnly: pointer.Ptr(true),
							Driver:   "k8s.csi.datadoghq.com",
							VolumeAttributes: map[string]string{
								"type": string(csiAPMSocketDirectory),
							},
						},
					},
				},
			},
			expectedVolumeMounts: []corev1.VolumeMount{
				{
					Name:      "datadog-dsd",
					MountPath: "/var/run/datadog/dsd",
					ReadOnly:  true,
				},
				{
					Name:      "datadog-apm",
					MountPath: "/var/run/datadog/apm",
					ReadOnly:  true,
				},
			},
			expectedEnvs: []corev1.EnvVar{
				mutatecommon.FakeEnvWithValue("DD_TRACE_AGENT_URL", "unix:///var/run/datadog/apm/apm.sock"),
				mutatecommon.FakeEnvWithValue("DD_DOGSTATSD_URL", "unix:///var/run/datadog/dsd/dsd.socket"),
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			pod := mutatecommon.FakePodWithContainer("foo-pod", corev1.Container{})
			mode := "socket"
			if test.withCSIDriver {
				mode = "csi"
			}

			pod = mutatecommon.WithLabels(pod, map[string]string{"admission.datadoghq.com/enabled": "true", "admission.datadoghq.com/config.mode": mode})

			datadogConfig := config.NewMockWithOverrides(t, map[string]interface{}{
				"csi.enabled":                  test.withCSIDriver,
				"trace_agent_host_socket_path": test.TraceHostSocketPath,
				"dogstatsd_host_socket_path":   test.DogStatsDHostSocketPath,
				"apm_config.receiver_socket":   test.apmSocketFilePath,
				"dogstatsd_socket":             test.dsdSocketFilePath,
			})

			filter, err := NewFilter(datadogConfig)
			require.NoError(t, err)
			mutator := NewMutator(NewMutatorConfig(datadogConfig), filter)
			webhook := NewWebhook(datadogConfig, mutator)
			injected, err := webhook.inject(pod, "", nil)
			assert.Nil(t, err)
			assert.True(t, injected)

			assert.ElementsMatch(t, pod.Spec.Containers[0].VolumeMounts, test.expectedVolumeMounts)
			assert.ElementsMatch(t, pod.Spec.Volumes, test.expectedVolumes)
			for _, want := range test.expectedEnvs {
				assert.Contains(t, pod.Spec.Containers[0].Env, want)
			}
			safe := pod.Annotations[mutatecommon.K8sAutoscalerSafeToEvictVolumesAnnotation]

			parts := strings.Split(safe, ",")

			expectedNames := make([]string, 0, len(test.expectedVolumes))
			for _, v := range test.expectedVolumes {
				expectedNames = append(expectedNames, v.Name)
			}

			assert.ElementsMatch(t, expectedNames, parts)
		})
	}
}

func TestInjectSocket_VolumeTypeSocket(t *testing.T) {

	tests := []struct {
		name                      string
		withCSIDriver             bool
		TraceHostSocketPath       string
		DogStatsDHostSocketPath   string
		apmSocketFilePath         string
		dsdSocketFilePath         string
		expectedVolumeMounts      []corev1.VolumeMount
		expectedVolumes           []corev1.Volume
		globalTypeSocketVolumes   bool
		typeSocketVolumesPodLabel bool
		expectedEnvs              []corev1.EnvVar
	}{
		{
			name:                    "no csi driver",
			withCSIDriver:           false,
			DogStatsDHostSocketPath: "/var/run/datadog-dsd",
			TraceHostSocketPath:     "/var/run/datadog-apm",
			apmSocketFilePath:       "/var/run/datadog/apm.sock",
			dsdSocketFilePath:       "/var/run/datadog/dsd.socket",
			globalTypeSocketVolumes: true,
			expectedVolumes: []corev1.Volume{
				{
					Name: "datadog-dogstatsd",
					VolumeSource: corev1.VolumeSource{
						HostPath: &corev1.HostPathVolumeSource{
							Path: "/var/run/datadog-dsd/dsd.socket",
							Type: pointer.Ptr(corev1.HostPathSocket),
						},
					},
				},
				{
					Name: "datadog-trace-agent",
					VolumeSource: corev1.VolumeSource{
						HostPath: &corev1.HostPathVolumeSource{
							Path: "/var/run/datadog-apm/apm.sock",
							Type: pointer.Ptr(corev1.HostPathSocket),
						},
					},
				},
			},
			expectedVolumeMounts: []corev1.VolumeMount{
				{
					Name:      "datadog-dogstatsd",
					MountPath: "/var/run/datadog/dsd.socket",
					ReadOnly:  true,
				},
				{
					Name:      "datadog-trace-agent",
					MountPath: "/var/run/datadog/apm.sock",
					ReadOnly:  true,
				},
			},
			expectedEnvs: []corev1.EnvVar{
				mutatecommon.FakeEnvWithValue("DD_TRACE_AGENT_URL", "unix:///var/run/datadog/apm.sock"),
				mutatecommon.FakeEnvWithValue("DD_DOGSTATSD_URL", "unix:///var/run/datadog/dsd.socket"),
			},
		},
		{
			name:                      "pod label overrides global setting",
			withCSIDriver:             false,
			DogStatsDHostSocketPath:   "/var/run/datadog-dsd",
			TraceHostSocketPath:       "/var/run/datadog-apm",
			apmSocketFilePath:         "/var/run/datadog/apm.sock",
			dsdSocketFilePath:         "/var/run/datadog/dsd.socket",
			globalTypeSocketVolumes:   false,
			typeSocketVolumesPodLabel: true,
			expectedVolumes: []corev1.Volume{
				{
					Name: "datadog-dogstatsd",
					VolumeSource: corev1.VolumeSource{
						HostPath: &corev1.HostPathVolumeSource{
							Path: "/var/run/datadog-dsd/dsd.socket",
							Type: pointer.Ptr(corev1.HostPathSocket),
						},
					},
				},
				{
					Name: "datadog-trace-agent",
					VolumeSource: corev1.VolumeSource{
						HostPath: &corev1.HostPathVolumeSource{
							Path: "/var/run/datadog-apm/apm.sock",
							Type: pointer.Ptr(corev1.HostPathSocket),
						},
					},
				},
			},
			expectedVolumeMounts: []corev1.VolumeMount{
				{
					Name:      "datadog-dogstatsd",
					MountPath: "/var/run/datadog/dsd.socket",
					ReadOnly:  true,
				},
				{
					Name:      "datadog-trace-agent",
					MountPath: "/var/run/datadog/apm.sock",
					ReadOnly:  true,
				},
			},
			expectedEnvs: []corev1.EnvVar{
				mutatecommon.FakeEnvWithValue("DD_TRACE_AGENT_URL", "unix:///var/run/datadog/apm.sock"),
				mutatecommon.FakeEnvWithValue("DD_DOGSTATSD_URL", "unix:///var/run/datadog/dsd.socket"),
			},
		},
		{
			name:                    "with csi driver (type socket volumes)",
			withCSIDriver:           true,
			globalTypeSocketVolumes: true,
			apmSocketFilePath:       "/var/run/datadog/apm.sock",
			dsdSocketFilePath:       "/var/run/datadog/dsd.socket",
			expectedVolumes: []corev1.Volume{
				{
					Name: "datadog-dogstatsd",

					VolumeSource: corev1.VolumeSource{
						CSI: &corev1.CSIVolumeSource{
							Driver:   "k8s.csi.datadoghq.com",
							ReadOnly: pointer.Ptr(true),
							VolumeAttributes: map[string]string{
								"type": string(csiDSDSocket),
							},
						},
					},
				},
				{
					Name: "datadog-trace-agent",
					VolumeSource: corev1.VolumeSource{
						CSI: &corev1.CSIVolumeSource{
							Driver:   "k8s.csi.datadoghq.com",
							ReadOnly: pointer.Ptr(true),
							VolumeAttributes: map[string]string{
								"type": string(csiAPMSocket),
							},
						},
					},
				},
			},
			expectedVolumeMounts: []corev1.VolumeMount{
				{
					Name:      "datadog-dogstatsd",
					MountPath: "/var/run/datadog/dsd.socket",
					ReadOnly:  true,
				},
				{
					Name:      "datadog-trace-agent",
					MountPath: "/var/run/datadog/apm.sock",
					ReadOnly:  true,
				},
			},
			expectedEnvs: []corev1.EnvVar{
				mutatecommon.FakeEnvWithValue("DD_TRACE_AGENT_URL", "unix:///var/run/datadog/apm.sock"),
				mutatecommon.FakeEnvWithValue("DD_DOGSTATSD_URL", "unix:///var/run/datadog/dsd.socket"),
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			mode := "socket"
			if test.withCSIDriver {
				mode = "csi"
			}
			pod := mutatecommon.FakePodWithContainer("foo-pod", corev1.Container{})

			labels := map[string]string{"admission.datadoghq.com/enabled": "true", "admission.datadoghq.com/config.mode": mode}
			if test.typeSocketVolumesPodLabel {
				labels["admission.datadoghq.com/config.type_socket_volumes"] = "true"
			}
			pod = mutatecommon.WithLabels(pod, labels)

			datadogConfig := config.NewMockWithOverrides(t, map[string]interface{}{
				"csi.enabled":                                            test.withCSIDriver,
				"admission_controller.csi.enabled":                       test.withCSIDriver,
				"admission_controller.inject_config.csi.enabled":         test.withCSIDriver,
				"admission_controller.inject_config.type_socket_volumes": test.globalTypeSocketVolumes,
				"dogstatsd_host_socket_path":                             test.DogStatsDHostSocketPath,
				"trace_agent_host_socket_path":                           test.TraceHostSocketPath,
				"apm_config.receiver_socket":                             test.apmSocketFilePath,
				"dogstatsd_socket":                                       test.dsdSocketFilePath,
			})
			filter, err := NewFilter(datadogConfig)
			require.NoError(t, err)
			mutator := NewMutator(NewMutatorConfig(datadogConfig), filter)
			webhook := NewWebhook(datadogConfig, mutator)
			injected, err := webhook.inject(pod, "", nil)
			assert.Nil(t, err)
			assert.True(t, injected)

			assert.ElementsMatch(t, pod.Spec.Containers[0].VolumeMounts, test.expectedVolumeMounts)
			assert.ElementsMatch(t, pod.Spec.Volumes, test.expectedVolumes)
			for _, want := range test.expectedEnvs {
				assert.Contains(t, pod.Spec.Containers[0].Env, want)
			}
			safeToEvictVolumes := strings.Split(pod.Annotations[mutatecommon.K8sAutoscalerSafeToEvictVolumesAnnotation], ",")
			assert.Len(t, safeToEvictVolumes, 2)
			assert.Contains(t, safeToEvictVolumes, "datadog-dogstatsd")
			assert.Contains(t, safeToEvictVolumes, "datadog-trace-agent")

		})
	}

}

func TestInjectSocketWithConflictingVolumeAndInitContainer(t *testing.T) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "foo",
			Labels: map[string]string{
				"admission.datadoghq.com/enabled":     "true",
				"admission.datadoghq.com/config.mode": "socket",
			},
		},
		Spec: corev1.PodSpec{
			InitContainers: []corev1.Container{
				{
					Name: "init",
				},
			},
			Containers: []corev1.Container{
				{
					Name: "foo",
					VolumeMounts: []corev1.VolumeMount{
						{
							Name:      "foo",
							MountPath: "/var/run/datadog/dsd.socket",
						},
						{
							Name:      "bar",
							MountPath: "/var/run/datadog/apm.socket",
						},
					},
				},
			},
			Volumes: []corev1.Volume{
				{
					Name: "foo",
					VolumeSource: corev1.VolumeSource{
						HostPath: &corev1.HostPathVolumeSource{
							Path: "/var/run/datadog",
							Type: pointer.Ptr(corev1.HostPathDirectoryOrCreate),
						},
					},
				},
			},
		},
	}

	datadogConfig := config.NewMock(t)
	filter, err := NewFilter(datadogConfig)
	require.NoError(t, err)
	mutator := NewMutator(NewMutatorConfig(datadogConfig), filter)
	webhook := NewWebhook(datadogConfig, mutator)
	injected, err := webhook.inject(pod, "", nil)
	assert.True(t, injected)
	assert.Nil(t, err)
	assert.Equal(t, len(pod.Spec.InitContainers), 1)
	assert.Equal(t, pod.Spec.InitContainers[0].VolumeMounts[0].Name, "datadog")
	assert.Equal(t, pod.Spec.InitContainers[0].VolumeMounts[0].MountPath, "/var/run/datadog")
	assert.Equal(t, pod.Spec.InitContainers[0].VolumeMounts[0].ReadOnly, true)
	assert.Equal(t, len(pod.Spec.Volumes), 2)
	assert.Equal(t, pod.Spec.Volumes[1].Name, "datadog")
	assert.Equal(t, pod.Spec.Volumes[1].VolumeSource.HostPath.Path, "/var/run/datadog")
	assert.Equal(t, *pod.Spec.Volumes[1].VolumeSource.HostPath.Type, corev1.HostPathDirectoryOrCreate)
}

func TestJSONPatchCorrectness(t *testing.T) {
	for _, tt := range []struct {
		name      string
		file      string
		overrides map[string]interface{}
	}{
		{
			name: "inject only pod uid",
			file: "./testdata/expected_jsonpatch.json",
		},
		{
			name: "inject pod uid and cont_name",
			file: "./testdata/expected_jsonpatch_with_cont_name.json",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			pod := mutatecommon.FakePodWithContainer("foo", mutatecommon.FakeContainer("container"))
			mutatecommon.WithLabels(pod, map[string]string{admCommon.EnabledLabelKey: "true"})
			podJSON, err := json.Marshal(pod)
			assert.NoError(t, err)
			datadogConfig := config.NewMockWithOverrides(t, tt.overrides)
			filter, err := NewFilter(datadogConfig)
			require.NoError(t, err)
			mutator := NewMutator(NewMutatorConfig(datadogConfig), filter)
			webhook := NewWebhook(datadogConfig, mutator)
			request := admission.Request{
				Object:    podJSON,
				Namespace: "bar",
			}
			admissionResponse := webhook.WebhookFunc()(&request)

			expected, err := os.ReadFile(tt.file)
			assert.NoError(t, err)
			assert.JSONEq(t, string(expected), string(admissionResponse.Patch))
		})
	}
}

func BenchmarkJSONPatch(b *testing.B) {
	scheme := runtime.NewScheme()
	_ = admiv1.AddToScheme(scheme)
	decoder := serializer.NewCodecFactory(scheme).UniversalDeserializer()

	content, err := os.ReadFile("./testdata/large_pod.json")
	if err != nil {
		b.Fatal(err)
	}

	obj, _, err := decoder.Decode(content, nil, nil)
	if err != nil {
		b.Fatal(err)
	}

	datadogConfig := config.NewMock(b)
	filter, err := NewFilter(datadogConfig)
	require.NoError(b, err)
	mutator := NewMutator(NewMutatorConfig(datadogConfig), filter)
	webhook := NewWebhook(datadogConfig, mutator)
	podJSON := obj.(*admiv1.AdmissionReview).Request.Object.Raw

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		request := admission.Request{
			Object:    podJSON,
			Namespace: "bar",
		}
		admissionResponse := webhook.WebhookFunc()(&request)
		jsonPatch, err := json.Marshal(admissionResponse.Patch)
		require.NoError(b, err)

		if len(jsonPatch) < 100 {
			b.Fatal("Empty JSONPatch")
		}
	}
}
