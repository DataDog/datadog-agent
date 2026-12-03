// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package hardening

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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
	// statusLogRead bounds a read of one pod's logs in a poll, and of all the
	// pods' logs in one attempt to keep them, so that a stuck stream delays
	// neither the next poll nor the next attempt.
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
			s.pollStatusLines(ctx)
			select {
			case <-ctx.Done():
				return
			case <-time.After(statusLogPoll):
			}
		}
	}()
}

// keepStatusLog reads the status lines of pods now, and stops the test if it
// can't: call it before deleting Cluster Agent pods, whose logs go with them.
func (s *hardeningSuite) keepStatusLog(pods ...string) {
	s.T().Helper()
	kept := s.eventually(func(c *assert.CollectT) {
		ctx, cancel := context.WithTimeout(s.T().Context(), statusLogRead)
		defer cancel()
		for _, pod := range pods {
			require.NoError(c, s.readStatusLines(ctx, pod), "logs of %s", pod)
		}
	}, time.Minute, "cannot keep the Cluster Agent's status lines")
	if !kept {
		s.T().FailNow()
	}
}

// pollStatusLines reads the status lines of every Cluster Agent pod. Errors
// are left for the next poll.
func (s *hardeningSuite) pollStatusLines(ctx context.Context) {
	list, cancel := context.WithTimeout(ctx, statusLogRead)
	defer cancel()
	pods, err := s.client.CoreV1().Pods(s.dca.namespace).List(list, metav1.ListOptions{LabelSelector: s.dca.selector})
	if err != nil {
		return
	}
	for _, pod := range pods.Items {
		read, done := context.WithTimeout(ctx, statusLogRead)
		_ = s.readStatusLines(read, pod.Name)
		done()
	}
}

// readStatusLines adds the status lines pod logged since the suite started.
func (s *hardeningSuite) readStatusLines(ctx context.Context, pod string) error {
	since := metav1.NewTime(s.suiteStart)
	stream, err := s.client.CoreV1().Pods(s.dca.namespace).GetLogs(pod, &corev1.PodLogOptions{Container: "cluster-agent", SinceTime: &since}).Stream(ctx)
	if err != nil {
		return err
	}
	defer stream.Close()
	reader := bufio.NewReader(stream)
	for {
		line, err := reader.ReadString('\n')
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		if strings.Contains(line, "hardening policy ") {
			s.statusLog.add(strings.TrimSuffix(line, "\n"))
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
