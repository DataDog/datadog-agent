// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package main

import (
	"io/fs"
	"path"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// TestCatalog checks every workload of the catalog: its description, its manifests, and its build.
func TestCatalog(t *testing.T) {
	catalog, err := loadCatalog()
	if err != nil {
		t.Fatal(err)
	}
	if len(catalog) == 0 {
		t.Fatal("empty catalog")
	}
	categories := map[string]bool{"traces": true, "dogstatsd": true, "logs": true, "integrations": true, "nodes": true}
	for name, w := range catalog {
		t.Run(name, func(t *testing.T) {
			if !categories[w.Category] {
				t.Errorf("unknown category %q", w.Category)
			}
			if w.Summary == "" || w.Staging == "" || w.Source == "" {
				t.Error("summary, staging and source are required")
			}
			b, err := workloadsFS.ReadFile(path.Join("workloads", name, "manifests.yaml"))
			if err != nil {
				t.Fatal(err)
			}
			objects, err := decodeManifests(string(b))
			if err != nil {
				t.Fatal(err)
			}
			if len(objects) == 0 {
				t.Fatal("no manifests")
			}
			for _, obj := range objects {
				if obj.GetNamespace() != "" {
					t.Errorf("%s %s sets a namespace: workload up puts it in %s", obj.GetKind(), obj.GetName(), w.namespace())
				}
			}
			_, err = fs.Stat(workloadsFS, path.Join("workloads", name, "build", "Dockerfile"))
			hasBuild := err == nil
			if usesImage := strings.Contains(string(b), "${IMAGE}"); usesImage != hasBuild {
				t.Errorf("manifests use ${IMAGE}: %v, but build/Dockerfile exists: %v", usesImage, hasBuild)
			}
		})
	}
}

func TestDecodeManifests(t *testing.T) {
	objects, err := decodeManifests("---\napiVersion: v1\nkind: ConfigMap\nmetadata: {name: a}\n---\n\n---\napiVersion: apps/v1\nkind: Deployment\nmetadata: {name: b}\n")
	if err != nil {
		t.Fatal(err)
	}
	if len(objects) != 2 || objects[0].GetName() != "a" || objects[1].GetKind() != "Deployment" {
		t.Fatalf("unexpected objects: %v", objects)
	}
	if _, err := decodeManifests("apiVersion: v1\nkind: ConfigMap\n"); err == nil {
		t.Fatal("a manifest without a name must be rejected")
	}
}

func TestContentHash(t *testing.T) {
	a := contentHash(map[string][]byte{"Dockerfile": []byte("FROM x"), "app.py": []byte("print()")})
	b := contentHash(map[string][]byte{"app.py": []byte("print()"), "Dockerfile": []byte("FROM x")})
	if a != b {
		t.Fatal("the hash must not depend on the order of the files")
	}
	if a == contentHash(map[string][]byte{"Dockerfile": []byte("FROM y"), "app.py": []byte("print()")}) {
		t.Fatal("the hash must change with the content")
	}
	// A file's content must not be able to pass for another file's name.
	if contentHash(map[string][]byte{"a": []byte("b")}) == contentHash(map[string][]byte{"ab": nil}) {
		t.Fatal("ambiguous hash")
	}
}

func TestSelectWorkloads(t *testing.T) {
	catalog := map[string]workload{"a": {Name: "a"}, "b": {Name: "b"}}
	all, err := selectWorkloads(catalog, []string{"all"})
	if err != nil || len(all) != 2 {
		t.Fatalf("all: %v, %v", all, err)
	}
	if _, err := selectWorkloads(catalog, []string{"c"}); err == nil {
		t.Fatal("an unknown workload must be rejected")
	}
	if _, err := selectWorkloads(catalog, nil); err == nil {
		t.Fatal("no workload must be rejected")
	}
}

func TestOOMKilledSince(t *testing.T) {
	start := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	terminated := func(reason string, at time.Time) *corev1.ContainerStateTerminated {
		return &corev1.ContainerStateTerminated{Reason: reason, FinishedAt: metav1.NewTime(at)}
	}
	pod := func(name string, statuses ...corev1.ContainerStatus) corev1.Pod {
		return corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name}, Status: corev1.PodStatus{ContainerStatuses: statuses}}
	}
	pods := []corev1.Pod{
		// Restarted after an OOM kill during the check.
		pod("dda-agent", corev1.ContainerStatus{Name: "system-probe", LastTerminationState: corev1.ContainerState{Terminated: terminated("OOMKilled", start.Add(time.Minute))}},
			// Killed before the check: an earlier run's.
			corev1.ContainerStatus{Name: "agent", LastTerminationState: corev1.ContainerState{Terminated: terminated("OOMKilled", start.Add(-time.Minute))}},
			// Ended otherwise.
			corev1.ContainerStatus{Name: "trace-agent", LastTerminationState: corev1.ContainerState{Terminated: terminated("Error", start.Add(time.Minute))}}),
		// Killed and not restarted yet.
		pod("memhog", corev1.ContainerStatus{Name: "memhog", State: corev1.ContainerState{Terminated: terminated("OOMKilled", start.Add(2*time.Minute))}}),
	}
	got := oomKilledSince(pods, start)
	if len(got) != 2 || got[0] != "dda-agent/system-probe" || got[1] != "memhog/memhog" {
		t.Fatalf("unexpected OOM-killed containers: %v", got)
	}
}

