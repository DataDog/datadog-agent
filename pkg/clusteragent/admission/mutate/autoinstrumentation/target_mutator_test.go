// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

package autoinstrumentation

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	jsonpatch "github.com/evanphx/json-patch/v5"
	"github.com/stretchr/testify/require"
	"go.uber.org/fx"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	coreconfig "github.com/DataDog/datadog-agent/comp/core/config"
	log "github.com/DataDog/datadog-agent/comp/core/log/def"
	logmock "github.com/DataDog/datadog-agent/comp/core/log/mock"
	"github.com/DataDog/datadog-agent/comp/core/workloadmeta/collectors/util"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	workloadmetafxmock "github.com/DataDog/datadog-agent/comp/core/workloadmeta/fx-mock"
	workloadmetamock "github.com/DataDog/datadog-agent/comp/core/workloadmeta/mock"
	"github.com/DataDog/datadog-agent/pkg/clusteragent/admission/common"
	"github.com/DataDog/datadog-agent/pkg/clusteragent/admission/mutate/autoinstrumentation/annotation"
	"github.com/DataDog/datadog-agent/pkg/clusteragent/admission/mutate/autoinstrumentation/imageresolver"
	"github.com/DataDog/datadog-agent/pkg/clusteragent/admission/mutate/autoinstrumentation/libraryinjection"
	mutatecommon "github.com/DataDog/datadog-agent/pkg/clusteragent/admission/mutate/common"
	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	"github.com/DataDog/datadog-agent/pkg/config/model"
	"github.com/DataDog/datadog-agent/pkg/languagedetection/languagemodels"
	"github.com/DataDog/datadog-agent/pkg/ssi"
	"github.com/DataDog/datadog-agent/pkg/util/fxutil"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes"
	"github.com/DataDog/dd-policy-engine/go/policies"
)

func ddiTarget(cr types.NamespacedName, enabled bool, tracerVersions map[string]string, tracerConfigs []corev1.EnvVar) ssi.DDIAPMConfig {
	return ssi.DDIAPMConfig{
		CR:             cr,
		Enabled:        enabled,
		TracerVersions: tracerVersions,
		TracerConfigs:  tracerConfigs,
	}
}

var (
	defaultLibraries = map[string]string{
		"java":   "v1",
		"python": "v4",
		"ruby":   "v2",
		"dotnet": "v3",
		"js":     "v6",
		"php":    "v1",
	}

	// Default bundle library image versions.
	defaultLibImageVersions = map[language]string{
		java:   "registry/dd-lib-java-init:" + defaultLibraries["java"],
		js:     "registry/dd-lib-js-init:" + defaultLibraries["js"],
		python: "registry/dd-lib-python-init:" + defaultLibraries["python"],
		dotnet: "registry/dd-lib-dotnet-init:" + defaultLibraries["dotnet"],
		ruby:   "registry/dd-lib-ruby-init:" + defaultLibraries["ruby"],
		php:    "registry/dd-lib-php-init:" + defaultLibraries["php"],
	}

	imageResolver = imageresolver.NewNoOpResolver()
)

type mockDDIProvider map[ssi.DDICRTarget]ssi.DDIAPMConfig

func (m mockDDIProvider) GetTarget(target ssi.DDICRTarget) (ssi.DDIAPMConfig, bool) {
	t, ok := m[target]
	return t, ok
}

func TestHasAllowedTracerConfigPrefix(t *testing.T) {
	require.True(t, hasAllowedTracerConfigPrefix("DD_PROFILING_ENABLED"))
	require.True(t, hasAllowedTracerConfigPrefix("OTEL_TRACES_EXPORTER"))
	require.False(t, hasAllowedTracerConfigPrefix("NOT_DD"))
	require.False(t, hasAllowedTracerConfigPrefix(""))
}

func TestBuildInjectionPlansTracerConfigPrefix(t *testing.T) {
	config := &Config{staticConfig: staticConfig{containerRegistry: "registry"}}

	t.Run("DD_ and OTEL_ prefixed tracer configs are accepted", func(t *testing.T) {
		plans, err := buildInjectionPlans(config, []Target{
			{
				Name: "otel-mode",
				TracerConfigs: []TracerConfig{
					{Name: "DD_TRACE_OTEL_ENABLED", Value: "true"},
					{Name: "OTEL_TRACES_EXPORTER", Value: "otlp"},
				},
			},
		}, nil)
		require.NoError(t, err)
		require.Len(t, plans, 1)
		require.Equal(t, []corev1.EnvVar{
			{Name: "DD_TRACE_OTEL_ENABLED", Value: "true"},
			{Name: "OTEL_TRACES_EXPORTER", Value: "otlp"},
		}, plans[0].tracerEnvVars)
	})

	t.Run("tracer config without an allowed prefix is rejected", func(t *testing.T) {
		_, err := buildInjectionPlans(config, []Target{
			{
				Name:          "bad-target",
				TracerConfigs: []TracerConfig{{Name: "GENERIC_VAR", Value: "true"}},
			},
		}, nil)
		require.Error(t, err)
	})
}

