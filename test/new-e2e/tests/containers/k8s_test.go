// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2023-present Datadog, Inc.

package containers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/DataDog/agent-payload/v5/contlcycle"
	"github.com/DataDog/agent-payload/v5/cyclonedx_v1_4"
	"github.com/DataDog/agent-payload/v5/sbom"
	datadoghq "github.com/DataDog/datadog-operator/api/datadoghq/v1alpha1"
	"gopkg.in/zorkian/go-datadog-api.v2"

	"github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/apps"

	"github.com/DataDog/datadog-agent/pkg/util/pointer"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/environments"
	"github.com/DataDog/datadog-agent/test/fakeintake/aggregator"
	fakeintake "github.com/DataDog/datadog-agent/test/fakeintake/client"

	"github.com/fatih/color"
	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/types"
	utilversion "k8s.io/apimachinery/pkg/util/version"
	"k8s.io/client-go/dynamic"
)

const (
	kubeNamespaceDogstatsWorkload           = "workload-dogstatsd"
	kubeNamespaceDogstatsStandaloneWorkload = "workload-dogstatsd-standalone"
	kubeNamespaceTracegenWorkload           = "workload-tracegen"
	kubeDeploymentDogstatsdUDP              = "dogstatsd-udp"
	kubeDeploymentDogstatsdUDPOrigin        = "dogstatsd-udp-origin-detection"
	kubeDeploymentDogstatsdUDPExternalData  = "dogstatsd-udp-external-data-only"
	kubeDeploymentDogstatsdUDSWithCSI       = "dogstatsd-uds-with-csi"
	kubeDeploymentDogstatsdUDS              = "dogstatsd-uds"
	kubeDeploymentTracegenTCPWorkload       = "tracegen-tcp"
	kubeDeploymentTracegenUDSWorkload       = "tracegen-uds"
)

var datadogMetricGVR = datadoghq.GroupVersion.WithResource("datadogmetrics")

type k8sSuite struct {
	baseSuite[environments.Kubernetes]
	envSpecificClusterTags []string
	runtime                string
}

func (suite *k8sSuite) SetupSuite() {
	suite.baseSuite.SetupSuite()
	suite.clusterName = suite.Env().KubernetesCluster.ClusterName
	suite.runtime = "containerd"
}

func (suite *k8sSuite) BeforeTest(suiteName, testName string) {
	suite.baseSuite.BeforeTest(suiteName, testName)
}

func (suite *k8sSuite) TearDownSuite() {
	suite.baseSuite.TearDownSuite()

	color.NoColor = false
	c := color.New(color.Bold).SprintfFunc()
	suite.T().Log(c("The data produced and asserted by these tests can be viewed on this dashboard:"))
	c = color.New(color.Bold, color.FgBlue).SprintfFunc()
	suite.T().Log(c("https://dddev.datadoghq.com/dashboard/qcp-brm-ysc/e2e-tests-containers-k8s?refresh_mode=paused&tpl_var_kube_cluster_name%%5B0%%5D=%s&tpl_var_fake_intake_task_family%%5B0%%5D=%s-fakeintake-ecs&from_ts=%d&to_ts=%d&live=false",
		suite.clusterName,
		suite.clusterName,
		suite.StartTime().UnixMilli(),
		suite.EndTime().UnixMilli(),
	))
}

// Once pulumi has finished to create a stack, it can still take some time for the images to be pulled,
// for the containers to be started, for the agent collectors to collect workload information
// and to feed workload meta and the tagger.
//
// We could increase the timeout of all tests to cope with the agent tagger warmup time.
// But in case of a single bug making a single tag missing from every metric,
// all the tests would time out and that would be a waste of time.
//
// It’s better to have the first test having a long timeout to wait for the agent to warmup,
// and to have the following tests with a smaller timeout.
//
// Inside a testify test suite, tests are executed in alphabetical order.
// The 00 in Test00UpAndRunning is here to guarantee that this test, waiting for the agent pods to be ready,
// is run first.
func (suite *k8sSuite) Test00UpAndRunning() {
	timeout := 10 * time.Minute
	// Windows FIPS images are bigger and take longer to pull and start
	if suite.Env().Agent.FIPSEnabled || suite.runtime == "cri-o" {
		timeout = 20 * time.Minute
	}
	suite.testUpAndRunning(timeout)
}

// An agent restart (because of a health probe failure or because of a OOM kill for ex.)
// can cause a completely random failure on a completely random test.
// A metric can be fully missing if the agent is restarted when the metric is checked.
// Only a subset of tags can be missing if the agent has just restarted, but not all the
// collectors have finished to feed workload meta and the tagger.
// So, checking if any agent has restarted during the tests can be valuable for investigations.
//
// Inside a testify test suite, tests are executed in alphabetical order.
// The ZZ in TestZZUpAndRunning is here to guarantee that this test, is run last.
func (suite *k8sSuite) TestZZUpAndRunning() {
	suite.testUpAndRunning(1 * time.Minute)
}

func (suite *k8sSuite) testUpAndRunning(waitFor time.Duration) {
	suite.Run("agent pods are ready and not restarting", func() {
		linuxNodeSelector := fields.AndSelectors(
			fields.OneTermEqualSelector("kubernetes.io/os", "linux"),
			fields.OneTermNotEqualSelector("eks.amazonaws.com/compute-type", "fargate"),
		).String()
		err := suite.Env().WaitForAgentReady(
			suite.T().Context(),
			environments.WithLinuxNodeAgentReady(),
			environments.WithWindowsNodeAgentReady(),
			environments.WithClusterAgentReady(),
			environments.WithClusterChecksReady(),
			environments.WithPodsReadyForNodes(
				"dogstatsd standalone",
				"dogstatsd-standalone",
				fields.OneTermEqualSelector("app", "dogstatsd-standalone").String(),
				linuxNodeSelector,
			),
			environments.WithAgentReadinessTimeout(waitFor),
		)
		suite.Require().NoError(err, "Not all agents eventually became ready in time.")
	})
}

func (suite *k8sSuite) TestAdmissionControllerWebhooksExist() {
	ctx := suite.T().Context()
	expectedWebhookName := "datadog-webhook"

	suite.Run("agent registered mutating webhook configuration", func() {
		mutatingConfig, err := suite.Env().KubernetesCluster.Client().AdmissionregistrationV1().MutatingWebhookConfigurations().Get(ctx, expectedWebhookName, metav1.GetOptions{})
		suite.Require().NoError(err)
		suite.NotNilf(mutatingConfig, "None of the mutating webhook configurations have the name '%s'", expectedWebhookName)
	})

	suite.Run("agent registered validating webhook configuration", func() {
		validatingConfig, err := suite.Env().KubernetesCluster.Client().AdmissionregistrationV1().ValidatingWebhookConfigurations().Get(ctx, expectedWebhookName, metav1.GetOptions{})
		suite.Require().NoError(err)
		suite.NotNilf(validatingConfig, "None of the validating webhook configurations have the name '%s'", expectedWebhookName)
	})
}

// selectPodForExec selects a suitable pod for exec from a list of pods for a given container.
// It filters out pods being deleted and containers not ready.
func selectPodForExec(pods []corev1.Pod, containerName string) *corev1.Pod {
	for _, pod := range pods {
		if pod.DeletionTimestamp != nil {
			continue
		}
		for _, cs := range pod.Status.ContainerStatuses {
			if cs.Name == containerName && cs.Ready {
				return &pod
			}
		}
	}
	return nil
}

func (suite *k8sSuite) TestVersion() {
	ctx := suite.T().Context()
	versionExtractor := regexp.MustCompile(`Commit: ([[:xdigit:]]+)`)
	gitCommit := os.Getenv("E2E_COMMIT_SHA")
	suite.Require().NotEmpty(gitCommit, "E2E_COMMIT_SHA must be set")

	for _, tt := range []struct {
		podType     string
		appSelector string
		container   string
	}{
		{
			"Linux agent",
			suite.Env().Agent.LinuxNodeAgent.LabelSelectors["app"],
			"agent",
		},
		{
			"Windows agent",
			suite.Env().Agent.WindowsNodeAgent.LabelSelectors["app"],
			"agent",
		},
		{
			"cluster agent",
			suite.Env().Agent.LinuxClusterAgent.LabelSelectors["app"],
			"cluster-agent",
		},
		{
			"cluster checks",
			suite.Env().Agent.LinuxClusterChecks.LabelSelectors["app"],
			"agent",
		},
	} {
		suite.Run(tt.podType+" pods are running the good version", func() {
			linuxPods, err := suite.Env().KubernetesCluster.Client().CoreV1().Pods("datadog").List(ctx, metav1.ListOptions{
				LabelSelector: fields.OneTermEqualSelector("app", tt.appSelector).String(),
			})
			if suite.NoError(err) && len(linuxPods.Items) >= 1 {
				suite.T().Logf("Found %d running pods matching selector", len(linuxPods.Items))
				execPod := selectPodForExec(linuxPods.Items, tt.container)
				suite.Require().NotNil(execPod, "No running pods found with container %s ready", tt.container)
				stdout, stderr, err := suite.Env().KubernetesCluster.KubernetesClient.PodExec("datadog", execPod.Name, tt.container, []string{"agent", "version"})
				if suite.NoError(err) {
					suite.Emptyf(stderr, "Standard error of `agent version` should be empty,")
					match := versionExtractor.FindStringSubmatch(stdout)
					if suite.Equalf(2, len(match), "'Commit' not found in the output of `agent version`.") {
						if suite.Greaterf(len(gitCommit), 6, "Couldn’t guess the expected version of the agent.") &&
							suite.Greaterf(len(match[1]), 6, "Couldn’t find the version of the agent.") {

							size2compare := len(gitCommit)
							if len(match[1]) < size2compare {
								size2compare = len(match[1])
							}

							suite.Equalf(gitCommit[:size2compare], match[1][:size2compare], "Agent isn’t running the expected version")
						}
					}
				}
			}
		})
	}
}

func (suite *k8sSuite) TestCLI() {
	// Run agent and cluster-agent CLI groups concurrently since they exec into separate pods.
	// Commands within each pod stay sequential: each exec spawns an agent Go binary inside
	// the container's cgroup, so running them concurrently risks OOM-killing or throttling it.
	// The synchronous parent ensures TestCLI waits for both before BaseSuite.AfterTest runs.
	suite.T().Run("CLI", func(t *testing.T) {
		t.Run("agent CLI", func(t *testing.T) {
			t.Parallel()
			suite.testAgentCLI(t)
		})
		t.Run("cluster agent CLI", func(t *testing.T) {
			t.Parallel()
			suite.testClusterAgentCLI(t)
		})
	})
}

