// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux || windows

package env

import (
	"errors"
	"os"
	"path"
	"runtime"
	"strings"
	"time"

	"github.com/DataDog/datadog-agent/pkg/config/model"
	"github.com/DataDog/datadog-agent/pkg/util/log"
	"github.com/DataDog/datadog-agent/pkg/util/system"
	"github.com/DataDog/datadog-agent/pkg/util/system/socket"
)

const (
	defaultLinuxDockerSocket           = "/var/run/docker.sock"
	defaultWindowsDockerSocketPath     = "//./pipe/docker_engine"
	defaultLinuxContainerdSocket       = "/var/run/containerd/containerd.sock"
	defaultWindowsContainerdSocketPath = "//./pipe/containerd-containerd"
	defaultLinuxCrioSocket             = "/var/run/crio/crio.sock"
	defaultHostMountPrefix             = "/host"
	defaultPodmanContainersStoragePath = "/var/lib/containers/storage"
	unixSocketPrefix                   = "unix://"
	winNamedPipePrefix                 = "npipe://"
	defaultNVMLLibraryName             = "libnvidia-ml.so.1"

	socketTimeout = 500 * time.Millisecond
)

func init() {
	registerFeature(Docker)
	registerFeature(Containerd)
	registerFeature(Cri)
	registerFeature(Crio)
	registerFeature(Kubernetes)
	registerFeature(ECSEC2)
	registerFeature(ECSFargate)
	registerFeature(ECSManagedInstances)
	registerFeature(EKSFargate)
	registerFeature(KubeOrchestratorExplorer)
	registerFeature(KubeletConfigOrchestratorCheck)
	registerFeature(JobSchedulerEvents)
	registerFeature(GPUTopology)
	registerFeature(ECSOrchestratorExplorer)
	registerFeature(CloudFoundry)
	registerFeature(Podman)
	registerFeature(PodResources)
	registerFeature(KubernetesDevicePlugins)
	registerFeature(NVML)
	registerFeature(Process)
	registerFeature(NonstandardCRIRuntime)
}

// IsAnyContainerFeaturePresent checks if any of known container features is present
func IsAnyContainerFeaturePresent() bool {
	return IsFeaturePresent(Docker) ||
		IsFeaturePresent(Containerd) ||
		IsFeaturePresent(Cri) ||
		IsFeaturePresent(Crio) ||
		IsFeaturePresent(Kubernetes) ||
		IsFeaturePresent(ECSEC2) ||
		IsFeaturePresent(ECSFargate) ||
		IsFeaturePresent(ECSManagedInstances) ||
		IsFeaturePresent(EKSFargate) ||
		IsFeaturePresent(CloudFoundry) ||
		IsFeaturePresent(Podman) ||
		IsFeaturePresent(NonstandardCRIRuntime)
}

func detectContainerFeatures(features FeatureMap, cfg model.ReaderWriter) {
	detectKubernetes(features, cfg)
	detectDocker(features)
	detectCriRuntimes(features, cfg)
	detectAWSEnvironments(features, cfg)
	detectCloudFoundry(features, cfg)
	detectPodman(features, cfg)
	detectPodResources(features, cfg)
	detectDevicePlugins(features, cfg)
	detectNVML(features, cfg)
	detectProcess(features)
}

func detectProcess(features FeatureMap) {
	if runtime.GOOS == "linux" {
		features[Process] = struct{}{}
	}
}

func detectKubernetes(features FeatureMap, cfg model.Reader) {
	if IsKubernetes() {
		features[Kubernetes] = struct{}{}
		if cfg.GetBool("orchestrator_explorer.enabled") {
			features[KubeOrchestratorExplorer] = struct{}{}
		}
		if cfg.GetBool("orchestrator_explorer.kubelet_config_check.enabled") {
			features[KubeletConfigOrchestratorCheck] = struct{}{}
		}
		if (cfg.GetBool("cluster_agent.kueue.enabled") && cfg.GetBool("cluster_agent.kueue.events.enabled")) ||
			(cfg.GetBool("cluster_agent.kai_scheduler.enabled") && cfg.GetBool("cluster_agent.kai_scheduler.events.enabled")) {
			features[JobSchedulerEvents] = struct{}{}
		}
		if cfg.GetBool("gpu.schedulers.topology.enabled") && (cfg.GetBool("cluster_agent.kueue.enabled") || cfg.GetBool("cluster_agent.kai_scheduler.enabled")) {
			features[GPUTopology] = struct{}{}
		}
		if (cfg.GetBool("cluster_agent.kueue.enabled") && cfg.GetBool("cluster_agent.kueue.goodput.enabled")) ||
			(cfg.GetBool("cluster_agent.kai_scheduler.enabled") && cfg.GetBool("cluster_agent.kai_scheduler.goodput.enabled")) {
			features[JobSchedulerGoodput] = struct{}{}
		}
	}
}