func TestNewTargetMutator(t *testing.T) {
	tests := map[string]struct {
		configPath string
		shouldErr  bool
	}{
		"valid config": {
			configPath: "testdata/filter.yaml",
			shouldErr:  false,
		},
		"invalid config": {
			configPath: "testdata/filter_invalid_configs.yaml",
			shouldErr:  true,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			// Load the config.
			mockConfig := configmock.NewFromFile(t, test.configPath)
			mockConfig.SetInTest("admission_controller.auto_instrumentation.container_registry", "registry")
			config, err := NewConfig(mockConfig)
			require.NoError(t, err)

			// Create a mock meta.
			wmeta := fxutil.Test[workloadmetamock.Mock](t, fx.Options(
				fx.Supply(coreconfig.Params{}),
				fx.Provide(func() log.Component { return logmock.New(t) }),
				fx.Provide(func() coreconfig.Component { return coreconfig.NewMock(t) }),
				workloadmetafxmock.MockModule(workloadmeta.NewParams()),
			))

			// Create the mutator.
			_, err = NewTargetMutator(config, wmeta, imageResolver, nil, nil, nil)

			// Validate the output.
			if test.shouldErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestMutatePod(t *testing.T) {
	tests := map[string]struct {
		configPath                  string
		configOverrides             map[string]any
		in                          *corev1.Pod
		namespaces                  []workloadmeta.KubernetesMetadata
		ddiTargetEntries            mockDDIProvider
		remotePolicies              []policies.Policy
		expectedEnv                 map[string]string
		expectedAnnotations         map[string]string
		expectedInitContainerImages []string
		expectNoChange              bool
	}{
		"a matching rule has single step enabled": {
			configPath: "testdata/filter_simple_namespace.yaml",
			in:         mutatecommon.FakePodWithNamespace("foo-service", "application"),
			namespaces: []workloadmeta.KubernetesMetadata{
				newTestNamespace("application", nil),
			},
			expectedInitContainerImages: []string{
				"registry/apm-inject:0",
				"registry/dd-lib-python-init:v3",
			},
			expectedEnv: map[string]string{
				"DD_INJECT_SENDER_TYPE":           "k8s",
				"DD_INSTRUMENTATION_INSTALL_ID":   "",
				"DD_INSTRUMENTATION_INSTALL_TYPE": "k8s_single_step",
				"DD_LOGS_INJECTION":               "true",
				"DD_RUNTIME_METRICS_ENABLED":      "true",
				"DD_TRACE_ENABLED":                "true",
				"DD_TRACE_HEALTH_METRICS_ENABLED": "true",
				"LD_PRELOAD":                      "/opt/datadog-packages/datadog-apm-inject/stable/inject/launcher.preload.so",
				AppliedTargetEnvVar:               "{\"name\":\"Application Namespace\",\"namespaceSelector\":{\"matchNames\":[\"application\"]},\"ddTraceVersions\":{\"python\":\"v3\"},\"ddTraceConfigs\":[{\"name\":\"DD_PROFILING_ENABLED\",\"value\":\"true\"},{\"name\":\"DD_DATA_JOBS_ENABLED\",\"value\":\"true\"}]}",
			},
			expectedAnnotations: map[string]string{
				annotation.InjectionSource: "static",
				annotation.AppliedConfig:   "{\"name\":\"Application Namespace\",\"namespaceSelector\":{\"matchNames\":[\"application\"]},\"ddTraceVersions\":{\"python\":\"v3\"},\"ddTraceConfigs\":[{\"name\":\"DD_PROFILING_ENABLED\",\"value\":\"true\"},{\"name\":\"DD_DATA_JOBS_ENABLED\",\"value\":\"true\"}]}",
			},
		},
		"inject all records fallback source": {
			configOverrides: map[string]any{
				"apm_config.instrumentation.enabled":      true,
				"apm_config.instrumentation.lib_versions": map[string]string{"python": "v3"},
			},
			in:                          mutatecommon.FakePodWithNamespace("foo-service", "application"),
			expectedInitContainerImages: []string{"registry/apm-inject:0", "registry/dd-lib-python-init:v3"},
			expectedAnnotations:         map[string]string{annotation.InjectionSource: "inject-all"},
		},
		"annotation overrides static selection but keeps SSI mode": {
			configPath:                  "testdata/filter_simple_namespace.yaml",
			in:                          annotatedEnabledPod("application", nil),
			namespaces:                  []workloadmeta.KubernetesMetadata{newTestNamespace("application", nil)},
			expectedInitContainerImages: []string{"registry/apm-inject:0", "registry/dd-lib-java-init:v1"},
			expectedAnnotations:         map[string]string{annotation.InjectionSource: "annotation"},
			expectedEnv:                 map[string]string{"DD_INSTRUMENTATION_INSTALL_TYPE": "k8s_single_step"},
		},
		"remote policy records source and configuration": {
			in:                          mutatecommon.FakePodSpec{NS: "application", Labels: map[string]string{"app": "foo"}}.Create(),
			remotePolicies:              []policies.Policy{podLabelPolicy("remote-python", "app", "foo", true, map[string]string{"python": "v3"})},
			expectedInitContainerImages: []string{"registry/apm-inject:0", "registry/dd-lib-python-init:v3"},
			expectedAnnotations:         map[string]string{annotation.InjectionSource: "remote-config", annotation.AppliedConfig: `{"name":"remote-python","ddTraceVersions":{"python":"v3"}}`},
		},
		"no matching rule does not mutate pod": {
			configPath: "testdata/filter_simple_namespace.yaml",
			in:         mutatecommon.FakePodWithNamespace("foo-service", "foo"),
			namespaces: []workloadmeta.KubernetesMetadata{
				newTestNamespace("foo", nil),
			},
			expectNoChange: true,
		},
		// Re-admission guard: when the webhook runs again on an already-injected pod we must not
		// mutate further (e.g. must not append to LD_PRELOAD or add duplicate init containers).
		"re-admission with init_container mode init container already present does not mutate": {
			configPath: "testdata/filter_simple_namespace.yaml",
			in: mutatecommon.FakePodSpec{
				NS: "application",
				InitContainers: []corev1.Container{
					{Name: "datadog-lib-python-init", Image: "registry/dd-lib-python-init:v3"},
				},
			}.Create(),
			namespaces: []workloadmeta.KubernetesMetadata{
				newTestNamespace("application", nil),
			},
			expectNoChange: true,
		},
		"re-admission with image_volume mode init container already present does not mutate": {
			configPath: "testdata/filter_simple_namespace.yaml",
			in: mutatecommon.FakePodSpec{
				NS: "application",
				InitContainers: []corev1.Container{
					{Name: libraryinjection.InjectLDPreloadInitContainerName, Image: "registry/apm-inject:0"},
				},
			}.Create(),
			namespaces: []workloadmeta.KubernetesMetadata{
				newTestNamespace("application", nil),
			},
			expectNoChange: true,
		},
		// CSI mode has no init container, so the guard relies on the instrumentation volume that
		// every mode adds. Without this, a webhook reinvocation (e.g. on GKE Autopilot) would
		// re-mutate the pod and append the injector to LD_PRELOAD twice.
		"re-admission with CSI mode instrumentation volume already present does not mutate": {
			configPath: "testdata/filter_simple_namespace.yaml",
			in: func() *corev1.Pod {
				pod := mutatecommon.FakePodWithNamespace("foo-service", "application")
				pod.Spec.Volumes = append(pod.Spec.Volumes, corev1.Volume{Name: libraryinjection.InstrumentationVolumeName})
				return pod
			}(),
			namespaces: []workloadmeta.KubernetesMetadata{
				newTestNamespace("application", nil),
			},
			expectNoChange: true,
		},
		"tracer configs get applied": {
			configPath: "testdata/filter_simple_configs.yaml",
			in: mutatecommon.WithLabels(
				mutatecommon.FakePodWithNamespace("foo-service", "application"),
				map[string]string{"language": "python"},
			),
			namespaces: []workloadmeta.KubernetesMetadata{
				newTestNamespace("application", nil),
			},
			expectedInitContainerImages: []string{
				"registry/apm-inject:0",
				"registry/dd-lib-python-init:v3",
			},
			expectedEnv: map[string]string{
				"DD_PROFILING_ENABLED":            "true",
				"DD_DATA_JOBS_ENABLED":            "true",
				"DD_INJECT_SENDER_TYPE":           "k8s",
				"DD_INSTRUMENTATION_INSTALL_ID":   "",
				"DD_INSTRUMENTATION_INSTALL_TYPE": "k8s_single_step",
				"DD_LOGS_INJECTION":               "true",
				"DD_RUNTIME_METRICS_ENABLED":      "true",
				"DD_TRACE_ENABLED":                "true",
				"DD_TRACE_HEALTH_METRICS_ENABLED": "true",
				"LD_PRELOAD":                      "/opt/datadog-packages/datadog-apm-inject/stable/inject/launcher.preload.so",
				AppliedTargetEnvVar:               "{\"name\":\"Python Apps\",\"podSelector\":{\"matchLabels\":{\"language\":\"python\"}},\"ddTraceVersions\":{\"python\":\"v3\"},\"ddTraceConfigs\":[{\"name\":\"DD_PROFILING_ENABLED\",\"value\":\"true\"},{\"name\":\"DD_DATA_JOBS_ENABLED\",\"value\":\"true\"}]}",
			},
			expectedAnnotations: map[string]string{
				annotation.InjectionSource: "static",
				annotation.AppliedConfig:   "{\"name\":\"Python Apps\",\"podSelector\":{\"matchLabels\":{\"language\":\"python\"}},\"ddTraceVersions\":{\"python\":\"v3\"},\"ddTraceConfigs\":[{\"name\":\"DD_PROFILING_ENABLED\",\"value\":\"true\"},{\"name\":\"DD_DATA_JOBS_ENABLED\",\"value\":\"true\"}]}",
			},
		},
		"service name is applied when set in tracer configs": {
			configPath: "testdata/filter_simple_service.yaml",
			in: mutatecommon.FakePodSpec{
				Labels:     map[string]string{"language": "python"},
				NS:         "application",
				ParentKind: "replicaset",
				ParentName: "deployment-1234",
			}.Create(),
			namespaces: []workloadmeta.KubernetesMetadata{
				newTestNamespace("application", nil),
			},
			expectedInitContainerImages: []string{
				"registry/apm-inject:0",
				"registry/dd-lib-python-init:v3",
			},
			expectedEnv: map[string]string{
				"DD_SERVICE": "best-service",
			},
		},
		"CRD target gets SSI defaults when static instrumentation is disabled": {
			configOverrides: map[string]any{
				"apm_config.instrumentation.enabled": false,
			},
			in: mutatecommon.FakePodSpec{
				NS:         "application",
				ParentKind: "replicaset",
				ParentName: "web-bcdfg",
			}.Create(),
			ddiTargetEntries: map[ssi.DDICRTarget]ssi.DDIAPMConfig{
				{Kind: "Deployment", Namespace: "application", Name: "web"}: ddiTarget(
					types.NamespacedName{Namespace: "default", Name: "ddi-web"},
					true,
					map[string]string{"python": "v4"},
					[]corev1.EnvVar{{Name: "DD_SERVICE", Value: "web"}},
				),
			},
			expectedInitContainerImages: []string{
				"registry/apm-inject:0",
				"registry/dd-lib-python-init:v4",
			},
			expectedEnv: map[string]string{
				"DD_INSTRUMENTATION_INSTALL_TYPE": "k8s_single_step",
				"DD_LOGS_INJECTION":               "true",
				"DD_RUNTIME_METRICS_ENABLED":      "true",
				"DD_SERVICE":                      "web",
				"DD_TRACE_ENABLED":                "true",
				"DD_TRACE_HEALTH_METRICS_ENABLED": "true",
				AppliedTargetEnvVar:               "{\"name\":\"datadoginstrumentation:default/ddi-web\",\"workload\":{\"Kind\":\"Deployment\",\"Namespace\":\"application\",\"Name\":\"web\"},\"ddTraceVersions\":{\"python\":\"v4\"},\"ddTraceConfigs\":[{\"name\":\"DD_SERVICE\",\"value\":\"web\"}]}",
			},
			expectedAnnotations: map[string]string{
				annotation.InjectionSource: "datadog-instrumentation",
				annotation.AppliedConfig:   "{\"name\":\"datadoginstrumentation:default/ddi-web\",\"workload\":{\"Kind\":\"Deployment\",\"Namespace\":\"application\",\"Name\":\"web\"},\"ddTraceVersions\":{\"python\":\"v4\"},\"ddTraceConfigs\":[{\"name\":\"DD_SERVICE\",\"value\":\"web\"}]}",
			},
		},
		"CRD target in disabled namespace does not mutate pod": {
			configOverrides: map[string]any{
				"apm_config.instrumentation.disabled_namespaces": []string{"application"},
			},
			in: mutatecommon.FakePodSpec{
				NS:         "application",
				ParentKind: "replicaset",
				ParentName: "web-bcdfg",
			}.Create(),
			ddiTargetEntries: map[ssi.DDICRTarget]ssi.DDIAPMConfig{
				{Kind: "Deployment", Namespace: "application", Name: "web"}: ddiTarget(
					types.NamespacedName{Namespace: "application", Name: "ddi-web"},
					true,
					map[string]string{"python": "v4"},
					nil,
				),
			},
			expectNoChange: true,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			// Load the config.
			var mockConfig model.BuildableConfig
			if test.configPath == "" {
				mockConfig = configmock.New(t)
			} else {
				mockConfig = configmock.NewFromFile(t, test.configPath)
			}
			mockConfig.SetInTest("admission_controller.auto_instrumentation.container_registry", "registry")
			for key, value := range test.configOverrides {
				mockConfig.SetInTest(key, value)
			}
			config, err := NewConfig(mockConfig)
			require.NoError(t, err)

			// Create a mock meta.
			wmeta := fxutil.Test[workloadmetamock.Mock](t, fx.Options(
				fx.Supply(coreconfig.Params{}),
				fx.Provide(func() log.Component { return logmock.New(t) }),
				fx.Provide(func() coreconfig.Component { return coreconfig.NewMock(t) }),
				workloadmetafxmock.MockModule(workloadmeta.NewParams()),
			))

			// Add the namespaces.
			for _, ns := range test.namespaces {
				wmeta.Set(&ns)
			}

			if test.ddiTargetEntries == nil {
				test.ddiTargetEntries = make(mockDDIProvider)
			}
			// Create the mutator.
			f, err := NewTargetMutator(config, wmeta, imageresolver.NewNoOpResolver(), nil, nil, test.ddiTargetEntries)
			require.NoError(t, err)

			if test.remotePolicies != nil {
				require.NoError(t, f.SetRemotePolicies(test.remotePolicies))
			}

			input := test.in.DeepCopy()

			// Mutate the pod.
			mutated, err := f.MutatePod(test.in, test.in.Namespace, nil)

			// If there is no change, validate that the pod is unchanged.
			if test.expectNoChange {
				require.False(t, mutated)
				require.NoError(t, err)
				require.Equal(t, input, test.in)
				return
			}

			require.True(t, mutated)
			require.NoError(t, err)
			require.Equal(t, 1, len(test.in.Spec.Containers))

			// Validate the desired env.
			actualEnv := make(map[string]string, len(test.in.Spec.Containers[0].Env))
			for _, env := range test.in.Spec.Containers[0].Env {
				actualEnv[env.Name] = env.Value
			}
			for k, v := range test.expectedEnv {
				require.Equal(t, v, actualEnv[k])
			}

			// Validate the init containers.
			actualInitContainerImages := make([]string, len(test.in.Spec.InitContainers))
			for i, ctr := range test.in.Spec.InitContainers {
				actualInitContainerImages[i] = ctr.Image
			}
			require.ElementsMatch(t, test.expectedInitContainerImages, actualInitContainerImages)

			// Validate the annotations.
			for k, v := range test.expectedAnnotations {
				require.Equal(t, v, test.in.Annotations[k])
			}

			// Reinvocation must preserve both the injected libraries and their provenance.
			injected := test.in.DeepCopy()
			mutated, err = f.MutatePod(test.in, test.in.Namespace, nil)
			require.NoError(t, err)
			require.False(t, mutated)
			require.Equal(t, injected, test.in)
		})
	}
}

// TestMutatePod_ReinvocationDropsConflictingLdSoPreloadMount covers a webhook that runs after us
// and mounts its own /etc/ld.so.preload. On reinvocation we must drop our mount, otherwise the API
// server rejects the pod for a duplicate mount path.
func TestMutatePod_ReinvocationDropsConflictingLdSoPreloadMount(t *testing.T) {
	mockConfig := configmock.NewFromFile(t, "testdata/filter_simple_namespace.yaml")
	mockConfig.SetInTest("admission_controller.auto_instrumentation.container_registry", "registry")
	config, err := NewConfig(mockConfig)
	require.NoError(t, err)

	wmeta := fxutil.Test[workloadmetamock.Mock](t, fx.Options(
		fx.Supply(coreconfig.Params{}),
		fx.Provide(func() log.Component { return logmock.New(t) }),
		fx.Provide(func() coreconfig.Component { return coreconfig.NewMock(t) }),
		workloadmetafxmock.MockModule(workloadmeta.NewParams()),
	))
	ns := newTestNamespace("application", nil)
	wmeta.Set(&ns)

	f, err := NewTargetMutator(config, wmeta, imageresolver.NewNoOpResolver(), nil, nil, make(mockDDIProvider))
	require.NoError(t, err)

	pod := mutatecommon.FakePodWithNamespace("foo-service", "application")
	mutated, err := f.MutatePod(pod, pod.Namespace, nil)
	require.NoError(t, err)
	require.True(t, mutated)
	ldPreload := envValue(pod.Spec.Containers[0].Env, "LD_PRELOAD")
	require.NotEmpty(t, ldPreload)

	var expectedMounts []corev1.VolumeMount
	for _, m := range pod.Spec.Containers[0].VolumeMounts {
		if m.Name != libraryinjection.EtcVolumeName {
			expectedMounts = append(expectedMounts, m)
		}
	}
	require.Less(t, len(expectedMounts), len(pod.Spec.Containers[0].VolumeMounts), "our /etc/ld.so.preload mount should be present after the first pass")
	foreignMount := corev1.VolumeMount{Name: "other-vendor-config", MountPath: "/etc/ld.so.preload", SubPath: "ld.so.preload", ReadOnly: true}
	expectedMounts = append(expectedMounts, foreignMount)
	pod.Spec.Containers[0].VolumeMounts = append(pod.Spec.Containers[0].VolumeMounts, foreignMount)
	rawPod, err := json.Marshal(pod)
	require.NoError(t, err)

	patchJSON, err := mutatecommon.Mutate(context.Background(), rawPod, pod.Namespace, "test", f.MutatePod, nil)
	require.NoError(t, err)
	patch, err := jsonpatch.DecodePatch(patchJSON)
	require.NoError(t, err)
	patchedJSON, err := patch.Apply(rawPod)
	require.NoError(t, err)
	var patched corev1.Pod
	require.NoError(t, json.Unmarshal(patchedJSON, &patched))

	require.Equal(t, expectedMounts, patched.Spec.Containers[0].VolumeMounts)
	require.Equal(t, ldPreload, envValue(patched.Spec.Containers[0].Env, "LD_PRELOAD"))
}

func envValue(envs []corev1.EnvVar, name string) string {
	for _, env := range envs {
		if env.Name == name {
			return env.Value
		}
	}
	return ""
}

func TestShouldMutatePod(t *testing.T) {
	tests := map[string]struct {
		configPath string
		in         *corev1.Pod
		expected   bool
		namespaces []workloadmeta.KubernetesMetadata
	}{
		"a matching rule gets mutated": {
			configPath: "testdata/filter_no_default.yaml",
			in: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "application",
					Labels: map[string]string{
						"language": "java",
					},
				},
			},
			namespaces: []workloadmeta.KubernetesMetadata{
				newTestNamespace("application", nil),
			},
			expected: true,
		},
		"no matching rule is not mutated": {
			configPath: "testdata/filter_no_default.yaml",
			in: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "default",
					Labels: map[string]string{
						"app": "frontend",
					},
				},
			},
			namespaces: []workloadmeta.KubernetesMetadata{
				newTestNamespace("default", nil),
			},
			expected: false,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			// Load the config.
			mockConfig := configmock.NewFromFile(t, test.configPath)
			mockConfig.SetInTest("admission_controller.auto_instrumentation.container_registry", "registry")
			config, err := NewConfig(mockConfig)
			require.NoError(t, err)

			// Create a mock meta.
			wmeta := fxutil.Test[workloadmetamock.Mock](t, fx.Options(
				fx.Supply(coreconfig.Params{}),
				fx.Provide(func() log.Component { return logmock.New(t) }),
				fx.Provide(func() coreconfig.Component { return coreconfig.NewMock(t) }),
				workloadmetafxmock.MockModule(workloadmeta.NewParams()),
			))

			// Add the namespaces.
			for _, ns := range test.namespaces {
				wmeta.Set(&ns)
			}

			// Create the mutator.
			f, err := NewTargetMutator(config, wmeta, imageresolver.NewNoOpResolver(), nil, nil, nil)
			require.NoError(t, err)

			// Determine if the pod should be mutated.
			actual := f.ShouldMutatePod(test.in)

			// Validate the output.
			require.Equal(t, test.expected, actual)
		})
	}
}