func (suite *k8sSuite) testAgentCLI(t *testing.T) {
	ctx := t.Context()

	pod, err := suite.Env().KubernetesCluster.Client().CoreV1().Pods("datadog").List(ctx, metav1.ListOptions{
		LabelSelector: fields.OneTermEqualSelector("app", suite.Env().Agent.LinuxNodeAgent.LabelSelectors["app"]).String(),
		Limit:         1,
	})
	require.NoError(t, err)
	require.Len(t, pod.Items, 1)

	t.Run("agent status", func(t *testing.T) {
		stdout, stderr, err := suite.Env().KubernetesCluster.KubernetesClient.PodExec("datadog", pod.Items[0].Name, "agent", []string{"agent", "status"})
		require.NoError(t, err)
		assert.Empty(t, stderr, "Standard error of `agent status` should be empty")
		assert.Contains(t, stdout, "Collector")
		assert.Contains(t, stdout, "Running Checks")
		assert.Contains(t, stdout, "Instance ID: container [OK]")
		if t.Failed() {
			t.Log(stdout)
		}
	})

	t.Run("agent status --json", func(t *testing.T) {
		stdout, stderr, err := suite.Env().KubernetesCluster.KubernetesClient.PodExec("datadog", pod.Items[0].Name, "agent", []string{"env", "DD_LOG_LEVEL=off", "agent", "status", "--json"})
		require.NoError(t, err)
		assert.Empty(t, stderr, "Standard error of `agent status` should be empty")
		if !assert.Truef(t, json.Valid([]byte(stdout)), "Output of `agent status --json` isn’t valid JSON") {
			var blob interface{}
			err := json.Unmarshal([]byte(stdout), &blob)
			assert.NoError(t, err)
		}
		if t.Failed() {
			t.Log(stdout)
		}
	})

	t.Run("agent checkconfig", func(t *testing.T) {
		stdout, stderr, err := suite.Env().KubernetesCluster.KubernetesClient.PodExec("datadog", pod.Items[0].Name, "agent", []string{"agent", "checkconfig"})
		require.NoError(t, err)
		assert.Empty(t, stderr, "Standard error of `agent checkconfig` should be empty")
		assert.Contains(t, stdout, "=== container check ===")
		assert.Contains(t, stdout, "Config for instance ID: container:")
		if t.Failed() {
			t.Log(stdout)
		}
	})

	t.Run("agent check -r container", func(t *testing.T) {
		var stdout string
		assert.EventuallyWithT(t, func(c *assert.CollectT) {
			var err error
			stdout, _, err = suite.Env().KubernetesCluster.KubernetesClient.PodExec("datadog", pod.Items[0].Name, "agent", []string{"agent", "check", "-t", "3", "container", "--table", "--delay", "1000", "--pause", "5000"})
			require.NoError(c, err)
			matched, err := regexp.MatchString(`container\.memory\.usage\s+gauge\s+\d+\s+\d+`, stdout)
			if assert.NoError(c, err) {
				assert.Truef(c, matched, "Output of `agent check -r container` doesn’t contain the expected metric")
			}
		}, 2*time.Minute, 1*time.Second)
		if t.Failed() {
			t.Log(stdout)
		}
	})

	t.Run("agent check -r container --json", func(t *testing.T) {
		var stdout string
		assert.EventuallyWithT(t, func(c *assert.CollectT) {
			var err error
			stdout, _, err = suite.Env().KubernetesCluster.KubernetesClient.PodExec("datadog", pod.Items[0].Name, "agent", []string{"env", "DD_LOG_LEVEL=off", "agent", "check", "-r", "container", "--table", "--delay", "1000", "--json"})
			require.NoError(c, err)
			if !assert.Truef(c, json.Valid([]byte(stdout)), "Output of `agent check -r container --json` isn’t valid JSON") {
				var blob interface{}
				err := json.Unmarshal([]byte(stdout), &blob)
				assert.NoError(c, err)
			}
		}, 2*time.Minute, 1*time.Second)
		if t.Failed() {
			t.Log(stdout)
		}
	})

	t.Run("agent workload-list", func(t *testing.T) {
		stdout, stderr, err := suite.Env().KubernetesCluster.KubernetesClient.PodExec("datadog", pod.Items[0].Name, "agent", []string{"agent", "workload-list", "-v"})
		require.NoError(t, err)
		assert.Empty(t, stderr, "Standard error of `agent workload-list` should be empty")
		assert.Contains(t, stdout, "=== Entity container sources(merged):[node_orchestrator runtime] id: ")
		assert.Contains(t, stdout, "=== Entity kubernetes_pod sources(merged):[cluster_orchestrator node_orchestrator] id: ")
		if t.Failed() {
			t.Log(stdout)
		}
	})

	t.Run("agent workload-list --json", func(t *testing.T) {
		stdout, stderr, err := suite.Env().KubernetesCluster.KubernetesClient.PodExec("datadog", pod.Items[0].Name, "agent", []string{"env", "DD_LOG_LEVEL=off", "agent", "workload-list", "--json"})
		require.NoError(t, err)
		assert.Empty(t, stderr, "Standard error of `agent workload-list --json` should be empty")

		// Validate JSON
		assert.Truef(t, json.Valid([]byte(stdout)), "Output of `agent workload-list --json` isn't valid JSON")

		// Unmarshal and validate structure
		var result map[string]any
		err = json.Unmarshal([]byte(stdout), &result)
		require.NoError(t, err)

		// Check for expected fields
		entities, ok := result["Entities"].(map[string]any)
		require.True(t, ok, "expected 'Entities' field in JSON output")
		assert.NotEmpty(t, entities, "Entities map should not be empty")
		assert.Contains(t, entities, "container", "expected 'container' kind in Entities")

		if t.Failed() {
			t.Log(stdout)
		}
	})

	t.Run("agent workload-list --json container", func(t *testing.T) {
		stdout, stderr, err := suite.Env().KubernetesCluster.KubernetesClient.PodExec("datadog", pod.Items[0].Name, "agent", []string{"env", "DD_LOG_LEVEL=off", "agent", "workload-list", "--json", "container"})
		require.NoError(t, err)
		assert.Empty(t, stderr, "Standard error of `agent workload-list --json container` should be empty")

		// Validate JSON
		assert.Truef(t, json.Valid([]byte(stdout)), "Output of `agent workload-list --json container` isn't valid JSON")

		// Unmarshal and validate structure
		var result map[string]any
		err = json.Unmarshal([]byte(stdout), &result)
		require.NoError(t, err)

		// Check for expected fields
		entities, ok := result["Entities"].(map[string]any)
		require.True(t, ok, "expected 'Entities' field in JSON output")

		// Search term "container" uses substring matching on kind names
		// Should match "container" and may also match "container_image_metadata" if present
		assert.Contains(t, entities, "container", "expected 'container' kind in filtered Entities")

		// Verify no unrelated kinds (like kubernetes_pod) are included
		assert.NotContains(t, entities, "kubernetes_pod", "kubernetes_pod should not match 'container' filter")

		if t.Failed() {
			t.Log(stdout)
		}
	})

	t.Run("agent tagger-list", func(t *testing.T) {
		stdout, stderr, err := suite.Env().KubernetesCluster.KubernetesClient.PodExec("datadog", pod.Items[0].Name, "agent", []string{"agent", "tagger-list"})
		require.NoError(t, err)
		assert.Empty(t, stderr, "Standard error of `agent tagger-list` should be empty")
		assert.Contains(t, stdout, "=== Entity container_id://")
		assert.Contains(t, stdout, "=== Entity kubernetes_pod_uid://")
		if t.Failed() {
			t.Log(stdout)
		}
	})

	t.Run("agent tagger-list --json", func(t *testing.T) {
		stdout, stderr, err := suite.Env().KubernetesCluster.KubernetesClient.PodExec("datadog", pod.Items[0].Name, "agent", []string{"env", "DD_LOG_LEVEL=off", "agent", "tagger-list", "--json"})
		require.NoError(t, err)
		assert.Empty(t, stderr, "Standard error of `agent tagger-list --json` should be empty")

		// Validate JSON
		assert.Truef(t, json.Valid([]byte(stdout)), "Output of `agent tagger-list --json` isn't valid JSON")

		// Unmarshal and validate structure
		var result map[string]any
		err = json.Unmarshal([]byte(stdout), &result)
		require.NoError(t, err)

		// Check for expected fields
		entities, ok := result["Entities"].(map[string]any)
		require.True(t, ok, "expected 'Entities' field in JSON output")
		assert.NotEmpty(t, entities, "Entities map should not be empty")

		// Check for expected entity types
		foundContainer := false
		foundPod := false
		for key := range entities {
			if strings.HasPrefix(key, "container_id://") {
				foundContainer = true
			}
			if strings.HasPrefix(key, "kubernetes_pod_uid://") {
				foundPod = true
			}
		}
		assert.True(t, foundContainer, "expected at least one container_id entity")
		assert.True(t, foundPod, "expected at least one kubernetes_pod_uid entity")

		if t.Failed() {
			t.Log(stdout)
		}
	})

	t.Run("agent tagger-list --json container_id", func(t *testing.T) {
		stdout, stderr, err := suite.Env().KubernetesCluster.KubernetesClient.PodExec("datadog", pod.Items[0].Name, "agent", []string{"env", "DD_LOG_LEVEL=off", "agent", "tagger-list", "--json", "container_id"})
		require.NoError(t, err)
		assert.Empty(t, stderr, "Standard error of `agent tagger-list --json container_id` should be empty")

		// Validate JSON
		assert.Truef(t, json.Valid([]byte(stdout)), "Output of `agent tagger-list --json container_id` isn't valid JSON")

		// Unmarshal and validate structure
		var result map[string]any
		err = json.Unmarshal([]byte(stdout), &result)
		require.NoError(t, err)

		// Check for expected fields
		entities, ok := result["Entities"].(map[string]any)
		require.True(t, ok, "expected 'Entities' field in JSON output")

		// Filter by "container_id" should match entities starting with "container_id://"
		foundContainer := false
		for key := range entities {
			if strings.HasPrefix(key, "container_id://") {
				foundContainer = true
				break
			}
		}
		assert.True(t, foundContainer, "expected at least one container_id entity in filtered results")

		if t.Failed() {
			t.Log(stdout)
		}
	})
}

