// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package cspm

import (
	"context"
	"encoding/json"
	"io/fs"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/kubernetesagentparams"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/e2e"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/environments"
	gcpopenshiftvm "github.com/DataDog/datadog-agent/test/e2e-framework/testing/provisioners/gcp/kubernetes/openshiftvm"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/runner"
)

type openShiftTestSuite struct {
	e2e.BaseSuite[environments.Kubernetes]
}

// TestOpenShiftCSPM runs the compliance loader on the single node of an
// OpenShift Local cluster, which runs the control plane as static pods.
func TestOpenShiftCSPM(t *testing.T) {
	config := runner.ConfigMap{}
	config.Set("ddtestworkload:deploy", "false", false)
	e2e.Run(t, &openShiftTestSuite{}, e2e.WithProvisioner(
		gcpopenshiftvm.OpenshiftVMProvisioner(
			gcpopenshiftvm.WithAgentOptions(kubernetesagentparams.WithHelmValues(complianceValues)),
			gcpopenshiftvm.WithExtraConfigParams(config),
		),
	))
}

// loadControlPlaneNode returns the node configuration of the OpenShift node,
// a control plane node, and the node agent pod that loaded it.
func (s *openShiftTestSuite) loadControlPlaneNode() (string, *nodeConfig) {
	pod := nodeAgentPod(s.T(), s.Env(), "")
	typ, out := loadNodeConfig(s.T(), s.Env(), pod)
	require.Equal(s.T(), "kubernetes_master_node", typ)
	var node nodeConfig
	require.NoError(s.T(), json.Unmarshal([]byte(out), &node), out)
	return pod, &node
}

// TestEtcd checks that the node reports the etcd server. OpenShift runs etcd
// grpc-proxy beside it, in the etcd-metrics container of the etcd static pod,
// with its own metrics certificates and client-cert-auth and
// peer-client-cert-auth at their false defaults.
func (s *openShiftTestSuite) TestEtcd() {
	pod, node := s.loadControlPlaneNode()
	proxies := processIDs(s.T(), s.Env(), pod, "etcd grpc-proxy ")
	servers := processIDs(s.T(), s.Env(), pod, "etcd --")
	require.NotEmpty(s.T(), proxies, "no etcd grpc-proxy on the node")
	require.NotEmpty(s.T(), servers, "no etcd server on the node")

	etcd := node.Components.Etcd
	require.NotNil(s.T(), etcd, "etcd missing from the node configuration")
	enabled := true
	assert.Equal(s.T(), &enabled, etcd.ClientCertAuth)
	assert.Equal(s.T(), &enabled, etcd.PeerClientCertAuth)
	if assert.NotNil(s.T(), etcd.CertFile) {
		cert := "/etc/kubernetes/static-pod-certs/secrets/etcd-all-certs/etcd-serving-" + podNode(s.T(), s.Env(), pod) + ".crt"
		assert.Equal(s.T(), cert, etcd.CertFile.Path)
	}
	assert.NotContains(s.T(), etcd.SkippedFlags, "grpc-proxy")

	// The loader lists processes by increasing PID, so a loader that kept
	// every etcd process would report the one started last.
	if slices.Max(proxies) < slices.Max(servers) {
		s.T().Skip("etcd started after its grpc-proxy, and the node would report the server either way")
	}
}

// TestManifests checks that the node reports the static pod manifests of the
// control plane, which OpenShift names after their pod, with the ownership and
// permissions stat(1) sees.
func (s *openShiftTestSuite) TestManifests() {
	pod, node := s.loadControlPlaneNode()
	for name, got := range map[string]*fileMeta{
		"etcd-pod.yaml":                    node.Manifests.Etcd,
		"kube-apiserver-pod.yaml":          node.Manifests.KubeApiserver,
		"kube-controller-manager-pod.yaml": node.Manifests.KubeControllerManager,
		"kube-scheduler-pod.yaml":          node.Manifests.KubeScheduler,
	} {
		assertFileMeta(s.T(), statFile(s.T(), s.Env(), pod, "/etc/kubernetes/manifests/"+name), got)
	}
}

// TestContainerPaths checks that the node reports the files etcd, the
// controller manager and the scheduler name by their paths in their
// containers, as the files on the host that the static pods mount there, and
// the files of the kubelet, which runs on the host, at their own paths.
func (s *openShiftTestSuite) TestContainerPaths() {
	pod, node := s.loadControlPlaneNode()

	// The etcd static pod mounts /etc/kubernetes/static-pod-resources/etcd-certs
	// at /etc/kubernetes/static-pod-certs.
	etcd := node.Components.Etcd
	require.NotNil(s.T(), etcd, "etcd missing from the node configuration")
	require.NotNil(s.T(), etcd.KeyFile)
	const certs = "/etc/kubernetes/static-pod-certs/"
	require.True(s.T(), strings.HasPrefix(etcd.KeyFile.Path, certs), etcd.KeyFile.Path)
	want := statFile(s.T(), s.Env(), pod, "/etc/kubernetes/static-pod-resources/etcd-certs/"+strings.TrimPrefix(etcd.KeyFile.Path, certs))
	want.Path = etcd.KeyFile.Path
	assertFileMeta(s.T(), want, etcd.KeyFile)

	scheduler := node.Components.KubeScheduler
	require.NotNil(s.T(), scheduler, "kube-scheduler missing from the node configuration")
	require.NotNil(s.T(), scheduler.Config)
	assert.Equal(s.T(), "KubeSchedulerConfiguration", scheduler.Config.Content["kind"])
	assert.NotZero(s.T(), scheduler.Config.Mode)

	kcm := node.Components.KubeControllerManager
	require.NotNil(s.T(), kcm, "kube-controller-manager missing from the node configuration")
	require.NotNil(s.T(), kcm.Kubeconfig)
	assert.NotZero(s.T(), kcm.Kubeconfig.Mode)

	kubelet := node.Components.Kubelet
	require.NotNil(s.T(), kubelet, "kubelet missing from the node configuration")
	assertFileMeta(s.T(), statFile(s.T(), s.Env(), pod, "/etc/kubernetes/kubelet.conf"), kubelet.Config)
}

