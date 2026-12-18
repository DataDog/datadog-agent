// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package k8sconfig is a compliance submodule that is able to parse the
// Kubernetes components configurations and export it as a log.
package k8sconfig

import (
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/DataDog/datadog-agent/pkg/compliance/types"
	"github.com/DataDog/datadog-agent/pkg/compliance/utils"
	"github.com/moby/sys/mountinfo"
	"github.com/shirou/gopsutil/v4/process"
	"go.yaml.in/yaml/v3"
)

const version = "202611"

const (
	k8sManifestsDir   = "/etc/kubernetes/manifests"
	k8sKubeconfigsDir = "/etc/kubernetes"
)

// redacted stands in for a setting that can hold credentials.
const redacted = "<redacted>"

type procsLoader func(ctx context.Context) []proc
type proc struct {
	name  string
	flags map[string]string
	// mounts are the mounts of the process, through which it reads the
	// files its flags name.
	mounts []*mountinfo.Info
}

type loader struct {
	hostroot string
	errs     []error
	// dropins holds each kubelet --config-dir of the process being read,
	// which both the kubelet configuration and its metadata read.
	dropins map[string]*dropinDir
	// agentMounts are the mounts of the agent itself, through which it
	// reaches the files of the host under hostroot, and mounts those of the
	// process whose files the loader reads.
	agentMounts []*mountinfo.Info
	mounts      []*mountinfo.Info
}

// dropinDir is a kubelet --config-dir: the lstat of the directory, nil when it
// failed, and the names of its drop-ins.
type dropinDir struct {
	info  os.FileInfo
	names []string
}

// LoadConfiguration extracts a complete summary of all current Kubernetes
// node configuration. It does so by first looking at the running processes,
// looking up for Kubernetes related processes. For each component's process
// that were find, it collects the command line flags and associated files.
// The knowledge of each components specificities is based on the
// k8s_types_generator.go utility that encodes every relevant flags
// specificities (see types_generated.go).
func LoadConfiguration(ctx context.Context, hostroot string) (types.ResourceType, *K8sNodeConfig) {
	l := &loader{hostroot: hostroot}
	mounts, err := utils.GetSelfMounts()
	l.pushError(err)
	l.agentMounts = mounts
	return l.load(ctx, l.loadProcesses)
}

// NOTE(jinroh): the reason we rely on the loadProcesses argument is to simplify
// our testing to mock the process table. see loader_test.go
func (l *loader) load(ctx context.Context, loadProcesses procsLoader) (types.ResourceType, *K8sNodeConfig) {
	node := K8sNodeConfig{Version: version}

	node.KubeletService = l.loadServiceFileMeta([]string{
		"/etc/systemd/system/kubelet.service.d/kubelet.conf",
		"/etc/systemd/system/kubelet.service.d/10-kubeadm.conf",
		"/etc/systemd/system/kubelet.service.d/10-kubelet-args.conf",
		"/etc/systemd/system/kubelet.service",
		"/usr/lib/systemd/system/kubelet.service",
		"/lib/systemd/system/kubelet.service",
	})

	if c, ok := l.loadKubeconfigMeta(filepath.Join(k8sKubeconfigsDir, "admin.conf")); ok {
		node.AdminKubeconfig = c
	}
	if c, ok := l.loadManifestMeta("kube-apiserver"); ok {
		node.Manifests.KubeApiserver = c
	}
	if c, ok := l.loadManifestMeta("kube-controller-manager"); ok {
		node.Manifests.KubeControllerManager = c
	}
	if c, ok := l.loadManifestMeta("kube-scheduler"); ok {
		node.Manifests.KubeScheduler = c
	}
	if c, ok := l.loadManifestMeta("etcd"); ok {
		node.Manifests.Etcd = c
	}

	for _, proc := range loadProcesses(ctx) {
		// Skip a bare command, such as a zombie with its empty command line: it
		// would replace the configuration of the live process of that name.
		if proc.flags == nil {
			continue
		}
		l.mounts = proc.mounts
		l.dropins = nil
		switch proc.name {
		case "etcd":
			// The subcommands grpc-proxy and gateway start etcd proxies, and buildProc
			// records them as flags. OpenShift runs a grpc-proxy beside the server.
			_, grpcProxy := proc.flags["grpc-proxy"]
			_, gateway := proc.flags["gateway"]
			if !grpcProxy && !gateway {
				node.Components.Etcd = l.newK8sEtcdConfig(proc.flags)
			}
		case "apiserver":
			// excludes apiserver process that is running on Bottlerocket OS.
			// identified via --datastore-path flag that is not a valid flag of K8s's apiserver
			if _, ok := proc.flags["--datastore-path"]; !ok {
				node.Components.KubeApiserver = l.newK8sKubeApiserverConfig(proc.flags)
			}
		case "kube-apiserver":
			if l.foldOpenShiftConfig(proc.flags) {
				node.Components.KubeApiserver = l.newK8sKubeApiserverConfig(proc.flags)
			}
		case "kube-controller-manager", "kube-controller", "controller-manager":
			node.Components.KubeControllerManager = l.newK8sKubeControllerManagerConfig(proc.flags)
		case "kube-scheduler":
			node.Components.KubeScheduler = l.newK8sKubeSchedulerConfig(proc.flags)
		case "kubelet":
			for _, f := range []string{"--manifest-url", "--manifest-url-header"} {
				if _, ok := proc.flags[f]; ok {
					proc.flags[f] = redacted
				}
			}
			node.Components.Kubelet = l.newK8sKubeletConfig(proc.flags)
			node.ManagedEnvironment = l.detectManagedEnvironment(proc.flags, node.Components.Kubelet)
		case "kube-proxy":
			node.Components.KubeProxy = l.newK8sKubeProxyConfig(proc.flags)
		}
	}
	l.mounts = nil

	// azure.json holds the cluster credentials: stat it, do not read it.
	if env := node.ManagedEnvironment; env != nil && env.Name == "aks" {
		node.AzureJSON = l.loadFileMeta("/etc/kubernetes/azure.json")
	}

	if len(l.errs) > 0 {
		node.Errors = make([]string, 0, len(l.errs))
		for _, err := range l.errs {
			node.Errors = append(node.Errors, err.Error())
		}
	}

	resourceType := types.ResourceTypeKubernetesWorkerNode
	if managedEnv := node.ManagedEnvironment; managedEnv != nil {
		switch managedEnv.Name {
		case "eks":
			resourceType = types.ResourceTypeAwsEksWorkerNode
		case "gke":
			resourceType = types.ResourceTypeGcpGkeWorkerNode
		case "aks":
			resourceType = types.ResourceTypeAzureAksWorkerNode
		}
	} else if node.Components.KubeApiserver != nil ||
		node.Components.Etcd != nil ||
		node.Components.KubeControllerManager != nil ||
		node.Components.KubeScheduler != nil {
		resourceType = types.ResourceTypeKubernetesMasterNode
	}

	return resourceType, &node
}

