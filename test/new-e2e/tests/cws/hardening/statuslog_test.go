// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package hardening

import (
	"bufio"
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// statusLog keeps the status lines the Cluster Agent replicas log, as they log
// them: a restart or a leader change takes the logs of the deleted pods away.
type statusLog struct {
	mu    sync.Mutex
	lines []string
	seen  map[string]bool
}

const (
	statusLogPoll = 10 * time.Second
	// statusLogRead bounds the read of one pod's logs, so that a stuck
	// stream delays no other.
	statusLogRead = 20 * time.Second
)

// collectStatusLog reads the replicas' status lines every statusLogPoll,
// until the suite ends, however it ends.
func (s *hardeningSuite) collectStatusLog() {
	ctx, stop := context.WithCancel(context.Background())
	s.T().Cleanup(stop)
	s.statusLog = &statusLog{seen: map[string]bool{}}
	go func() {
		for {
			s.readStatusLines(ctx)
			select {
			case <-ctx.Done():
				return
			case <-time.After(statusLogPoll):
			}
		}
	}()
}

// keepStatusLog reads the replicas' status lines now: call it before
// deleting a Cluster Agent pod, whose logs go with it.
func (s *hardeningSuite) keepStatusLog() {
	ctx, cancel := context.WithTimeout(s.T().Context(), 2*statusLogRead)
	defer cancel()
	s.readStatusLines(ctx)
}

// readStatusLines adds the status lines every Cluster Agent pod logged since
// the suite started. Errors are left for the next poll.
func (s *hardeningSuite) readStatusLines(ctx context.Context) {
	selector := metav1.ListOptions{LabelSelector: s.dca.selector}
	pods, err := s.client.CoreV1().Pods(s.dca.namespace).List(ctx, selector)
	if err != nil {
		return
	}
	for _, pod := range pods.Items {
		s.readPodStatusLines(ctx, pod.Name)
	}
}

func (s *hardeningSuite) readPodStatusLines(ctx context.Context, pod string) {
	ctx, cancel := context.WithTimeout(ctx, statusLogRead)
	defer cancel()
	since := metav1.NewTime(s.suiteStart)
	stream, err := s.client.CoreV1().Pods(s.dca.namespace).GetLogs(pod, &corev1.PodLogOptions{Container: "cluster-agent", SinceTime: &since}).Stream(ctx)
	if err != nil {
		return
	}
	defer stream.Close()
	scanner := bufio.NewScanner(stream)
	scanner.Buffer(nil, 1<<20)
	for scanner.Scan() {
		if line := scanner.Text(); strings.Contains(line, "hardening policy ") {
			s.statusLog.add(line)
		}
	}
}

func (l *statusLog) add(line string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.seen[line] {
		l.seen[line] = true
		l.lines = append(l.lines, line)
	}
}

// leaderLogged reports whether a replica logged, since the suite started, a
// status line "hardening policy <policy> on <namespace>/<name>: <status>",
// where status is a regular expression. It reads what the collector kept.
func (s *hardeningSuite) leaderLogged(policy, name, status string) bool {
	re := regexp.MustCompile(regexp.QuoteMeta(fmt.Sprintf("hardening policy %s on %s/%s: ", policy, s.namespace, name)) + status)
	s.statusLog.mu.Lock()
	defer s.statusLog.mu.Unlock()
	return slices.ContainsFunc(s.statusLog.lines, re.MatchString)
}