// TestOpenShiftConfig checks that the node reports the kube-apiserver flags
// that OpenShift keeps in the file given to --openshift-config, and the files
// they name as the files on the host. The kube-apiserver static pod mounts
// /etc/kubernetes/static-pod-resources/kube-apiserver-certs at
// /etc/kubernetes/static-pod-certs.
func (s *openShiftTestSuite) TestOpenShiftConfig() {
	pod, node := s.loadControlPlaneNode()
	api := node.Components.KubeApiserver
	require.NotNil(s.T(), api, "kube-apiserver missing from the node configuration")
	assert.Contains(s.T(), api.SkippedFlags, "--openshift-config")
	assert.Subset(s.T(), api.AuthorizationMode, []string{"RBAC", "Node"})
	assert.Contains(s.T(), api.EnableAdmissionPlugins, "NodeRestriction")
	if assert.NotNil(s.T(), api.AuditLogPath) {
		assert.Equal(s.T(), "/var/log/kube-apiserver/audit.log", *api.AuditLogPath)
	}

	// OpenShift lists directories of service account public keys, and
	// kube-apiserver reads the regular files in them.
	key := api.ServiceAccountKeyFile
	if assert.NotNil(s.T(), key, "service-account-key-file missing from the kube-apiserver configuration") {
		assert.True(s.T(), strings.HasPrefix(key.Path, "/etc/kubernetes/static-pod-resources/configmaps/"), key.Path)
		assert.NotZero(s.T(), key.Mode, "%s missing", key.Path)
		assert.Zero(s.T(), fs.FileMode(key.Mode)&fs.ModeType, "%s is not a regular file", key.Path)
	}

	require.NotNil(s.T(), api.TLSCertFile)
	const certs = "/etc/kubernetes/static-pod-certs/"
	require.True(s.T(), strings.HasPrefix(api.TLSCertFile.Path, certs), api.TLSCertFile.Path)
	want := statFile(s.T(), s.Env(), pod, "/etc/kubernetes/static-pod-resources/kube-apiserver-certs/"+strings.TrimPrefix(api.TLSCertFile.Path, certs))
	want.Path = api.TLSCertFile.Path
	assertFileMeta(s.T(), want, api.TLSCertFile)
}

// TestControllerManagerFlags checks that the node reports several feature gates
// and several entries of --controllers, * among them, which the
// kube-controller-manager operator passes one flag per value.
func (s *openShiftTestSuite) TestControllerManagerFlags() {
	_, node := s.loadControlPlaneNode()
	kcm := node.Components.KubeControllerManager
	require.NotNil(s.T(), kcm, "kube-controller-manager missing from the node configuration")
	if assert.NotNil(s.T(), kcm.FeatureGates) {
		assert.Greater(s.T(), strings.Count(*kcm.FeatureGates, "="), 1, *kcm.FeatureGates)
	}
	controllers := strings.Split(kcm.SkippedFlags["--controllers"], ",")
	assert.Contains(s.T(), controllers, "*")
	assert.Greater(s.T(), len(controllers), 1, controllers)
}

// processIDs returns the PIDs of the processes of the node whose command line
// starts with prefix, a basic regular expression, as /proc of the node lists
// them in the security-agent container of pod.
func processIDs(t *testing.T, env *environments.Kubernetes, pod, prefix string) []int {
	t.Helper()
	stdout, stderr, err := env.KubernetesCluster.KubernetesClient.PodExec("datadog", pod, "security-agent",
		[]string{"sh", "-c", `for d in /host/proc/[0-9]*; do printf '%s ' "${d##*/}"; tr '\0\n' '  ' < "$d/cmdline"; echo; done 2>/dev/null | grep -e "^[0-9][0-9]* $1" | cut -d ' ' -f 1`, "sh", prefix})
	require.NoError(t, err, stderr)
	var pids []int
	for f := range strings.FieldsSeq(stdout) {
		pid, err := strconv.Atoi(f)
		require.NoError(t, err, stdout)
		pids = append(pids, pid)
	}
	return pids
}

// podNode returns the node pod runs on.
func podNode(t *testing.T, env *environments.Kubernetes, pod string) string {
	t.Helper()
	p, err := env.KubernetesCluster.Client().CoreV1().Pods("datadog").Get(context.Background(), pod, metav1.GetOptions{})
	require.NoError(t, err)
	return p.Spec.NodeName
}
