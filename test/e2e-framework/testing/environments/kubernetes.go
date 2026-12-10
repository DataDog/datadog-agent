// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package environments

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/fields"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/agent"
	"github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/fakeintake"
	"github.com/DataDog/datadog-agent/test/e2e-framework/components/kubernetes"
	"github.com/DataDog/datadog-agent/test/e2e-framework/scenarios/outputs"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/components"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/utils/common"
)

// Kubernetes is an environment that contains a Kubernetes cluster, the Agent and a FakeIntake.
type Kubernetes struct {
	CoverageBase
	// Components
	KubernetesCluster *components.KubernetesCluster
	FakeIntake        *components.FakeIntake
	Agent             *components.KubernetesAgent
}

// Ensure Kubernetes implements the KubernetesOutputs interface
var _ outputs.KubernetesOutputs = (*Kubernetes)(nil)

var (
	_ common.Diagnosable      = (*Kubernetes)(nil)
	_ common.FinalDiagnosable = (*Kubernetes)(nil)
)

// KubernetesClusterOutput implements eks.KubernetesOutputs
func (e *Kubernetes) KubernetesClusterOutput() *kubernetes.ClusterOutput {
	if e.KubernetesCluster == nil {
		e.KubernetesCluster = &components.KubernetesCluster{}
	}
	return &e.KubernetesCluster.ClusterOutput
}

// FakeIntakeOutput implements eks.KubernetesOutputs
func (e *Kubernetes) FakeIntakeOutput() *fakeintake.FakeintakeOutput {
	if e.FakeIntake == nil {
		e.FakeIntake = &components.FakeIntake{}
	}
	return &e.FakeIntake.FakeintakeOutput
}

// KubernetesAgentOutput implements eks.KubernetesOutputs
func (e *Kubernetes) KubernetesAgentOutput() *agent.KubernetesAgentOutput {
	if e.Agent == nil {
		e.Agent = &components.KubernetesAgent{}
	}
	return &e.Agent.KubernetesAgentOutput
}

// DisableFakeIntake implements eks.KubernetesOutputs
func (e *Kubernetes) DisableFakeIntake() {
	e.FakeIntake = nil
}

// DisableAgent implements eks.KubernetesOutputs
func (e *Kubernetes) DisableAgent() {
	e.Agent = nil
}

// agentWorkload is a workload of the Agent, whose pods the diagnose covers.
type agentWorkload struct {
	name      string // e.g. "Cluster Agent"
	ref       kubernetes.KubernetesObjRefOutput
	binary    string // agent binary, which takes the flare
	container string // container that runs the binary
}

func (e *Kubernetes) agentWorkloads() []agentWorkload {
	return []agentWorkload{
		{name: "Linux node agent", ref: e.Agent.LinuxNodeAgent, binary: "agent", container: "agent"},
		{name: "Windows node agent", ref: e.Agent.WindowsNodeAgent, binary: "agent.exe", container: "agent"},
		{name: "Cluster Agent", ref: e.Agent.LinuxClusterAgent, binary: "datadog-cluster-agent", container: "cluster-agent"},
		{name: "Cluster Checks Runner", ref: e.Agent.LinuxClusterChecks, binary: "agent", container: "agent"},
	}
}

// Diagnose downloads the container logs of the Agent pods after each failed test. Logs are read
// through the Kubernetes API, without loading the agents (see common.FinalDiagnosable).
func (e *Kubernetes) Diagnose(outputDir string) (string, error) {
	return e.diagnoseAgentPods("Kubernetes Diagnose", outputDir, func(ctx context.Context, _ agentWorkload, pod v1.Pod) string {
		return e.downloadContainerLogs(ctx, pod, outputDir)
	})
}

// FinalDiagnose takes a flare in each Agent pod, once, at the end of a suite in which a test failed
// (see common.FinalDiagnosable).
func (e *Kubernetes) FinalDiagnose(outputDir string) (string, error) {
	return e.diagnoseAgentPods("Kubernetes final diagnose", outputDir, func(_ context.Context, w agentWorkload, pod v1.Pod) string {
		if podRejectsExec(pod) {
			return gkeAutopilotNoFlareMessage
		}
		flarePath, err := e.generateAndDownloadAgentFlare(w.binary, pod, w.container, outputDir)
		if err != nil {
			return fmt.Sprintf("Failed to generate and download %s flare: %s\n", w.name, err)
		}
		return "Downloaded flare: " + flarePath
	})
}

