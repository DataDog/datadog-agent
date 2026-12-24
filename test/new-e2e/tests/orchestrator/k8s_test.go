// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package orchestrator

import (
	"context"
	_ "embed"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	agentmodel "github.com/DataDog/agent-payload/v5/process"

	"github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/kubernetesagentparams"
	scenariokindvm "github.com/DataDog/datadog-agent/test/e2e-framework/scenarios/aws/kindvm"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/e2e"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/environments"
	awskindvm "github.com/DataDog/datadog-agent/test/e2e-framework/testing/provisioners/aws/kubernetes/kindvm"
	"github.com/DataDog/datadog-agent/test/fakeintake/aggregator"
)

const defaultTimeout = 10 * time.Minute

//go:embed agent_values.yaml
var agentCustomValuesFmt string

type k8sSuite struct {
	e2e.BaseSuite[environments.Kubernetes]
}

func TestKindSuite(t *testing.T) {
	t.Parallel()
	options := []e2e.SuiteOption{
		e2e.WithProvisioner(awskindvm.Provisioner(
			awskindvm.WithRunOptions(kindSuiteRunOptions(
				kubernetesagentparams.WithDualShipping(),
				kubernetesagentparams.WithHelmValues(agentCustomValuesFmt),
			)...),
		)),
	}
	e2e.Run(t, &k8sSuite{}, options...)
}

// kindSuiteRunOptions returns the run options of TestKindSuite with the given Agent options.
// Tests that redeploy the Agent with UpdateEnv must reuse them: dropping a workload makes
// Pulumi delete it, and a pod stuck terminating then fails the update after 10 minutes.
func kindSuiteRunOptions(agentOptions ...kubernetesagentparams.Option) []scenariokindvm.RunOption {
	return []scenariokindvm.RunOption{
		// TODO: Mirror Kubernetes component and workload images internally.
		scenariokindvm.WithInternetAccess(),
		scenariokindvm.WithDeployTestWorkload(),
		scenariokindvm.WithPreAgentWorkloadApp(deployKubeAITestResource),
		scenariokindvm.WithPreAgentWorkloadApp(deployKServeTestResource),
		scenariokindvm.WithAgentOptions(agentOptions...),
	}
}

func (suite *k8sSuite) TestRedisPod() {
	expectAtLeastOneManifest{
		test: func(_ *aggregator.OrchestratorManifestPayload, manif manifest) bool {
			return manif.Kind == "Pod" && strings.HasPrefix(manif.Metadata.Name, "redis-query") &&
				manif.Metadata.Namespace == "workload-redis"
		},
		message: "find a redis-query pod",
		timeout: defaultTimeout,
	}.Assert(suite)
}

func (suite *k8sSuite) TestNode() {
	expectAtLeastOneManifest{
		test: func(_ *aggregator.OrchestratorManifestPayload, manif manifest) bool {
			return manif.Kind == "Node" && manif.Metadata.Name == suite.Env().KubernetesCluster.ClusterName+"-control-plane"
		},
		message: "find a control plane node",
		timeout: defaultTimeout,
	}.Assert(suite)
}

func (suite *k8sSuite) TestDeploymentManif() {
	expectAtLeastOneManifest{
		test: func(payload *aggregator.OrchestratorManifestPayload, manif manifest) bool {
			return payload.Type == agentmodel.TypeCollectorManifest &&
				manif.Metadata.Name == "redis" &&
				manif.Metadata.Namespace == "workload-redis"
		},
		message: "find a Deployment manifest",
		timeout: defaultTimeout,
	}.Assert(suite)
}

// TestTeamLabel checks that a manifest carries the team label, which the intake computes the team tag from.
func (suite *k8sSuite) TestTeamLabel() {
	expectAtLeastOneManifest{
		test: func(_ *aggregator.OrchestratorManifestPayload, manif manifest) bool {
			return manif.Kind == "Deployment" && manif.Metadata.Name == "redis" &&
				manif.Metadata.Namespace == "workload-redis" &&
				manif.Metadata.Labels["team"] == "container-integrations"
		},
		message: "find the redis deployment with its team label",
		timeout: defaultTimeout,
	}.Assert(suite)
}

func (suite *k8sSuite) TestCRDManif() {
	expectAtLeastOneManifest{
		test: func(payload *aggregator.OrchestratorManifestPayload, manif manifest) bool {
			return payload.Type == agentmodel.TypeCollectorManifest &&
				manif.Kind == "CustomResourceDefinition" &&
				manif.Spec.Group == "datadoghq.com" &&
				manif.Spec.Names.Kind == "DatadogMetric"
		},
		message: "find a DatadogMetric manifest CRD",
		timeout: defaultTimeout,
	}.Assert(suite)
}