func TestGetTargetFromAnnotation(t *testing.T) {
	tests := map[string]struct {
		configPath string
		in         *corev1.Pod
		expected   *injectionPlan
	}{
		"a pod with no annotations gets no values": {
			configPath: "testdata/filter_limited.yaml",
			in: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "foo",
				},
			},
			expected: nil,
		},
		"a pod with an annotation gets a value": {
			configPath: "testdata/filter_limited.yaml",
			in: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "foo",
					Labels: map[string]string{
						common.EnabledLabelKey: "true",
					},
					Annotations: map[string]string{
						"admission.datadoghq.com/python-lib.version": "v3",
					},
				},
			},
			expected: &injectionPlan{
				libraries: []libInfo{
					defaultLibInfoWithVersion(python, "v3"),
				},
			},
		},
		"a pod with an annotation but disabled label gets no value": {
			configPath: "testdata/filter_limited.yaml",
			in: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "foo",
					Labels: map[string]string{
						common.EnabledLabelKey: "false",
					},
					Annotations: map[string]string{
						"admission.datadoghq.com/python-lib.version": "v3",
					},
				},
			},
			expected: nil,
		},
		"a pod with a lib annotation and tracer-configs gets env vars": {
			configPath: "testdata/filter_limited.yaml",
			in: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "foo",
					Labels: map[string]string{
						common.EnabledLabelKey: "true",
					},
					Annotations: map[string]string{
						"admission.datadoghq.com/python-lib.version":        "v3",
						"admission.datadoghq.com/apm-inject.tracer-configs": `[{"name":"DD_PROFILING_ENABLED","value":"true"},{"name":"DD_DATA_JOBS_ENABLED","value":"true"}]`,
					},
				},
			},
			expected: &injectionPlan{
				libraries: []libInfo{
					defaultLibInfoWithVersion(python, "v3"),
				},
				tracerEnvVars: []corev1.EnvVar{
					{Name: "DD_PROFILING_ENABLED", Value: "true"},
					{Name: "DD_DATA_JOBS_ENABLED", Value: "true"},
				},
			},
		},
		"a pod with the inject-all annotation and tracer-configs gets env vars": {
			configPath: "testdata/filter_limited.yaml",
			in: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "foo",
					Labels: map[string]string{
						common.EnabledLabelKey: "true",
					},
					Annotations: map[string]string{
						"admission.datadoghq.com/all-lib.version":           "latest",
						"admission.datadoghq.com/apm-inject.tracer-configs": `[{"name":"DD_PROFILING_ENABLED","value":"true"}]`,
					},
				},
			},
			expected: &injectionPlan{
				tracerEnvVars: []corev1.EnvVar{
					{Name: "DD_PROFILING_ENABLED", Value: "true"},
				},
			},
		},
		"tracer-configs entries without a DD_ or OTEL_ prefix are skipped": {
			configPath: "testdata/filter_limited.yaml",
			in: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "foo",
					Labels: map[string]string{
						common.EnabledLabelKey: "true",
					},
					Annotations: map[string]string{
						"admission.datadoghq.com/python-lib.version":        "v3",
						"admission.datadoghq.com/apm-inject.tracer-configs": `[{"name":"NOT_DD","value":"true"},{"name":"DD_PROFILING_ENABLED","value":"true"}]`,
					},
				},
			},
			expected: &injectionPlan{
				libraries: []libInfo{
					defaultLibInfoWithVersion(python, "v3"),
				},
				tracerEnvVars: []corev1.EnvVar{
					{Name: "DD_PROFILING_ENABLED", Value: "true"},
				},
			},
		},
		"tracer-configs entries with an OTEL_ prefix are forwarded": {
			configPath: "testdata/filter_limited.yaml",
			in: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "foo",
					Labels: map[string]string{
						common.EnabledLabelKey: "true",
					},
					Annotations: map[string]string{
						"admission.datadoghq.com/python-lib.version":        "v3",
						"admission.datadoghq.com/apm-inject.tracer-configs": `[{"name":"OTEL_TRACES_EXPORTER","value":"otlp"},{"name":"DD_TRACE_OTEL_ENABLED","value":"true"}]`,
					},
				},
			},
			expected: &injectionPlan{
				libraries: []libInfo{
					defaultLibInfoWithVersion(python, "v3"),
				},
				tracerEnvVars: []corev1.EnvVar{
					{Name: "OTEL_TRACES_EXPORTER", Value: "otlp"},
					{Name: "DD_TRACE_OTEL_ENABLED", Value: "true"},
				},
			},
		},
		"malformed tracer-configs json is ignored": {
			configPath: "testdata/filter_limited.yaml",
			in: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "foo",
					Labels: map[string]string{
						common.EnabledLabelKey: "true",
					},
					Annotations: map[string]string{
						"admission.datadoghq.com/python-lib.version":        "v3",
						"admission.datadoghq.com/apm-inject.tracer-configs": `not json`,
					},
				},
			},
			expected: &injectionPlan{
				libraries: []libInfo{
					defaultLibInfoWithVersion(python, "v3"),
				},
			},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			// Load the config.
			mockConfig := configmock.NewFromFile(t, test.configPath)
			mockConfig.SetInTest("admission_controller.auto_instrumentation.container_registry", "registry")
			config, err := NewConfig(mockConfig)
			require.NoError(t, err)

			// Create a mock meta.
			wmeta := fxutil.Test[workloadmetamock.Mock](t, fx.Options(
				fx.Supply(coreconfig.Params{}),
				fx.Provide(func() log.Component { return logmock.New(t) }),
				fx.Provide(func() coreconfig.Component { return coreconfig.NewMock(t) }),
				workloadmetafxmock.MockModule(workloadmeta.NewParams()),
			))

			// Create the mutator.
			f, err := NewTargetMutator(config, wmeta, imageresolver.NewNoOpResolver(), nil, nil, nil)
			require.NoError(t, err)

			// Get the target from the annotation source.
			actual := findInjectionSource(t, f, injectionSourceAnnotation).resolve(test.in)

			// Validate the output.
			if test.expected == nil {
				require.Nil(t, actual.plan)
			} else {
				require.NotNil(t, actual)
				require.NotNil(t, actual.plan)
				// Some cases (e.g. inject-all) populate libVersions with the default
				// libraries, which we don't assert on here; only check when set.
				if test.expected.libraries != nil {
					require.Equal(t, test.expected.libraries, actual.plan.libraries)
				}
				require.Equal(t, test.expected.tracerEnvVars, actual.plan.tracerEnvVars)
			}
		})
	}
}