func (l *loader) detectManagedEnvironment(flags map[string]string, kubelet *K8sKubeletConfig) *K8sManagedEnvConfig {
	nodeLabels, ok := flags["--node-labels"]
	if ok {
		for label := range strings.SplitSeq(nodeLabels, ",") {
			label = strings.TrimSpace(label)
			switch {
			case strings.HasPrefix(label, "cloud.google.com/gke"):
				return &K8sManagedEnvConfig{
					Name: "gke",
				}
			case strings.HasPrefix(label, "eks.amazonaws.com/"):
				env := &K8sManagedEnvConfig{
					Name: "eks",
				}
				eksMeta, ok := l.loadConfigFileMeta("/etc/eks/release")
				if ok {
					env.Metadata = eksMeta.Content
				}
				return env
			case strings.HasPrefix(label, "kubernetes.azure.com/"):
				return &K8sManagedEnvConfig{
					Name: "aks",
				}
			}
		}
	}
	if kubelet != nil && kubelet.Kubeconfig != nil && kubelet.Kubeconfig.Kubeconfig != nil {
		// If we did not find any node-label with clear indication, we check
		// for the kubelet's kubeconfig server to see if it uses a managed
		// control-plane. This may be useful for custom images like
		// Bottlerocket running in EKS for instance.
		for _, cluster := range kubelet.Kubeconfig.Kubeconfig.Clusters {
			if clusterURL, err := url.Parse(cluster.Server); err == nil {
				switch {
				case strings.HasSuffix(clusterURL.Hostname(), ".eks.amazonaws.com"):
					return &K8sManagedEnvConfig{
						Name: "eks",
					}
				case strings.HasSuffix(clusterURL.Hostname(), ".azmk8s.io"):
					return &K8sManagedEnvConfig{
						Name: "aks",
					}
				}
			}
		}
		// For GKE, if we did not find any node-label, we check for the exec
		// command of the kubeconfig, relying on the gke-exec-auth-plugin
		// binary.
		for _, user := range kubelet.Kubeconfig.Kubeconfig.Users {
			if strings.HasSuffix(user.Exec.Command, "gke-exec-auth-plugin") {
				return &K8sManagedEnvConfig{
					Name: "gke",
				}
			}
		}
	}
	return nil
}

// flagDefault returns the value to assume for a flag left off the command line.
// Kubernetes keeps historical defaults for a few kubelet flags to preserve the
// command line API and drops them once --config is used, where the configuration
// file defaults apply instead. The two disagree on the settings the CIS
// benchmarks check.
func flagDefault(config *K8sConfigFileMeta, cli, file string) string {
	if config == nil {
		return cli
	}
	return file
}

// hostFile returns where the loader finds the file that the process being read
// names name: the path at which the agent reaches the file through its mounts,
// or else name under the host root.
func (l *loader) hostFile(name string) string {
	if p, ok := hostPath(name, l.mounts, l.agentMounts, l.hostroot); ok {
		return p
	}
	return filepath.Join(l.hostroot, name)
}

// processMounts returns the mounts of the process pid, or nil on a read error.
// The mountinfo of a zombie reads as EINVAL, its mount namespace gone.
func (l *loader) processMounts(pid int32) []*mountinfo.Info {
	mounts, err := utils.GetProcessMounts(pid)
	if err != nil {
		if !errors.Is(err, syscall.EINVAL) {
			l.pushError(err)
		}
		return nil
	}
	return mounts
}

