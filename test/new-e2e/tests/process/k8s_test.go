// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2024-present Datadog, Inc.

package process

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"testing"
	"text/template"
	"time"

	"github.com/pulumi/pulumi-kubernetes/sdk/v4/go/kubernetes"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	kubeClient "k8s.io/client-go/kubernetes"

	"github.com/DataDog/datadog-agent/pkg/util/testutil/flake"
	"github.com/DataDog/datadog-agent/test/e2e-framework/common/config"
	"github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/apps/cpustress"
	"github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/kubernetesagentparams"
	kubeComp "github.com/DataDog/datadog-agent/test/e2e-framework/components/kubernetes"

	scenkindvm "github.com/DataDog/datadog-agent/test/e2e-framework/scenarios/aws/kindvm"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/components"

	"github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/apps/nginx"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/e2e"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/environments"
	provkindvm "github.com/DataDog/datadog-agent/test/e2e-framework/testing/provisioners/aws/kubernetes/kindvm"
	"github.com/DataDog/datadog-agent/test/fakeintake/aggregator"
)

// helmTemplate define the embedded minimal configuration for NPM
//
//go:embed config/helm-template.tmpl
var helmTemplate string

type helmConfig struct {
	ProcessCollection            bool
	ProcessDiscoveryCollection   bool
	ContainerCollection          bool
	NetworkPerformanceMonitoring bool
}

func createHelmValues(cfg helmConfig) (string, error) {
	var buffer bytes.Buffer
	tmpl, err := template.New("agent").Parse(helmTemplate)
	if err != nil {
		return "", err
	}
	err = tmpl.Execute(&buffer, cfg)
	if err != nil {
		return "", err
	}
	return buffer.String(), nil
}

type K8sSuite struct {
	e2e.BaseSuite[environments.Kubernetes]
}

func TestK8sTestSuite(t *testing.T) {
	t.Parallel()
	helmValues, err := createHelmValues(helmConfig{
		ProcessCollection: true,
	})
	require.NoError(t, err)

	options := []e2e.SuiteOption{
		e2e.WithProvisioner(
			provkindvm.Provisioner(
				provkindvm.WithRunOptions(
					// TODO: Mirror Kubernetes component and workload images internally.
					scenkindvm.WithInternetAccess(),
					scenkindvm.WithWorkloadApp(func(e config.Env, kubeProvider *kubernetes.Provider) (*kubeComp.Workload, error) {
						return cpustress.K8sAppDefinition(e, kubeProvider, "workload-stress")
					}),
					scenkindvm.WithWorkloadApp(func(e config.Env, kubeProvider *kubernetes.Provider) (*kubeComp.Workload, error) {
						return nginx.K8sAppDefinition(e, kubeProvider, "workload-nginx", 80, "", false, nil)
					}),
					scenkindvm.WithAgentOptions(kubernetesagentparams.WithHelmValues(helmValues)),
				),
			),
		),
	}

	e2e.Run(t, &K8sSuite{}, options...)
}

func (s *K8sSuite) TestProcessCheck() {
	t := s.T()
	ctx := t.Context()

	assert.EventuallyWithT(t, func(c *assert.CollectT) {
		status := k8sAgentStatus(ctx, c, s.Env().KubernetesCluster)
		// On Linux, process checks run in the core agent's process component
		assert.ElementsMatch(c, []string{"process", "rtprocess", "service_discovery"}, status.ProcessComponentStatus.Expvars.Map.EnabledChecks)
	}, 5*time.Minute, 10*time.Second)

	var payloads []*aggregator.ProcessPayload
	assert.EventuallyWithT(t, func(c *assert.CollectT) {
		var err error
		payloads, err = s.Env().FakeIntake.Client().GetProcesses()
		assert.NoError(c, err, "failed to get process payloads from fakeintake")

		// Wait for two payloads, as processes must be detected in two check runs to be returned
		assert.GreaterOrEqual(c, len(payloads), 2, "fewer than 2 payloads returned")

		assertProcessCollected(c, payloads, false, "stress-ng-cpu [run]")
		assertContainersCollected(c, payloads, []string{"stress-ng"})
	}, 5*time.Minute, 10*time.Second)
}