// diagnoseAgentPods runs diagnosePod on each pod of the Agent workloads and returns the report.
func (e *Kubernetes) diagnoseAgentPods(title string, outputDir string, diagnosePod func(context.Context, agentWorkload, v1.Pod) string) (string, error) {
	fmt.Println(title, "will be written to", outputDir)
	if e.KubernetesCluster == nil {
		return "", errors.New("KubernetesCluster component is not initialized")
	}
	if e.Agent == nil {
		return "", errors.New("Agent component is not initialized")
	}
	if e.KubernetesCluster.KubernetesClient == nil {
		return "", errors.New("KubernetesClient component is not initialized")
	}
	ctx := context.Background()

	output := []string{"==== " + title + " ===="}
	for _, w := range e.agentWorkloads() {
		output = append(output, "==== "+w.name+" pods ====")
		pods, err := e.KubernetesCluster.Client().CoreV1().Pods(cmp.Or(w.ref.Namespace, agentNamespace)).List(ctx, metav1.ListOptions{
			LabelSelector: fields.OneTermEqualSelector("app", w.ref.LabelSelectors["app"]).String(),
		})
		if err != nil {
			output = append(output, fmt.Sprintf("Failed to list %s pods: %s\n", w.name, err))
			continue
		}
		if len(pods.Items) == 0 {
			output = append(output, "No "+w.name+" pods found")
		}
		for _, pod := range pods.Items {
			output = append(output, fmt.Sprintf("Pod %s:\n", pod.Name), diagnosePod(ctx, w, pod))
		}
	}
	return strings.Join(output, "\n"), nil
}

// gkeAutopilotNoConnectAnnotation is set by GKE Autopilot on allowlisted Datadog pods. When
// present, GKE Warden denies exec/connect to the pod, so the flare command (run via PodExec)
// cannot succeed.
const gkeAutopilotNoConnectAnnotation = "autopilot.gke.io/no-connect"

// gkeAutopilotNoFlareMessage replaces the (always-failing) flare error for such pods.
const gkeAutopilotNoFlareMessage = "Skipping flare: GKE Autopilot blocks exec into this pod (" + gkeAutopilotNoConnectAnnotation + "=true)\n"

// podRejectsExec reports whether GKE Autopilot blocks exec/connect to the pod, which makes
// flare generation impossible.
func podRejectsExec(pod v1.Pod) bool {
	return pod.Annotations[gkeAutopilotNoConnectAnnotation] == "true"
}

// containerLogsTimeout bounds each container log download, so a stalled stream cannot block Diagnose.
const containerLogsTimeout = 30 * time.Second

// downloadContainerLogs writes the logs of every container of the pod to <outputDir>/<pod>/<container>.log,
// plus <container>.previous.log for restarted containers. Reading logs does not need exec.
func (e *Kubernetes) downloadContainerLogs(ctx context.Context, pod v1.Pod, outputDir string) string {
	dir := filepath.Join(outputDir, pod.Name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Sprintf("Failed to create %s: %s\n", dir, err)
	}
	var output []string
	for _, status := range slices.Concat(pod.Status.InitContainerStatuses, pod.Status.ContainerStatuses) {
		output = append(output, e.saveContainerLogs(ctx, pod, status.Name, false, filepath.Join(dir, status.Name+".log")))
		if status.RestartCount > 0 {
			output = append(output, e.saveContainerLogs(ctx, pod, status.Name, true, filepath.Join(dir, status.Name+".previous.log")))
		}
	}
	return strings.Join(output, "\n") + "\n"
}

func (e *Kubernetes) saveContainerLogs(ctx context.Context, pod v1.Pod, container string, previous bool, path string) string {
	if err := e.writeContainerLogs(ctx, pod, container, previous, path); err != nil {
		return fmt.Sprintf("Failed to download %s: %s", path, err)
	}
	return "Downloaded container logs: " + path
}

func (e *Kubernetes) writeContainerLogs(ctx context.Context, pod v1.Pod, container string, previous bool, path string) error {
	ctx, cancel := context.WithTimeout(ctx, containerLogsTimeout)
	defer cancel()
	logs, err := e.KubernetesCluster.Client().CoreV1().Pods(pod.Namespace).GetLogs(pod.Name, &v1.PodLogOptions{Container: container, Previous: previous}).Stream(ctx)
	if err != nil {
		return err
	}
	defer logs.Close()
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = io.Copy(f, logs)
	return err
}

