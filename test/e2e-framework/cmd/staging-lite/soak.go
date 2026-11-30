// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	e2eclient "github.com/DataDog/datadog-agent/test/e2e-framework/testing/utils/e2e/client"
)

// soakDuration is how long soak scenarios measure each variant (repro --soak).
var soakDuration = 40 * time.Minute

// otelAgentGrowthLimitMB is the anonymous memory growth of otel-agent, between the end of the
// warm-up and the end of the soak, above which the scenario calls the variant unhealthy.
//
// Calibration is pending: the growth shows over hours rather than minutes, so the report gives
// the full curve of both variants to judge from.
const otelAgentGrowthLimitMB = 60

const telemetrygenImage = "ghcr.io/open-telemetry/opentelemetry-collector-contrib/telemetrygen:v0.130.0"

func init() {
	scenarios["otel-agent-malloc-arenas"] = scenario{
		name: "otel-agent-malloc-arenas",
		summary: "glibc keeps the C memory otel-agent freed in per-thread malloc arenas, whose number grows with the CPU count " +
			"(8 per core): RSS climbs, worst on FIPS through OpenSSL, and OOMs. Fixed by capping the arenas.",
		flavor: "big-cpu",
		// FIPS shows the growth best: OpenSSL work from many threads.
		bad:  variant{Agent: "7.86.0-rc.3-fips-full", ClusterAgent: "7.86.0-rc.3"},
		good: variant{Agent: "7.86.0-fips-full", ClusterAgent: "7.86.0"},
		values: map[string]any{
			"datadog": map[string]any{
				"otelCollector": map[string]any{"enabled": true, "useStandaloneImage": false},
			},
		},
		check: checkOtelAgentMemory,
		// The regression leaves no log line: the memory curve is the evidence.
		evidence:     regexp.MustCompile(`a^`),
		logContainer: "otel-agent",
	}
}