// loadMeta stats the file hostFile finds for name and, if loadContent is set,
// reads it. The content is nil after a read error, and an empty slice for an
// empty file.
func (l *loader) loadMeta(name string, loadContent bool) (os.FileInfo, []byte, bool) {
	name = l.hostFile(name)
	info, err := os.Stat(name)
	if err != nil {
		l.pushError(err)
		return nil, nil, false
	}
	if loadContent && info.IsDir() {
		return nil, nil, false
	}
	var b []byte
	const maxSize = 512 * 1024
	if loadContent && info.Size() < maxSize {
		f, _, err := utils.OpenRegularFile(name)
		if err != nil {
			l.pushError(err)
		} else {
			defer f.Close()
			b, err = io.ReadAll(io.LimitReader(f, maxSize))
			if err != nil {
				l.pushError(err)
				b = nil
			}
		}
	}
	return info, b, true
}

func (l *loader) loadDirMeta(name string) *K8sDirMeta {
	info, _, ok := l.loadMeta(name, false)
	if !ok {
		return &K8sDirMeta{Path: name}
	}
	return &K8sDirMeta{
		Path:  name,
		User:  utils.GetFileUser(info),
		Group: utils.GetFileGroup(info),
		Mode:  uint32(info.Mode()),
	}
}

// loadFileMeta stats name and returns its ownership and permissions, or nil
// when the stat fails.
func (l *loader) loadFileMeta(name string) *K8sFileMeta {
	info, _, ok := l.loadMeta(name, false)
	if !ok {
		return nil
	}
	return &K8sFileMeta{
		Path:  name,
		User:  utils.GetFileUser(info),
		Group: utils.GetFileGroup(info),
		Mode:  uint32(info.Mode()),
	}
}

func (l *loader) loadServiceFileMeta(names []string) *K8sConfigFileMeta {
	// Stat each unit and leave its content out: YAML decodes a systemd unit
	// to the name of its first section.
	for _, name := range names {
		if info, _, ok := l.loadMeta(name, false); ok && !info.IsDir() {
			return &K8sConfigFileMeta{
				Path:  name,
				User:  utils.GetFileUser(info),
				Group: utils.GetFileGroup(info),
				Mode:  uint32(info.Mode()),
			}
		}
	}
	return nil
}

// statConfigFileMeta reports the path, owner, group and mode of name, a file
// that can hold credentials, or its path alone for a directory or a stat error.
func (l *loader) statConfigFileMeta(name string) *K8sConfigFileMeta {
	f := l.loadFileMeta(name)
	if f == nil || os.FileMode(f.Mode).IsDir() {
		return &K8sConfigFileMeta{Path: name}
	}
	return &K8sConfigFileMeta{Path: f.Path, User: f.User, Group: f.Group, Mode: f.Mode}
}

func (l *loader) loadConfigFileMeta(name string) (*K8sConfigFileMeta, bool) {
	info, b, ok := l.loadMeta(name, true)
	if !ok {
		return &K8sConfigFileMeta{Path: name}, false
	}

	var content interface{}
	erru := json.Unmarshal(b, &content)
	if erru != nil {
		erru = yaml.Unmarshal(b, &content)
	}
	if erru != nil {
		content = string(b)
	}

	return &K8sConfigFileMeta{
		Path:    name,
		User:    utils.GetFileUser(info),
		Group:   utils.GetFileGroup(info),
		Mode:    uint32(info.Mode()),
		Content: content,
	}, true
}

// loadManifestMeta loads the static pod manifest of a control plane component,
// which kubeadm names name.yaml and OpenShift name-pod.yaml.
func (l *loader) loadManifestMeta(name string) (*K8sConfigFileMeta, bool) {
	if c, ok := l.loadConfigFileMeta(filepath.Join(k8sManifestsDir, name+".yaml")); ok {
		return c, true
	}
	return l.loadConfigFileMeta(filepath.Join(k8sManifestsDir, name+"-pod.yaml"))
}

// foldOpenShiftConfig adds to flags the flags that kube-apiserver derives
// from the KubeAPIServerConfig file given to --openshift-config with
// GetOpenshiftConfig and ConfigToFlags of openshift/kubernetes, all but those
// of the admission plugins, the audit, the SNI certificates and the curves:
// https://github.com/openshift/kubernetes/blob/0a10535355e2b423814e8eed4eb133195b8de7eb/openshift-kube-apiserver/openshiftkubeapiserver/flags.go#L19
// It reports false when the file cannot be read, as kube-apiserver then exits.
func (l *loader) foldOpenShiftConfig(flags map[string]string) bool {
	name := flags["--openshift-config"]
	if name == "" {
		return true
	}
	_, b, ok := l.loadMeta(name, true)
	if !ok || b == nil {
		l.pushError(fmt.Errorf("kube-apiserver configuration %q given to --openshift-config could not be read", name))
		return false
	}
	var config k8sOpenShiftConfigSource
	if err := yaml.Unmarshal(b, &config); err != nil {
		l.pushError(fmt.Errorf("kube-apiserver configuration loaded from %q: %w", name, err))
		return false
	}
	// The defaults of SetRecommendedKubeAPIServerConfigDefaults, but for the
	// cipher suites, which change with the version of library-go.
	setDefault := func(s *string, v string) {
		if *s == "" {
			*s = v
		}
	}
	setDefault(&config.ServingInfo.BindAddress, "0.0.0.0:6443")
	setDefault(&config.ServingInfo.MinTLSVersion, "VersionTLS12")
	setDefault(&config.ServicesSubnet, "10.0.0.0/24")
	if len(config.ServiceAccountPublicKeyFiles) == 0 {
		config.ServiceAccountPublicKeyFiles = []string{"/etc/kubernetes/static-pod-resources/configmaps/sa-token-signing-certs"}
	}

	args := make(map[string][]string)
	for k, v := range config.APIServerArguments {
		if len(v) > 0 {
			args[k] = v
		}
	}
	setIfUnset := func(k string, v ...string) {
		if _, ok := args[k]; !ok {
			args[k] = v
		}
	}
	if host, port, err := net.SplitHostPort(config.ServingInfo.BindAddress); err == nil {
		// pflag ignores an empty IP address.
		if host != "" {
			setIfUnset("bind-address", host)
		}
		setIfUnset("secure-port", port)
	}
	setIfUnset("cors-allowed-origins", config.CORSAllowedOrigins...)
	setIfUnset("service-account-key-file", l.openShiftKeyFiles(name, config.ServiceAccountPublicKeyFiles)...)
	setIfUnset("service-cluster-ip-range", config.ServicesSubnet)
	setIfUnset("tls-cipher-suites", config.ServingInfo.CipherSuites...)
	setIfUnset("tls-min-version", config.ServingInfo.MinTLSVersion)

	// ConfigToFlags emits the flags in the order of their names, and pflag
	// reads _ in a name as -.
	values := make(map[string][]string)
	for _, k := range slices.Sorted(maps.Keys(args)) {
		f := "--" + strings.ReplaceAll(k, "_", "-")
		values[f] = append(values[f], args[k]...)
	}
	// kube-apiserver parses these flags after its command line.
	kinds := componentFlags["kube-apiserver"]
	for f, v := range values {
		if len(v) == 0 {
			continue
		}
		if cli, ok := flags[f]; ok {
			v = append([]string{cli}, v...)
		}
		flags[f] = kinds[f].combine(v)
	}
	return true
}

