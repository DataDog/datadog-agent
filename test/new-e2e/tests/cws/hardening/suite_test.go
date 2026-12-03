// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

// Package hardening contains end-to-end tests for the Cluster Agent's workload
// hardening: the leader that marks Deployments and watches their rollouts, and
// the webhook that sets the controls on their pods. They run on a kind cluster
// with two Cluster Agent replicas, whose policies come from
// admission_controller.hardening.configs_file rather than Remote Config.
package hardening

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/kubernetesagentparams"
	kindvmscen "github.com/DataDog/datadog-agent/test/e2e-framework/scenarios/aws/kindvm"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/e2e"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/environments"
	awskindvm "github.com/DataDog/datadog-agent/test/e2e-framework/testing/provisioners/aws/kubernetes/kindvm"
	localkubernetes "github.com/DataDog/datadog-agent/test/e2e-framework/testing/provisioners/local/kubernetes"
)

// The keys the leader and the webhook read and write. They mirror
// pkg/clusteragent/hardening/marks.go, a kubeapiserver-tagged package this
// module doesn't import.
const (
	enabledLabel       = "hardening.datadoghq.com/enabled"
	policiesAnnotation = "hardening.datadoghq.com/policies"
	appliedAnnotation  = "hardening.datadoghq.com/applied"
	excludedAnnotation = "hardening.datadoghq.com/excluded"
	changedAnnotation  = "hardening.datadoghq.com/changed"
	optOutAnnotation   = "hardening.datadoghq.com/opt-out"
	appliedOK          = "applied"
	appliedUnknown     = "skipped: unknown policy"
	appliedInactive    = "skipped: the policy is stopped or does not list this cluster"
)

// helmValuesFmt turns hardening on with two Cluster Agent replicas, and leaves
// out the node Agents and cluster checks runners, which the tests don't need.
// The configs ConfigMap is optional: the suite writes it once the Cluster Agent
// has created the cluster ID that the policies list.
const helmValuesFmt = `
datadog:
  remoteConfiguration:
    enabled: false
  kubeStateMetricsCore:
    useClusterCheckRunners: false
agents:
  enabled: false
clusterChecksRunner:
  enabled: false
clusterAgent:
  replicas: 2
  image:
    pullPolicy: %s
  admissionController:
    enabled: true
    mutateUnlabelled: false
%s
  envDict:
    DD_ADMISSION_CONTROLLER_HARDENING_ENABLED: "true"
    DD_ADMISSION_CONTROLLER_HARDENING_CONFIGS_FILE: ` + configsPath + `
  volumes:
    - name: hardening-configs
      configMap:
        name: ` + configsConfigMap + `
        optional: true
  volumeMounts:
    - name: hardening-configs
      mountPath: /etc/hardening
      readOnly: true
`

// helmValues returns the suite's Helm values. registry, when set, is the ECR
// pull-through cache that the library injection's init images come from.
func helmValues(pullPolicy, registry string) string {
	containerRegistry := ""
	if registry != "" {
		containerRegistry = "    containerRegistry: " + registry + "/ecr-public/datadog"
	}
	return fmt.Sprintf(helmValuesFmt, pullPolicy, containerRegistry)
}

type hardeningSuite struct {
	e2e.BaseSuite[environments.Kubernetes]
	client     kubernetes.Interface
	dca        clusterAgent
	configs    *configsFile
	images     images
	namespace  string
	fixtures   map[string]*appsv1.Deployment
	suiteStart time.Time
	statusLog  *statusLog
}

// kindSuite runs in CI, on a kind cluster in AWS, with the pipeline's Cluster Agent image.
type kindSuite struct{ hardeningSuite }

// localKindSuite runs on a local kind cluster, with a locally built Cluster Agent image.
type localKindSuite struct{ hardeningSuite }

func TestWorkloadHardeningKindSuite(t *testing.T) {
	t.Parallel()
	e2e.Run(t, &kindSuite{}, e2e.WithProvisioner(awskindvm.Provisioner(
		awskindvm.WithRunOptions(
			kindvmscen.WithoutFakeIntake(),
			kindvmscen.WithAgentOptions(
				kubernetesagentparams.WithHelmValues(helmValues("IfNotPresent", imagePullRegistry())),
				kubernetesagentparams.WithTimeout(600),
			),
		),
	)))
}

// TestWorkloadHardeningLocalKindSuite needs DD_TEST_CLUSTER_AGENT_IMAGE, a
// Cluster Agent image in the local Docker daemon.
func TestWorkloadHardeningLocalKindSuite(t *testing.T) {
	image := os.Getenv("DD_TEST_CLUSTER_AGENT_IMAGE")
	if image == "" {
		t.Skip("DD_TEST_CLUSTER_AGENT_IMAGE not set; skipping the local workload hardening suite")
	}
	e2e.Run(t, &localKindSuite{}, e2e.WithProvisioner(localkubernetes.Provisioner(
		localkubernetes.WithName("hardening"),
		localkubernetes.WithoutFakeIntake(),
		localkubernetes.WithKindLoadImage(image),
		localkubernetes.WithAgentOptions(
			kubernetesagentparams.WithClusterAgentFullImagePath(image),
			kubernetesagentparams.WithHelmValues(helmValues("Never", "")),
		),
	)))
}

func (s *hardeningSuite) SetupSuite() {
	s.BaseSuite.SetupSuite()
	s.suiteStart = time.Now()
	s.client = s.Env().KubernetesCluster.Client()
	s.images = newImages()
	s.dca = s.findClusterAgent()
	s.collectStatusLog()
	s.grantLeaderRBAC()
	s.waitForWebhook()
	s.namespace = s.createNamespace("hardening-e2e")
	s.configs = s.newConfigs()
	s.writeConfigs()
	s.waitForPolicies()
	s.fixtures = s.createFixtures()
}

func (s *hardeningSuite) TearDownSuite() {
	s.deleteNamespace(s.namespace)
	s.BaseSuite.TearDownSuite()
}

// eventually retries fn until it passes, and reports whether it did: the
// leader reconciles every 30 s, and a rollout takes a few more. A failure
// doesn't stop the test, since testify runs T.Cleanup callbacks with the
// suite's T, which they must not stop.
func (s *hardeningSuite) eventually(fn func(c *assert.CollectT), timeout time.Duration, msg string) bool {
	s.T().Helper()
	return s.EventuallyWithT(fn, timeout, 5*time.Second, msg)
}

// createNamespace creates a namespace for workloads, with the image pull
// secret their pods need when the images come from the ECR cache.
func (s *hardeningSuite) createNamespace(name string) string {
	_, err := s.client.CoreV1().Namespaces().Create(s.T().Context(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}}, metav1.CreateOptions{})
	require.NoError(s.T(), err)
	s.copyPullSecret(name)
	return name
}

func (s *hardeningSuite) deleteNamespace(name string) {
	err := s.client.CoreV1().Namespaces().Delete(context.Background(), name, metav1.DeleteOptions{})
	if err != nil {
		s.T().Logf("cannot delete namespace %s: %v", name, err)
	}
}

// deleteNamespaceAndWait deletes a namespace and waits until its workloads are gone.
func (s *hardeningSuite) deleteNamespaceAndWait(name string) {
	s.deleteNamespace(name)
	s.eventually(func(c *assert.CollectT) {
		_, err := s.client.CoreV1().Namespaces().Get(context.Background(), name, metav1.GetOptions{})
		require.True(c, apierrors.IsNotFound(err), "namespace %s is still there: %v", name, err)
	}, 3*time.Minute, "namespace "+name+" was not deleted")
}