// isReachable reports whether exists+err from socket.IsAvailable should count as a working endpoint, requiring a clean dial on Windows since it surfaces every dial error this way, not just permission ones.
func isReachable(exists bool, err error) bool {
	if !exists {
		return false
	}
	if runtime.GOOS == "windows" {
		return err == nil
	}
	return !errors.Is(err, os.ErrPermission)
}

func detectDocker(features FeatureMap) {
	if _, dockerHostSet := os.LookupEnv("DOCKER_HOST"); dockerHostSet {
		features[Docker] = struct{}{}
	} else {
		for _, defaultDockerSocketPath := range getDefaultDockerPaths() {
			exists, err := socket.IsAvailable(defaultDockerSocketPath, socketTimeout)
			if exists && errors.Is(err, os.ErrPermission) {
				log.Warnf("Agent found Docker socket at: %s but socket not reachable (permissions?)", defaultDockerSocketPath)
				continue
			}

			if isReachable(exists, err) {
				features[Docker] = struct{}{}

				// Even though it does not modify configuration, using the OverrideFunc mechanism for uniformity
				model.AddOverrideFunc(func(model.Config) {
					os.Setenv("DOCKER_HOST", getDefaultSocketPrefix()+defaultDockerSocketPath)
				})
				break
			}
		}
	}
}

// detectCriRuntimes checks for both containerd and crio runtimes
func detectCriRuntimes(features FeatureMap, cfg model.ReaderWriter) {
	// CRI Socket - Do not automatically default socket path if the Agent runs in Docker
	// as we'll very likely discover the containerd instance wrapped by Docker.
	criSocket := cfg.GetString("cri_socket_path")

	// If no cri_socket_path is provided and the Agent is not running in Docker, check default paths
	if criSocket == "" && !IsDockerRuntime() {
		for _, defaultCriPath := range getDefaultCriPaths() {
			// Check default CRI paths
			criSocket = checkCriSocket(defaultCriPath)
			if criSocket != "" {
				cfg.Set("cri_socket_path", criSocket, model.SourceAgentRuntime)
				// Currently we do not support multiple CRI paths
				break
			}
		}
	} else {
		// Check manually provided CRI socket path
		criSocket = checkCriSocket(criSocket)
	}

	// If a valid CRI socket path was found, determine the runtime (containerd or crio)
	if criSocket != "" {
		if isCriSupported() {
			features[Cri] = struct{}{}
		}
		if strings.Contains(criSocket, "containerd") {
			features[Containerd] = struct{}{}
			mergeContainerdNamespaces(cfg)
		} else if strings.Contains(criSocket, "crio") {
			features[Crio] = struct{}{}
		} else {
			features[NonstandardCRIRuntime] = struct{}{}
		}
	}
}

func checkCriSocket(socketPath string) string {
	// Check if the socket exists and is reachable
	exists, err := socket.IsAvailable(socketPath, socketTimeout)
	if isReachable(exists, err) {
		log.Infof("Agent found cri socket at: %s", socketPath)
		return socketPath
	} else if exists && errors.Is(err, os.ErrPermission) {
		log.Warnf("Agent found cri socket at: %s but socket not reachable (permissions?)", socketPath)
	}
	return ""
}

func mergeContainerdNamespaces(cfg model.ReaderWriter) {
	// Merge containerd_namespace with containerd_namespaces
	namespaces := merge(
		cfg.GetStringSlice("containerd_namespaces"),
		cfg.GetStringSlice("containerd_namespace"),
	)

	// Workaround: convert to []interface{}.
	// Arrays read from a config file are decoded as []interface{}, so setting a []string{}
	// here could raise a type-mismatch error when the value is merged with the existing one.
	convertedNamespaces := make([]interface{}, len(namespaces))
	for i, namespace := range namespaces {
		convertedNamespaces[i] = namespace
	}

	cfg.Set("containerd_namespace", convertedNamespaces, model.SourceAgentRuntime)
	cfg.Set("containerd_namespaces", convertedNamespaces, model.SourceAgentRuntime)
}