func TestGetTargetFromCRD(t *testing.T) {
	tests := map[string]struct {
		pod                *corev1.Pod
		workload           ssi.DDICRTarget
		entry              ssi.DDIAPMConfig
		expected           *injectionPlan
		continueResolution bool
	}{
		"deployment owned pod gets CRD target": {
			pod: mutatecommon.FakePodSpec{
				NS:         "application",
				ParentKind: "replicaset",
				ParentName: "web-bcdfg",
			}.Create(),
			workload: ssi.DDICRTarget{Kind: "Deployment", Namespace: "application", Name: "web"},
			entry:    ddiTarget(types.NamespacedName{Namespace: "application", Name: "ddi-web"}, true, map[string]string{"python": "v4"}, []corev1.EnvVar{{Name: "DD_SERVICE", Value: "web"}}),
			expected: &injectionPlan{
				libraries:     []libInfo{defaultLibInfoWithVersion(python, "v4")},
				tracerEnvVars: []corev1.EnvVar{{Name: "DD_SERVICE", Value: "web"}},
			},
		},
		"rollout owned pod gets CRD target": {
			pod: mutatecommon.FakePodSpec{
				NS:         "application",
				ParentKind: "replicaset",
				ParentName: "web-rollout-bcdfg",
				Labels: map[string]string{
					kubernetes.ArgoRolloutLabelKey: "bcdfg",
				},
			}.Create(),
			workload: ssi.DDICRTarget{Kind: "Rollout", Namespace: "application", Name: "web-rollout"},
			entry:    ddiTarget(types.NamespacedName{Namespace: "application", Name: "ddi-rollout"}, true, map[string]string{"python": "v4"}, []corev1.EnvVar{{Name: "DD_SERVICE", Value: "web"}}),
			expected: &injectionPlan{
				libraries:     []libInfo{defaultLibInfoWithVersion(python, "v4")},
				tracerEnvVars: []corev1.EnvVar{{Name: "DD_SERVICE", Value: "web"}},
			},
		},
		"statefulset owned pod gets CRD target": {
			pod: mutatecommon.FakePodSpec{
				NS:         "application",
				ParentKind: "statefulset",
				ParentName: "db",
			}.Create(),
			workload: ssi.DDICRTarget{Kind: "StatefulSet", Namespace: "application", Name: "db"},
			entry:    ddiTarget(types.NamespacedName{Namespace: "application", Name: "ddi-db"}, true, map[string]string{"java": "v1"}, nil),
			expected: &injectionPlan{
				libraries: []libInfo{defaultLibInfoWithVersion(java, "v1")},
			},
		},
		"job owned pod gets CRD target": {
			pod: mutatecommon.FakePodSpec{
				NS:         "application",
				ParentKind: "job",
				ParentName: "batch-job",
			}.Create(),
			workload: ssi.DDICRTarget{Kind: "Job", Namespace: "application", Name: "batch-job"},
			entry:    ddiTarget(types.NamespacedName{Namespace: "application", Name: "ddi-job"}, true, map[string]string{"dotnet": "v3"}, nil),
			expected: &injectionPlan{
				libraries: []libInfo{defaultLibInfoWithVersion(dotnet, "v3")},
			},
		},
		"cronjob owned job pod gets CRD target": {
			pod: mutatecommon.FakePodSpec{
				NS:         "application",
				ParentKind: "job",
				ParentName: "nightly-28104120",
			}.Create(),
			workload: ssi.DDICRTarget{Kind: "CronJob", Namespace: "application", Name: "nightly"},
			entry:    ddiTarget(types.NamespacedName{Namespace: "application", Name: "ddi-cron"}, true, map[string]string{"ruby": "v2"}, nil),
			expected: &injectionPlan{
				libraries: []libInfo{defaultLibInfoWithVersion(ruby, "v2")},
			},
		},
		"cronjob owned pod does not match generated job target": {
			pod: mutatecommon.FakePodSpec{
				NS:         "application",
				ParentKind: "job",
				ParentName: "nightly-28104120",
			}.Create(),
			workload:           ssi.DDICRTarget{Kind: "Job", Namespace: "application", Name: "nightly-28104120"},
			entry:              ddiTarget(types.NamespacedName{Namespace: "application", Name: "ddi-job"}, true, map[string]string{"ruby": "v2"}, nil),
			continueResolution: true,
		},
		"disabled CRD target stops resolution": {
			pod: mutatecommon.FakePodSpec{
				NS:         "application",
				ParentKind: "daemonset",
				ParentName: "node-agent",
			}.Create(),
			workload: ssi.DDICRTarget{Kind: "DaemonSet", Namespace: "application", Name: "node-agent"},
			entry:    ddiTarget(types.NamespacedName{Namespace: "application", Name: "ddi-node"}, false, nil, nil),
			expected: nil,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			mockConfig := configmock.New(t)
			mockConfig.SetInTest("admission_controller.auto_instrumentation.container_registry", "registry")
			config, err := NewConfig(mockConfig)
			require.NoError(t, err)
			wmeta := fxutil.Test[workloadmetamock.Mock](t, fx.Options(
				fx.Supply(coreconfig.Params{}),
				fx.Provide(func() log.Component { return logmock.New(t) }),
				fx.Provide(func() coreconfig.Component { return coreconfig.NewMock(t) }),
				workloadmetafxmock.MockModule(workloadmeta.NewParams()),
			))

			mutator, err := NewTargetMutator(config, wmeta, imageResolver, nil, nil, mockDDIProvider{
				test.workload: test.entry,
			})
			require.NoError(t, err)

			actual := findInjectionSource(t, mutator, injectionSourceDatadogInstrumentation).resolve(test.pod)
			if test.continueResolution {
				require.Equal(t, sourcePass, actual.action)
				require.Nil(t, actual.plan)
				return
			}
			require.NotEqual(t, sourcePass, actual.action)
			if test.expected == nil {
				require.Nil(t, actual.plan)
				return
			}

			require.NotNil(t, actual.plan)
			require.Equal(t, test.expected.libraries, actual.plan.libraries)
			require.ElementsMatch(t, test.expected.tracerEnvVars, actual.plan.tracerEnvVars)
		})
	}
}