func (suite *k8sSuite) testClusterAgentCLI(t *testing.T) {
	leaderDcaPodName := suite.testDCALeaderElection(t, false) // check cluster agent leaderelection without restart
	require.NotEmpty(t, leaderDcaPodName, "Leader DCA pod name should not be empty")

	t.Run("cluster-agent status", func(t *testing.T) {
		stdout, stderr, err := suite.Env().KubernetesCluster.KubernetesClient.PodExec("datadog", leaderDcaPodName, "cluster-agent", []string{"datadog-cluster-agent", "status"})
		require.NoError(t, err)
		assert.Empty(t, stderr, "Standard error of `datadog-cluster-agent status` should be empty")
		assert.Contains(t, stdout, "Collector")
		assert.Contains(t, stdout, "Running Checks")
		assert.Contains(t, stdout, "kubernetes_apiserver")
		if suite.Env().Agent.FIPSEnabled {
			// Verify FIPS mode is reported as enabled
			assert.Contains(t, stdout, "FIPS Mode: enabled", "Cluster agent should report FIPS Mode as enabled")
			t.Logf("Cluster agent correctly reports FIPS status as enabled")
		} else {
			assert.NotContains(t, stdout, "FIPS Mode: enabled", "Cluster agent should not report FIPS Mode as enabled")
		}
		if t.Failed() {
			t.Log(stdout)
		}
	})

	t.Run("cluster-agent version", func(t *testing.T) {
		if suite.Env().Agent.FIPSEnabled {
			stdout, stderr, err := suite.Env().KubernetesCluster.KubernetesClient.PodExec("datadog", leaderDcaPodName, "cluster-agent", []string{"datadog-cluster-agent", "version"})
			require.NoError(t, err)
			assert.Empty(t, stderr, "Standard error of `datadog-cluster-agent version` should be empty")
			assert.Contains(t, stdout, "Cluster Agent")
			// Verify cluster agent is built with Go-Boring SSL (X:boringcrypto)
			assert.Contains(t, stdout, "X:boringcrypto", "Cluster agent must be built with Go-Boring SSL")
			t.Logf("Cluster agent correctly reports Go-Boring SSL via X:boringcrypto flag")
			if t.Failed() {
				t.Log(stdout)
			}
		}
	})

	t.Run("cluster-agent status --json", func(t *testing.T) {
		stdout, stderr, err := suite.Env().KubernetesCluster.KubernetesClient.PodExec("datadog", leaderDcaPodName, "cluster-agent", []string{"env", "DD_LOG_LEVEL=off", "datadog-cluster-agent", "status", "--json"})
		require.NoError(t, err)
		assert.Empty(t, stderr, "Standard error of `datadog-cluster-agent status` should be empty")
		if !assert.Truef(t, json.Valid([]byte(stdout)), "Output of `datadog-cluster-agent status --json` isn’t valid JSON") {
			var blob interface{}
			err := json.Unmarshal([]byte(stdout), &blob)
			assert.NoError(t, err)
		}
		if t.Failed() {
			t.Log(stdout)
		}
	})

	t.Run("cluster-agent checkconfig", func(t *testing.T) {
		stdout, stderr, err := suite.Env().KubernetesCluster.KubernetesClient.PodExec("datadog", leaderDcaPodName, "cluster-agent", []string{"datadog-cluster-agent", "checkconfig"})
		require.NoError(t, err)
		assert.Empty(t, stderr, "Standard error of `datadog-cluster-agent checkconfig` should be empty")
		assert.Contains(t, stdout, "=== kubernetes_apiserver check ===")
		assert.Contains(t, stdout, "Config for instance ID: kubernetes_apiserver:")
		if t.Failed() {
			t.Log(stdout)
		}
	})

	t.Run("cluster-agent clusterchecks", func(t *testing.T) {
		stdout, stderr, err := suite.Env().KubernetesCluster.KubernetesClient.PodExec("datadog", leaderDcaPodName, "cluster-agent", []string{"datadog-cluster-agent", "clusterchecks", "--verbose"})
		require.NoError(t, err)
		assert.Empty(t, stderr, "Standard error of `datadog-cluster-agent clusterchecks` should be empty")
		assert.Contains(t, stdout, "agent(s) reporting ===")
		assert.Contains(t, stdout, "===== Checks on ")
		assert.Contains(t, stdout, "=== helm check ===")
		assert.Contains(t, stdout, "=== kubernetes_state_core check ===")
		if t.Failed() {
			t.Log(stdout)
		}
	})

	t.Run("cluster-agent clusterchecks force rebalance", func(t *testing.T) {
		stdout, stderr, err := suite.Env().KubernetesCluster.KubernetesClient.PodExec("datadog", leaderDcaPodName, "cluster-agent", []string{"datadog-cluster-agent", "clusterchecks", "rebalance", "--force"})
		require.NoError(t, err)
		assert.NotContains(t, stdout+stderr, "advanced dispatching is not enabled", "Advanced dispatching must be enabled for force rebalance")
		matched := regexp.MustCompile(`\d+\s+cluster checks rebalanced successfully`).MatchString(stdout)
		assert.True(t, matched, "Expected 'X cluster checks rebalanced successfully' in output")
		if t.Failed() {
			t.Log(stdout)
			t.Log(stderr)
		}
	})

	t.Run("cluster-agent autoscaler-list --localstore", func(t *testing.T) {
		// Wait for some workload metrics to be collected in the local store
		assert.EventuallyWithTf(t, func(c *assert.CollectT) {
			// Execute the CLI command to list workload metrics from local store
			stdout, stderr, err := suite.Env().KubernetesCluster.KubernetesClient.PodExec(
				"datadog",
				leaderDcaPodName,
				"cluster-agent",
				[]string{"datadog-cluster-agent", "autoscaler-list", "--localstore"},
			)
			// Assert that the command executes successfully
			assert.NoError(c, err, "autoscaler-list command should execute successfully. stdout: %s, stderr: %s", stdout, stderr)
			// The output should contain workload metrics information
			// Format: Namespace: <ns>, PodOwner: <owner>, MetricName: <metric>, Datapoints: <count>
			assert.NotEmpty(c, stdout, "workload-list --local-store should return data")

			// Log full output for debugging
			t.Logf("Output:\n%s", stdout)

			validEntryCount := 0
			lines := strings.SplitSeq(stdout, "\n")

			for line := range lines {
				line = strings.TrimSpace(line)
				if line == "" {
					continue
				}

				// Each line should have the format: "Namespace: ..., PodOwner: ..., MetricName: ..., Datapoints: ..."
				if strings.Contains(line, "Namespace:") &&
					strings.Contains(line, "PodOwner:") &&
					strings.Contains(line, "MetricName:") &&
					strings.Contains(line, "Datapoints:") {
					validEntryCount++
					assert.NotContains(c, line, "datadog", "datadog namespace should be filtered")
				}
			}

			t.Logf("Found %d workload metric entries in local store", validEntryCount)
			assert.GreaterOrEqual(c, validEntryCount, 10, "Should have at least 10 workload entries in local store, but got %d", validEntryCount)
		}, 3*time.Minute, 10*time.Second, "Failed to get workload metrics from local store")
	})

	t.Run("cluster-agent CRD collector", func(t *testing.T) {
		stdout, stderr, err := suite.Env().KubernetesCluster.KubernetesClient.PodExec("datadog", leaderDcaPodName, "cluster-agent", []string{"agent", "workload-list"})
		require.NoError(t, err)
		assert.Empty(t, stderr, "Standard error of `agent workload-list` should be empty")
		assert.Contains(t, stdout, "=== Entity crd sources(merged):[kubeapiserver] id: datadogmetrics.datadoghq.com ===")

	})
}

func (suite *k8sSuite) testDCALeaderElection(t *testing.T, restartLeader bool) string {
	ctx := t.Context()
	var leaderPodName string

	success := assert.EventuallyWithTf(t, func(c *assert.CollectT) {
		// find cluster agent pod, it could be either leader or follower
		pods, err := suite.Env().KubernetesCluster.Client().CoreV1().Pods("datadog").List(ctx, metav1.ListOptions{
			LabelSelector: fields.OneTermEqualSelector("app", suite.Env().Agent.LinuxClusterAgent.LabelSelectors["app"]).String(),
			Limit:         1,
		})
		require.NoError(c, err)
		require.Len(c, pods.Items, 1, "Expected at least one running cluster agent pod")
		stdout, stderr, err := suite.Env().KubernetesCluster.KubernetesClient.PodExec("datadog", pods.Items[0].Name, "cluster-agent", []string{"env", "DD_LOG_LEVEL=off", "datadog-cluster-agent", "status", "--json"})
		require.NoError(c, err)
		assert.Empty(c, stderr, "Standard error of `datadog-cluster-agent status` should be empty")
		var blob interface{}
		err = json.Unmarshal([]byte(stdout), &blob)
		require.NoError(c, err, "Failed to unmarshal JSON output of `datadog-cluster-agent status --json`")

		// Check if the "leaderelection" field exists
		require.NotNil(c, blob, "Failed to unmarshal JSON output of `datadog-cluster-agent status --json`")
		blobMap, ok := blob.(map[string]interface{})
		require.Truef(c, ok, "Failed to assert blob as map[string]interface{}")

		// Check if the "leaderName" field exists
		require.Contains(c, blobMap, "leaderelection", "Field `leaderelection` not found in the JSON output")
		leaderElection, ok := blobMap["leaderelection"].(map[string]interface{})
		require.Truef(c, ok, "Failed to assert `leaderelection` as map[string]interface{}")
		require.Contains(c, leaderElection, "leaderName", "Field `leaderelection.leaderName` not found in the JSON output")
		leaderPodName, ok = leaderElection["leaderName"].(string)
		require.Truef(c, ok, "Failed to assert `leaderelection.leaderName` as string")
		require.NotEmpty(c, leaderPodName, "Field `leaderelection.leaderName` is empty in the JSON output")
		t.Logf("Cluster agent pods have a leader name: %s", leaderPodName)
		leaderPod, err := suite.Env().KubernetesCluster.Client().CoreV1().Pods("datadog").Get(ctx, leaderPodName, metav1.GetOptions{})
		require.NoError(c, err)
		require.NotNilf(c, leaderPod, "Leader pod: %s not found", leaderPodName)

		// restart the leader pod
		if restartLeader {
			// TODO: not enabled for now because it will cause other tests to fail
			t.Logf("Restarting leader pod: %s", leaderPodName)
			err = suite.Env().KubernetesCluster.Client().CoreV1().Pods("datadog").Delete(ctx, leaderPodName, metav1.DeleteOptions{})
			assert.NoError(c, err)
		}
		if t.Failed() {
			t.Log(stdout)
		}
	}, 2*time.Minute, 10*time.Second, "Cluster agent leader election failed")

	if !success {
		return ""
	}
	return leaderPodName
}

func (suite *k8sSuite) TestNginx() {
	// `nginx` check is configured via AD annotation on pods
	// Test it is properly scheduled

	var sourceCodeIntegrationTags []string
	if suite.runtime != "cri-o" {
		sourceCodeIntegrationTags = []string{
			`^git\.commit\.sha:[[:xdigit:]]{40}$`,                                      // org.opencontainers.image.revision docker image label
			`^git\.repository_url:https://github\.com/DataDog/test-infra-definitions$`, // org.opencontainers.image.source docker image label
		}
	}

	suite.testMetric(&testMetricArgs{
		Filter: testMetricFilterArgs{
			Name: "nginx.net.request_per_s",
			Tags: []string{
				`^kube_namespace:workload-nginx$`,
			},
		},
		Expect: testMetricExpectArgs{
			Tags: suite.combineTags([]string{
				`^container_id:`,
				`^container_name:nginx$`,
				`^display_container_name:nginx`,
				"^image_id:.*/apps-nginx-server@sha256:",
				"^image_name:.*/apps-nginx-server$",
				`^image_tag:` + regexp.QuoteMeta(apps.Version) + `$`,
				`^kube_container_name:nginx$`,
				`^kube_deployment:nginx$`,
				`^kube_namespace:workload-nginx$`,
				`^kube_ownerref_kind:replicaset$`,
				`^kube_ownerref_name:nginx-[[:alnum:]]+$`,
				`^kube_qos:Burstable$`,
				`^kube_replica_set:nginx-[[:alnum:]]+$`,
				`^kube_service:nginx$`,
				`^pod_name:nginx-[[:alnum:]]+-[[:alnum:]]+$`,
				`^pod_phase:running$`,
				`^short_image:apps-nginx-server$`,
				`^domain:deployment$`,
				`^mail:team-container-platform@datadoghq.com$`,
				`^org:agent-org$`,
				`^parent-name:nginx$`,
				`^service:nginx-from-annotation$`,
				`^team:contp$`,
			}, sourceCodeIntegrationTags),
			AcceptUnexpectedTags: true,
		},
	})

	// `http_check` is configured via AD annotation on service
	// Test it is properly scheduled
	suite.testMetric(&testMetricArgs{
		Filter: testMetricFilterArgs{
			Name: "network.http.response_time",
			Tags: []string{
				`^kube_namespace:workload-nginx$`,
			},
		},
		Expect: testMetricExpectArgs{
			Tags: suite.testClusterTags([]string{
				`^cluster_name:`,
				`^instance:My_Nginx$`,
				`^kube_cluster_name:`,
				`^orch_cluster_id:`,
				`^kube_namespace:workload-nginx$`,
				`^kube_service:nginx$`,
				`^url:http://`,
			}),
		},
	})

	// Test KSM metrics for the nginx deployment
	suite.testMetric(&testMetricArgs{
		Filter: testMetricFilterArgs{
			Name: "kubernetes_state.deployment.replicas_available",
			Tags: []string{
				"^kube_deployment:nginx$",
				"^kube_namespace:workload-nginx$",
			},
		},
		Expect: testMetricExpectArgs{
			Tags: suite.testClusterTags([]string{
				`^kube_cluster_name:`,
				`^cluster_name:`,
				`^orch_cluster_id:`,
				`^kube_deployment:nginx$`,
				`^kube_namespace:workload-nginx$`,
				`^org:agent-org$`,
				`^team:contp$`,
				`^mail:team-container-platform@datadoghq.com$`,
				`^sub-team:contint$`,
				`^kube_instance_tag:static$`,                            // This is applied via KSM core check instance config
				`^stackid:` + regexp.QuoteMeta(suite.clusterName) + `$`, // Pulumi applies this via DD_TAGS env var
			}),
			Value: &testMetricExpectValueArgs{
				Max: 5,
				Min: 1,
			},
		},
	})

	// Test Nginx logs
	suite.testLog(&testLogArgs{
		Filter: testLogFilterArgs{
			Service: "nginx-from-annotation",
			Tags: []string{
				`^kube_namespace:workload-nginx$`,
			},
		},
		Expect: testLogExpectArgs{
			Tags: suite.combineTags([]string{
				`^container_id:`,
				`^container_name:nginx$`,
				`^dirname:/var/log/pods/workload-nginx_nginx-`,
				`^display_container_name:nginx`,
				`^filename:[[:digit:]]+.log$`,
				"^image_id:.*/apps-nginx-server@sha256:",
				"^image_name:.*/apps-nginx-server$",
				`^image_tag:` + regexp.QuoteMeta(apps.Version) + `$`,
				`^kube_container_name:nginx$`,
				`^kube_deployment:nginx$`,
				`^kube_namespace:workload-nginx$`,
				`^kube_ownerref_kind:replicaset$`,
				`^kube_ownerref_name:nginx-[[:alnum:]]+$`,
				`^kube_qos:Burstable$`,
				`^kube_replica_set:nginx-[[:alnum:]]+$`,
				`^kube_service:nginx$`,
				`^pod_name:nginx-[[:alnum:]]+-[[:alnum:]]+$`,
				`^pod_phase:running$`,
				`^short_image:apps-nginx-server$`,
				`^domain:deployment$`,
				`^mail:team-container-platform@datadoghq.com$`,
				`^org:agent-org$`,
				`^parent-name:nginx$`,
				`^service:nginx-from-annotation$`,
				`^team:contp$`,
			}, sourceCodeIntegrationTags),
			Message: `GET / HTTP/1\.1`,
		},
	})

	// Check HPA is properly scaling up and down
	// This indirectly tests the cluster-agent external metrics server
	suite.testHPA("workload-nginx", "nginx")
}