func (suite *k8sSuite) TestCRManif() {
	expectAtLeastOneManifest{
		test: func(payload *aggregator.OrchestratorManifestPayload, manif manifest) bool {
			return payload.Type == agentmodel.TypeCollectorManifest &&
				manif.APIVersion == "datadoghq.com/v1alpha1" &&
				manif.Kind == "DatadogMetric" &&
				manif.Metadata.Name == "redis"
		},
		message: "find a DatadogMetric manifest CR instance",
		timeout: defaultTimeout,
	}.Assert(suite)
}

func (suite *k8sSuite) TestAgentVersion() {
	expectAtLeastOneManifest{
		test: func(payload *aggregator.OrchestratorManifestPayload, manif manifest) bool {
			return manif.Kind == "Node" && payload.ManifestParentCollector.AgentVersion != nil
		},
		message: "find the version of the Cluster Agent in a node payload",
		timeout: defaultTimeout,
	}.Assert(suite)

	expectAtLeastOneManifest{
		test: func(payload *aggregator.OrchestratorManifestPayload, manif manifest) bool {
			return manif.Kind == "Pod" && payload.ManifestParentCollector.AgentVersion != nil
		},
		message: "find the version of the node Agent in a pod payload",
		timeout: defaultTimeout,
	}.Assert(suite)
}

func (suite *k8sSuite) TestTerminatedResource() {
	deploymentName := "terminated-deployment"
	replicas := int32(1)
	namespace := "datadog"
	client := suite.Env().KubernetesCluster.KubernetesClient.K8sClient

	// Check if the namespace exists, create it if not
	if _, err := client.CoreV1().Namespaces().Get(context.Background(), namespace, metav1.GetOptions{}); err != nil {
		_, err = client.CoreV1().Namespaces().Create(context.Background(), &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{
				Name: namespace,
			},
		}, metav1.CreateOptions{})
		require.NoError(suite.T(), err)
	}

	// create a deployment
	deploy := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: deploymentName},
		Spec: appsv1.DeploymentSpec{
			Replicas: &replicas,
			Selector: &metav1.LabelSelector{
				MatchLabels: map[string]string{"app": "terminated-resource"},
			},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "terminated-resource"}},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{Name: "nginx", Image: "nginx"},
					},
				},
			},
		},
	}
	_, err := client.AppsV1().Deployments(namespace).Create(context.Background(), deploy, metav1.CreateOptions{})
	require.NoError(suite.T(), err)

	// ensure the running deployment and pod are collected by the agent
	expectAtLeastOneManifest{
		test: func(payload *aggregator.OrchestratorManifestPayload, manif manifest) bool {
			return manif.Kind == "Pod" && !payload.Manifest.IsTerminated &&
				strings.HasPrefix(manif.Metadata.Name, deploymentName) &&
				manif.Metadata.Namespace == namespace
		},
		message: "find a running pod: " + deploymentName,
		timeout: defaultTimeout,
	}.Assert(suite)
	expectAtLeastOneManifest{
		test: func(payload *aggregator.OrchestratorManifestPayload, manif manifest) bool {
			return manif.Kind == "Deployment" && !payload.Manifest.IsTerminated &&
				manif.Metadata.Name == deploymentName &&
				manif.Metadata.Namespace == namespace
		},
		message: "find a running deployment: " + deploymentName,
		timeout: defaultTimeout,
	}.Assert(suite)

	// delete the deployment
	err = client.AppsV1().Deployments(namespace).Delete(context.Background(), deploymentName, metav1.DeleteOptions{})
	require.NoError(suite.T(), err)

	// ensure the terminated deployment and pod are collected by the agent
	expectAtLeastOneManifest{
		test: func(payload *aggregator.OrchestratorManifestPayload, manif manifest) bool {
			return manif.Kind == "Pod" && payload.Manifest.IsTerminated &&
				strings.HasPrefix(manif.Metadata.Name, deploymentName) &&
				manif.Metadata.Namespace == namespace
		},
		message: "find a terminated pod: " + deploymentName,
		timeout: defaultTimeout,
	}.Assert(suite)
	expectAtLeastOneManifest{
		test: func(payload *aggregator.OrchestratorManifestPayload, manif manifest) bool {
			return manif.Kind == "Deployment" && payload.Manifest.IsTerminated &&
				manif.Metadata.Name == deploymentName &&
				manif.Metadata.Namespace == namespace
		},
		message: "find a terminated deployment: " + deploymentName,
		timeout: defaultTimeout,
	}.Assert(suite)
}