func TestGetTargetPrecedenceWithCRD(t *testing.T) {
	mockConfig := configmock.New(t)
	mockConfig.SetInTest("admission_controller.auto_instrumentation.container_registry", "registry")
	mockConfig.SetInTest("apm_config.instrumentation.enabled", true)
	config, err := NewConfig(mockConfig)
	require.NoError(t, err)
	wmeta := fxutil.Test[workloadmetamock.Mock](t, fx.Options(
		fx.Supply(coreconfig.Params{}),
		fx.Provide(func() log.Component { return logmock.New(t) }),
		fx.Provide(func() coreconfig.Component { return coreconfig.NewMock(t) }),
		workloadmetafxmock.MockModule(workloadmeta.NewParams()),
	))
	store := make(mockDDIProvider)
	workload := ssi.DDICRTarget{Kind: "Deployment", Namespace: "application", Name: "web"}
	store[workload] = ddiTarget(types.NamespacedName{Namespace: "application", Name: "ddi-web"}, true, map[string]string{"python": "v4"}, nil)
	mutator, err := NewTargetMutator(config, wmeta, imageResolver, nil, nil, store)
	require.NoError(t, err)
	require.NoError(t, mutator.SetRemotePolicies([]policies.Policy{{
		Name:  "remote-config",
		Rules: policies.AlwaysTrue(),
		Outcome: policies.Outcome{
			Inject:         true,
			TracerVersions: map[string]string{"java": "v1"},
		},
	}}))

	pod := mutatecommon.FakePodSpec{
		NS:         "application",
		ParentKind: "replicaset",
		ParentName: "web-bcdfg",
		Labels:     map[string]string{common.EnabledLabelKey: "false"},
	}.Create()
	require.Nil(t, mutator.getTarget(pod), "annotation opt-out should win over remote config")

	pod = mutatecommon.FakePodSpec{
		NS:         "application",
		ParentKind: "replicaset",
		ParentName: "web-bcdfg",
	}.Create()
	resolved := mutator.getTarget(pod)
	require.NotNil(t, resolved)
	require.Equal(t, []libInfo{defaultLibInfoWithVersion(python, "v4")}, resolved.plan.libraries, "DDI should win over remote config")

	store[workload] = ddiTarget(types.NamespacedName{Namespace: "application", Name: "ddi-web"}, false, nil, nil)
	require.Nil(t, mutator.getTarget(pod), "CRD opt-out should block static and remote config fallback")

	store[workload] = ddiTarget(types.NamespacedName{Namespace: "application", Name: "ddi-web"}, true, map[string]string{"python": "v4"}, nil)
	mutator.ClearRemotePolicies()
	resolved = mutator.getTarget(pod)
	require.NotNil(t, resolved)
	require.Equal(t, []libInfo{defaultLibInfoWithVersion(python, "v4")}, resolved.plan.libraries)
}