func (e *Kubernetes) generateAndDownloadAgentFlare(agentBinary string, pod v1.Pod, container string, outputDir string) (string, error) {
	stdout, stderr, err := e.KubernetesCluster.KubernetesClient.PodExec(pod.Namespace, pod.Name, container, []string{agentBinary, "flare", "--email", "e2e-tests@datadog-agent", "--send"})
	flareOutput := strings.Join([]string{stdout, stderr}, "\n")
	if err != nil {
		flareOutput = fmt.Sprintf("%s\n%s", flareOutput, err.Error())
	}
	// find <path to flare>.zip in flare command output
	// (?m) is a flag that allows ^ and $ to match the beginning and end of each line
	re := regexp.MustCompile(`(?m)^(.+\.zip) is going to be uploaded to Datadog$`)
	matches := re.FindStringSubmatch(flareOutput)
	if len(matches) < 2 {
		return "", fmt.Errorf("Failed to find flare path in output: %s", flareOutput)
	}
	flarePath := matches[1]
	err = e.KubernetesCluster.KubernetesClient.DownloadFromPod(pod.Namespace, pod.Name, container, flarePath, strings.Join([]string{outputDir, pod.Name}, "/"))
	if err != nil {
		return "", fmt.Errorf("failed to download flare archive: %w", err)
	}
	return flarePath, nil
}

type podType int

const (
	podTypeLinux podType = iota
	podTypeWindows
	podTypeClusterAgent
)

// Should return the coverage commands for each pod and each container
func (e *Kubernetes) getAgentCoverageCommands(podType podType) []CoverageTargetSpec {
	var targets []CoverageTargetSpec
	switch podType {
	case podTypeWindows:
		targets = []CoverageTargetSpec{
			{
				AgentName:       "agent",
				CoverageCommand: []string{"agent.exe", "coverage", "generate"},
				Required:        true,
			},
			{
				AgentName:       "trace-agent",
				CoverageCommand: []string{"trace-agent.exe", "coverage", "generate"},
				Required:        false,
			},
			{
				AgentName:       "process-agent",
				CoverageCommand: []string{"process-agent.exe", "coverage", "generate"},
				Required:        false,
			},
			{
				AgentName:       "security-agent",
				CoverageCommand: []string{"security-agent.exe", "coverage", "generate"},
				Required:        false,
			},
			{
				AgentName:       "system-probe",
				CoverageCommand: []string{"system-probe.exe", "coverage", "generate"},
				Required:        false,
			},
			{
				AgentName:       "otel-agent",
				CoverageCommand: []string{"otel-agent.exe", "coverage"},
				Required:        false,
			},
		}
	case podTypeClusterAgent:
		targets = []CoverageTargetSpec{
			{
				AgentName:       "cluster-agent",
				CoverageCommand: []string{"datadog-cluster-agent", "coverage", "generate"},
				Required:        true,
			},
		}
	default:
		targets = []CoverageTargetSpec{
			{
				AgentName:       "agent",
				CoverageCommand: []string{"agent", "coverage", "generate"},
				Required:        true,
			},
			{
				AgentName:       "trace-agent",
				CoverageCommand: []string{"trace-agent", "coverage", "generate", "-c", "/etc/datadog-agent/datadog.yaml"},
				Required:        false,
			},
			{
				AgentName:       "process-agent",
				CoverageCommand: []string{"process-agent", "coverage", "generate"},
				Required:        false,
			},
			{
				AgentName:       "security-agent",
				CoverageCommand: []string{"security-agent", "coverage", "generate"},
				Required:        false,
			},
			{
				AgentName:       "system-probe",
				CoverageCommand: []string{"system-probe", "coverage", "generate"},
				Required:        false,
			},
			{
				AgentName:       "otel-agent",
				CoverageCommand: []string{"otel-agent", "coverage"},
				Required:        false,
			},
		}
	}
	e.applyCoverageOverrides(targets)
	return targets
}