// openShiftKeyFiles resolves the service account key files of the OpenShift
// kube-apiserver configuration loaded from config as GetOpenshiftConfig does: a
// relative name against the directory of config, a directory into its regular
// files.
func (l *loader) openShiftKeyFiles(config string, names []string) []string {
	var files []string
	for _, name := range names {
		if !filepath.IsAbs(name) {
			name = filepath.Join(filepath.Dir(config), name)
		}
		dir := l.hostFile(name)
		if info, err := os.Stat(dir); err != nil || !info.IsDir() {
			files = append(files, name)
			continue
		}
		entries, err := os.ReadDir(dir)
		l.pushError(err)
		for _, e := range entries {
			if e.Type().IsRegular() {
				files = append(files, filepath.Join(name, e.Name()))
			}
		}
	}
	return files
}

// A flagKind is the way a component combines the values of a flag given
// several times.
type flagKind int

const (
	lastValue  flagKind = iota // the last value
	listValues                 // every value, as string slices add them up
	mapValues                  // the pairs of every value, the last of a key winning
	firstValue                 // the first value
)

// combine returns the value that a flag of kind k takes from values, one or
// more, in the order the component reads them.
func (k flagKind) combine(values []string) string {
	switch k {
	case listValues:
		var list []string
		for _, v := range values {
			if v != "" {
				list = append(list, v)
			}
		}
		return strings.Join(list, ",")
	case mapValues:
		var keys []string
		pairs := make(map[string]string)
		for _, v := range values {
			for pair := range strings.SplitSeq(v, ",") {
				if strings.TrimSpace(pair) == "" {
					continue
				}
				// A key ends at = or, in an eviction threshold, at <.
				key := pair
				if i := strings.IndexAny(pair, "=<"); i >= 0 {
					key = pair[:i]
				}
				key = strings.TrimSpace(key)
				if _, ok := pairs[key]; !ok {
					keys = append(keys, key)
				}
				pairs[key] = pair
			}
		}
		list := make([]string, len(keys))
		for i, key := range keys {
			list[i] = pairs[key]
		}
		return strings.Join(list, ",")
	case firstValue:
		return values[0]
	}
	return values[len(values)-1]
}

// componentFlags holds, by component, the kinds of the flags whose repeated
// values the node combines. Any other flag keeps its last value.
var componentFlags = map[string]map[string]flagKind{
	"etcd": {
		"--feature-gates": mapValues,
	},
	"kube-apiserver": {
		"--admission-control":                    listValues,
		"--api-audiences":                        listValues,
		"--authorization-mode":                   listValues,
		"--cors-allowed-origins":                 listValues,
		"--disable-admission-plugins":            listValues,
		"--enable-admission-plugins":             listValues,
		"--etcd-servers":                         listValues,
		"--etcd-servers-overrides":               listValues,
		"--feature-gates":                        mapValues,
		"--kubelet-preferred-address-types":      listValues,
		"--requestheader-allowed-names":          listValues,
		"--requestheader-extra-headers-prefix":   listValues,
		"--requestheader-group-headers":          listValues,
		"--requestheader-uid-headers":            listValues,
		"--requestheader-username-headers":       listValues,
		"--runtime-config":                       mapValues,
		"--service-account-issuer":               firstValue, // the first signs the tokens
		"--strict-transport-security-directives": listValues,
		"--tls-cipher-suites":                    listValues,
		"--watch-cache-sizes":                    listValues,
	},
	"kube-controller-manager": {
		"--authorization-always-allow-paths":   listValues,
		"--controllers":                        listValues,
		"--feature-gates":                      mapValues,
		"--requestheader-allowed-names":        listValues,
		"--requestheader-extra-headers-prefix": listValues,
		"--requestheader-group-headers":        listValues,
		"--requestheader-uid-headers":          listValues,
		"--requestheader-username-headers":     listValues,
		"--tls-cipher-suites":                  listValues,
	},
	"kube-scheduler": {
		"--authorization-always-allow-paths":   listValues,
		"--feature-gates":                      mapValues,
		"--requestheader-allowed-names":        listValues,
		"--requestheader-extra-headers-prefix": listValues,
		"--requestheader-group-headers":        listValues,
		"--requestheader-uid-headers":          listValues,
		"--requestheader-username-headers":     listValues,
		"--tls-cipher-suites":                  listValues,
	},
	"kubelet": {
		"--allowed-unsafe-sysctls":          listValues,
		"--cluster-dns":                     listValues,
		"--cpu-manager-policy-options":      mapValues,
		"--enforce-node-allocatable":        listValues,
		"--eviction-hard":                   mapValues,
		"--eviction-minimum-reclaim":        mapValues,
		"--eviction-soft":                   mapValues,
		"--eviction-soft-grace-period":      mapValues,
		"--feature-gates":                   mapValues,
		"--kube-reserved":                   mapValues,
		"--node-labels":                     mapValues,
		"--qos-reserved":                    mapValues,
		"--system-reserved":                 mapValues,
		"--tls-cipher-suites":               listValues,
		"--topology-manager-policy-options": mapValues,
	},
	"kube-proxy": {
		"--feature-gates":      mapValues,
		"--ipvs-exclude-cidrs": listValues,
		"--nodeport-addresses": listValues,
	},
}