func TestGetTargetLibraries(t *testing.T) {
	imageResolver := imageresolver.NewNoOpResolver()

	tests := map[string]struct {
		configPath string
		in         *corev1.Pod
		namespaces []workloadmeta.KubernetesMetadata
		expected   *injectionPlan
	}{
		"a rule without selectors applies as a default": {
			configPath: "testdata/filter.yaml",
			in: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "foo",
					Labels: map[string]string{
						"app": "frontend",
					},
				},
			},
			namespaces: []workloadmeta.KubernetesMetadata{
				newTestNamespace("foo", nil),
			},
			expected: &injectionPlan{
				libraries: []libInfo{
					defaultLibInfoWithVersion(js, "v5"),
				},
			},
		},
		"a pod that matches no targets gets no values": {
			configPath: "testdata/filter_no_default.yaml",
			in: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "foo",
					Labels: map[string]string{
						"app": "frontend",
					},
				},
			},
			namespaces: []workloadmeta.KubernetesMetadata{
				newTestNamespace("foo", nil),
			},
			expected: nil,
		},
		"a single service example matches rule": {
			configPath: "testdata/filter.yaml",
			in: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "billing-service",
					Labels: map[string]string{
						"app": "billing-service",
					},
				},
			},
			namespaces: []workloadmeta.KubernetesMetadata{
				newTestNamespace("billing-service", nil),
			},
			expected: &injectionPlan{
				libraries: []libInfo{
					defaultLibInfoWithVersion(python, "v3"),
				},
			},
		},
		"a java microservice service matches rule": {
			configPath: "testdata/filter.yaml",
			in: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "application",
					Labels: map[string]string{
						"language": "java",
					},
				},
			},
			namespaces: []workloadmeta.KubernetesMetadata{
				newTestNamespace("application", nil),
			},
			expected: &injectionPlan{
				libraries: []libInfo{
					defaultLibInfoWithVersion(java, "v1"),
				},
			},
		},
		"a disabled namespace gets no tracers": {
			configPath: "testdata/filter.yaml",
			in: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "infra",
					Labels: map[string]string{
						"language": "java",
					},
				},
			},
			namespaces: []workloadmeta.KubernetesMetadata{
				newTestNamespace("infra", nil),
			},
			expected: nil,
		},
		"namespace labels are used to match namespaces": {
			configPath: "testdata/filter.yaml",
			in: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "foo",
					Labels:    map[string]string{},
				},
			},
			namespaces: []workloadmeta.KubernetesMetadata{
				newTestNamespace("foo", map[string]string{
					"tracing": "yes",
					"env":     "prod",
				}),
			},
			expected: &injectionPlan{
				libraries: []libInfo{
					defaultLibInfoWithVersion(dotnet, "v1"),
				},
			},
		},
		"misconfigured namespace labels gets no tracers": {
			configPath: "testdata/filter_no_default.yaml",
			in: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "bar",
					Labels:    map[string]string{},
				},
			},
			namespaces: []workloadmeta.KubernetesMetadata{
				newTestNamespace("foo", map[string]string{
					"tracing": "yes",
					"env":     "prod",
				}),
			},
			expected: nil,
		},
		// When the namespace is absent from the store, the namespace-label rule
		// ("Enabled Prod Namespaces") cannot be evaluated and is skipped, so the
		// pod falls through to the selector-less "Default" target rather than
		// aborting all matching.
		"missing namespace in store falls through to the default target": {
			configPath: "testdata/filter.yaml",
			in: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "foo",
					Labels:    map[string]string{},
				},
			},
			expected: &injectionPlan{
				libraries: []libInfo{
					defaultLibInfoWithVersion(js, "v5"),
				},
			},
		},
		"unset tracer versions applies all tracers": {
			configPath: "testdata/filter.yaml",
			in: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "application",
					Labels: map[string]string{
						"language": "unknown",
					},
				},
			},
			namespaces: []workloadmeta.KubernetesMetadata{
				newTestNamespace("application", nil),
			},
			expected: &injectionPlan{
				libraries: []libInfo{
					defaultLibInfoWithVersion(java, "v1"),
					defaultLibInfoWithVersion(js, "v6"),
					defaultLibInfoWithVersion(python, "v4"),
					defaultLibInfoWithVersion(dotnet, "v3"),
					defaultLibInfoWithVersion(ruby, "v2"),
					defaultLibInfoWithVersion(php, "v1"),
				},
			},
		},
		"kube-system matches target because default namespaces are filtered at the webhook layer": {
			configPath: "testdata/filter.yaml",
			in: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "kube-system",
					Labels: map[string]string{
						"language": "java",
					},
				},
			},
			namespaces: []workloadmeta.KubernetesMetadata{
				newTestNamespace("kube-system", nil),
			},
			expected: &injectionPlan{
				libraries: []libInfo{
					defaultLibInfoWithVersion(java, "v1"),
				},
			},
		},
		"enabled namespace gets converted to target": {
			configPath: "testdata/enabled_namespaces.yaml",
			in: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "application",
				},
			},
			namespaces: []workloadmeta.KubernetesMetadata{
				newTestNamespace("application", nil),
			},
			expected: &injectionPlan{
				libraries: []libInfo{
					defaultLibInfoWithVersion(python, "v3"),
				},
			},
		},
		"no targets with instrumentation enabled injects all SDKs": {
			configPath: "testdata/instrumentation_enabled.yaml",
			in: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "application",
				},
			},
			namespaces: []workloadmeta.KubernetesMetadata{
				newTestNamespace("application", nil),
			},
			expected: &injectionPlan{
				libraries: []libInfo{
					defaultLibInfoWithVersion(java, "v1"),
					defaultLibInfoWithVersion(js, "v6"),
					defaultLibInfoWithVersion(python, "v4"),
					defaultLibInfoWithVersion(dotnet, "v3"),
					defaultLibInfoWithVersion(ruby, "v2"),
					defaultLibInfoWithVersion(php, "v1"),
				},
			},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			// Load the config.
			mockConfig := configmock.NewFromFile(t, test.configPath)
			mockConfig.SetInTest("admission_controller.auto_instrumentation.container_registry", "registry")
			config, err := NewConfig(mockConfig)
			require.NoError(t, err)

			// Create a mock meta.
			wmeta := fxutil.Test[workloadmetamock.Mock](t, fx.Options(
				fx.Supply(coreconfig.Params{}),
				fx.Provide(func() log.Component { return logmock.New(t) }),
				fx.Provide(func() coreconfig.Component { return coreconfig.NewMock(t) }),
				workloadmetafxmock.MockModule(workloadmeta.NewParams()),
			))

			// Add the namespaces.
			for _, ns := range test.namespaces {
				wmeta.Set(&ns)
			}

			// Create the mutator.
			f, err := NewTargetMutator(config, wmeta, imageResolver, nil, nil, nil)
			require.NoError(t, err)

			actual := f.resolveTarget(test.in)

			// Validate the output.
			if test.expected == nil {
				require.Nil(t, actual)
			} else {
				require.NotNil(t, actual)
				require.NotNil(t, actual.plan)
				require.True(t, actual.isSSI)
				require.False(t, actual.plan.blocked)
				require.Equal(t, test.expected.libraries, actual.plan.libraries)
			}
		})
	}
}