func (s *K8sSuite) TestManualProcessCheck() {
	checkOutput := execProcessAgentCheck(s.T().Context(), s.T(), s.Env().KubernetesCluster, "process")
	assertManualProcessCheck(s.T(), checkOutput, false, "stress-ng-cpu [run]", "stress-ng")
}

func (s *K8sSuite) TestManualProcessDiscoveryCheck() {
	checkOutput := execProcessAgentCheck(s.T().Context(), s.T(), s.Env().KubernetesCluster, "process_discovery")
	assertManualProcessDiscoveryCheck(s.T(), checkOutput, "stress-ng-cpu [run]")
}

func (s *K8sSuite) TestManualContainerCheck() {
	checkOutput := execProcessAgentCheck(s.T().Context(), s.T(), s.Env().KubernetesCluster, "container")
	assertManualContainerCheck(s.T(), checkOutput, "stress-ng")
	assertAbsentManualContainerCheck(s.T(), checkOutput, "nginx")
}

func (s *K8sSuite) TestProcessDiscoveryCheck() {
	t := s.T()
	ctx := t.Context()

	helmValues, err := createHelmValues(helmConfig{
		ProcessDiscoveryCollection: true,
	})
	require.NoError(t, err)

	s.UpdateEnv(provkindvm.Provisioner(
		provkindvm.WithRunOptions(
			// TODO: Mirror Kubernetes component and workload images internally.
			scenkindvm.WithInternetAccess(),
			scenkindvm.WithWorkloadApp(func(e config.Env, kubeProvider *kubernetes.Provider) (*kubeComp.Workload, error) {
				return cpustress.K8sAppDefinition(e, kubeProvider, "workload-stress")
			}),
			scenkindvm.WithAgentOptions(kubernetesagentparams.WithHelmValues(helmValues)),
		),
	))

	var status AgentStatus
	defer func() {
		if t.Failed() {
			t.Logf("status: %+v\n", status)
		}
	}()
	assert.EventuallyWithT(t, func(c *assert.CollectT) {
		status = k8sAgentStatus(ctx, c, s.Env().KubernetesCluster)
		// On Linux, process discovery runs in the core agent's process component
		assert.ElementsMatch(c, []string{"process_discovery"}, status.ProcessComponentStatus.Expvars.Map.EnabledChecks)
	}, 5*time.Minute, 10*time.Second)

	var payloads []*aggregator.ProcessDiscoveryPayload
	assert.EventuallyWithT(t, func(c *assert.CollectT) {
		var err error
		payloads, err = s.Env().FakeIntake.Client().GetProcessDiscoveries()
		assert.NoError(c, err, "failed to get process discovery payloads from fakeintake")
		assert.NotEmpty(c, payloads, "no process discovery payloads returned")
	}, 5*time.Minute, 10*time.Second)

	assertProcessDiscoveryCollected(t, payloads, "stress-ng-cpu [run]")
}