// processComponents maps the name of each process that the loader reads to
// the component it runs.
var processComponents = map[string]string{
	"etcd":                    "etcd",
	"kube-apiserver":          "kube-apiserver",
	"apiserver":               "kube-apiserver",
	"kube-controller-manager": "kube-controller-manager",
	"kube-controller":         "kube-controller-manager",
	"controller-manager":      "kube-controller-manager",
	"kube-scheduler":          "kube-scheduler",
	"kubelet":                 "kubelet",
	"kube-proxy":              "kube-proxy",
}

func (l *loader) getConfigFromPath(meta *K8sConfigFileMeta, path string) (map[string]interface{}, string, bool) {
	if meta == nil || meta.Content == nil {
		return nil, "", false
	}
	content, ok := meta.Content.(map[string]interface{})
	if !ok {
		return nil, "", false
	}
	fields := strings.Split(path, ".")
	if len(fields) == 0 {
		return nil, "", false
	}
	if len(fields) > 1 {
		for _, field := range fields[:len(fields)-1] {
			content, ok = content[field].(map[string]interface{})
			if !ok {
				return nil, "", false
			}
		}
	}
	return content, fields[len(fields)-1], true
}

func (l *loader) configFileMetaHasField(meta *K8sConfigFileMeta, path string) bool {
	content, lastField, ok := l.getConfigFromPath(meta, path)
	if ok {
		_, hasField := content[lastField]
		return hasField
	}
	return false
}

func (l *loader) loadKubeletConfigFileMeta(name, dropinDir string) *K8sConfigFileMeta {
	meta, ok := l.loadConfigFileMeta(name)
	if !ok || meta.Content == nil {
		return meta
	}
	content, ok := meta.Content.(map[string]interface{})
	if !ok {
		l.pushError(fmt.Errorf("kubelet configuration loaded from %q is not a valid configuration", name))
		meta.Content = nil
		return meta
	}
	if kind := content["kind"]; kind != "KubeletConfiguration" {
		l.pushError(fmt.Errorf(`kubelet configuration loaded from %q is expected to be of kind "KubeletConfiguration"`, name))
		meta.Content = nil
		return meta
	}
	// The drop-ins of --config-dir land on top of the file given to --config,
	// so they have to be folded in before anything reads a setting.
	if dropinDir != "" {
		for _, dropin := range l.loadKubeletDropins(dropinDir) {
			mergeConfig(content, dropin)
		}
	}
	// The kubelet matches the keys of its drop-ins case-insensitively.
	for k := range content {
		if strings.EqualFold(k, "staticPodURL") || strings.EqualFold(k, "staticPodURLHeader") {
			content[k] = redacted
		}
	}
	// specifically parse key/cert files path to load their associated meta info.
	if keyPath, ok := content["tlsPrivateKeyFile"].(string); ok {
		content["tlsPrivateKeyFile"] = l.loadKeyFileMeta(keyPath)
	}
	if certPath, ok := content["tlsCertFile"].(string); ok {
		content["tlsCertFile"] = l.loadCertFileMeta(certPath)
	}
	if authentication, ok := content["authentication"].(map[string]interface{}); ok {
		if x509, ok := authentication["x509"].(map[string]interface{}); ok {
			if clientCAFile, ok := x509["clientCAFile"].(string); ok {
				x509["clientCAFile"] = l.loadCertFileMeta(clientCAFile)
			}
		}
	}
	return meta
}

// kubeletDropinDir returns the kubelet drop-in directory dir, with its
// drop-ins in the order the kubelet merges them. The kubelet walks dir with
// filepath.WalkDir and keeps the files named *.conf. WalkDir lstats dir
// itself, so a dir that is a symbolic link is walked only when it ends with a
// slash, and a dir naming a .conf file is its own single drop-in.
func (l *loader) kubeletDropinDir(dir string) *dropinDir {
	if d, ok := l.dropins[dir]; ok {
		return d
	}
	d := &dropinDir{}
	root := l.hostFile(dir)
	if strings.HasSuffix(dir, "/") {
		root += "/"
	}
	if info, err := os.Lstat(root); err != nil {
		l.pushError(err)
	} else {
		d.info = info
		switch {
		case info.IsDir():
			d.names = l.walkKubeletDropins(dir)
		case filepath.Ext(dir) == ".conf":
			d.names = []string{dir}
		}
	}
	if l.dropins == nil {
		l.dropins = make(map[string]*dropinDir)
	}
	l.dropins[dir] = d
	return d
}