func TestLanguageDetection(t *testing.T) {
	tests := map[string]struct {
		config                     map[string]any
		configYAML                 string
		pod                        *corev1.Pod
		deployments                []mutatecommon.MockDeployment
		expectNoMutation           bool
		expectedInitContainerNames []string
		expectedEnv                map[string]string
	}{
		"default target uses language detection when enabled": {
			config: map[string]interface{}{
				"apm_config.instrumentation.enabled":                                       true,
				"language_detection.enabled":                                               true,
				"language_detection.reporting.enabled":                                     true,
				"admission_controller.auto_instrumentation.inject_auto_detected_libraries": true,
			},
			pod: mutatecommon.FakePodSpec{
				ParentKind: "replicaset",
				ParentName: "deployment-123",
			}.Create(),
			deployments: []mutatecommon.MockDeployment{
				{
					ContainerName:  "pod",
					DeploymentName: "deployment",
					Namespace:      "ns",
					Languages:      languageSetOf("python"),
				},
			},
			expectedInitContainerNames: []string{
				"datadog-init-apm-inject",
				"datadog-lib-python-init",
			},
		},
		"user set default libraries uses language detection when enabled": {
			config: map[string]interface{}{
				"apm_config.instrumentation.enabled":                                       true,
				"language_detection.enabled":                                               true,
				"language_detection.reporting.enabled":                                     true,
				"admission_controller.auto_instrumentation.inject_auto_detected_libraries": true,
				"apm_config.instrumentation.lib_versions":                                  defaultLibraries,
			},
			pod: mutatecommon.FakePodSpec{
				ParentKind: "replicaset",
				ParentName: "deployment-123",
			}.Create(),
			deployments: []mutatecommon.MockDeployment{
				{
					ContainerName:  "pod",
					DeploymentName: "deployment",
					Namespace:      "ns",
					Languages:      languageSetOf("python"),
				},
			},
			expectedInitContainerNames: []string{
				"datadog-init-apm-inject",
				"datadog-lib-python-init",
			},
		},
		"fallback target is used when namespace metadata is unavailable": {
			configYAML: `
apm_config:
  instrumentation:
    enabled: true
    targets:
      - name: "namespace-label-target"
        namespaceSelector:
          matchLabels:
            instrument: "true"
        ddTraceVersions:
          java: "default"
      - name: "fallback"
language_detection:
  enabled: true
  reporting:
    enabled: true
admission_controller:
  auto_instrumentation:
    inject_auto_detected_libraries: true
`,
			pod: mutatecommon.FakePodSpec{
				ParentKind: "replicaset",
				ParentName: "deployment-123",
			}.Create(),
			deployments: []mutatecommon.MockDeployment{
				{
					ContainerName:  "pod",
					DeploymentName: "deployment",
					Namespace:      "ns",
					Languages:      languageSetOf("python"),
				},
			},
			expectedInitContainerNames: []string{
				"datadog-init-apm-inject",
				"datadog-lib-python-init",
			},
			expectedEnv: map[string]string{
				"DD_TRACE_ENABLED":                "true",
				"DD_LOGS_INJECTION":               "true",
				"DD_RUNTIME_METRICS_ENABLED":      "true",
				"DD_TRACE_HEALTH_METRICS_ENABLED": "true",
			},
		},
		"default target does not use language detection when disabled": {
			config: map[string]interface{}{
				"apm_config.instrumentation.enabled":                                       true,
				"language_detection.enabled":                                               false,
				"language_detection.reporting.enabled":                                     false,
				"admission_controller.auto_instrumentation.inject_auto_detected_libraries": false,
			},
			pod: mutatecommon.FakePodSpec{
				ParentKind: "replicaset",
				ParentName: "deployment-123",
			}.Create(),
			deployments: []mutatecommon.MockDeployment{
				{
					ContainerName:  "pod",
					DeploymentName: "deployment",
					Namespace:      "ns",
					Languages:      languageSetOf("python"),
				},
			},
			expectedInitContainerNames: []string{
				"datadog-init-apm-inject",
				"datadog-lib-python-init",
				"datadog-lib-java-init",
				"datadog-lib-js-init",
				"datadog-lib-dotnet-init",
				"datadog-lib-ruby-init",
				"datadog-lib-php-init",
			},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			// Load the config.
			mockConfig := configmock.New(t)
			if test.configYAML != "" {
				mockConfig = configmock.NewFromYAML(t, test.configYAML)
			}
			for k, v := range test.config {
				mockConfig.SetInTest(k, v)
			}
			config, err := NewConfig(mockConfig)
			require.NoError(t, err)

			// Create a mock meta.
			wmeta := mutatecommon.FakeStoreWithDeployment(t, test.deployments)

			// Create the mutator.
			m, err := NewTargetMutator(config, wmeta, imageResolver, nil, nil, nil)
			require.NoError(t, err)

			// Mutate the pod.
			mutated, err := m.MutatePod(test.pod, test.pod.Namespace, nil)
			require.NoError(t, err)
			if test.expectNoMutation {
				require.False(t, mutated)
				return
			}
			require.True(t, mutated)

			// Ensure the init containers match.
			actualInitContainerNames := []string{}
			for _, container := range test.pod.Spec.InitContainers {
				actualInitContainerNames = append(actualInitContainerNames, container.Name)
			}
			require.ElementsMatch(t, test.expectedInitContainerNames, actualInitContainerNames)

			actualEnv := make(map[string]string)
			for _, env := range test.pod.Spec.Containers[0].Env {
				actualEnv[env.Name] = env.Value
			}
			for name, expected := range test.expectedEnv {
				require.Equal(t, expected, actualEnv[name], "environment variable %s", name)
			}
		})
	}
}