func isCriSupported() bool {
	// Containerd support was historically meant for K8S
	// However, containerd is now used standalone elsewhere.
	return IsKubernetes()
}

func detectAWSEnvironments(features FeatureMap, cfg model.Reader) {
	if IsECSFargate() {
		features[ECSFargate] = struct{}{}
		if cfg.GetBool("orchestrator_explorer.enabled") &&
			cfg.GetBool("ecs_task_collection_enabled") {
			features[ECSOrchestratorExplorer] = struct{}{}
		}
		return
	}

	if IsECSManagedInstances() {
		features[ECSManagedInstances] = struct{}{}
		if cfg.GetBool("orchestrator_explorer.enabled") &&
			cfg.GetBool("ecs_task_collection_enabled") {
			features[ECSOrchestratorExplorer] = struct{}{}
		}
		return
	}

	if cfg.GetBool("eks_fargate") {
		features[EKSFargate] = struct{}{}
		features[Kubernetes] = struct{}{}
		return
	}

	if IsECS() {
		features[ECSEC2] = struct{}{}
		if cfg.GetBool("orchestrator_explorer.enabled") &&
			cfg.GetBool("ecs_task_collection_enabled") {
			features[ECSOrchestratorExplorer] = struct{}{}
		}
	}
}

func detectCloudFoundry(features FeatureMap, cfg model.Reader) {
	if cfg.GetBool("cloud_foundry") {
		features[CloudFoundry] = struct{}{}
	}
}

func detectPodman(features FeatureMap, cfg model.Reader) {
	podmanDbPath := cfg.GetString("podman_db_path")
	if podmanDbPath != "" {
		features[Podman] = struct{}{}
		return
	}
	for _, defaultPath := range getDefaultPodmanPaths() {
		if _, err := os.Stat(defaultPath); err == nil {
			features[Podman] = struct{}{}
			return
		}
	}
	// Scan /home/ for rootless Podman installations.
	detectPodmanInHomeDir("/home", features)
}

// detectPodmanInHomeDir scans the given base directory for rootless Podman
// storage directories and sets the Podman feature if any are found.
func detectPodmanInHomeDir(homeBase string, features FeatureMap) {
	homeEntries, err := os.ReadDir(homeBase)
	if err != nil {
		return
	}
	for _, entry := range homeEntries {
		if !entry.IsDir() {
			continue
		}
		storagePath := path.Join(homeBase, entry.Name(), ".local/share/containers/storage")
		if _, err := os.Stat(storagePath); err == nil {
			features[Podman] = struct{}{}
			return
		}
	}
}

func detectPodResources(features FeatureMap, cfg model.Reader) {
	// We only check the path from config. Default socket path is defined in the config,
	// without the unix:/// prefix, as socket.IsAvailable receives a filesystem path.
	socketPath := cfg.GetString("kubernetes_kubelet_podresources_socket")

	exists, err := socket.IsAvailable(socketPath, socketTimeout)
	if isReachable(exists, err) {
		log.Infof("Agent found PodResources socket at %s", socketPath)
		features[PodResources] = struct{}{}
	} else if exists && errors.Is(err, os.ErrPermission) {
		log.Warnf("Agent found PodResources socket at %s but socket not reachable (permissions?)", socketPath)
	} else {
		log.Infof("Agent did not find PodResources socket at %s", socketPath)
	}
}

func detectDevicePlugins(features FeatureMap, cfg model.Reader) {
	// We only check the path from config if the path from config exists (does not have unix:// prefix)
	socketDir := cfg.GetString("kubernetes_kubelet_deviceplugins_socketdir")
	if socketDir == "" {
		return
	}

	configured := cfg.IsConfigured("kubernetes_kubelet_deviceplugins_socketdir")
	stat, err := os.Stat(socketDir)
	if err != nil {
		if configured {
			log.Infof("Agent did not find device plugins socket path dir %s: %v", socketDir, err)
		}
		return
	}
	if !stat.IsDir() {
		if configured {
			log.Infof("Agent did not find valid device plugins socket path dir %s", socketDir)
		}
		return
	}

	features[KubernetesDevicePlugins] = struct{}{}
	log.Infof("Agent found device plugins socket path dir %s", socketDir)
}

