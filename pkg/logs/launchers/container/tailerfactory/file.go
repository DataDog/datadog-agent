// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubelet || docker

// Package tailerfactory implements the logic required to determine which kind
// of tailer to use for a container-related LogSource, and to create that tailer.
package tailerfactory

// This file handles creating docker tailers which access the container runtime
// via files.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"

	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	"github.com/DataDog/datadog-agent/comp/logs/agent/config"
	"github.com/DataDog/datadog-agent/pkg/config/env"
	pkgconfigsetup "github.com/DataDog/datadog-agent/pkg/config/setup"
	"github.com/DataDog/datadog-agent/pkg/logs/internal/util/containersorpods"
	"github.com/DataDog/datadog-agent/pkg/logs/internal/util/opener"
	"github.com/DataDog/datadog-agent/pkg/logs/launchers/container/tailerfactory/tailers"
	"github.com/DataDog/datadog-agent/pkg/logs/sources"
	status "github.com/DataDog/datadog-agent/pkg/logs/status/utils"
	containerutilPkg "github.com/DataDog/datadog-agent/pkg/util/containers"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

var (
	podLogsBasePath         = "/var/log/pods"
	dockerLogsBasePathNix   = "/var/lib/docker"
	dockerLogsBasePathWin   = "c:\\programdata\\docker"
	ecsJSONFileLogsBasePath = "/var/log/ecs/json-file"
)

// makeFileTailer makes a file-based tailer for the given source, or returns
// an error if it cannot do so (e.g., due to permission errors)
func (tf *factory) makeFileTailer(source *sources.LogSource) (Tailer, error) {
	fileSource, err := tf.makeFileSource(source)
	if err != nil {
		return nil, err
	}
	return tf.attachChildSource(source, fileSource)
}

// makeFileSource makes a new LogSource with Config.Type=="file" to log the
// given source.
func (tf *factory) makeFileSource(source *sources.LogSource) (*sources.LogSource, error) {
	// The user configuration consulted is different depending on what we are
	// logging.  Note that we assume that by the time we have gotten a source
	// from AD, it is clear what we are logging.  The `Wait` here should return
	// quickly. But it doesn't if there is no docker socket, in case of Podman for example.
	// Make expiring context to run detection on.
	to := pkgconfigsetup.Datadog().GetDuration("logs_config.container_runtime_waiting_timeout")
	ctx, cancel := context.WithTimeout(context.Background(), to)
	defer cancel()

	logWhat := tf.cop.Wait(ctx)

	switch logWhat {
	case containersorpods.LogContainers:
		// determine what the type of file source to create depending on the
		// container runtime
		switch source.Config.Type {
		case "docker":
			return tf.makeDockerFileSource(source)
		case "podman":
			return tf.makeDockerFileSource(source)
		case config.ContainerdType:
			// Only ECS Managed Instances daemons read containerd containers'
			// logs from files; the json-file log driver writes the Docker format.
			if env.IsECSManagedInstancesDaemonMode(pkgconfigsetup.Datadog()) {
				return tf.makeDockerFileSource(source)
			}
			fallthrough
		default:
			return nil, fmt.Errorf("file tailing is not supported for source type %s", source.Config.Type)
		}

	case containersorpods.LogPods:
		return tf.makeK8sFileSource(source)

	default:
		// if this occurs, then sources have been arriving before the
		// container interfaces to them are ready.  Something is wrong.
		return nil, fmt.Errorf("LogWhat = %s; not ready to log containers", logWhat.String())
	}
}

// attachChildSource attaches a child source to the parent source, sorting out
// status, info, and so on.
func (tf *factory) attachChildSource(source, childSource *sources.LogSource) (Tailer, error) {
	containerID := source.Config.Identifier

	sourceInfo := status.NewMappedInfo("Container Info")
	source.RegisterInfo(sourceInfo)

	// Update parent source with additional information
	sourceInfo.SetMessage(containerID,
		fmt.Sprintf("Container ID: %s, Tailing from file: %s",
			containerutilPkg.ShortContainerID(containerID),
			childSource.Config.Path))

	// link status for this source and the parent, and hide the parent
	childSource.SetStatus(source.Status())
	childSource.ParentSource = source
	source.HideFromStatus()

	// return a "tailer" that will schedule and unschedule this source
	// when started and stopped
	return &tailers.WrappedSource{
		Source:  childSource,
		Sources: tf.sources,
	}, nil
}