// walkKubeletDropins returns the files named *.conf of a lexical walk of the
// tree under dir.
func (l *loader) walkKubeletDropins(dir string) []string {
	entries, err := os.ReadDir(l.hostFile(dir))
	if err != nil {
		l.pushError(err)
		return nil
	}
	var names []string
	for _, entry := range entries {
		name := filepath.Join(dir, entry.Name())
		switch {
		case entry.IsDir():
			names = append(names, l.walkKubeletDropins(name)...)
		case filepath.Ext(name) == ".conf":
			names = append(names, name)
		}
	}
	return names
}

// loadKubeletDropins returns the KubeletConfiguration drop-ins under dir, in
// the order the kubelet merges them.
func (l *loader) loadKubeletDropins(dir string) []map[string]interface{} {
	var dropins []map[string]interface{}
	for _, name := range l.kubeletDropinDir(dir).names {
		meta, ok := l.loadConfigFileMeta(name)
		if !ok {
			continue
		}
		content, ok := meta.Content.(map[string]interface{})
		if !ok {
			l.pushError(fmt.Errorf("kubelet configuration drop-in loaded from %q is not a valid configuration", name))
			continue
		}
		if kind := content["kind"]; kind != "KubeletConfiguration" {
			l.pushError(fmt.Errorf(`kubelet configuration drop-in loaded from %q is expected to be of kind "KubeletConfiguration"`, name))
			continue
		}
		dropins = append(dropins, content)
	}
	return dropins
}

// loadConfigDirMeta returns the ownership and permissions of the kubelet
// drop-in directory dir, as its lstat reports them, and of the drop-ins the
// kubelet reads from it. An empty dir, the flag given no value, turns the
// drop-ins off and yields nil.
func (l *loader) loadConfigDirMeta(dir string) *K8sConfigDirMeta {
	if dir == "" {
		return nil
	}
	d := l.kubeletDropinDir(dir)
	if d.info == nil {
		return &K8sConfigDirMeta{Path: dir}
	}
	meta := &K8sConfigDirMeta{
		Path:  dir,
		User:  utils.GetFileUser(d.info),
		Group: utils.GetFileGroup(d.info),
		Mode:  uint32(d.info.Mode()),
	}
	for _, name := range d.names {
		if f := l.loadFileMeta(name); f != nil {
			meta.Files = append(meta.Files, f)
		}
	}
	return meta
}

// mergeConfig folds patch into content the way the kubelet folds a drop-in into
// its configuration file, with the JSON merge patch rules of RFC 7386: an
// object merges into an object, a null drops the key, anything else replaces.
func mergeConfig(content, patch map[string]interface{}) {
	for k, v := range patch {
		if v == nil {
			delete(content, k)
			continue
		}
		if sub, ok := v.(map[string]interface{}); ok {
			dst, ok := content[k].(map[string]interface{})
			if !ok {
				dst = make(map[string]interface{})
				content[k] = dst
			}
			mergeConfig(dst, sub)
			continue
		}
		content[k] = v
	}
}

func (l *loader) loadAdmissionConfigFileMeta(name string) *K8sAdmissionConfigFileMeta {
	info, b, ok := l.loadMeta(name, true)
	if !ok {
		return &K8sAdmissionConfigFileMeta{Path: name}
	}
	var content k8sAdmissionConfigSource
	if err := yaml.Unmarshal(b, &content); err != nil {
		l.pushError(err)
		return &K8sAdmissionConfigFileMeta{Path: name}
	}
	var result K8sAdmissionConfigFileMeta
	for _, plugin := range content.Plugins {
		added := &K8sAdmissionPluginConfigMeta{Name: plugin.Name}
		if plugin.Configuration != nil {
			added.Configuration = plugin.Configuration
		} else if plugin.Path != "" {
			if c, ok := l.loadConfigFileMeta(plugin.Path); ok {
				added.Configuration = c
			}
		}
		result.Plugins = append(result.Plugins, added)
	}
	result.Path = name
	result.User = utils.GetFileUser(info)
	result.Group = utils.GetFileGroup(info)
	result.Mode = uint32(info.Mode())
	return &result
}

func (l *loader) loadEncryptionProviderConfigFileMeta(name string) *K8sEncryptionProviderConfigFileMeta {
	info, b, ok := l.loadMeta(name, true)
	if !ok {
		return &K8sEncryptionProviderConfigFileMeta{Path: name}
	}
	var content K8sEncryptionProviderConfigFileMeta
	if err := yaml.Unmarshal(b, &content); err != nil {
		l.pushError(err)
		return &K8sEncryptionProviderConfigFileMeta{Path: name}
	}
	content.Path = name
	content.User = utils.GetFileUser(info)
	content.Group = utils.GetFileGroup(info)
	content.Mode = uint32(info.Mode())
	return &content
}