// checkOtelAgentMemory drives steady OTLP traffic into the node's otel-agent and samples the
// anonymous memory of its container every minute for soakDuration.
func checkOtelAgentMemory(env *sandboxEnv, runID string) (bool, map[string]any, error) {
	const ns = "environment-otlp"
	if err := ensureNamespace(env, ns); err != nil {
		return false, nil, err
	}
	k8s := env.KubernetesCluster.Client()
	ctx := context.Background()
	hostIP := corev1.EnvVar{Name: "HOST_IP", ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{FieldPath: "status.hostIP"}}}
	// Metrics and traces with enough attributes and workers to keep otel-agent's exporters busy.
	generators := map[string][]string{
		"metrics-sum":   {"metrics", "--metric-type", "Sum", "--rate", "500", "--workers", "8"},
		"metrics-gauge": {"metrics", "--metric-type", "Gauge", "--rate", "500", "--workers", "8"},
		"traces":        {"traces", "--rate", "200", "--workers", "8"},
	}
	for name, args := range generators {
		args = append(args,
			"--otlp-endpoint", "$(HOST_IP):4317", "--otlp-insecure", "--duration", (soakDuration + 5*time.Minute).String(),
			"--otlp-attributes", `run="`+runID+`"`, "--telemetry-attributes", `generator="`+name+`"`)
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "otlp-" + name + "-" + runID, Labels: map[string]string{"run": runID}},
			Spec: corev1.PodSpec{
				RestartPolicy: corev1.RestartPolicyNever,
				Containers:    []corev1.Container{{Name: "telemetrygen", Image: telemetrygenImage, Args: args, Env: []corev1.EnvVar{hostIP}}},
			},
		}
		if _, err := k8s.CoreV1().Pods(ns).Create(ctx, pod, metav1.CreateOptions{}); err != nil {
			return false, nil, err
		}
	}
	defer func() {
		_ = k8s.CoreV1().Pods(ns).DeleteCollection(ctx, metav1.DeleteOptions{}, metav1.ListOptions{LabelSelector: "run=" + runID})
	}()

	// An otel-agent that receives nothing doesn't grow either: without traffic, there's no verdict.
	if err := waitForOTLPTraffic(env); err != nil {
		return false, nil, err
	}

	pods, err := k8s.CoreV1().Pods(agentNamespace).List(ctx, metav1.ListOptions{LabelSelector: "app=dda-linux-datadog"})
	if err != nil {
		return false, nil, fmt.Errorf("finding the node Agent pod: %w", err)
	}
	if len(pods.Items) == 0 {
		return false, nil, errors.New("no node Agent pod found")
	}
	agentPod := pods.Items[0].Name

	const warmUp = 5 * time.Minute
	var samples []map[string]any
	var afterWarmUp, last float64 = -1, -1
	start := time.Now()
	for elapsed := time.Duration(0); elapsed <= soakDuration; elapsed = time.Since(start) {
		mb, err := otelAgentAnonMB(env.KubernetesCluster.KubernetesClient, agentPod)
		if err != nil {
			// A restart of otel-agent (an OOM kill, say) shows as a failed read: keep sampling.
			fmt.Fprintln(os.Stderr, "reading otel-agent memory:", err)
		} else {
			samples = append(samples, map[string]any{"minute": int(elapsed.Minutes()), "anon_mb": mb})
			if afterWarmUp < 0 && elapsed >= warmUp {
				afterWarmUp = mb
			}
			last = mb
		}
		time.Sleep(time.Minute)
	}
	restarts := 0
	if p, err := k8s.CoreV1().Pods(agentNamespace).Get(ctx, agentPod, metav1.GetOptions{}); err == nil {
		for _, cs := range p.Status.ContainerStatuses {
			if cs.Name == "otel-agent" {
				restarts = int(cs.RestartCount)
			}
		}
	}
	if afterWarmUp < 0 || last < 0 {
		return false, map[string]any{"samples": samples}, fmt.Errorf("not enough otel-agent memory samples over %s", soakDuration)
	}
	growth := last - afterWarmUp
	details := map[string]any{
		"soak":             soakDuration.String(),
		"anon_mb_warm":     afterWarmUp,
		"anon_mb_end":      last,
		"growth_mb":        growth,
		"growth_limit_mb":  otelAgentGrowthLimitMB,
		"otel_restarts":    restarts,
		"samples":          samples,
		"calibration_note": "the growth limit isn't calibrated yet: compare both variants' curves",
	}
	return growth <= otelAgentGrowthLimitMB && restarts == 0, details, nil
}

// otelAgentAnonMB reads the anonymous memory of the otel-agent container from its cgroup: the
// memory glibc keeps in its arenas counts there, unlike in the Go heap.
func otelAgentAnonMB(k *e2eclient.KubernetesClient, pod string) (float64, error) {
	stdout, _, err := k.PodExec(agentNamespace, pod, "otel-agent", []string{"cat", "/sys/fs/cgroup/memory.stat"})
	if err != nil {
		return 0, err
	}
	for _, line := range strings.Split(stdout, "\n") {
		if v, ok := strings.CutPrefix(line, "anon "); ok {
			bytes, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
			if err != nil {
				return 0, err
			}
			return bytes / (1 << 20), nil
		}
	}
	return 0, fmt.Errorf("no anon line in memory.stat of otel-agent")
}

// waitForOTLPTraffic waits for telemetrygen's metrics (named "gen") to reach fakeintake, which
// shows they went through otel-agent. fakeintake is flushed before each variant, so they are this
// run's.
func waitForOTLPTraffic(env *sandboxEnv) error {
	deadline := time.Now().Add(5 * time.Minute)
	for time.Now().Before(deadline) {
		series, err := env.FakeIntake.Client().FilterMetrics("gen")
		if err == nil && len(series) > 0 {
			return nil
		}
		time.Sleep(15 * time.Second)
	}
	return errors.New("no OTLP metric reached fakeintake through otel-agent within 5 minutes: the run is inconclusive")
}