// makeDockerFileSource makes a LogSource with Config.Type="file" for a docker container.
func (tf *factory) makeDockerFileSource(source *sources.LogSource) (*sources.LogSource, error) {
	containerID := source.Config.Identifier

	path, err := tf.findDockerLogPath(containerID)
	if err != nil {
		return nil, err
	}

	// The json-file log driver creates its file after the Agent first sees the
	// container, and the path is a wildcard that cannot be opened. The file
	// launcher rescans until the file appears, so skip the access check.
	if !usesECSJSONFileLogs() {
		// check access to the file; if it is not readable, then returning an error will
		// try to fall back to reading from a socket.
		f, err := opener.OpenLogFile(path)
		if err != nil {
			// (this error already has the form 'open <path>: ..' so needs no further embellishment)
			return nil, err
		}
		f.Close()
	}

	sourceName, serviceName := tf.defaultSourceAndService(source, containersorpods.LogContainers)

	// New file source that inherits most of its parent's properties
	fileSource := sources.NewLogSource(source.Name, &config.LogsConfig{
		Type:                          config.FileType,
		TailingMode:                   source.Config.TailingMode,
		Identifier:                    containerID,
		Path:                          path,
		Service:                       serviceName,
		Source:                        sourceName,
		Encoding:                      source.Config.Encoding,
		Tags:                          source.Config.Tags,
		TagFilters:                    source.Config.TagFilters,
		ProcessingRules:               source.Config.ProcessingRules,
		FingerprintConfig:             source.Config.FingerprintConfig,
		Format:                        source.Config.Format,
		AttributeParsing:              source.Config.AttributeParsing,
		DebugAttrParsing:              source.Config.DebugAttrParsing,
		MaxMessageSizeBytes:           source.Config.MaxMessageSizeBytes,
		AutoMultiLine:                 source.Config.AutoMultiLine,
		AutoMultiLineSampleSize:       source.Config.AutoMultiLineSampleSize,
		AutoMultiLineMatchThreshold:   source.Config.AutoMultiLineMatchThreshold,
		AutoMultiLineOptions:          source.Config.AutoMultiLineOptions,
		AutoMultiLineSamples:          source.Config.AutoMultiLineSamples,
		ExperimentalAdaptiveSampling:  source.Config.ExperimentalAdaptiveSampling,
		ExperimentalNoisyLogDetection: source.Config.ExperimentalNoisyLogDetection,
		ExperimentalNoisyLogDetectionShadowEnabled: source.Config.ExperimentalNoisyLogDetectionShadowEnabled,
	})

	// inform the file launcher that it should expect docker-formatted content
	// in this file
	fileSource.SetSourceType(sources.DockerSourceType)

	return fileSource, nil
}

// usesECSJSONFileLogs reports whether findDockerLogPath resolves to the ECS
// Managed Instances json-file log driver directory.
func usesECSJSONFileLogs() bool {
	cfg := pkgconfigsetup.Datadog()
	return cfg.GetString("logs_config.docker_path_override") == "" &&
		env.IsECSManagedInstancesDaemonMode(cfg)
}