func (l *loader) loadTokenFileMeta(name string) *K8sTokenFileMeta {
	info, _, ok := l.loadMeta(name, false)
	if !ok {
		return &K8sTokenFileMeta{Path: name}
	}
	return &K8sTokenFileMeta{
		Path:  name,
		User:  utils.GetFileUser(info),
		Group: utils.GetFileGroup(info),
		Mode:  uint32(info.Mode()),
	}
}

func (l *loader) loadKeyFileMeta(name string) *K8sKeyFileMeta {
	info, _, ok := l.loadMeta(name, false)
	if !ok {
		return &K8sKeyFileMeta{Path: name}
	}
	var meta K8sKeyFileMeta
	meta.Path = name
	meta.User = utils.GetFileUser(info)
	meta.Group = utils.GetFileGroup(info)
	meta.Mode = uint32(info.Mode())
	return &meta
}

// https://github.com/kubernetes/kubernetes/blob/ad18954259eae3db51bac2274ed4ca7304b923c4/cmd/kubeadm/test/kubeconfig/util.go#L77-L87
func (l *loader) loadCertFileMeta(name string) *K8sCertFileMeta {
	info, certData, ok := l.loadMeta(name, true)
	if !ok {
		return &K8sCertFileMeta{
			Path: name,
		}
	}
	meta := l.extractCertData(certData)
	if meta == nil {
		return &K8sCertFileMeta{
			Path: name,
		}
	}
	meta.Path = name
	meta.User = utils.GetFileUser(info)
	meta.Group = utils.GetFileGroup(info)
	meta.Mode = uint32(info.Mode())
	if dirInfo, err := os.Stat(filepath.Dir(l.hostFile(name))); err == nil {
		meta.DirMode = uint32(dirInfo.Mode())
		meta.DirUser = utils.GetFileUser(dirInfo)
		meta.DirGroup = utils.GetFileGroup(dirInfo)
	}
	return meta
}

func (l *loader) extractCertData(certData []byte) *K8sCertFileMeta {
	const CertificateBlockType = "CERTIFICATE"
	certPemBlock, _ := pem.Decode(certData)
	if certPemBlock == nil {
		l.pushError(errors.New("could not PEM decode certificate data"))
		return nil
	}
	if certPemBlock.Type != CertificateBlockType {
		l.pushError(errors.New("decoded PEM does not start with correct block type"))
		return nil
	}
	c, err := x509.ParseCertificate(certPemBlock.Bytes)
	if err != nil {
		l.pushError(err)
		return nil
	}
	sn := c.SerialNumber.String()
	if sn == "0" {
		sn = ""
	}

	h256 := sha256.New()
	h256.Write(certPemBlock.Bytes)

	var data K8sCertFileMeta
	data.Certificate.Fingerprint = printSHA256Fingerprint(h256.Sum(nil))
	data.Certificate.SerialNumber = sn
	data.Certificate.SubjectKeyId = printColumnSeparatedHex(c.SubjectKeyId)
	data.Certificate.AuthorityKeyId = printColumnSeparatedHex(c.AuthorityKeyId)
	data.Certificate.CommonName = c.Subject.CommonName
	data.Certificate.Organization = c.Subject.Organization
	data.Certificate.DNSNames = c.DNSNames
	data.Certificate.IPAddresses = c.IPAddresses
	data.Certificate.NotAfter = &c.NotAfter
	data.Certificate.NotBefore = &c.NotBefore
	return &data
}

func (l *loader) loadKubeconfigMeta(name string) (*K8sKubeconfigMeta, bool) {
	info, b, ok := l.loadMeta(name, true)
	if !ok {
		return &K8sKubeconfigMeta{Path: name}, false
	}

	meta := &K8sKubeconfigMeta{
		Path:  name,
		User:  utils.GetFileUser(info),
		Group: utils.GetFileGroup(info),
		Mode:  uint32(info.Mode()),
	}
	if b == nil {
		return meta, true
	}

	var source k8SKubeconfigSource
	erru := json.Unmarshal(b, &source)
	if erru != nil {
		erru = yaml.Unmarshal(b, &source)
	}
	if erru != nil {
		l.pushError(erru)
		return meta, false
	}

	content := &K8SKubeconfig{
		Clusters: make(map[string]*K8sKubeconfigCluster),
		Users:    make(map[string]*K8sKubeconfigUser),
		Contexts: make(map[string]*K8sKubeconfigContext),
	}
	for _, cluster := range source.Clusters {
		var certAuth *K8sCertFileMeta
		if certAuthDataB64 := cluster.Cluster.CertificateAuthorityData; certAuthDataB64 != "" {
			certAuthData, err := base64.StdEncoding.DecodeString(certAuthDataB64)
			if err != nil {
				l.pushError(err)
			} else {
				certAuth = l.extractCertData(certAuthData)
			}
		} else if certAuthFile := cluster.Cluster.CertificateAuthority; certAuthFile != "" {
			certAuth = l.loadCertFileMeta(certAuthFile)
		}
		content.Clusters[cluster.Name] = &K8sKubeconfigCluster{
			Server:                redactURL(cluster.Cluster.Server),
			TLSServerName:         cluster.Cluster.TLSServerName,
			InsecureSkipTLSVerify: cluster.Cluster.InsecureSkipTLSVerify,
			CertificateAuthority:  certAuth,
			ProxyURL:              redactURL(cluster.Cluster.ProxyURL),
			DisableCompression:    cluster.Cluster.DisableCompression,
		}
	}
	for _, user := range source.Users {
		var clientCert *K8sCertFileMeta
		var clientKey *K8sKeyFileMeta
		if clientCertDataB64 := user.User.ClientCertificateData; clientCertDataB64 != "" {
			clientCertDataB64, err := base64.StdEncoding.DecodeString(clientCertDataB64)
			if err != nil {
				l.pushError(err)
			} else {
				clientCert = l.extractCertData(clientCertDataB64)
			}
		} else if clientCertFile := user.User.ClientCertificate; clientCertFile != "" {
			clientCert = l.loadCertFileMeta(clientCertFile)
		}
		if clientKeyFile := user.User.ClientKey; clientKeyFile != "" {
			clientKey = l.loadKeyFileMeta(clientKeyFile)
		}
		userTgt := &K8sKubeconfigUser{
			UseToken:          user.User.TokenFile != "" || user.User.Token != "",
			UsePassword:       user.User.Password != "",
			ClientCertificate: clientCert,
			ClientKey:         clientKey,
		}
		if exec := user.User.Exec; exec != nil {
			userTgt.Exec.APIVersion = exec.APIVersion
			userTgt.Exec.Command = exec.Command
			args := make([]string, len(exec.Args))
			for i := range args {
				args[i] = redacted
			}
			userTgt.Exec.Args = args
		}
		content.Users[user.Name] = userTgt
	}
	for _, context := range source.Contexts {
		content.Contexts[context.Name] = &K8sKubeconfigContext{
			Cluster:   context.Context.Cluster,
			User:      context.Context.User,
			Namespace: context.Context.Namespace,
		}
	}

	meta.Kubeconfig = content
	return meta, true
}

