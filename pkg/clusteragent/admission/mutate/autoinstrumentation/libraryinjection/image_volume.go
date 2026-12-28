// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

package libraryinjection

import (
	"errors"
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
)

const (
	// librarySubPath is the path where the library files are stored in the library image.
	// See library Dockerfile: https://github.com/DataDog/libdatadog-build/blob/f2325768e60d6bb02e8467f5321b6f9fa10ff850/scripts/lib-injection/Dockerfile.
	librarySubPath = "datadog-init/package"

	// InjectLDPreloadInitContainerName is the name of the "micro" init container used by image_volume injection
	// to copy the ld.so.preload file and create symlinks into the pod's shared EmptyDir.
	InjectLDPreloadInitContainerName = "datadog-apm-inject-preload"

	imageVolumeInjectorMountPath = "/datadog-images/injector"
	imageVolumeLibraryMountPath  = "/datadog-images/lib"
	etcInjectorSubPath           = "injector"
	etcLibsSubPath               = "libs"
)

type ImageVolumeProvider struct {
	cfg LibraryInjectionConfig
}

func NewImageVolumeProvider(cfg LibraryInjectionConfig) *ImageVolumeProvider {
	return &ImageVolumeProvider{
		cfg: cfg,
	}
}

// GetName returns the injection mode for this provider.
func (p *ImageVolumeProvider) GetName() string {
	return string(InjectionModeImageVolume)
}

func (p *ImageVolumeProvider) InjectInjector(pod *corev1.Pod, cfg InjectorConfig) MutationResult {
	// Validate that the pod has sufficient resources for the micro init container.
	result, err := ComputeInitContainerResourceRequirementsForInitContainer(pod, p.cfg.DefaultResourceRequirements, InjectLDPreloadInitContainerName)
	if err != nil {
		return MutationResult{Status: MutationStatusSkipped, Err: err}
	}
	if result.ShouldSkip {
		return MutationResult{Status: MutationStatusSkipped, Err: errors.New(result.Message)}
	}
	requirements := result.Requirements
	patcher := NewPodPatcher(pod, p.cfg.ContainerFilter)

	// Image volume for the injector image contents
	patcher.AddVolume(corev1.Volume{
		Name: InstrumentationVolumeName,
		VolumeSource: corev1.VolumeSource{
			Image: &corev1.ImageVolumeSource{
				Reference:  cfg.Package.FullRef(),
				PullPolicy: corev1.PullIfNotPresent,
			},
		},
	})

	// Mount the whole injector OCI image without SubPath (for containerd 2.1 compatibility).
	patcher.AddVolumeMount(corev1.VolumeMount{
		Name:      InstrumentationVolumeName,
		MountPath: imageVolumeInjectorMountPath,
		ReadOnly:  true,
	})

	etcMountInitContainer := addEtcLdSoPreloadVolumeAndMounts(patcher)

	// Expose symlinks created by the init container at the expected injector path.
	patcher.AddVolumeMount(corev1.VolumeMount{
		Name:      EtcVolumeName,
		MountPath: asAbsPath(injectPackageDir),
		SubPath:   etcInjectorSubPath,
		ReadOnly:  true,
	})

	preloadPath := asAbsPath(injectorFilePath("launcher.preload.so"))
	dst := etcMountPath + "/" + ldSoPreloadFileName
	injectorLinksDir := etcMountPath + "/" + etcInjectorSubPath
	libsLinksDir := etcMountPath + "/" + etcLibsSubPath

	// Init container writes /etc/ld.so.preload and creates symlinks into the shared EmptyDir.
	patcher.AddInitContainer(corev1.Container{
		Name:    InjectLDPreloadInitContainerName,
		Image:   cfg.Package.FullRef(),
		Command: []string{"/bin/sh", "-c", "--"},
		Args: []string{
			fmt.Sprintf(
				`set -e; echo %s > %s; mkdir -p %s %s; for p in %s/*; do ln -sfn "%s$p" "%s/${p##*/}"; done`,
				preloadPath, dst, injectorLinksDir, libsLinksDir, asAbsPath(injectPackageDir), imageVolumeInjectorMountPath, injectorLinksDir,
			),
		},
		VolumeMounts: []corev1.VolumeMount{
			etcMountInitContainer,
		},
		SecurityContext: resolveInitSecurityContext(p.cfg, pod.Namespace),
		Resources:       requirements,
	})

	return MutationResult{
		Status: MutationStatusInjected,
		Context: MutationContext{
			ResourceRequirements: requirements,
		},
	}
}

func (p *ImageVolumeProvider) InjectLibrary(pod *corev1.Pod, cfg LibraryConfig) MutationResult {
	patcher := NewPodPatcher(pod, p.cfg.ContainerFilter)

	volumeName := "dd-lib-" + cfg.Language
	patcher.AddVolume(corev1.Volume{
		Name: volumeName,
		VolumeSource: corev1.VolumeSource{
			Image: &corev1.ImageVolumeSource{
				Reference:  cfg.Package.FullRef(),
				PullPolicy: corev1.PullIfNotPresent,
			},
		},
	})

	libImageMountPath := imageVolumeLibraryMountPath + "/" + cfg.Language
	// Mount the whole library OCI image without SubPath (for containerd 2.1 compatibility).
	patcher.AddVolumeMountWithTarget(corev1.VolumeMount{
		Name:      volumeName,
		MountPath: libImageMountPath,
		ReadOnly:  true,
	}, cfg.ContainerName)

	// Expose library symlinks created by the init container at /opt/datadog/apm/library.
	patcher.AddVolumeMountWithTarget(corev1.VolumeMount{
		Name:      EtcVolumeName,
		MountPath: asAbsPath(libraryPackagesDir),
		SubPath:   etcLibsSubPath,
		ReadOnly:  true,
	}, cfg.ContainerName)

	// Append symlink creation for this library to the preload init container script.
	libsLinksDir := etcMountPath + "/" + etcLibsSubPath
	symlinkCmd := fmt.Sprintf(`ln -sfn "%s/%s" "%s/%s"`, libImageMountPath, librarySubPath, libsLinksDir, cfg.Language)
	for i := range pod.Spec.InitContainers {
		if pod.Spec.InitContainers[i].Name == InjectLDPreloadInitContainerName && len(pod.Spec.InitContainers[i].Args) > 0 {
			if !strings.Contains(pod.Spec.InitContainers[i].Args[0], symlinkCmd) {
				pod.Spec.InitContainers[i].Args[0] += "; " + symlinkCmd
			}
			break
		}
	}

	return MutationResult{
		Status: MutationStatusInjected,
	}
}

// Verify that ImageVolumeProvider implements LibraryInjectionProvider.
var _ LibraryInjectionProvider = (*ImageVolumeProvider)(nil)