func detectNVML(features FeatureMap, cfg model.Reader) {
	var defaultPaths []string
	configuredNvmlPath := cfg.GetString("gpu.nvml_lib_path")
	if configuredNvmlPath == "" {
		defaultPaths = append(defaultPaths, defaultNVMLLibraryName) // non-absolute path will force dlopen to search for the library in the usual dlopen system paths
	} else {
		defaultPaths = append(defaultPaths, configuredNvmlPath)
	}

	// Add common paths for the NVML library as a fallback, matching the logic in the safenvml package.
	defaultPaths = append(defaultPaths, getDefaultNvmlPaths()...)

	for _, path := range defaultPaths {
		// Use dlopen to search for the library to avoid importing the go-nvml package here,
		// which is 1MB in size and would increase the agent binary size, when we don't really
		// need it for anything else.
		if err := system.CheckLibraryExists(path); err == nil {
			features[NVML] = struct{}{}
			log.Infof("Agent found NVML library at %s", path)
			return
		}
	}

	log.Debugf("Agent did not find NVML library in any of the default paths: %v", defaultPaths)
}

func getHostMountPrefixes() []string {
	if IsContainerized() {
		return []string{"", defaultHostMountPrefix}
	}
	return []string{""}
}

func getDefaultSocketPrefix() string {
	if runtime.GOOS == "windows" {
		return winNamedPipePrefix
	}

	return unixSocketPrefix
}

func getDefaultDockerPaths() []string {
	if runtime.GOOS == "windows" {
		return []string{defaultWindowsDockerSocketPath}
	}

	paths := []string{}
	for _, prefix := range getHostMountPrefixes() {
		paths = append(paths, path.Join(prefix, defaultLinuxDockerSocket))
	}
	return paths
}

func getDefaultCriPaths() []string {
	if runtime.GOOS == "windows" {
		return []string{defaultWindowsContainerdSocketPath}
	}

	paths := []string{}
	for _, prefix := range getHostMountPrefixes() {
		paths = append(
			paths,
			path.Join(prefix, defaultLinuxContainerdSocket),
			path.Join(prefix, defaultLinuxCrioSocket),
		)
	}
	return paths
}

func getDefaultPodmanPaths() []string {
	paths := []string{}
	for _, prefix := range getHostMountPrefixes() {
		paths = append(paths, path.Join(prefix, defaultPodmanContainersStoragePath))
	}
	return paths
}

// getDefaultNvmlPaths returns the common paths where the NVML library may be installed.
// NOTE: This logic is intentionally duplicated in pkg/gpu/safenvml/lib.go
// (generateDefaultNvmlPaths). We keep it inline here to avoid adding a dependency on
// pkg/gpu from pkg/config/env, which is imported by nearly every binary in the repo.
func getDefaultNvmlPaths() []string {
	if runtime.GOOS != "linux" {
		return nil
	}

	systemPaths := []string{
		"/usr/lib/x86_64-linux-gnu/libnvidia-ml.so.1",                    // default system install
		"/run/nvidia/driver/usr/lib/x86_64-linux-gnu/libnvidia-ml.so.1",  // nvidia-gpu-operator install
		"/usr/lib/aarch64-linux-gnu/libnvidia-ml.so.1",                   // default system install on ARM64
		"/run/nvidia/driver/usr/lib/aarch64-linux-gnu/libnvidia-ml.so.1", // nvidia-gpu-operator install on ARM64
	}

	hostRoot := os.Getenv("HOST_ROOT")
	if hostRoot == "" {
		if !IsContainerized() {
			return systemPaths
		}

		hostRoot = defaultHostMountPrefix
	}

	paths := make([]string, 0, len(systemPaths))
	for _, p := range systemPaths {
		paths = append(paths, path.Join(hostRoot, p))
	}
	return paths
}

// merge merges and dedupes 2 slices without changing order
func merge(s1, s2 []string) []string {
	dedupe := map[string]struct{}{}
	merged := []string{}

	for _, elem := range append(s1, s2...) {
		if _, seen := dedupe[elem]; !seen {
			merged = append(merged, elem)
		}

		dedupe[elem] = struct{}{}
	}

	return merged
}