func (s *K8sSuite) TestProcessCheckWithNPM() {
	// https://datadoghq.atlassian.net/browse/CXP-2767
	flake.Mark(s.T())
	t := s.T()
	ctx := t.Context()

	helmValues, err := createHelmValues(helmConfig{
		ProcessCollection:            true,
		NetworkPerformanceMonitoring: true,
	})
	require.NoError(t, err)

	s.UpdateEnv(provkindvm.Provisioner(
		provkindvm.WithRunOptions(
			// TODO: Mirror Kubernetes component and workload images internally.
			scenkindvm.WithInternetAccess(),
			scenkindvm.WithWorkloadApp(func(e config.Env, kubeProvider *kubernetes.Provider) (*kubeComp.Workload, error) {
				return cpustress.K8sAppDefinition(e, kubeProvider, "workload-stress")
			}),
			scenkindvm.WithAgentOptions(kubernetesagentparams.WithHelmValues(helmValues)),
		),
	))

	var status AgentStatus
	defer func() {
		if t.Failed() {
			t.Logf("status: %+v\n", status)
		}
	}()
	assert.EventuallyWithT(t, func(c *assert.CollectT) {
		status = k8sAgentStatus(ctx, c, s.Env().KubernetesCluster)
		assert.ElementsMatch(c, []string{"process", "rtprocess", "service_discovery"}, status.ProcessComponentStatus.Expvars.Map.EnabledChecks)
		assert.ElementsMatch(c, []string{"connections"}, status.ProcessAgentStatus.Expvars.Map.EnabledChecks)
	}, 5*time.Minute, 10*time.Second)

	// Flush fake intake to remove any payloads which may have
	s.Env().FakeIntake.Client().FlushServerAndResetAggregators()

	var payloads []*aggregator.ProcessPayload
	assert.EventuallyWithT(t, func(c *assert.CollectT) {
		var err error
		payloads, err = s.Env().FakeIntake.Client().GetProcesses()
		assert.NoError(c, err, "failed to get process payloads from fakeintake")

		// Wait for two payloads, as processes must be detected in two check runs to be returned
		assert.GreaterOrEqual(c, len(payloads), 2, "fewer than 2 payloads returned")

		assertProcessCollected(c, payloads, false, "stress-ng-cpu [run]")
		assertProcessCollected(c, payloads, false, "process-agent")
		assertContainersCollected(c, payloads, []string{"stress-ng", "process-agent"})
	}, 5*time.Minute, 10*time.Second)
}

func execProcessAgentCheck(ctx context.Context, t *testing.T, cluster *components.KubernetesCluster, check string) string {
	// set the wait interval as workloadmeta takes some time to initialize for container data
	// https://datadoghq.atlassian.net/browse/PROCS-4157
	cmd := fmt.Sprintf("DD_LOG_LEVEL=OFF agent processchecks %s -w 10s --json", check)

	// The exec occasionally returns an empty stdout without any error, so retry until the check
	// returns valid JSON
	// https://datadoghq.atlassian.net/browse/CXP-2804
	var checkOutput string
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		agent := getAgentPod(ctx, c, cluster.Client())

		// The log level needs to be overridden as the pod has an ENV var set.
		// This is so we get just json back from the check
		stdout, stderr, err := cluster.KubernetesClient.
			PodExec(agent.Namespace, agent.Name, "agent", []string{"bash", "-c", cmd})
		require.NoError(c, err, "failed to exec %q\nstdout: %q\nstderr: %q", cmd, stdout, stderr)
		require.Empty(c, stderr, "unexpected stderr from %q\nstdout: %q", cmd, stdout)
		require.True(c, json.Valid([]byte(stdout)), "invalid JSON output from %q\nstdout: %q\nstderr: %q", cmd, stdout, stderr)

		checkOutput = stdout
	}, 2*time.Minute, 10*time.Second)

	return checkOutput
}

func k8sAgentStatus(ctx context.Context, t assert.TestingT, cluster *components.KubernetesCluster) AgentStatus {
	agent := getAgentPod(ctx, t, cluster.Client())

	stdout, stderr, err := cluster.KubernetesClient.
		PodExec(agent.Namespace, agent.Name, "agent",
			[]string{"bash", "-c", "DD_LOG_LEVEL=OFF agent status --json"})
	assert.NoError(t, err)
	assert.Empty(t, stderr)
	assert.NotNil(t, stdout, "failed to get agent status")

	var statusMap AgentStatus
	err = json.Unmarshal([]byte(stdout), &statusMap)
	assert.NoError(t, err, "failed to unmarshal agent status")

	return statusMap
}

func getAgentPod(ctx context.Context, t assert.TestingT, client kubeClient.Interface) corev1.Pod {
	res, err := client.CoreV1().Pods("datadog").
		List(ctx, v1.ListOptions{LabelSelector: "app=dda-linux-datadog"})
	assert.NoError(t, err)
	assert.NotEmpty(t, res.Items)

	return res.Items[0]
}