// findDockerLogPath returns a path for the given container.
func (tf *factory) findDockerLogPath(containerID string) (string, error) {
	// if the user has set a custom docker data root, this will pick it up
	// and set it in place of the usual docker base path
	overridePath := pkgconfigsetup.Datadog().GetString("logs_config.docker_path_override")
	if len(overridePath) > 0 {
		return filepath.Join(overridePath, "containers", containerID, containerID+"-json.log"), nil
	}

	// On ECS Managed Instances daemon mode the json-file log driver writes to a
	// fixed, platform-managed path rather than a docker/containerd data root.
	// Use the same daemon-mode check as the Chooser (containersorpods package) so
	// the two agree on what counts as "MI".
	//
	// The driver creates the file after the container is first seen, so match it
	// with a wildcard that the file launcher keeps resolving. "*-json.log" does
	// not match rotated files (.log.1, .log.2.gz).
	if env.IsECSManagedInstancesDaemonMode(pkgconfigsetup.Datadog()) {
		return filepath.Join(ecsJSONFileLogsBasePath, containerID, "*-json.log"), nil
	}

	switch runtime.GOOS {
	case "windows":
		return filepath.Join(
			dockerLogsBasePathWin, "containers", containerID,
			containerID+"-json.log"), nil
	default: // linux, darwin
		// this config flag provides temporary support for podman while it is
		// still recognized by AD as a "docker" runtime.
		if pkgconfigsetup.Datadog().GetBool("logs_config.use_podman_logs") {
			// The podman collector adds annotation to containers it pulls with their storage location
			// This is used to construct the log location (podman k8s-file driver)
			wmeta, ok := tf.workloadmetaStore.Get()
			if !ok {
				return "", fmt.Errorf("cannot determine Podman log root for container %q: workloadmeta store is not initialized", containerID)
			}
			ctr, err := wmeta.GetContainer(containerID)
			if err != nil {
				return "", fmt.Errorf("cannot determine Podman log root for container %q: cannot find container in workloadmeta: %w", containerID, err)
			}
			rootDir := ctr.Annotations[log.ContainerRootDirAnnotationKey]
			if rootDir == "" {
				return "", fmt.Errorf("cannot determine Podman log root for container %q: missing annotation %q", containerID, log.ContainerRootDirAnnotationKey)
			}
			return filepath.Join(rootDir, "storage/overlay-containers", containerID, "userdata/ctr.log"), nil
		}
		return filepath.Join(
			dockerLogsBasePathNix, "containers", containerID,
			containerID+"-json.log"), nil
	}
}

func (tf *factory) getPodAndContainer(containerID string) (*workloadmeta.OrchestratorContainer, *workloadmeta.KubernetesPod, error) {
	wmeta, ok := tf.workloadmetaStore.Get()
	if !ok {
		return nil, nil, errors.New("workloadmeta store is not initialized")
	}

	pod, err := wmeta.GetKubernetesPodForContainer(containerID)
	if err != nil {
		return nil, nil, fmt.Errorf("cannot find pod for container %q: %w", containerID, err)
	}

	var container *workloadmeta.OrchestratorContainer
	for _, pc := range pod.GetAllContainers() {
		if pc.ID == containerID {
			container = &pc
			break
		}
	}

	if container == nil {
		// this failure is impossible, as GetKubernetesPodForContainer found
		// the pod by searching for this container
		return nil, nil, fmt.Errorf("cannot find container %q in pod %q", containerID, pod.Name)
	}

	return container, pod, nil
}

