// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package main

import (
	"context"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/yaml"

	fakeintakeclient "github.com/DataDog/datadog-agent/test/fakeintake/client"
)

const (
	churnNamespace = "environment-churn"
	churnService   = "environment-churn"
)

var churnLine = regexp.MustCompile(`environment-churn run=(\S+) pod=(\d+)`)

// podChurn creates short-lived pods that each write one log line, then waits for those
// lines in fakeintake. It reproduces the shape of a regression where Autodiscovery
// missed short-lived pods and their logs were lost: the coverage it reports is the
// fraction of pods whose line made it.
func podChurn(env *sandboxEnv, c churnFlags) (map[string]any, error) {
	ctx := context.Background()
	k8s := env.KubernetesCluster.Client()
	runID := strconv.FormatInt(time.Now().Unix(), 36)
	started := time.Now()

	if _, err := k8s.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: churnNamespace}}, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
		return nil, fmt.Errorf("creating namespace %s: %w", churnNamespace, err)
	}

	if c.pods <= 0 {
		return nil, fmt.Errorf("--pods must be positive, got %d", c.pods)
	}
	sleepSeconds := strconv.FormatFloat(c.lifetime.Seconds(), 'f', -1, 64)
	var deletions sync.WaitGroup
	for i := range c.pods {
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:   fmt.Sprintf("churn-%s-%d", runID, i),
				Labels: map[string]string{"app": "environment-churn", "run": runID},
				Annotations: map[string]string{
					"ad.datadoghq.com/churn.logs": fmt.Sprintf(`[{"source":"environment","service":%q}]`, churnService),
				},
			},
			Spec: corev1.PodSpec{
				RestartPolicy:                 corev1.RestartPolicyNever,
				TerminationGracePeriodSeconds: new(int64),
				Containers: []corev1.Container{{
					Name:    "churn",
					Image:   c.image,
					Command: []string{"sh", "-c", fmt.Sprintf("echo 'environment-churn run=%s pod=%d'; sleep %s", runID, i, sleepSeconds)},
				}},
			},
		}
		for k, v := range c.extraAnnotations {
			pod.Annotations[k] = v
		}
		if _, err := k8s.CoreV1().Pods(churnNamespace).Create(ctx, pod, metav1.CreateOptions{}); err != nil {
			_ = k8s.CoreV1().Pods(churnNamespace).DeleteCollection(ctx, metav1.DeleteOptions{}, metav1.ListOptions{LabelSelector: "run=" + runID})
			return nil, fmt.Errorf("creating pod %s: %w", pod.Name, err)
		}
		if c.deleteAfter > 0 {
			// Like a busy batch node, where finished pods go away quickly: their log files
			// under /var/log/pods go with them, so a late Agent can no longer catch up.
			name := pod.Name
			deletions.Add(1)
			time.AfterFunc(c.deleteAfter, func() {
				defer deletions.Done()
				_ = k8s.CoreV1().Pods(churnNamespace).Delete(ctx, name, metav1.DeleteOptions{GracePeriodSeconds: new(int64)})
			})
		}
		time.Sleep(c.interval)
	}
	deletions.Wait()
	createdSeconds := time.Since(started).Seconds()

	fi := env.FakeIntake.Client()
	seen := map[string]bool{}
	// The error of the last query: each successful one returns every log received so far, so only a
	// last query that succeeded tells how many pods' lines made it.
	var lastErr error
	deadline := time.Now().Add(c.timeout)
	for {
		logs, err := fi.FilterLogs(churnService, fakeintakeclient.WithMessageContaining("run="+runID))
		lastErr = err
		if err != nil {
			fmt.Fprintln(os.Stderr, "querying fakeintake:", err)
		}
		for _, l := range logs {
			if m := churnLine.FindStringSubmatch(l.Message); m != nil && m[1] == runID {
				seen[m[2]] = true
			}
		}
		if len(seen) >= c.pods || time.Now().After(deadline) {
			break
		}
		time.Sleep(5 * time.Second)
	}

	// Leave nothing behind for the next run; deleting the pods is best effort.
	_ = k8s.CoreV1().Pods(churnNamespace).DeleteCollection(ctx, metav1.DeleteOptions{}, metav1.ListOptions{LabelSelector: "run=" + runID})

	if err := churnObservationError(len(seen), c.pods, lastErr); err != nil {
		return nil, err
	}
	coverage := float64(len(seen)) / float64(c.pods)
	res := map[string]any{
		"step":                "churn",
		"run_id":              runID,
		"pods":                c.pods,
		"pods_with_logs":      len(seen),
		"coverage":            coverage,
		"min_coverage":        c.minCoverage,
		"pass":                coverage >= c.minCoverage,
		"create_seconds":      createdSeconds,
		"churn_total_seconds": time.Since(started).Seconds(),
	}
	if coverage < c.minCoverage {
		return res, fmt.Errorf("only %d/%d short-lived pods had their log line in fakeintake (coverage %.2f < %.2f)", len(seen), c.pods, coverage, c.minCoverage)
	}
	return res, nil
}

func readValues(path string) (map[string]any, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	values := map[string]any{}
	if err := yaml.Unmarshal(b, &values); err != nil {
		return nil, fmt.Errorf("parsing %s: %w", path, err)
	}
	return values, nil
}

// deepMerge merges src into dst, src winning, and returns dst.
func deepMerge(dst, src map[string]any) map[string]any {
	for k, v := range src {
		if sm, ok := v.(map[string]any); ok {
			if dm, ok := dst[k].(map[string]any); ok {
				dst[k] = deepMerge(dm, sm)
				continue
			}
		}
		dst[k] = v
	}
	return dst
}

// churnObservationError returns an error when the coverage of a churn run can't be told: some pods' lines
// are missing, and the last fakeintake query failed, so they may have reached it. A low coverage then
// says nothing about the Agent: `repro` must not read it as an affected version failing its check.
func churnObservationError(seen, pods int, lastErr error) error {
	if seen >= pods || lastErr == nil {
		return nil
	}
	return fmt.Errorf("the last fakeintake query failed with %d/%d pods' lines seen, so the coverage is unknown and the run inconclusive: %w", seen, pods, lastErr)
}