func (suite *k8sSuite) TestRedis() {
	// `redis` check is auto-configured due to image name
	// Test it is properly scheduled

	var sourceCodeIntegrationTags []string
	if suite.runtime != "cri-o" {
		sourceCodeIntegrationTags = []string{
			`^git\.commit\.sha:[[:xdigit:]]{40}$`,                                      // org.opencontainers.image.revision docker image label
			`^git\.repository_url:https://github\.com/DataDog/test-infra-definitions$`, // org.opencontainers.image.source docker image label
		}
	}

	suite.testMetric(&testMetricArgs{
		Filter: testMetricFilterArgs{
			Name: "redis.net.instantaneous_ops_per_sec",
			Tags: []string{
				`^kube_namespace:workload-redis$`,
			},
		},
		Expect: testMetricExpectArgs{
			Tags: suite.combineTags([]string{
				`^container_id:`,
				`^container_name:redis$`,
				`^display_container_name:redis`,
				"^image_id:.*/redis@sha256:",
				"^image_name:.*/redis$",
				`^image_tag:` + regexp.QuoteMeta(apps.Version) + `$`,
				`^kube_container_name:redis$`,
				`^kube_deployment:redis$`,
				`^kube_namespace:workload-redis$`,
				`^kube_ownerref_kind:replicaset$`,
				`^kube_ownerref_name:redis-[[:alnum:]]+$`,
				`^kube_qos:Burstable$`,
				`^kube_replica_set:redis-[[:alnum:]]+$`,
				`^kube_service:redis$`,
				`^pod_name:redis-[[:alnum:]]+-[[:alnum:]]+$`,
				`^pod_phase:running$`,
				`^short_image:redis$`,
			}, sourceCodeIntegrationTags),
			AcceptUnexpectedTags: true,
		},
	})

	// Test AD annotated endpoint check configured as an 'http_check' for redis service
	// http checks are expected to fail for redis services. This assertion is focused
	// on confirming an endpoint check is scheduled and running as expected.
	suite.testMetric(&testMetricArgs{
		Filter: testMetricFilterArgs{
			Name: "network.http.cant_connect",
			Tags: []string{
				`^kube_namespace:workload-redis$`,
			},
		},
		Expect: testMetricExpectArgs{
			Tags: suite.testClusterTags([]string{
				`^cluster_name:`,
				`^instance:My_Redis$`,
				`^kube_cluster_name:`,
				`^orch_cluster_id:`,
				`^kube_namespace:workload-redis$`,
				`^kube_service:redis$`,
				`^kube_endpoint_ip:`,
				`^pod_name:redis-[[:alnum:]]+-[[:alnum:]]+$`, // endpoint checks should have pod tags
				`^pod_phase:running$`,
			}),
			AcceptUnexpectedTags: true,
		},
	})

	// Test KSM metrics for the redis deployment
	suite.testMetric(&testMetricArgs{
		Filter: testMetricFilterArgs{
			Name: "kubernetes_state.deployment.replicas_available",
			Tags: []string{
				"^kube_deployment:redis$",
				"^kube_namespace:workload-redis$",
			},
		},
		Expect: testMetricExpectArgs{
			Tags: suite.testClusterTags([]string{
				`^kube_cluster_name:`,
				`^cluster_name:`,
				`^orch_cluster_id:`,
				`^kube_deployment:redis$`,
				`^kube_namespace:workload-redis$`,
				`^kube_instance_tag:static$`,                            // This is applied via KSM core check instance config
				`^stackid:` + regexp.QuoteMeta(suite.clusterName) + `$`, // Pulumi applies this via DD_TAGS env var
			}),
			Value: &testMetricExpectValueArgs{
				Max: 5,
				Min: 1,
			},
		},
	})

	// Test Redis logs
	suite.testLog(&testLogArgs{
		Filter: testLogFilterArgs{
			Service: "redis",
			Tags: []string{
				`^kube_namespace:workload-redis$`,
			},
		},
		Expect: testLogExpectArgs{
			Tags: suite.combineTags([]string{
				`^container_id:`,
				`^container_name:redis$`,
				`^dirname:/var/log/pods/workload-redis_redis-`,
				`^display_container_name:redis`,
				`^filename:[[:digit:]]+.log$`,
				"^image_id:.*/redis@sha256:",
				"^image_name:.*/redis$",
				`^image_tag:` + regexp.QuoteMeta(apps.Version) + `$`,
				`^kube_container_name:redis$`,
				`^kube_deployment:redis$`,
				`^kube_namespace:workload-redis$`,
				`^kube_ownerref_kind:replicaset$`,
				`^kube_ownerref_name:redis-[[:alnum:]]+$`,
				`^kube_qos:Burstable$`,
				`^kube_replica_set:redis-[[:alnum:]]+$`,
				`^kube_service:redis$`,
				`^pod_name:redis-[[:alnum:]]+-[[:alnum:]]+$`,
				`^pod_phase:running$`,
				`^short_image:redis$`,
			}, sourceCodeIntegrationTags),
			Message: `Accepted`,
		},
	})

	// Check HPA is properly scaling up and down
	// This indirectly tests the cluster-agent external metrics server
	suite.testHPA("workload-redis", "redis")
}

func (suite *k8sSuite) TestArgoRollout() {
	// Check that kube_argo_rollout tag is added to metric
	suite.testMetric(&testMetricArgs{
		Filter: testMetricFilterArgs{
			Name: "container.cpu.system",
			Tags: []string{
				`^kube_namespace:workload-argo-rollout-nginx$`,
			},
		},
		Expect: testMetricExpectArgs{
			Tags: &[]string{
				`^container_id:`,
				`^container_name:nginx$`,
				`^display_container_name:nginx`,
				`^kube_container_name:nginx$`,
				`^kube_deployment:nginx-rollout$`,
				`^kube_argo_rollout:nginx-rollout$`,
				`^kube_namespace:workload-argo-rollout-nginx$`,
			},
			AcceptUnexpectedTags: true,
		},
	})

	// rollouts-pod-template-hash is mapped to rollout_hash in labels-as-tags
	suite.testMetric(&testMetricArgs{
		Filter: testMetricFilterArgs{
			Name: "kubernetes_state.pod.ready",
			Tags: []string{
				`^kube_namespace:workload-argo-rollout-nginx$`,
			},
		},
		Expect: testMetricExpectArgs{
			Tags: &[]string{
				`^kube_argo_rollout:nginx-rollout$`,
				`^rollout_hash:[[:alnum:]]+$`,
				`^kube_namespace:workload-argo-rollout-nginx$`,
			},
			AcceptUnexpectedTags: true,
		},
	})
}

func (suite *k8sSuite) TestCPU() {
	// TODO: https://datadoghq.atlassian.net/browse/CONTINT-4143
	// Test CPU metrics

	var sourceCodeIntegrationTags []string
	if suite.runtime != "cri-o" {
		sourceCodeIntegrationTags = []string{
			`^git\.commit\.sha:[[:xdigit:]]{40}$`,                                      // org.opencontainers.image.revision docker image label
			`^git\.repository_url:https://github\.com/DataDog/test-infra-definitions$`, // org.opencontainers.image.source docker image label
		}
	}

	suite.testMetric(&testMetricArgs{
		Filter: testMetricFilterArgs{
			Name: "container.cpu.usage",
			Tags: []string{
				"^kube_deployment:stress-ng$",
				"^kube_namespace:workload-cpustress$",
			},
		},
		Expect: testMetricExpectArgs{
			Tags: suite.combineTags([]string{
				`^container_id:`,
				`^container_name:stress-ng$`,
				`^display_container_name:stress-ng`,
				"^image_id:.*/apps-stress-ng@sha256:",
				"^image_name:.*/apps-stress-ng$",
				`^image_tag:`,
				`^kube_container_name:stress-ng$`,
				`^kube_deployment:stress-ng$`,
				`^kube_namespace:workload-cpustress$`,
				`^kube_ownerref_kind:replicaset$`,
				`^kube_ownerref_name:stress-ng-[[:alnum:]]+$`,
				`^kube_qos:Guaranteed$`,
				`^kube_replica_set:stress-ng-[[:alnum:]]+$`,
				`^pod_name:stress-ng-[[:alnum:]]+-[[:alnum:]]+$`,
				`^pod_phase:running$`,
				`^runtime:` + regexp.QuoteMeta(suite.runtime) + `$`,
				`^short_image:apps-stress-ng$`,
			}, sourceCodeIntegrationTags),
			Value: &testMetricExpectValueArgs{
				Max:          160000000,
				Min:          140000000,
				RecentWindow: time.Minute,
			},
		},
		Timeout: 6 * time.Minute,
	})

	suite.testMetric(&testMetricArgs{
		Filter: testMetricFilterArgs{
			Name: "container.cpu.limit",
			Tags: []string{
				"^kube_deployment:stress-ng$",
				"^kube_namespace:workload-cpustress$",
			},
		},
		Expect: testMetricExpectArgs{
			Tags: suite.combineTags([]string{
				`^container_id:`,
				`^container_name:stress-ng$`,
				`^display_container_name:stress-ng`,
				"^image_id:.*/apps-stress-ng@sha256:",
				"^image_name:.*/apps-stress-ng$",
				`^image_tag:`,
				`^kube_container_name:stress-ng$`,
				`^kube_deployment:stress-ng$`,
				`^kube_namespace:workload-cpustress$`,
				`^kube_ownerref_kind:replicaset$`,
				`^kube_ownerref_name:stress-ng-[[:alnum:]]+$`,
				`^kube_qos:Guaranteed$`,
				`^kube_replica_set:stress-ng-[[:alnum:]]+$`,
				`^pod_name:stress-ng-[[:alnum:]]+-[[:alnum:]]+$`,
				`^pod_phase:running$`,
				`^runtime:` + regexp.QuoteMeta(suite.runtime) + `$`,
				`^short_image:apps-stress-ng$`,
			}, sourceCodeIntegrationTags),
			Value: &testMetricExpectValueArgs{
				Max: 200000000,
				Min: 200000000,
			},
		},
	})

	suite.testMetric(&testMetricArgs{
		Filter: testMetricFilterArgs{
			Name: "kubernetes.cpu.usage.total",
			Tags: []string{
				"^kube_deployment:stress-ng$",
				"^kube_namespace:workload-cpustress$",
			},
		},
		Expect: testMetricExpectArgs{
			Tags: suite.combineTags([]string{
				`^container_id:`,
				`^container_name:stress-ng$`,
				`^display_container_name:stress-ng`,
				"^image_id:.*/apps-stress-ng@sha256:",
				"^image_name:.*/apps-stress-ng$",
				`^image_tag:` + regexp.QuoteMeta(apps.Version) + `$`,
				`^kube_container_name:stress-ng$`,
				`^kube_deployment:stress-ng$`,
				`^kube_namespace:workload-cpustress$`,
				`^kube_ownerref_kind:replicaset$`,
				`^kube_ownerref_name:stress-ng-[[:alnum:]]+$`,
				`^kube_qos:Guaranteed$`,
				`^kube_replica_set:stress-ng-[[:alnum:]]+$`,
				`^pod_name:stress-ng-[[:alnum:]]+-[[:alnum:]]+$`,
				`^pod_phase:running$`,
				`^short_image:apps-stress-ng$`,
				`^kube_static_cpus:false$`,
			}, sourceCodeIntegrationTags),
			Value: &testMetricExpectValueArgs{
				Max: 250000000,
				Min: 75000000,
			},
		},
	})

	suite.testMetric(&testMetricArgs{
		Filter: testMetricFilterArgs{
			Name: "kubernetes.cpu.limits",
			Tags: []string{
				"^kube_deployment:stress-ng$",
				"^kube_namespace:workload-cpustress$",
			},
		},
		Expect: testMetricExpectArgs{
			Tags: suite.combineTags([]string{
				`^container_id:`,
				`^container_name:stress-ng$`,
				`^display_container_name:stress-ng`,
				"^image_id:.*/apps-stress-ng@sha256:",
				"^image_name:.*/apps-stress-ng$",
				`^image_tag:` + regexp.QuoteMeta(apps.Version) + `$`,
				`^kube_container_name:stress-ng$`,
				`^kube_deployment:stress-ng$`,
				`^kube_namespace:workload-cpustress$`,
				`^kube_ownerref_kind:replicaset$`,
				`^kube_ownerref_name:stress-ng-[[:alnum:]]+$`,
				`^kube_qos:Guaranteed$`,
				`^kube_replica_set:stress-ng-[[:alnum:]]+$`,
				`^pod_name:stress-ng-[[:alnum:]]+-[[:alnum:]]+$`,
				`^pod_phase:running$`,
				`^short_image:apps-stress-ng$`,
				`^kube_static_cpus:false$`,
			}, sourceCodeIntegrationTags),
			Value: &testMetricExpectValueArgs{
				Max: 0.2,
				Min: 0.2,
			},
		},
	})
}