func newTestNamespace(name string, labels map[string]string) workloadmeta.KubernetesMetadata {
	return workloadmeta.KubernetesMetadata{
		EntityID: workloadmeta.EntityID{
			Kind: workloadmeta.KindKubernetesMetadata,
			ID:   string(util.GenerateKubeMetadataEntityID("", "namespaces", "", name)),
		},
		EntityMeta: workloadmeta.EntityMeta{
			Name:   name,
			Labels: labels,
		},
	}
}

func languageSetOf(languages ...string) languagemodels.LanguageSet {
	set := languagemodels.LanguageSet{}
	for _, l := range languages {
		_ = set.Add(languagemodels.LanguageName(l))
	}
	return set
}

func defaultLibInfo(l language) libInfo {
	return libInfo{
		lang:       l,
		image:      defaultLibImageVersions[l],
		registry:   "registry",
		repository: fmt.Sprintf("dd-lib-%s-init", l),
		tag:        defaultLibraries[string(l)],
		ctrName:    "",
	}
}

func defaultLibInfoWithVersion(l language, version string) libInfo {
	return libInfo{
		lang:       l,
		image:      fmt.Sprintf("registry/dd-lib-%s-init:%s", l, version),
		registry:   "registry",
		repository: fmt.Sprintf("dd-lib-%s-init", l),
		tag:        version,
		ctrName:    "",
	}
}

func defaultLibrariesFor(languages ...string) map[string]string {
	out := map[string]string{}
	for _, l := range languages {
		out[l] = defaultLibraries[l]
	}
	return out
}
