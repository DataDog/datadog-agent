// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

package agentsidecar

import corev1 "k8s.io/api/core/v1"

const (
	agentSidecarContainerName = "datadog-agent-injected"
	providerFargate           = "fargate"
	agentSidecarSecretName    = "datadog-secret"
)

const (
	agentSidecarInjectionStatusAnnotation = "internal.agent.datadoghq.com/sidecar-injection-status"
	agentSidecarInjectionErrorAnnotation  = "internal.agent.datadoghq.com/sidecar-injection-error"
	agentSidecarInjectionStatusSkipped    = "skipped"
)

const (
	agentSidecarSkipReasonSecretNotFound = "secret_not_found"
	agentSidecarSkipReasonAPIKeyNotFound = "api_key_not_found"
	agentSidecarSkipReasonTokenNotFound  = "token_not_found"
)

const (
	agentConfigVolumeName         = "agent-config"
	agentOptionsVolumeName        = "agent-option"
	agentTmpVolumeName            = "agent-tmp"
	agentLogsVolumeName           = "agent-log"
	agentProcmgrStagingVolumeName = "agent-procmgr-staging"
	clusterCACertVolumeName       = "agent-ca-cert"
)

const (
	// configMapCAName is the name of the ConfigMap containing the cluster agent CA certificate
	configMapCAName = "datadog-ca-cert"
	// caCertDirPath is the path to the directory containing the CA certificate
	caCertDirPath = "/etc/datadog-agent/certificates"
)

var readOnlyRootFilesystemVolumes = []corev1.Volume{
	{
		Name:     agentConfigVolumeName,
		EmptyDir: &corev1.EmptyDirVolumeSource{},
	},
	{
		Name:     agentOptionsVolumeName,
		EmptyDir: &corev1.EmptyDirVolumeSource{},
	},
	{
		Name:     agentTmpVolumeName,
		EmptyDir: &corev1.EmptyDirVolumeSource{},
	},
	{
		Name:     agentLogsVolumeName,
		EmptyDir: &corev1.EmptyDirVolumeSource{},
	},
	{
		// Memory-backed (tmpfs, mode 1777). A disk-backed emptyDir is 0777 without the sticky bit,
		// which procmgr-all-in-one rejects for non-root users.
		Name: agentProcmgrStagingVolumeName,
		EmptyDir: &corev1.EmptyDirVolumeSource{
			Medium: corev1.StorageMediumMemory,
		},
	},
}

var kubernetesAPILoggingVolumes = []corev1.Volume{
	{
		Name:     agentOptionsVolumeName,
		EmptyDir: &corev1.EmptyDirVolumeSource{},
	},
}

var readOnlyRootFilesystemVolumeMounts = []corev1.VolumeMount{
	{
		Name:      agentConfigVolumeName,
		MountPath: "/etc/datadog-agent",
	},
	{
		Name:      agentOptionsVolumeName,
		MountPath: "/opt/datadog-agent/run",
	},
	{
		// /tmp and /var/run/s6 use sibling subdirectories, so clearing /tmp cannot delete s6 state.
		// The kubelet creates each one with the volume root's mode, so non-root users can write to it.
		Name:      agentTmpVolumeName,
		MountPath: "/tmp",
		SubPath:   "tmp",
	},
	{
		Name:      agentLogsVolumeName,
		MountPath: "/var/log/datadog",
	},
	{
		Name:      agentProcmgrStagingVolumeName,
		MountPath: "/var/run/datadog-procmgr-staging",
	},
	{
		// s6-all-in-one (ENTRYPOINT=s6-all-in-one) writes its service state here.
		Name:      agentTmpVolumeName,
		MountPath: "/var/run/s6",
		SubPath:   "s6",
	},
}

var kubernetesAPILoggingVolumeMounts = []corev1.VolumeMount{
	{
		Name:      agentOptionsVolumeName,
		MountPath: "/opt/datadog-agent/run",
	},
}

var clusterCACertVolume = corev1.Volume{
	Name: clusterCACertVolumeName,
	ConfigMap: &corev1.ConfigMapVolumeSource{
		Name: configMapCAName,
	},
}

var clusterCACertVolumeMount = corev1.VolumeMount{
	Name:      clusterCACertVolumeName,
	MountPath: caCertDirPath,
	ReadOnly:  true,
}