func (suite *k8sSuite) TestKSM() {
	// After KSM v2.14, kube_endpoint_address is emitted only for addresses that
	// exist in that ready state. The transformer must still submit the opposite
	// series as 0 so both address_available and address_not_ready keep reporting
	// (this healthy nginx endpoint should include address_not_ready=0).
	suite.testKSMEndpointAddressZeros("workload-nginx", "nginx")

	// Test VPA, HPA and PDB metrics for nginx and redis.
	// On Kubernetes < 1.23 (HPA, autoscaling/v2beta2) and < 1.21 (PDB, policy/v1beta1),
	// HPA and PDB metrics are produced by the agent's replacement stores instead of
	// the KSM built-in ones: both must yield the same metrics and tags. The kind 1.19
	// and 1.22 CI jobs are what exercise those replacement stores.
	for _, app := range []struct {
		name          string
		namespaceTags []string // Tags derived from the namespace labels and annotations
	}{
		{
			name: "nginx",
			namespaceTags: []string{
				`^org:agent-org$`,
				`^team:contp$`,
				`^mail:team-container-platform@datadoghq.com$`,
			},
		},
		{
			name: "redis",
		},
	} {
		nsTag := `^kube_namespace:workload-` + app.name + `$`
		commonTags := append([]string{
			`^kube_cluster_name:` + regexp.QuoteMeta(suite.clusterName) + `$`,
			`^cluster_name:` + regexp.QuoteMeta(suite.clusterName) + `$`,
			`^orch_cluster_id:`,
			nsTag,
			`^kube_instance_tag:static$`, // This is applied via KSM core check instance config
			`^stackid:` + regexp.QuoteMeta(suite.clusterName) + `$`, // Pulumi applies this via DD_TAGS env var
		}, app.namespaceTags...)

		for _, m := range []struct {
			name      string
			objTagKey string // Tag holding the object name, if any
			min, max  float64
		}{
			{name: "kubernetes_state.vpa.count", min: 1, max: 1},
			// The HPA is created with MinReplicas: 1 and MaxReplicas: 5
			{name: "kubernetes_state.hpa.max_replicas", objTagKey: "horizontalpodautoscaler", min: 5, max: 5},
			// The PDB selects the deployment pods, whose replica count is driven by the HPA
			{name: "kubernetes_state.pdb.pods_total", objTagKey: "poddisruptionbudget", min: 1, max: 5},
		} {
			filterTags := []string{nsTag}
			expectedTags := commonTags
			if m.objTagKey != "" {
				objTag := `^` + m.objTagKey + `:` + app.name + `$`
				filterTags = append(filterTags, objTag)
				expectedTags = append([]string{objTag}, commonTags...)
			}

			suite.testMetric(&testMetricArgs{
				Filter: testMetricFilterArgs{
					Name: m.name,
					Tags: filterTags,
				},
				Expect: testMetricExpectArgs{
					Tags: suite.testClusterTags(expectedTags),
					Value: &testMetricExpectValueArgs{
						Max: m.max,
						Min: m.min,
					},
				},
			})
		}
	}

	suite.testMetric(&testMetricArgs{
		Filter: testMetricFilterArgs{
			Name: "kubernetes_state_customresource.ddm_value",
		},
		Expect: testMetricExpectArgs{
			Tags: suite.testClusterTags([]string{
				`^kube_cluster_name:` + regexp.QuoteMeta(suite.clusterName) + `$`,
				`^cluster_name:` + regexp.QuoteMeta(suite.clusterName) + `$`,
				`^orch_cluster_id:`,
				`^customresource_group:datadoghq.com$`,
				`^customresource_version:v1alpha1$`,
				`^customresource_kind:DatadogMetric`,
				`^cr_type:ddm$`,
				`^ddm_namespace:workload-(?:nginx|redis)$`,
				`^ddm_name:(?:nginx|redis)$`,
				`^kube_instance_tag:static$`,                            // This is applied via KSM core check instance config
				`^stackid:` + regexp.QuoteMeta(suite.clusterName) + `$`, // Pulumi applies this via DD_TAGS env var
			}),
		},
	})
}

func (suite *k8sSuite) testKSMEndpointAddressZeros(namespace, endpoint string) {
	endpointTags := []string{
		"kube_namespace:" + namespace,
		"kube_endpoint:" + endpoint,
	}

	suite.Run(fmt.Sprintf("metric kubernetes_state.endpoint.address_available+address_not_ready{kube_namespace:%s,kube_endpoint:%s}", namespace, endpoint), func() {
		suite.EventuallyWithTf(func(c *assert.CollectT) {
			available, err := suite.Fakeintake.FilterMetrics(
				"kubernetes_state.endpoint.address_available",
				fakeintake.WithTags[*aggregator.MetricSeries](endpointTags),
			)
			require.NoErrorf(c, err, "Failed to query fake intake")
			require.NotEmptyf(c, available, "No `kubernetes_state.endpoint.address_available{kube_namespace:%s,kube_endpoint:%s}` metrics yet", namespace, endpoint)

			notReady, err := suite.Fakeintake.FilterMetrics(
				"kubernetes_state.endpoint.address_not_ready",
				fakeintake.WithTags[*aggregator.MetricSeries](endpointTags),
			)
			require.NoErrorf(c, err, "Failed to query fake intake")
			require.NotEmptyf(c, notReady, "No `kubernetes_state.endpoint.address_not_ready{kube_namespace:%s,kube_endpoint:%s}` metrics yet", namespace, endpoint)

			hasPositiveAvailable := false
			for _, metric := range available {
				for _, point := range metric.GetPoints() {
					if point.GetValue() >= 1 {
						hasPositiveAvailable = true
					}
				}
			}
			assert.Truef(c, hasPositiveAvailable, "expected `kubernetes_state.endpoint.address_available` >= 1 for a healthy endpoint")

			hasSynthesizedZero := false
			for _, metric := range notReady {
				for _, point := range metric.GetPoints() {
					if point.GetValue() == 0 {
						hasSynthesizedZero = true
					}
				}
			}
			assert.Truef(c, hasSynthesizedZero, "expected synthesized `kubernetes_state.endpoint.address_not_ready` = 0 for a healthy endpoint")
		}, 2*time.Minute, 10*time.Second, "Failed finding kubernetes_state.endpoint.address_* including synthesized zeros")
	})
}

func (suite *k8sSuite) TestDogstatsdInAgent() {
	// Test with UDP + External Data
	suite.testDogstatsd(kubeNamespaceDogstatsWorkload, kubeDeploymentDogstatsdUDPExternalData)

	if suite.runtime == "cri-o" {
		suite.T().Skip("Dogstatsd tests not using External Data are not currently supported on CRI-O")
		return
	}

	// Test with UDS
	suite.testDogstatsd(kubeNamespaceDogstatsWorkload, kubeDeploymentDogstatsdUDS)
	// Test with UDP + Origin detection
	suite.testDogstatsd(kubeNamespaceDogstatsWorkload, kubeDeploymentDogstatsdUDPOrigin)
	// Test with UDP + DD_ENTITY_ID
	suite.testDogstatsd(kubeNamespaceDogstatsWorkload, kubeDeploymentDogstatsdUDP)
	// Test with UDS + CSI Driver
	suite.testDogstatsd(kubeNamespaceDogstatsWorkload, kubeDeploymentDogstatsdUDSWithCSI)
}

func (suite *k8sSuite) TestDogstatsdStandalone() {
	if suite.runtime == "cri-o" {
		suite.T().Skip("DogstatsdStandalone tests not using External Data are not currently supported on CRI-O")
		return
	}

	// Test with UDS
	suite.testDogstatsd(kubeNamespaceDogstatsStandaloneWorkload, kubeDeploymentDogstatsdUDS)
	// Dogstatsd standalone does not support origin detection
	// Test with UDP + DD_ENTITY_ID
	suite.testDogstatsd(kubeNamespaceDogstatsWorkload, kubeDeploymentDogstatsdUDP)
}

func (suite *k8sSuite) testDogstatsd(kubeNamespace, kubeDeployment string) {

	var sourceCodeIntegrationTags []string
	if suite.runtime != "cri-o" {
		sourceCodeIntegrationTags = []string{
			`^git\.commit\.sha:[[:xdigit:]]{40}$`,                                    // org.opencontainers.image.revision docker image label
			`^git.repository_url:https://github.com/DataDog/test-infra-definitions$`, // org.opencontainers.image.source docker image label
		}
	}

	suite.testMetric(&testMetricArgs{
		Filter: testMetricFilterArgs{
			Name: "custom.metric",
			Tags: []string{
				"^kube_deployment:" + regexp.QuoteMeta(kubeDeployment) + "$",
				"^kube_namespace:" + regexp.QuoteMeta(kubeNamespace) + "$",
			},
		},
		Expect: testMetricExpectArgs{
			Tags: suite.combineTags([]string{
				`^container_id:`,
				`^container_name:dogstatsd$`,
				`^display_container_name:dogstatsd`,
				"^image_id:.*/apps-dogstatsd@sha256:",
				"^image_name:.*/apps-dogstatsd$",
				`^image_tag:` + regexp.QuoteMeta(apps.Version) + `$`,
				`^kube_container_name:dogstatsd$`,
				`^kube_deployment:` + regexp.QuoteMeta(kubeDeployment) + `$`,
				"^kube_namespace:" + regexp.QuoteMeta(kubeNamespace) + "$",
				`^kube_ownerref_kind:replicaset$`,
				`^kube_ownerref_name:` + regexp.QuoteMeta(kubeDeployment) + `-[[:alnum:]]+$`,
				`^kube_qos:Burstable$`,
				`^kube_replica_set:` + regexp.QuoteMeta(kubeDeployment) + `-[[:alnum:]]+$`,
				`^pod_name:` + regexp.QuoteMeta(kubeDeployment) + `-[[:alnum:]]+-[[:alnum:]]+$`,
				`^pod_phase:running$`,
				`^series:`,
				`^short_image:apps-dogstatsd$`,
			}, sourceCodeIntegrationTags),
		},
	})
}

func (suite *k8sSuite) TestPrometheus() {
	// Test Prometheus check

	var sourceCodeIntegrationTags []string
	if suite.runtime != "cri-o" {
		sourceCodeIntegrationTags = []string{
			`^git\.commit\.sha:[[:xdigit:]]{40}$`,                                    // org.opencontainers.image.revision docker image label
			`^git.repository_url:https://github.com/DataDog/test-infra-definitions$`, // org.opencontainers.image.source docker image label
		}
	}

	suite.testMetric(&testMetricArgs{
		Filter: testMetricFilterArgs{
			Name: "prom_gauge",
			Tags: []string{
				"^kube_deployment:prometheus$",
				"^kube_namespace:workload-prometheus$",
			},
		},
		Expect: testMetricExpectArgs{
			Tags: suite.combineTags([]string{
				`^container_id:`,
				`^container_name:prometheus$`,
				`^display_container_name:prometheus`,
				`^endpoint:http://.*:8080/metrics$`,
				"^image_id:.*/apps-prometheus@sha256:",
				"^image_name:.*/apps-prometheus$",
				`^image_tag:` + regexp.QuoteMeta(apps.Version) + `$`,
				`^kube_container_name:prometheus$`,
				`^kube_deployment:prometheus$`,
				`^kube_namespace:workload-prometheus$`,
				`^kube_ownerref_kind:replicaset$`,
				`^kube_ownerref_name:prometheus-[[:alnum:]]+$`,
				`^kube_qos:Burstable$`,
				`^kube_replica_set:prometheus-[[:alnum:]]+$`,
				`^pod_name:prometheus-[[:alnum:]]+-[[:alnum:]]+$`,
				`^pod_phase:running$`,
				`^series:`,
				`^short_image:apps-prometheus$`,
			}, sourceCodeIntegrationTags),
		},
	})
}

