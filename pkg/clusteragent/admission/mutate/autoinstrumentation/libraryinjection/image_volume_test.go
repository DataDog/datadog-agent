// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

package libraryinjection_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	"github.com/DataDog/datadog-agent/pkg/clusteragent/admission/mutate/autoinstrumentation/libraryinjection"
)

func TestImageVolumeProvider_InjectInjector(t *testing.T) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "test-pod", Namespace: "default"},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{Name: "app", Image: "my-app:latest"},
			},
		},
	}

	provider := libraryinjection.NewImageVolumeProvider(libraryinjection.LibraryInjectionConfig{})
	result := provider.InjectInjector(pod, libraryinjection.InjectorConfig{
		Package: libraryinjection.NewLibraryImageFromFullRef("gcr.io/datadoghq/apm-inject:0.52.0", "0.52.0"),
	})

	assert.Equal(t, libraryinjection.MutationStatusInjected, result.Status)
	assert.Nil(t, result.Err)

	// Verify the injector image volume and empty dir volume were added.
	require.Len(t, pod.Spec.Volumes, 2)
	var instrVol, etcVol *corev1.Volume
	for i := range pod.Spec.Volumes {
		switch pod.Spec.Volumes[i].Name {
		case libraryinjection.InstrumentationVolumeName:
			instrVol = &pod.Spec.Volumes[i]
		case libraryinjection.EtcVolumeName:
			etcVol = &pod.Spec.Volumes[i]
		}
	}

	require.NotNil(t, instrVol, "instrumentation volume should exist")
	assert.Equal(t, libraryinjection.InstrumentationVolumeName, instrVol.Name)
	require.NotNil(t, instrVol.VolumeSource.Image)
	assert.Equal(t, "gcr.io/datadoghq/apm-inject:0.52.0", instrVol.VolumeSource.Image.Reference)
	assert.Equal(t, corev1.PullIfNotPresent, instrVol.VolumeSource.Image.PullPolicy)

	require.NotNil(t, etcVol, "etc volume should exist")
	assert.Equal(t, libraryinjection.EtcVolumeName, etcVol.Name)
	require.NotNil(t, etcVol.VolumeSource.EmptyDir)

	// Verify init container was added with only the etc EmptyDir mount.
	require.Len(t, pod.Spec.InitContainers, 1)
	assert.Equal(t, libraryinjection.InjectLDPreloadInitContainerName, pod.Spec.InitContainers[0].Name)
	require.Len(t, pod.Spec.InitContainers[0].VolumeMounts, 1)
	assert.Equal(t, libraryinjection.EtcVolumeName, pod.Spec.InitContainers[0].VolumeMounts[0].Name)

	// Verify volume mounts were added to the application container.
	require.Len(t, pod.Spec.Containers, 1)
	require.Len(t, pod.Spec.Containers[0].VolumeMounts, 3)

	// Find mounts by mount path (order may vary).
	var imgMount, instrMount, etcMount *corev1.VolumeMount
	for i := range pod.Spec.Containers[0].VolumeMounts {
		m := &pod.Spec.Containers[0].VolumeMounts[i]
		switch m.MountPath {
		case "/datadog-images/injector":
			imgMount = m
		case "/opt/datadog-packages/datadog-apm-inject":
			instrMount = m
		case "/etc/ld.so.preload":
			etcMount = m
		}
	}
	require.NotNil(t, imgMount, "injector image mount should exist")
	require.NotNil(t, instrMount, "injector symlink mount should exist")
	require.NotNil(t, etcMount, "ld.so.preload mount should exist")

	assert.Equal(t, libraryinjection.InstrumentationVolumeName, imgMount.Name)
	assert.True(t, imgMount.ReadOnly)
	assert.Empty(t, imgMount.SubPath, "image volume mount must not use SubPath")

	assert.Equal(t, libraryinjection.EtcVolumeName, instrMount.Name)
	assert.True(t, instrMount.ReadOnly)
	assert.Equal(t, "injector", instrMount.SubPath)

	assert.Equal(t, libraryinjection.EtcVolumeName, etcMount.Name)
	assert.True(t, etcMount.ReadOnly)
	assert.Equal(t, "ld.so.preload", etcMount.SubPath)
}

func TestImageVolumeProvider_InjectInjector_SkipsWhenInsufficientResources(t *testing.T) {
	podLowResources := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "test-pod-low", Namespace: "default"},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{
					Name: "app",
					Resources: corev1.ResourceRequirements{
						Limits: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("1m"),  // below micro minimum (5m)
							corev1.ResourceMemory: resource.MustParse("8Mi"), // below micro minimum (16Mi)
						},
					},
				},
			},
		},
	}

	provider := libraryinjection.NewImageVolumeProvider(libraryinjection.LibraryInjectionConfig{})
	resultLow := provider.InjectInjector(podLowResources, libraryinjection.InjectorConfig{
		Package: libraryinjection.NewLibraryImageFromFullRef("test-image", ""),
	})

	assert.Equal(t, libraryinjection.MutationStatusSkipped, resultLow.Status)
	assert.NotNil(t, resultLow.Err)
}