// Coverage generates a coverage report for each pod and container
func (e *Kubernetes) Coverage(outputDir string) (string, error) {
	if e.KubernetesCluster == nil {
		return "KubernetesCluster component is not initialized, skipping coverage", nil
	}
	if e.Agent == nil {
		return "Agent component is not initialized, skipping coverage", nil
	}
	if e.KubernetesCluster.KubernetesClient == nil {
		return "KubernetesClient component is not initialized, skipping coverage", nil
	}

	errs := []error{}
	ctx := context.Background()
	outStr := []string{"===== Coverage ====="}

	// Process Linux pods
	if e.Agent.LinuxNodeAgent.LabelSelectors == nil {
		outStr = append(outStr, "LinuxNodeAgent not initialized, skipping Linux pod coverage")
	} else if linuxPods, err := e.KubernetesCluster.Client().CoreV1().Pods("datadog").List(ctx, metav1.ListOptions{
		LabelSelector: fields.OneTermEqualSelector("app", e.Agent.LinuxNodeAgent.LabelSelectors["app"]).String(),
	}); err != nil {
		outStr = append(outStr, "Failed to list linux pods: "+err.Error())
	} else {
		if len(linuxPods.Items) >= 1 {
			outStr = append(outStr, "==== Linux pods ====")
		}
		for _, pod := range linuxPods.Items {
			outStr = append(outStr, fmt.Sprintf("Pod %s:", pod.Name))
			result, err := e.generateAndDownloadCoverageForPod(pod, podTypeLinux, outputDir)
			if err != nil {
				errs = append(errs, err)
			}
			outStr = append(outStr, result)
		}
	}

	// Process Windows pods
	if e.Agent.WindowsNodeAgent.LabelSelectors == nil {
		outStr = append(outStr, "WindowsNodeAgent not initialized, skipping Windows pod coverage")
	} else if windowsPods, err := e.KubernetesCluster.Client().CoreV1().Pods("datadog").List(ctx, metav1.ListOptions{
		LabelSelector: fields.OneTermEqualSelector("app", e.Agent.WindowsNodeAgent.LabelSelectors["app"]).String(),
	}); err != nil {
		outStr = append(outStr, "Failed to list windows pods: "+err.Error())
	} else {
		if len(windowsPods.Items) >= 1 {
			outStr = append(outStr, "==== Windows pods ====")
		}
		for _, pod := range windowsPods.Items {
			result, err := e.generateAndDownloadCoverageForPod(pod, podTypeWindows, outputDir)
			if err != nil {
				errs = append(errs, err)
			}
			outStr = append(outStr, result)
		}
	}

	// Process Cluster Agent pods
	if e.Agent.LinuxClusterAgent.LabelSelectors == nil {
		outStr = append(outStr, "LinuxClusterAgent not initialized, skipping Cluster Agent pod coverage")
	} else if clusterAgentPods, err := e.KubernetesCluster.Client().CoreV1().Pods("datadog").List(ctx, metav1.ListOptions{
		LabelSelector: fields.OneTermEqualSelector("app", e.Agent.LinuxClusterAgent.LabelSelectors["app"]).String(),
	}); err != nil {
		outStr = append(outStr, "Failed to list cluster agent pods: "+err.Error())
	} else {
		if len(clusterAgentPods.Items) >= 1 {
			outStr = append(outStr, "==== Cluster Agent pods ====")
		}
		for _, pod := range clusterAgentPods.Items {
			result, err := e.generateAndDownloadCoverageForPod(pod, podTypeClusterAgent, outputDir)
			if err != nil {
				errs = append(errs, err)
			}
			outStr = append(outStr, result)
		}
	}

	if len(errs) > 0 {
		return strings.Join(outStr, "\n"), errors.Join(errs...)
	}
	return strings.Join(outStr, "\n"), nil
}

func (e *Kubernetes) generateAndDownloadCoverageForPod(pod v1.Pod, podType podType, outputDir string) (string, error) {
	commandCoverages := e.getAgentCoverageCommands(podType)
	outStr := []string{}
	errs := []error{}
	for _, target := range commandCoverages {
		outStr = append(outStr, fmt.Sprintf("Container %s:", target.AgentName))
		stdout, stderr, err := e.KubernetesCluster.KubernetesClient.PodExec(pod.Namespace, pod.Name, target.AgentName, target.CoverageCommand)
		output := strings.Join([]string{stdout, stderr}, "\n")
		if err != nil {
			outStr, errs = updateErrorOutput(target, outStr, errs, err.Error())
			continue
		}
		// find coverage folder in command output
		re := regexp.MustCompile(`(?m)Coverage written to (.+)$`)
		matches := re.FindStringSubmatch(output)
		if len(matches) < 2 {
			outStr, errs = updateErrorOutput(target, outStr, errs, "output does not contain the path to the coverage folder, output: "+output)
			continue
		}
		err = e.KubernetesCluster.KubernetesClient.DownloadFromPod(pod.Namespace, pod.Name, target.AgentName, matches[1], outputDir+"/coverage")
		if err != nil {
			outStr, errs = updateErrorOutput(target, outStr, errs, err.Error())
			continue
		}
		outStr = append(outStr, "Downloaded coverage folder: "+matches[1])
	}
	if len(errs) > 0 {
		return strings.Join(outStr, "\n"), errors.Join(errs...)
	}
	return strings.Join(outStr, "\n"), nil
}