// This test verifies a metric collected by a Prometheus check using a custom
// configuration stored in etcd. The configuration is identical to the previous
// test, except that the metric "prom_gauge" has been renamed to
// "prom_gauge_configured_in_etcd" to confirm that the check is using the
// etcd-defined configuration.
func (suite *k8sSuite) TestPrometheusWithConfigFromEtcd() {

	var sourceCodeIntegrationTags []string
	if suite.runtime != "cri-o" {
		sourceCodeIntegrationTags = []string{
			`^git\.commit\.sha:[[:xdigit:]]{40}$`,                                    // org.opencontainers.image.revision docker image label
			`^git.repository_url:https://github.com/DataDog/test-infra-definitions$`, // org.opencontainers.image.source docker image label
		}
	}

	suite.testMetric(&testMetricArgs{
		Filter: testMetricFilterArgs{
			Name: "prom_gauge_configured_in_etcd", // This is the name defined in the check config stored in etcd
			Tags: []string{
				"^kube_deployment:prometheus$",
				"^kube_namespace:workload-prometheus$",
			},
		},
		Expect: testMetricExpectArgs{
			Tags: suite.combineTags([]string{
				`^container_id:`,
				`^container_name:prometheus$`,
				`^display_container_name:prometheus`,
				`^endpoint:http://.*:8080/metrics$`,
				"^image_id:.*/apps-prometheus@sha256:",
				"^image_name:.*/apps-prometheus$",
				`^image_tag:` + regexp.QuoteMeta(apps.Version) + `$`,
				`^kube_container_name:prometheus$`,
				`^kube_deployment:prometheus$`,
				`^kube_namespace:workload-prometheus$`,
				`^kube_ownerref_kind:replicaset$`,
				`^kube_ownerref_name:prometheus-[[:alnum:]]+$`,
				`^kube_qos:Burstable$`,
				`^kube_replica_set:prometheus-[[:alnum:]]+$`,
				`^pod_name:prometheus-[[:alnum:]]+-[[:alnum:]]+$`,
				`^pod_phase:running$`,
				`^series:`,
				`^short_image:apps-prometheus$`,
			}, sourceCodeIntegrationTags),
		},
	})
}

func (suite *k8sSuite) TestAdmissionControllerWithoutAPMInjection() {
	suite.testAdmissionControllerPod("workload-mutated", "mutated", "", false)
}

func (suite *k8sSuite) TestAdmissionControllerWithLibraryAnnotation() {
	suite.testAdmissionControllerPod("workload-mutated-lib-injection", "mutated-with-lib-annotation", "python", false)
}

func (suite *k8sSuite) TestAdmissionControllerWithAutoDetectedLanguage() {
	suite.testAdmissionControllerPod("workload-mutated-lib-injection", "mutated-with-auto-detected-language", "python", true)
}

func (suite *k8sSuite) testAdmissionControllerPod(namespace string, name string, language string, languageShouldBeAutoDetected bool) {
	ctx := suite.T().Context()

	// When the language should be auto-detected, we need to wait for the
	// deployment to be created and the annotation with the languages to be set
	// by the Cluster Agent so that we can be sure that in the next restart the
	// libraries for the detected language are injected
	if languageShouldBeAutoDetected {

		suite.Require().EventuallyWithTf(func(c *assert.CollectT) {
			appPod, err := suite.Env().KubernetesCluster.Client().CoreV1().Pods("workload-mutated-lib-injection").List(ctx, metav1.ListOptions{
				LabelSelector: fields.OneTermEqualSelector("app", name).String(),
				Limit:         1,
			})

			require.NoError(c, err)
			require.Len(c, appPod.Items, 1)

			nodeName := appPod.Items[0].Spec.NodeName

			agentPod, err := suite.Env().KubernetesCluster.Client().CoreV1().Pods("datadog").List(ctx, metav1.ListOptions{
				LabelSelector: fields.OneTermEqualSelector("app", suite.Env().Agent.LinuxNodeAgent.LabelSelectors["app"]).String(),
				FieldSelector: fields.OneTermEqualSelector("spec.nodeName", nodeName).String(),
				Limit:         1,
			})

			require.NoError(c, err)
			require.Len(c, agentPod.Items, 1)

			stdout, _, err := suite.Env().KubernetesCluster.KubernetesClient.PodExec("datadog", agentPod.Items[0].Name, "agent", []string{"agent", "workload-list", "-v"})
			require.NoError(c, err)
			if !assert.Contains(c, stdout, "Language: python") {
				suite.T().Log(stdout)
			}
		}, 5*time.Minute, 10*time.Second, "Language python was never detected by node agent.")

		suite.Require().EventuallyWithTf(func(c *assert.CollectT) {
			deployment, err := suite.Env().KubernetesCluster.Client().AppsV1().Deployments(namespace).Get(ctx, name, metav1.GetOptions{})
			require.NoErrorf(c, err, "deployment with name %s in namespace %s not found", name, namespace)

			assert.NotZerof(c, deployment.Status.AvailableReplicas, "deployment with name %s in namespace %s has 0 available replicas", name, namespace)

			detectedLangsLabelIsSet := false
			detectedLangsAnnotationRegex := regexp.MustCompile(`^internal\.dd\.datadoghq\.com/.*\.detected_langs$`)
			for annotation := range deployment.Annotations {
				if detectedLangsAnnotationRegex.Match([]byte(annotation)) {
					detectedLangsLabelIsSet = true
					break
				}
			}
			assert.True(c, detectedLangsLabelIsSet)
		}, 5*time.Minute, 10*time.Second, "The deployment with name %s in namespace %s does not exist or does not have the auto detected languages annotation", name, namespace)
	}

	pods, err := suite.Env().KubernetesCluster.Client().CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{
		LabelSelector: fields.OneTermEqualSelector("app", name).String(),
	})
	suite.Require().NoError(err)
	suite.Require().Len(pods.Items, 1)
	pod := pods.Items[0]

	suite.Require().Len(pod.Spec.Containers, 1)

	// Assert injected env vars
	env := make(map[string]string)
	for _, envVar := range pod.Spec.Containers[0].Env {
		env[envVar.Name] = envVar.Value
	}

	// OpenShift disables the UDS socket, so we skip
	// checking for socket URLs, hostPath volume, or mount.
	socketInjection := suite.runtime != "cri-o"
	if socketInjection && suite.Contains(env, "DD_DOGSTATSD_URL") {
		suite.Equal("unix:///var/run/datadog/dsd.socket", env["DD_DOGSTATSD_URL"])
	}
	if socketInjection && suite.Contains(env, "DD_TRACE_AGENT_URL") {
		suite.Equal("unix:///var/run/datadog/apm.socket", env["DD_TRACE_AGENT_URL"])
	}
	suite.Contains(env, "DD_ENTITY_ID")
	if suite.Contains(env, "DD_ENV") {
		suite.Equal("e2e", env["DD_ENV"])
	}
	if suite.Contains(env, "DD_SERVICE") {
		suite.Equal(name, env["DD_SERVICE"])
	}
	if suite.Contains(env, "DD_VERSION") {
		suite.Equal("v0.0.1", env["DD_VERSION"])
	}

	// Assert injected volumes and mounts
	hostPathVolumes := make(map[string]*corev1.HostPathVolumeSource)
	for _, volume := range pod.Spec.Volumes {
		if volume.HostPath != nil {
			hostPathVolumes[volume.Name] = volume.HostPath
		}
	}

	volumesMarkedAsSafeToEvict := strings.Split(
		pod.Annotations["cluster-autoscaler.kubernetes.io/safe-to-evict-local-volumes"], ",",
	)

	if socketInjection && suite.Contains(hostPathVolumes, "datadog") {
		// trim trailing '/' if exists
		ddHostPath := strings.TrimSuffix(hostPathVolumes["datadog"].Path, "/")
		suite.Contains("/var/run/datadog", ddHostPath)
		suite.Contains(volumesMarkedAsSafeToEvict, "datadog")
	}

	volumeMounts := make(map[string][]string)
	for _, volumeMount := range pod.Spec.Containers[0].VolumeMounts {
		volumeMounts[volumeMount.Name] = append(volumeMounts[volumeMount.Name], volumeMount.MountPath)
	}

	if socketInjection && suite.Contains(volumeMounts, "datadog") {
		suite.ElementsMatch([]string{"/var/run/datadog"}, volumeMounts["datadog"])
	}

	switch language {
	// APM supports several languages, but for now all the test apps are Python
	case "python":
		// The volumes are emptyDir with init containers and CSI volumes with
		// the CSI driver, so only mode-independent properties are checked.
		volumeNames := make(map[string]struct{})
		for _, volume := range pod.Spec.Volumes {
			volumeNames[volume.Name] = struct{}{}
		}

		if suite.Contains(volumeNames, "datadog-auto-instrumentation") {
			suite.Contains(volumesMarkedAsSafeToEvict, "datadog-auto-instrumentation")
		}

		if suite.Contains(volumeNames, "datadog-auto-instrumentation-etc") {
			suite.Contains(volumesMarkedAsSafeToEvict, "datadog-auto-instrumentation-etc")
		}

		if suite.Contains(volumeMounts, "datadog-auto-instrumentation") {
			suite.Contains(volumeMounts["datadog-auto-instrumentation"], "/opt/datadog-packages/datadog-apm-inject")
		}
	}
}

func (suite *k8sSuite) TestAdmissionControllerExcludesSystemNamespaces() {
	if suite.runtime == "cri-o" {
		// Won't work on OpenShift because the kube-system namespace is unused
		// Since OpenShift is the only platform that uses cri-o by default, we assume this test is running on OpenShift.
		suite.T().Skip("TestAdmissionControllerExcludesSystemNamespaces is not supported on CRI-O")
		return
	}

	ctx := suite.T().Context()

	suite.Run("webhooks should not mutate pods in kube-system namespace", func() {
		// Get a pod from kube-system namespace
		pods, err := suite.Env().KubernetesCluster.Client().CoreV1().Pods("kube-system").List(ctx, metav1.ListOptions{})
		suite.Require().NoError(err)
		suite.Require().NotEmpty(pods.Items, "No pods found in kube-system namespace")

		// Verify the pod does NOT have admission controller mutations
		suite.Run("should not have config env injected", func() {
			for _, pod := range pods.Items {
				env := make(map[string]string)
				for _, container := range pod.Spec.Containers {
					for _, envVar := range container.Env {
						env[envVar.Name] = envVar.Value
					}
				}

				// These env vars should NOT be present in kube-system pods
				suite.NotContainsf(env, "DD_AGENT_HOST", "DD_AGENT_HOST should not be injected in kube-system resource %v", pod.Name)
				suite.NotContainsf(env, "DD_ENTITY_ID", "DD_ENTITY_ID should not be injected in kube-system resource %v", pod.Name)
				suite.NotContainsf(env, "DD_DOGSTATSD_URL", "DD_DOGSTATSD_URL should not be injected in kube-system resource %v", pod.Name)
				suite.NotContainsf(env, "DD_TRACE_AGENT_URL", "DD_TRACE_AGENT_URL should not be injected in kube-system resource %v", pod.Name)
			}
		})

		suite.Run("should not have datadog volumes mounted", func() {
			for _, pod := range pods.Items {
				volumeNames := make(map[string]bool)
				for _, volume := range pod.Spec.Volumes {
					volumeNames[volume.Name] = true
				}

				suite.NotContainsf(volumeNames, "datadog", "datadog volume should not be mounted in kube-system resource %v", pod.Name)
				suite.NotContainsf(volumeNames, "datadog-auto-instrumentation", "APM library volume should not be mounted in kube-system resource %v", pod.Name)
			}
		})
	})
}

