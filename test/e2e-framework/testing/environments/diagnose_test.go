// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package environments

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	kubeoutput "github.com/DataDog/datadog-agent/test/e2e-framework/components/kubernetes"

	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/components"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/utils/common"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/utils/e2e/client/agentclient"
)

// stubAgent stands in for an agent client that Diagnose must not reach.
type stubAgent struct{ agentclient.Agent }

// TestDiagnoseNilClient diagnoses environments whose provisioning failed: the
// components exist, but a client the flare needs is nil.
func TestDiagnoseNilClient(t *testing.T) {
	envs := map[string]common.Diagnosable{
		"DockerHost agent client":  &DockerHost{RemoteHost: &components.RemoteHost{}, Docker: &components.RemoteHostDocker{}, Agent: &components.DockerAgent{}},
		"DockerHost docker client": &DockerHost{RemoteHost: &components.RemoteHost{}, Docker: &components.RemoteHostDocker{}, Agent: &components.DockerAgent{Client: stubAgent{}}},
		"Host agent client":        &Host{RemoteHost: &components.RemoteHost{}, Agent: &components.RemoteHostAgent{}},
		"Host remote host client":  &Host{RemoteHost: &components.RemoteHost{}, Agent: &components.RemoteHostAgent{Client: stubAgent{}}},
	}
	for name, env := range envs {
		t.Run(name, func(t *testing.T) {
			_, err := env.Diagnose(t.TempDir())
			assert.ErrorContains(t, err, "not initialized")
		})
	}
}

// TestKubernetesDiagnoseDownloadsLogsOnly checks that the Diagnose that runs after each failed test
// downloads the container logs of the Agent pods, and leaves the flares to FinalDiagnose.
func TestKubernetesDiagnoseDownloadsLogsOnly(t *testing.T) {
	agentPod := func(name, app string, containers ...corev1.ContainerStatus) *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: agentNamespace, Labels: map[string]string{"app": app}},
			Status:     corev1.PodStatus{ContainerStatuses: containers},
		}
	}
	env := newReadinessTestEnvironment(
		agentPod("agent-1", "agent", corev1.ContainerStatus{Name: "agent"}, corev1.ContainerStatus{Name: "trace-agent"}),
		agentPod("ccr-1", "ccr", corev1.ContainerStatus{Name: "agent", RestartCount: 1}),
	)
	env.Agent.LinuxClusterChecks = kubeoutput.KubernetesObjRefOutput{LabelSelectors: map[string]string{"app": "ccr"}}
	outputDir := t.TempDir()

	report, err := env.Diagnose(outputDir)

	require.NoError(t, err)
	assert.NotContains(t, report, " flare: ", "Diagnose must not take flares")
	for _, path := range []string{"agent-1/agent.log", "agent-1/trace-agent.log", "ccr-1/agent.log", "ccr-1/agent.previous.log"} {
		assert.FileExists(t, filepath.Join(outputDir, path))
	}
	entries, err := os.ReadDir(outputDir)
	require.NoError(t, err)
	assert.Len(t, entries, 2, "Diagnose must only write the directories of the two pods")
}