func TestForProfile(t *testing.T) {
	selected := []workload{{Name: "redisdb"}, {Name: "dense-node-oom", Profile: profileDenseNodeOOM}}
	if got := forProfile(selected, ""); len(got) != 1 || got[0].Name != "redisdb" {
		t.Fatalf("without a profile: %v", got)
	}
	if got := forProfile(selected, profileDenseNodeOOM); len(got) != 2 {
		t.Fatalf("with the profile: %v", got)
	}
}

func TestNeedFakeintake(t *testing.T) {
	if needFakeintake([]workload{{Evidence: evidence{OOMKills: true}}}) {
		t.Fatal("OOM kills come from Kubernetes")
	}
	if !needFakeintake([]workload{{Evidence: evidence{OOMKills: true}}, {Evidence: evidence{LogService: "x"}}}) {
		t.Fatal("logs come from fakeintake")
	}
}

func TestNodeAgentOnNodes(t *testing.T) {
	ready := []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
	agent := corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "dda-agent", OwnerReferences: []metav1.OwnerReference{{Kind: "DaemonSet"}}},
		Spec:       corev1.PodSpec{NodeName: "worker"},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning, Conditions: ready},
	}
	clusterAgent := corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "dda-cluster-agent", OwnerReferences: []metav1.OwnerReference{{Kind: "ReplicaSet"}}},
		Spec:       corev1.PodSpec{NodeName: "worker"},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning, Conditions: ready},
	}
	nodes := nodesOf([]corev1.Pod{{Spec: corev1.PodSpec{NodeName: "worker"}}})
	if !nodeAgentOnNodes([]corev1.Pod{agent}, nodes) {
		t.Fatal("the node Agent runs on the workload's node")
	}
	// The Cluster Agent isn't a node Agent, nor is a node Agent elsewhere or not running.
	if nodeAgentOnNodes([]corev1.Pod{clusterAgent}, nodes) {
		t.Fatal("not a node Agent")
	}
	// Running with a crash-looping container: not ready.
	crashing := agent
	crashing.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionFalse}}
	if nodeAgentOnNodes([]corev1.Pod{crashing}, nodes) || nodeAgentOnNodes([]corev1.Pod{agent}, map[string]bool{"other": true}) {
		t.Fatal("no ready node Agent on the workload's node")
	}
}

func TestAgentChanges(t *testing.T) {
	pod := func(uid, name string, restarts int32) corev1.Pod {
		return corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{UID: types.UID(uid), Name: name},
			Status:     corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{Name: "system-probe", RestartCount: restarts}}},
		}
	}
	baseline := agentRestarts([]corev1.Pod{pod("1", "dda-agent-a", 2)})
	if got := agentChanges([]corev1.Pod{pod("1", "dda-agent-a", 2)}, baseline); len(got) != 0 {
		t.Fatalf("nothing changed: %v", got)
	}
	// A restart, whatever its last termination says by now.
	if got := agentChanges([]corev1.Pod{pod("1", "dda-agent-a", 3)}, baseline); len(got) != 1 || !strings.Contains(got[0], "restarted 1 times") {
		t.Fatalf("a restart: %v", got)
	}
	// A pod that replaced the one of the baseline.
	if got := agentChanges([]corev1.Pod{pod("2", "dda-agent-b", 0)}, baseline); len(got) != 1 || !strings.Contains(got[0], "created during the check") {
		t.Fatalf("a replaced pod: %v", got)
	}
}