func (suite *k8sSuite) TestContainerImage() {
	sendEvent := func(alertType, text string) {
		if _, err := suite.DatadogClient().PostEvent(&datadog.Event{
			Title: pointer.Ptr(suite.T().Name()),
			Text: pointer.Ptr(fmt.Sprintf(`%%%%%%
`+"```"+`
%s
`+"```"+`
 %%%%%%`, text)),
			AlertType: &alertType,
			Tags: []string{
				"app:agent-new-e2e-tests-containers",
				"cluster_name:" + suite.clusterName,
				"contimage:apps-nginx-server",
				"test:" + suite.T().Name(),
			},
		}); err != nil {
			suite.T().Logf("Failed to post event: %s", err)
		}
	}

	defer func() {
		if suite.T().Failed() {
			sendEvent("error", "Failed finding the apps-nginx-server container image payload with proper tags")
		} else {
			sendEvent("success", "All good!")
		}
	}()

	suite.EventuallyWithTf(func(collect *assert.CollectT) {
		c := &myCollectT{
			CollectT: collect,
			errors:   []error{},
		}
		// To enforce the use of myCollectT instead
		collect = nil //nolint:ineffassign

		defer func() {
			if len(c.errors) > 0 {
				sendEvent("warning", errors.Join(c.errors...).Error())
			}
		}()

		// The image name depends on the registry the workload apps are pulled
		// from (the environment internal registry in CI, the public ghcr.io
		// registry locally), so resolve the actual name from the received
		// payloads instead of hardcoding it.
		names, err := suite.Fakeintake.GetContainerImageNames()
		require.NoErrorf(c, err, "Failed to query fake intake")
		imageName := ""
		for _, name := range names {
			if strings.HasSuffix(name, "/apps-nginx-server") {
				imageName = name
				break
			}
		}
		require.NotEmptyf(c, imageName, "No apps-nginx-server container image name yet")

		images, err := suite.Fakeintake.FilterContainerImages(imageName)
		require.NoErrorf(c, err, "Failed to query fake intake")
		require.NotEmptyf(c, images, "No container_image yet")

		expectedTags := []*regexp.Regexp{
			regexp.MustCompile(`^architecture:(amd|arm)64$`),
			regexp.MustCompile(`^git\.commit\.sha:[[:xdigit:]]{40}$`),
			regexp.MustCompile(`^git\.repository_url:https://github\.com/DataDog/test-infra-definitions$`),
			regexp.MustCompile("^image_id:.*/apps-nginx-server@sha256:"),
			regexp.MustCompile("^image_name:.*/apps-nginx-server$"),
			regexp.MustCompile(`^image_tag:` + regexp.QuoteMeta(apps.Version) + `$`),
			regexp.MustCompile(`^os_name:linux$`),
			regexp.MustCompile(`^short_image:apps-nginx-server$`),
		}
		err = assertTags(images[len(images)-1].GetTags(), expectedTags, []*regexp.Regexp{}, false)
		assert.NoErrorf(c, err, "Tags mismatch")
	}, 2*time.Minute, 10*time.Second, "Failed finding the container image payload")
}

func (suite *k8sSuite) TestSBOM() {
	sendEvent := func(alertType, text string) {
		if _, err := suite.DatadogClient().PostEvent(&datadog.Event{
			Title: pointer.Ptr(suite.T().Name()),
			Text: pointer.Ptr(fmt.Sprintf(`%%%%%%
`+"```"+`
%s
`+"```"+`
 %%%%%%`, text)),
			AlertType: &alertType,
			Tags: []string{
				"app:agent-new-e2e-tests-containers",
				"cluster_name:" + suite.clusterName,
				"sbom:apps-nginx-server",
				"test:" + suite.T().Name(),
			},
		}); err != nil {
			suite.T().Logf("Failed to post event: %s", err)
		}
	}

	defer func() {
		if suite.T().Failed() {
			sendEvent("error", "Failed finding the apps-nginx-server SBOM payload with proper tags")
		} else {
			sendEvent("success", "All good!")
		}
	}()

	suite.EventuallyWithTf(func(collect *assert.CollectT) {
		c := &myCollectT{
			CollectT: collect,
			errors:   []error{},
		}
		// To enforce the use of myCollectT instead
		collect = nil //nolint:ineffassign

		defer func() {
			if len(c.errors) > 0 {
				sendEvent("warning", errors.Join(c.errors...).Error())
			}
		}()

		sbomIDs, err := suite.Fakeintake.GetSBOMIDs()
		require.NoErrorf(c, err, "Failed to query fake intake")

		sbomIDs = lo.Filter(sbomIDs, func(id string, _ int) bool {
			// The SBOM IDs are `<registry>/<repo>@sha256:<digest>`; the registry
			// part depends on where the workload apps are pulled from, so match
			// on the repository name followed by the digest marker.
			return strings.Contains(id, "/apps-nginx-server@sha256:")
		})

		require.NotEmptyf(c, sbomIDs, "No SBOM for apps-nginx-server yet")

		images := lo.FlatMap(sbomIDs, func(id string, _ int) []*aggregator.SBOMPayload {
			images, err := suite.Fakeintake.FilterSBOMs(id)
			assert.NoErrorf(c, err, "Failed to query fake intake")
			return images
		})

		require.NotEmptyf(c, images, "No SBOM payload yet")

		images = lo.Filter(images, func(image *aggregator.SBOMPayload, _ int) bool {
			return image.Status == sbom.SBOMStatus_SUCCESS
		})

		require.NotEmptyf(c, images, "No successful SBOM yet")

		images = lo.Filter(images, func(image *aggregator.SBOMPayload, _ int) bool {
			cyclonedx := image.GetCyclonedx()
			return cyclonedx != nil &&
				cyclonedx.Metadata != nil &&
				cyclonedx.Metadata.Component != nil
		})

		require.NotEmptyf(c, images, "No SBOM with complete CycloneDX")

		for _, image := range images {
			if !assert.NotNil(c, image.GetCyclonedx().Metadata.Component.Properties) {
				continue
			}

			expectedTags := []*regexp.Regexp{
				regexp.MustCompile(`^architecture:(amd|arm)64$`),
				regexp.MustCompile(`^git\.commit\.sha:[[:xdigit:]]{40}$`),
				regexp.MustCompile(`^git\.repository_url:https://github\.com/DataDog/test-infra-definitions$`),
				regexp.MustCompile("^image_id:.*/apps-nginx-server@sha256:"),
				regexp.MustCompile("^image_name:.*/apps-nginx-server$"),
				regexp.MustCompile(`^image_tag:` + regexp.QuoteMeta(apps.Version) + `$`),
				regexp.MustCompile(`^os_name:linux$`),
				regexp.MustCompile(`^scan_method:(tarball|overlayfs)$`),
				regexp.MustCompile(`^short_image:apps-nginx-server$`),
			}
			err = assertTags(image.GetTags(), expectedTags, []*regexp.Regexp{}, false)
			assert.NoErrorf(c, err, "Tags mismatch")

			properties := lo.Associate(image.GetCyclonedx().Metadata.Component.Properties, func(property *cyclonedx_v1_4.Property) (string, string) {
				return property.Name, *property.Value
			})

			if assert.Contains(c, properties, "aquasecurity:trivy:RepoTag") {
				assert.Regexp(c, ".*/apps-nginx-server:"+regexp.QuoteMeta(apps.Version)+"$", properties["aquasecurity:trivy:RepoTag"])
			}

			if assert.Contains(c, properties, "aquasecurity:trivy:RepoDigest") {
				assert.Contains(c, properties["aquasecurity:trivy:RepoDigest"], "/apps-nginx-server@sha256:")
			}
		}
	}, 2*time.Minute, 10*time.Second, "Failed finding the container image payload")
}

func (suite *k8sSuite) TestContainerLifecycleEvents() {
	sendEvent := func(alertType, text string) {
		if _, err := suite.DatadogClient().PostEvent(&datadog.Event{
			Title: pointer.Ptr(suite.T().Name()),
			Text: pointer.Ptr(fmt.Sprintf(`%%%%%%
`+"```"+`
%s
`+"```"+`
 %%%%%%`, text)),
			AlertType: &alertType,
			Tags: []string{
				"app:agent-new-e2e-tests-containers",
				"cluster_name:" + suite.clusterName,
				"contlcycle:apps-nginx-server",
				"test:" + suite.T().Name(),
			},
		}); err != nil {
			suite.T().Logf("Failed to post event: %s", err)
		}
	}

	defer func() {
		if suite.T().Failed() {
			sendEvent("error", "Failed finding the apps-nginx-server container lifecycle event")
		} else {
			sendEvent("success", "All good!")
		}
	}()

	var nginxPod corev1.Pod

	suite.Require().EventuallyWithTf(func(c *assert.CollectT) {
		pods, err := suite.Env().KubernetesCluster.Client().CoreV1().Pods("workload-nginx").List(suite.T().Context(), metav1.ListOptions{
			LabelSelector: fields.OneTermEqualSelector("app", "nginx").String(),
			FieldSelector: fields.OneTermEqualSelector("status.phase", "Running").String(),
		})
		require.NoErrorf(c, err, "Failed to list nginx pods")
		require.NotEmptyf(c, pods.Items, "Failed to find an nginx pod")

		// Choose the oldest pod.
		// If we choose a pod that is too recent, there is a risk that we delete a pod that hasn’t been seen by the agent yet.
		// So that no pod lifecycle event is sent.
		nginxPod = lo.MinBy(pods.Items, func(item corev1.Pod, min corev1.Pod) bool {
			return item.Status.StartTime.Before(min.Status.StartTime)
		})
	}, 1*time.Minute, 10*time.Second, "Failed to find an nginx pod")

	k8sVersion, err := suite.Env().KubernetesCluster.ServerVersion()
	suite.Require().NoError(err)

	// Before Kubernetes 1.22, once the containers of a deleted pod have been removed, the kubelet
	// reports them as waiting again and the pod phase goes back to Pending. The tagger keeps the
	// last phase seen by the agent, so the Delete event can carry pod_phase:pending.
	// Kubernetes 1.22 fixed this by reporting such containers as terminated (ContainerStatusUnknown).
	expectedPodPhases := "running|succeeded|failed"
	if !k8sVersion.AtLeast(utilversion.MajorMinor(1, 22)) {
		expectedPodPhases += "|pending"
	}
	expectedPodPhaseTag := regexp.MustCompile(`^pod_phase:(` + expectedPodPhases + `)$`)

	err = suite.Env().KubernetesCluster.Client().CoreV1().Pods("workload-nginx").Delete(suite.T().Context(), nginxPod.Name, metav1.DeleteOptions{})
	suite.Require().NoError(err)

	suite.EventuallyWithTf(func(collect *assert.CollectT) {
		c := &myCollectT{
			CollectT: collect,
			errors:   []error{},
		}
		// To enforce the use of myCollectT instead
		collect = nil //nolint:ineffassign

		defer func() {
			if len(c.errors) > 0 {
				sendEvent("warning", errors.Join(c.errors...).Error())
			}
		}()

		events, err := suite.Fakeintake.GetContainerLifecycleEvents()
		require.NoErrorf(c, err, "Failed to query fake intake")

		// kube_service is optional: the tagger drops it once the pod stops being
		// Ready, which can land before or after the Delete event is flushed.
		expectedPodEventTags := []*regexp.Regexp{
			regexp.MustCompile(`^domain:deployment$`),
			regexp.MustCompile(`^kube_deployment:nginx$`),
			regexp.MustCompile(`^kube_namespace:workload-nginx$`),
			regexp.MustCompile(`^kube_ownerref_kind:replicaset$`),
			regexp.MustCompile(`^kube_ownerref_name:nginx-[[:alnum:]]+$`),
			regexp.MustCompile(`^kube_qos:Burstable$`),
			regexp.MustCompile(`^kube_replica_set:nginx-[[:alnum:]]+$`),
			regexp.MustCompile(`^mail:team-container-platform@datadoghq\.com$`),
			regexp.MustCompile(`^org:agent-org$`),
			regexp.MustCompile(`^parent-name:nginx$`),
			regexp.MustCompile(`^pod_name:nginx-[[:alnum:]]+-[[:alnum:]]+$`),
			expectedPodPhaseTag,
			regexp.MustCompile(`^service:nginx-from-annotation$`),
			regexp.MustCompile(`^team:contp$`),
		}

		optionalPodEventTags := []*regexp.Regexp{
			regexp.MustCompile(`^kube_service:nginx$`),
		}

		// The container state transition is enriched with the tags of the bare
		// container ID, so a matching kube_namespace tag also proves the ID is
		// normalized: a prefixed ID would resolve no tagger entity.
		expectedContainerEventTags := []*regexp.Regexp{
			regexp.MustCompile(`^container_name:nginx$`),
			regexp.MustCompile(`^kube_namespace:workload-nginx$`),
			regexp.MustCompile(`^pod_name:` + regexp.QuoteMeta(nginxPod.Name) + `$`),
		}

		foundPodEvent := false
		foundPodEventWithTags := false
		var lastTagsErr error

		foundContainerTransition := false
		foundContainerTransitionWithTags := false
		var lastContainerTagsErr error

		for _, event := range events {
			if podEvent := event.GetPod(); podEvent != nil && types.UID(podEvent.GetPodUID()) == nginxPod.UID && event.GetEventType() == contlcycle.Event_Delete {
				foundPodEvent = true

				err := assertTags(event.GetTags(), expectedPodEventTags, optionalPodEventTags, false)
				if err == nil {
					foundPodEventWithTags = true
				} else {
					lastTagsErr = err
				}
			}

			ctr := event.GetContainer()
			if ctr == nil || event.GetEventType() != contlcycle.Event_Transition {
				continue
			}
			transition := ctr.GetTransition()
			if transition == nil || ctr.GetOwner().GetOwnerUID() != string(nginxPod.UID) ||
				transition.GetNewState().GetKind() != contlcycle.ContainerStateKind_CONTAINER_STATE_KIND_RUNNING {
				continue
			}

			foundContainerTransition = true
			assert.Equalf(c, "nginx", ctr.GetContainerName(), "Container state transition of pod %s/%s has an unexpected container name", nginxPod.Namespace, nginxPod.Name)
			assert.Equalf(c, contlcycle.ObjectKind_Pod, ctr.GetOwner().GetOwnerType(), "Container state transition of pod %s/%s has an unexpected owner type", nginxPod.Namespace, nginxPod.Name)
			assert.NotEmptyf(c, ctr.GetContainerID(), "Container state transition of pod %s/%s has no container ID", nginxPod.Namespace, nginxPod.Name)
			assert.NotContainsf(c, ctr.GetContainerID(), "://", "Container state transition of pod %s/%s carries a non-normalized container ID: %s", nginxPod.Namespace, nginxPod.Name, ctr.GetContainerID())
			assert.Equalf(c, contlcycle.ContainerKind_CONTAINER_KIND_REGULAR, transition.GetContainerKind(), "Container state transition of pod %s/%s has an unexpected container kind", nginxPod.Namespace, nginxPod.Name)
			// The kubelet polls the CRI, so a skipped state cannot prove a missed intermediate.
			assert.Equalf(c, contlcycle.MissedIntermediate_MISSED_INTERMEDIATE_UNKNOWABLE, transition.GetMissedIntermediate(), "Container state transition of pod %s/%s has an unexpected missed-intermediate value", nginxPod.Namespace, nginxPod.Name)

			if err := assertTags(event.GetTags(), expectedContainerEventTags, nil, true); err == nil {
				foundContainerTransitionWithTags = true
			} else {
				lastContainerTagsErr = err
			}
		}

		assert.Truef(c, foundPodEvent, "Failed to find the pod lifecycle event for pod %s/%s", nginxPod.Namespace, nginxPod.Name)
		assert.Truef(c, foundPodEventWithTags, "Pod lifecycle event for pod %s/%s does not carry the expected dd_tags: %v", nginxPod.Namespace, nginxPod.Name, lastTagsErr)
		assert.Truef(c, foundContainerTransition, "Failed to find the terminated container state transition for pod %s/%s", nginxPod.Namespace, nginxPod.Name)
		assert.Truef(c, foundContainerTransitionWithTags, "Container state transition of pod %s/%s does not carry the expected dd_tags: %v", nginxPod.Namespace, nginxPod.Name, lastContainerTagsErr)
	}, 2*time.Minute, 10*time.Second, "Failed to find the pod lifecycle event for pod %s/%s", nginxPod.Namespace, nginxPod.Name)
}