// makeK8sFileSource makes a LogSource with Config.Type="file" for a container in a K8s pod.
func (tf *factory) makeK8sFileSource(source *sources.LogSource) (*sources.LogSource, error) {
	containerID := source.Config.Identifier

	container, pod, err := tf.getPodAndContainer(containerID)
	if err != nil {
		return nil, err
	}

	// get the path for the discovered pod and container
	path := findK8sLogPath(pod, container.Name)

	// Note that it's not clear from k8s documentation that the container logs,
	// or even the directory containing these logs, must exist at this point.
	// To avoid incorrectly falling back to socket logging (or failing to log
	// entirely) we do not check for the file here. This matches older
	// kubernetes-launcher behavior.

	sourceName, serviceName := tf.defaultSourceAndService(source, containersorpods.LogPods)
	// New file source that inherits most of its parent's properties
	fileSource := sources.NewLogSource(
		fmt.Sprintf("%s/%s/%s", pod.Namespace, pod.Name, container.Name),
		&config.LogsConfig{
			Type:                          config.FileType,
			TailingMode:                   source.Config.TailingMode,
			Identifier:                    containerID,
			Path:                          path,
			Service:                       serviceName,
			Source:                        sourceName,
			Encoding:                      source.Config.Encoding,
			Tags:                          source.Config.Tags,
			TagFilters:                    source.Config.TagFilters,
			ProcessingRules:               source.Config.ProcessingRules,
			FingerprintConfig:             source.Config.FingerprintConfig,
			Format:                        source.Config.Format,
			AttributeParsing:              source.Config.AttributeParsing,
			DebugAttrParsing:              source.Config.DebugAttrParsing,
			MaxMessageSizeBytes:           source.Config.MaxMessageSizeBytes,
			AutoMultiLine:                 source.Config.AutoMultiLine,
			AutoMultiLineSampleSize:       source.Config.AutoMultiLineSampleSize,
			AutoMultiLineMatchThreshold:   source.Config.AutoMultiLineMatchThreshold,
			AutoMultiLineOptions:          source.Config.AutoMultiLineOptions,
			AutoMultiLineSamples:          source.Config.AutoMultiLineSamples,
			ExperimentalAdaptiveSampling:  source.Config.ExperimentalAdaptiveSampling,
			ExperimentalNoisyLogDetection: source.Config.ExperimentalNoisyLogDetection,
			ExperimentalNoisyLogDetectionShadowEnabled: source.Config.ExperimentalNoisyLogDetectionShadowEnabled,
		})

	switch source.Config.Type {
	case config.DockerType:
		// docker runtime uses SourceType "docker"
		fileSource.SetSourceType(sources.DockerSourceType)
	default:
		// containerd runtime uses SourceType "kubernetes"
		fileSource.SetSourceType(sources.KubernetesSourceType)
	}

	return fileSource, nil
}

// findK8sLogPath returns a wildcard matching logs files for the given container in pod.
func findK8sLogPath(pod *workloadmeta.KubernetesPod, containerName string) string {
	// the pattern for container logs is different depending on the version of Kubernetes
	// so we need to try three possbile formats
	// until v1.9 it was `/var/log/pods/{pod_uid}/{container_name_n}.log`,
	// v.1.10 to v1.13 it was `/var/log/pods/{pod_uid}/{container_name}/{n}.log`,
	// since v1.14 it is `/var/log/pods/{pod_namespace}_{pod_name}_{pod_uid}/{container_name}/{n}.log`.
	// see: https://github.com/kubernetes/kubernetes/pull/74441 for more information.

	const (
		anyLogFile    = "*.log"
		anyV19LogFile = "%s_*.log"
	)

	// getPodDirectoryUntil1_13 returns the name of the directory of pod containers until Kubernetes v1.13.
	getPodDirectoryUntil1_13 := func(pod *workloadmeta.KubernetesPod) string {
		return pod.ID
	}

	// getPodDirectorySince1_14 returns the name of the directory of pod containers since Kubernetes v1.14.
	getPodDirectorySince1_14 := func(pod *workloadmeta.KubernetesPod) string {
		return fmt.Sprintf("%s_%s_%s", pod.Namespace, pod.Name, pod.ID)
	}

	oldDirectory := filepath.Join(podLogsBasePath, getPodDirectoryUntil1_13(pod))
	if _, err := os.Stat(oldDirectory); err == nil {
		v110Dir := filepath.Join(oldDirectory, containerName)
		_, err := os.Stat(v110Dir)
		if err == nil {
			log.Debugf("Logs path found for container %s, v1.13 >= kubernetes version >= v1.10", containerName)
			return filepath.Join(v110Dir, anyLogFile)
		}
		if !os.IsNotExist(err) {
			log.Debugf("Cannot get file info for %s: %v", v110Dir, err)
		}

		v19Files := filepath.Join(oldDirectory, fmt.Sprintf(anyV19LogFile, containerName))
		files, err := filepath.Glob(v19Files)
		if err == nil && len(files) > 0 {
			log.Debugf("Logs path found for container %s, kubernetes version <= v1.9", containerName)
			return v19Files
		}
		if err != nil {
			log.Debugf("Cannot get file info for %s: %v", v19Files, err)
		}
		if len(files) == 0 {
			log.Debugf("Files matching %s not found", v19Files)
		}
	}

	log.Debugf("Using the latest kubernetes logs path for container %s", containerName)
	return filepath.Join(podLogsBasePath, getPodDirectorySince1_14(pod), containerName, anyLogFile)
}