// redactURL returns the kubeconfig server or proxy URL u, or redacted when u
// holds an @, as every URL with user information does.
func redactURL(u string) string {
	if strings.Contains(u, "@") {
		return redacted
	}
	return u
}

// in OpenSSH >= 2.6, a fingerprint is now displayed as base64 SHA256.
func printSHA256Fingerprint(f []byte) string {
	return "SHA256:" + strings.TrimSuffix(base64.StdEncoding.EncodeToString(f), "=")
}

func printColumnSeparatedHex(d []byte) string {
	h := strings.ToUpper(hex.EncodeToString(d))
	var sb strings.Builder
	for i, r := range h {
		sb.WriteRune(r)
		if i%2 == 1 && i != len(h)-1 {
			sb.WriteRune(':')
		}
	}
	return sb.String()
}

func (l *loader) loadProcesses(ctx context.Context) []proc {
	var procs []proc
	processes, err := process.ProcessesWithContext(ctx)
	if err != nil {
		l.pushError(err)
		return nil
	}
	for _, p := range processes {
		name, err := p.Name()
		if err != nil {
			l.pushError(err)
			continue
		}
		if _, ok := processComponents[name]; ok {
			cmdline, err := p.CmdlineSlice()
			if err != nil {
				l.pushError(err)
			} else {
				proc := buildProc(name, cmdline)
				proc.mounts = l.processMounts(p.Pid)
				procs = append(procs, proc)
			}
		}
	}
	return procs
}

func (l *loader) pushError(err error) {
	if err != nil && !os.IsNotExist(err) {
		l.errs = append(l.errs, err)
	}
}

func (l *loader) parseBool(v string) *bool {
	if v == "" {
		return nil
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		l.pushError(err)
		return nil
	}
	return &b
}

//nolint:unused
func (l *loader) parseFloat(v string) *float64 {
	if v == "" {
		return nil
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil {
		l.pushError(err)
		return nil
	}
	return &f
}

func (l *loader) parseInt(v string) *int {
	if v == "" {
		return nil
	}
	i, err := strconv.Atoi(v)
	if err != nil {
		l.pushError(err)
		return nil
	}
	return &i
}

func (l *loader) parseDuration(v string) *time.Duration {
	if v == "" {
		return nil
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		l.pushError(err)
		return nil
	}
	return &d
}

func buildProc(name string, cmdline []string) proc {
	p := proc{name: name}
	if len(cmdline) <= 1 {
		return p
	}
	values := make(map[string][]string)
	add := func(k, v string) {
		values[k] = append(values[k], v)
	}
	pending := ""
	for _, arg := range normalizeFlagNames(cmdline[1:]) {
		switch {
		case strings.HasPrefix(arg, "--") && len(arg) > 2:
			if pending != "" {
				add(pending, "true")
			}
			pending = ""
			if k, v, ok := strings.Cut(arg, "="); ok {
				add(k, v)
			} else {
				pending = arg
			}
		case pending != "":
			add(pending, arg)
			pending = ""
		default:
			add(arg, "")
		}
	}
	if pending != "" {
		add(pending, "true")
	}
	kinds := componentFlags[processComponents[name]]
	p.flags = make(map[string]string, len(values))
	for k, v := range values {
		p.flags[k] = kinds[k].combine(v)
	}
	return p
}

// normalizeFlagNames spells the name of every --flag argument with dashes, as
// Kubernetes components read them: --read_only_port is --read-only-port.
func normalizeFlagNames(args []string) []string {
	normalized := make([]string, len(args))
	for i, arg := range args {
		if strings.HasPrefix(arg, "--") {
			name, value, found := strings.Cut(arg, "=")
			arg = strings.ReplaceAll(name, "_", "-")
			if found {
				arg += "=" + value
			}
		}
		normalized[i] = arg
	}
	return normalized
}