func TestImageVolumeProvider_InjectInjector_UsesConfiguredInitSecurityContext(t *testing.T) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "test-pod", Namespace: "default"},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{Name: "app", Image: "my-app:latest"},
			},
		},
	}

	sc := &corev1.SecurityContext{
		RunAsNonRoot: ptr.To(true),
	}

	provider := libraryinjection.NewImageVolumeProvider(libraryinjection.LibraryInjectionConfig{
		InitSecurityContext: sc,
	})
	result := provider.InjectInjector(pod, libraryinjection.InjectorConfig{
		Package: libraryinjection.NewLibraryImageFromFullRef("gcr.io/datadoghq/apm-inject:0.52.0", "0.52.0"),
	})

	require.Equal(t, libraryinjection.MutationStatusInjected, result.Status)
	require.Len(t, pod.Spec.InitContainers, 1)
	require.Same(t, sc, pod.Spec.InitContainers[0].SecurityContext)
}

func TestImageVolumeProvider_InjectLibrary_TargetsSingleContainer(t *testing.T) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "test-pod", Namespace: "default"},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{Name: "app", Image: "my-app:latest"},
				{Name: "app2", Image: "my-app:latest"},
			},
		},
	}

	provider := libraryinjection.NewImageVolumeProvider(libraryinjection.LibraryInjectionConfig{})
	result := provider.InjectLibrary(pod, libraryinjection.LibraryConfig{
		Language:      "java",
		Package:       libraryinjection.NewLibraryImageFromFullRef("gcr.io/datadoghq/dd-lib-java-init:1.2.3", "1.2.3"),
		ContainerName: "app",
	})

	assert.Equal(t, libraryinjection.MutationStatusInjected, result.Status)
	require.Len(t, pod.Spec.Containers[0].VolumeMounts, 2)
	mountsByPath := make(map[string]corev1.VolumeMount, len(pod.Spec.Containers[0].VolumeMounts))
	for _, m := range pod.Spec.Containers[0].VolumeMounts {
		mountsByPath[m.MountPath] = m
	}
	require.Contains(t, mountsByPath, "/datadog-images/lib/java")
	assert.Empty(t, mountsByPath["/datadog-images/lib/java"].SubPath, "image volume mount must not use SubPath")
	require.Contains(t, mountsByPath, "/opt/datadog/apm/library")
	assert.Equal(t, "libs", mountsByPath["/opt/datadog/apm/library"].SubPath)
	assert.Empty(t, pod.Spec.Containers[1].VolumeMounts)
}

func TestImageVolumeProvider_InjectInjectorAndLibrary_AppendsSymlinkCommand(t *testing.T) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "test-pod", Namespace: "default"},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{Name: "app", Image: "my-app:latest"},
			},
		},
	}

	provider := libraryinjection.NewImageVolumeProvider(libraryinjection.LibraryInjectionConfig{})
	require.Equal(t, libraryinjection.MutationStatusInjected, provider.InjectInjector(pod, libraryinjection.InjectorConfig{
		Package: libraryinjection.NewLibraryImageFromFullRef("gcr.io/datadoghq/apm-inject:0.75.0", "0.75.0"),
	}).Status)
	require.Equal(t, libraryinjection.MutationStatusInjected, provider.InjectLibrary(pod, libraryinjection.LibraryConfig{
		Language: "python",
		Package:  libraryinjection.NewLibraryImageFromFullRef("gcr.io/datadoghq/dd-lib-python-init:v3", "v3"),
	}).Status)
	require.Equal(t, libraryinjection.MutationStatusInjected, provider.InjectLibrary(pod, libraryinjection.LibraryConfig{
		Language: "java",
		Package:  libraryinjection.NewLibraryImageFromFullRef("gcr.io/datadoghq/dd-lib-java-init:v1", "v1"),
	}).Status)

	// Injecting the same library again must not duplicate its symlink command.
	require.Equal(t, libraryinjection.MutationStatusInjected, provider.InjectLibrary(pod, libraryinjection.LibraryConfig{
		Language: "python",
		Package:  libraryinjection.NewLibraryImageFromFullRef("gcr.io/datadoghq/dd-lib-python-init:v3", "v3"),
	}).Status)

	require.Len(t, pod.Spec.InitContainers, 1)
	require.Len(t, pod.Spec.InitContainers[0].Args, 1)
	script := pod.Spec.InitContainers[0].Args[0]
	pythonLink := `ln -sfn "/datadog-images/lib/python/datadog-init/package" "/datadog-etc/libs/python"`
	javaLink := `ln -sfn "/datadog-images/lib/java/datadog-init/package" "/datadog-etc/libs/java"`
	assert.Contains(t, script, `set -e`)
	assert.Contains(t, script, `ln -sfn "/datadog-images/injector$p" "/datadog-etc/injector/${p##*/}"`)
	assert.Equal(t, 1, strings.Count(script, pythonLink))
	assert.Equal(t, 1, strings.Count(script, javaLink))

	// Several libraries share a single symlink mount, and no image mount uses a SubPath.
	require.Len(t, pod.Spec.Containers, 1)
	libsMounts := 0
	imageMounts := 0
	for _, m := range pod.Spec.Containers[0].VolumeMounts {
		if m.MountPath == "/opt/datadog/apm/library" {
			libsMounts++
		}
		if strings.HasPrefix(m.MountPath, "/datadog-images/") {
			imageMounts++
			assert.Empty(t, m.SubPath, "image volume mount %s must not use SubPath", m.MountPath)
		}
	}
	assert.Equal(t, 1, libsMounts)
	assert.Equal(t, 3, imageMounts, "injector, python and java images")
}