func (suite *k8sSuite) testHPA(namespace, deployment string) {
	suite.Run(fmt.Sprintf("hpa   kubernetes_state.deployment.replicas_available{kube_namespace:%s,kube_deployment:%s}", namespace, deployment), func() {
		sendEvent := func(alertType, text string, time *int) {
			if _, err := suite.DatadogClient().PostEvent(&datadog.Event{
				Title: pointer.Ptr(fmt.Sprintf("testHPA %s/%s", namespace, deployment)),
				Text: pointer.Ptr(fmt.Sprintf(`%%%%%%
%s
 %%%%%%`, text)),
				Time:      time,
				AlertType: &alertType,
				Tags: []string{
					"app:agent-new-e2e-tests-containers",
					"cluster_name:" + suite.clusterName,
					"metric:kubernetes_state.deployment.replicas_available",
					"filter_tag_kube_namespace:" + namespace,
					"filter_tag_kube_deployment:" + deployment,
					"test:" + suite.T().Name(),
				},
			}); err != nil {
				suite.T().Logf("Failed to post event: %s", err)
			}
		}

		defer func() {
			if suite.T().Failed() {
				sendEvent("error", "Failed to witness a scale up *or* scale down event.", nil)
			} else {
				sendEvent("success", "Scale up or scale down event detected.", nil)
			}
		}()

		dynamicClient, err := dynamic.NewForConfig(suite.Env().KubernetesCluster.KubernetesClient.K8sConfig)
		suite.Require().NoError(err)
		datadogMetrics := dynamicClient.Resource(datadogMetricGVR).Namespace(namespace)

		// An authentication error doesn't recover during the test, so stop waiting when there is one.
		var authError string
		suite.EventuallyWithTf(func(c *assert.CollectT) {
			// Checked on every poll, not once before because the Cluster Agent only reports the error after its first
			// query of the DatadogMetric, which can come after this subtest starts.
			ddmError, err := datadogMetricError(suite.T().Context(), datadogMetrics, deployment)
			if err != nil {
				ddmError = fmt.Sprintf("failed to get the DatadogMetric: %v", err)
			}
			if isDatadogAPIAuthError(ddmError) {
				authError = ddmError
				return
			}
			// Explain a failed poll with the error of the DatadogMetric, if any.
			reportDatadogMetricError := func() {
				if ddmError != "" {
					c.Errorf("Error of DatadogMetric %s/%s: %s", namespace, deployment, ddmError)
				}
			}

			metrics, err := suite.Fakeintake.FilterMetrics(
				"kubernetes_state.deployment.replicas_available",
				fakeintake.WithTags[*aggregator.MetricSeries]([]string{
					"kube_namespace:" + namespace,
					"kube_deployment:" + deployment,
				}),
			)
			require.NoErrorf(c, err, "Failed to query fake intake")
			if !assert.NotEmptyf(c, metrics, "No `kubernetes_state.deployment.replicas_available{kube_namespace:%s,kube_deployment:%s}` metrics yet", namespace, deployment) {
				reportDatadogMetricError()
				sendEvent("warning", fmt.Sprintf("No `kubernetes_state.deployment.replicas_available{kube_namespace:%s,kube_deployment:%s}` metrics yet", namespace, deployment), nil)
				return
			}

			// Check HPA is properly scaling up or down
			// This indirectly tests the cluster-agent external metrics server
			scaled := false
			prevValue := -1.0
		outer:
			for _, metric := range metrics {
				for _, point := range metric.GetPoints() {
					if prevValue == -1.0 {
						prevValue = point.Value
						continue
					}

					if point.Value > prevValue+0.5 {
						sendEvent("success", "Scale up detected.", pointer.Ptr(int(point.Timestamp)))
						scaled = true
						break outer
					} else if point.Value < prevValue-0.5 {
						sendEvent("success", "Scale down detected.", pointer.Ptr(int(point.Timestamp)))
						scaled = true
						break outer
					}
					prevValue = point.Value
				}
			}
			if !assert.Truef(c, scaled, "No scale up or scale down detected") {
				reportDatadogMetricError()
			}
		}, 7*time.Minute, 10*time.Second, "Failed to witness scale up or scale down of %s.%s", namespace, deployment)
		suite.Require().Emptyf(authError, "The Cluster Agent can't query the metric of DatadogMetric %s/%s, check the Datadog API and app keys (E2E_API_KEY/E2E_APP_KEY)", namespace, deployment)
	})
}

func (suite *k8sSuite) TestTraceUDS() {
	suite.testTrace(kubeDeploymentTracegenUDSWorkload)
}

func (suite *k8sSuite) TestTraceTCP() {
	suite.testTrace(kubeDeploymentTracegenTCPWorkload)
}

// testTrace verifies that traces are tagged with container and pod tags.
func (suite *k8sSuite) testTrace(kubeDeployment string) {
	suite.EventuallyWithTf(func(c *assert.CollectT) {
		traces, cerr := suite.Fakeintake.GetTraces()
		require.NoErrorf(c, cerr, "Failed to query fake intake")

		var err error
		// Iterate starting from the most recent traces
		for _, trace := range traces {
			tags := lo.MapToSlice(trace.Tags, func(k string, v string) string {
				return k + ":" + v
			})
			// Assert origin detection is working properly
			err = assertTags(tags, []*regexp.Regexp{
				regexp.MustCompile(`^container_id:`),
				regexp.MustCompile(`^container_name:` + kubeDeployment + `$`),
				regexp.MustCompile(`^display_container_name:` + kubeDeployment + `_` + kubeDeployment + `-[[:alnum:]]+-[[:alnum:]]+$`),
				regexp.MustCompile(`^git\.commit\.sha:[[:xdigit:]]{40}$`),
				regexp.MustCompile(`^git.repository_url:https://github.com/DataDog/test-infra-definitions$`),
				regexp.MustCompile(`^image_id:`), // field is inconsistent. it can be a hash or an image + hash
				regexp.MustCompile("^image_name:.*/apps-tracegen$"),
				regexp.MustCompile(`^image_tag:` + regexp.QuoteMeta(apps.Version) + `$`),
				regexp.MustCompile(`^kube_container_name:` + kubeDeployment + `$`),
				regexp.MustCompile(`^kube_deployment:` + kubeDeployment + `$`),
				regexp.MustCompile(`^kube_namespace:` + kubeNamespaceTracegenWorkload + `$`),
				regexp.MustCompile(`^kube_ownerref_kind:replicaset$`),
				regexp.MustCompile(`^kube_ownerref_name:` + kubeDeployment + `-[[:alnum:]]+$`),
				regexp.MustCompile(`^kube_replica_set:` + kubeDeployment + `-[[:alnum:]]+$`),
				regexp.MustCompile(`^kube_qos:burstable$`),
				regexp.MustCompile(`^pod_name:` + kubeDeployment + `-[[:alnum:]]+-[[:alnum:]]+$`),
				regexp.MustCompile(`^pod_phase:running$`),
				regexp.MustCompile(`^short_image:apps-tracegen$`),
			}, []*regexp.Regexp{}, false)
			if err == nil {
				break
			}
		}
		require.NoErrorf(c, err, "Failed finding trace with proper tags")
	}, 2*time.Minute, 10*time.Second, "Failed finding trace with proper tags")
}

func (suite *k8sSuite) combineTags(tags []string, sourceCodeIntegrationTags []string) *[]string {
	// slices.Concat never writes into the spare capacity of tags, which callers may reuse.
	combined := slices.Concat(tags, sourceCodeIntegrationTags)
	return &combined
}

func (suite *k8sSuite) testClusterTags(tags []string) *[]string {
	return suite.combineTags(tags, suite.envSpecificClusterTags)
}

// datadogMetricError returns the error that the Cluster Agent reported in the status of a
// DatadogMetric, or "" if there is none.
func datadogMetricError(ctx context.Context, datadogMetrics dynamic.ResourceInterface, name string) (string, error) {
	ddm, err := datadogMetrics.Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return "", err
	}
	conditions, _, err := unstructured.NestedSlice(ddm.Object, "status", "conditions")
	if err != nil {
		return "", err
	}
	for _, c := range conditions {
		condition, ok := c.(map[string]any)
		if ok && condition["type"] == string(datadoghq.DatadogMetricConditionTypeError) && condition["status"] == "True" {
			message, _ := condition["message"].(string)
			return message, nil
		}
	}
	return "", nil
}

// isDatadogAPIAuthError reports whether a DatadogMetric error comes from the Datadog API rejecting the keys
func isDatadogAPIAuthError(ddmError string) bool {
	return strings.Contains(ddmError, "403 Forbidden")
}
