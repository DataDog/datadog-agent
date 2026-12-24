// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path"
	"sort"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/discovery/cached/memory"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/restmapper"
	"sigs.k8s.io/yaml"

	"github.com/DataDog/datadog-agent/test/fakeintake/aggregator"
	fakeintakeclient "github.com/DataDog/datadog-agent/test/fakeintake/client"
)

// workloadsFS holds the catalog: one directory per workload, with a workload.yaml describing it, a
// manifests.yaml applied in its namespace, and an optional build/ directory, the context of an image
// built on the kind VM.
//
//go:embed all:workloads
var workloadsFS embed.FS

// workload describes an entry of the catalog.
type workload struct {
	Name string `json:"-"`
	// Category is one of traces, dogstatsd, logs, integrations, nodes.
	Category string `json:"category"`
	// Profile, when set, is the environment profile the workload needs (up --profile), e.g. for a node
	// whose pods can't exhaust the VM's memory.
	Profile string `json:"profile,omitempty"`
	Summary string `json:"summary"`
	// Staging says what of staging the workload stands for.
	Staging string `json:"staging"`
	// Source is where the workload, or its configuration, comes from.
	Source   string   `json:"source"`
	Evidence evidence `json:"evidence"`
}

// evidence is what fakeintake must receive for a workload to count as observed.
type evidence struct {
	// Metrics must all be in fakeintake, with MetricTags.
	Metrics []string `json:"metrics,omitempty"`
	// MetricTags tell the workload's metrics from another source's of the same names; by default the
	// workload's namespace, which the Agent tags the checks it schedules with.
	MetricTags []string `json:"metricTags,omitempty"`
	// TraceService must have spans in fakeintake.
	TraceService string `json:"traceService,omitempty"`
	// LogService must have logs in fakeintake.
	LogService string `json:"logService,omitempty"`
	// OOMKills asks Kubernetes, rather than fakeintake, whom the kernel's OOM killer picked during the
	// check: a container of the workload must have been OOM-killed, which tells the node ran out of memory,
	// and none of the Agent's, which fails the check at once. The Agent can't report the kill of its own
	// processes, while the kubelet records each one as the container's last termination.
	OOMKills bool `json:"oomKills,omitempty"`
}

// oomKillSettle is how long the check keeps watching after the first OOM kill of the workload: kills come
// in waves, as the killed containers restart and fill up again, and the Agent's can come in a later one.
const oomKillSettle = 2 * time.Minute

func (w workload) namespace() string { return "environment-" + w.Name }

// loadCatalog reads every workload of the catalog, by name.
func loadCatalog() (map[string]workload, error) {
	entries, err := fs.ReadDir(workloadsFS, "workloads")
	if err != nil {
		return nil, err
	}
	catalog := map[string]workload{}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		b, err := workloadsFS.ReadFile(path.Join("workloads", e.Name(), "workload.yaml"))
		if err != nil {
			return nil, err
		}
		var w workload
		if err := yaml.UnmarshalStrict(b, &w); err != nil {
			return nil, fmt.Errorf("workload %s: %w", e.Name(), err)
		}
		w.Name = e.Name()
		if w.Profile != "" {
			if _, ok := profiles[w.Profile]; !ok {
				return nil, fmt.Errorf("workload %s: unknown profile %q", w.Name, w.Profile)
			}
		}
		if len(w.Evidence.MetricTags) == 0 {
			w.Evidence.MetricTags = []string{"kube_namespace:" + w.namespace()}
		}
		if w.Evidence.TraceService == "" && w.Evidence.LogService == "" && len(w.Evidence.Metrics) == 0 && !w.Evidence.OOMKills {
			return nil, fmt.Errorf("workload %s: no evidence: `workload check` couldn't tell whether it's observed", w.Name)
		}
		catalog[w.Name] = w
	}
	return catalog, nil
}

func sortedNames(catalog map[string]workload) []string {
	names := make([]string, 0, len(catalog))
	for n := range catalog {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// selectWorkloads returns the named workloads, or all of them for `all`.
func selectWorkloads(catalog map[string]workload, names []string) ([]workload, error) {
	if len(names) == 0 {
		return nil, fmt.Errorf("name the workloads, or `all`: %s", strings.Join(sortedNames(catalog), ", "))
	}
	if len(names) == 1 && names[0] == "all" {
		names = sortedNames(catalog)
	}
	var selected []workload
	for _, n := range names {
		w, ok := catalog[n]
		if !ok {
			return nil, fmt.Errorf("unknown workload %q, expected one of: all, %s", n, strings.Join(sortedNames(catalog), ", "))
		}
		selected = append(selected, w)
	}
	return selected, nil
}

func cmdWorkload(args []string) error {
	fs := newFlagSet("workload")
	var c commonFlags
	c.register(fs)
	timeout := fs.Duration("timeout", 5*time.Minute, "check: how long to wait for each workload's evidence in fakeintake")
	noFlush := fs.Bool("no-flush", false, "check: keep what fakeintake already has, instead of flushing it first")
	// Flags may come before the action and after it.
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() == 0 {
		fs.Usage()
		return errors.New("missing action: list, up, check or down")
	}
	sub := fs.Arg(0)
	if err := fs.Parse(fs.Args()[1:]); err != nil {
		return err
	}
	catalog, err := loadCatalog()
	if err != nil {
		return err
	}
	if sub == "list" {
		var rows []map[string]any
		for _, n := range sortedNames(catalog) {
			w := catalog[n]
			rows = append(rows, map[string]any{"name": w.Name, "category": w.Category, "summary": w.Summary, "staging": w.Staging, "source": w.Source})
		}
		return report(map[string]any{"step": "workload list", "workloads": rows})
	}
	selected, err := selectWorkloads(catalog, fs.Args())
	if err != nil {
		return err
	}
	if len(fs.Args()) == 1 && fs.Arg(0) == "all" {
		// `all` means those the environment can run: a workload that needs a profile only when it has it.
		profile, err := savedProfile(c)
		if err != nil {
			return err
		}
		selected = forProfile(selected, profile)
	}
	c.resolve()
	env, err := loadEnv(c)
	if err != nil {
		return err
	}
	ctx := context.Background()
	if sub == "check" && !*noFlush && needFakeintake(selected) {
		// Filtering metrics makes fakeintake return every series it holds: after a while, more than its client's
		// timeout allows. The workloads send continuously, so their evidence comes back after a flush.
		if err := env.FakeIntake.Client().FlushServerAndResetAggregators(); err != nil {
			return fmt.Errorf("flushing fakeintake: %w", err)
		}
	}
	results := map[string]any{}
	var failed []string
	for _, w := range selected {
		start := time.Now()
		var res map[string]any
		switch sub {
		case "up":
			res, err = workloadUp(ctx, env, c, w)
		case "check":
			res, err = workloadCheck(ctx, env, w, *timeout)
		case "down":
			res, err = workloadDown(ctx, env, w)
		default:
			return fmt.Errorf("unknown workload subcommand %q: list, up, check or down", sub)
		}
		if res == nil {
			res = map[string]any{}
		}
		res["seconds"] = time.Since(start).Seconds()
		if err != nil {
			res["error"] = err.Error()
			failed = append(failed, w.Name)
		}
		results[w.Name] = res
	}
	if err := report(map[string]any{"step": "workload " + sub, "workloads": results}); err != nil {
		return err
	}
	if len(failed) > 0 {
		return fmt.Errorf("workload %s failed for: %s", sub, strings.Join(failed, ", "))
	}
	return nil
}

// workloadUp builds the workload's image, if it has one, and applies its manifests in its namespace.
func workloadUp(ctx context.Context, env *sandboxEnv, c commonFlags, w workload) (map[string]any, error) {
	res := map[string]any{"namespace": w.namespace()}
	profile, err := savedProfile(c)
	if err != nil {
		return res, err
	}
	if w.Profile != "" && profile != w.Profile {
		return res, fmt.Errorf("%s needs an environment with the %s profile: run `staging-lite up --name %s --profile %s` first", w.Name, w.Profile, c.name, w.Profile)
	}
	image, err := buildWorkloadImage(env, w)
	if err != nil {
		return res, err
	}
	if image != "" {
		res["image"] = image
	}
	manifests, err := workloadsFS.ReadFile(path.Join("workloads", w.Name, "manifests.yaml"))
	if err != nil {
		return res, err
	}
	rendered := strings.NewReplacer("${NAMESPACE}", w.namespace(), "${IMAGE}", image).Replace(string(manifests))
	if err := ensureNamespace(env, w.namespace()); err != nil {
		return res, err
	}
	applied, err := applyManifests(ctx, env, w.namespace(), rendered)
	res["applied"] = applied
	return res, err
}

// buildWorkloadImage builds the image of the workload's build/ directory on the kind VM, tagged with a
// hash of its content, and returns its name, or "" when the workload has none.
func buildWorkloadImage(env *sandboxEnv, w workload) (string, error) {
	root := path.Join("workloads", w.Name, "build")
	if _, err := fs.Stat(workloadsFS, root); errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	files := map[string][]byte{}
	err := fs.WalkDir(workloadsFS, root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := workloadsFS.ReadFile(p)
		files[strings.TrimPrefix(p, root+"/")] = b
		return err
	})
	if err != nil {
		return "", err
	}
	image := "staging-lite/workload-" + w.Name + ":" + contentHash(files)
	if env.RemoteHost == nil {
		return "", errors.New("the environment state has no remote host: recreate it with `staging-lite up`")
	}
	dir := "/tmp/staging-lite-workload-" + w.Name + "-" + fmt.Sprint(time.Now().Unix())
	for name, content := range files {
		if err := env.RemoteHost.MkdirAll(path.Dir(path.Join(dir, name))); err != nil {
			return "", err
		}
		if _, err := env.RemoteHost.WriteFile(path.Join(dir, name), content); err != nil {
			_, _ = env.RemoteHost.Execute("rm -rf " + shellQuote(dir))
			return "", err
		}
	}
	return image, buildAndImport(env, dir, image, nil)
}

// contentHash is a short hash of files, so that an unchanged build context keeps its image tag.
func contentHash(files map[string][]byte) string {
	names := make([]string, 0, len(files))
	for n := range files {
		names = append(names, n)
	}
	sort.Strings(names)
	h := sha256.New()
	for _, n := range names {
		fmt.Fprintf(h, "%s\x00%d\x00", n, len(files[n]))
		h.Write(files[n])
	}
	return hex.EncodeToString(h.Sum(nil))[:12]
}

// applyManifests applies the multi-document YAML manifests with server-side apply, in namespace for the
// namespaced objects, and returns the kind/name of each object.
func applyManifests(ctx context.Context, env *sandboxEnv, namespace, manifests string) ([]string, error) {
	cfg := env.KubernetesCluster.KubernetesClient.K8sConfig
	dyn, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return nil, err
	}
	mapper := restmapper.NewDeferredDiscoveryRESTMapper(memory.NewMemCacheClient(env.KubernetesCluster.Client().Discovery()))
	objects, err := decodeManifests(manifests)
	if err != nil {
		return nil, err
	}
	var applied []string
	force := true
	for _, obj := range objects {
		gvk := obj.GroupVersionKind()
		mapping, err := mapper.RESTMapping(gvk.GroupKind(), gvk.Version)
		if err != nil {
			return applied, fmt.Errorf("%s %s: %w", gvk.Kind, obj.GetName(), err)
		}
		resource := dyn.Resource(mapping.Resource)
		var ri dynamic.ResourceInterface = resource
		if mapping.Scope.Name() == meta.RESTScopeNameNamespace {
			obj.SetNamespace(namespace)
			ri = resource.Namespace(namespace)
		}
		b, err := obj.MarshalJSON()
		if err != nil {
			return applied, err
		}
		if _, err := ri.Patch(ctx, obj.GetName(), types.ApplyPatchType, b, metav1.PatchOptions{FieldManager: "staging-lite", Force: &force}); err != nil {
			return applied, fmt.Errorf("applying %s %s: %w", gvk.Kind, obj.GetName(), err)
		}
		applied = append(applied, gvk.Kind+"/"+obj.GetName())
	}
	return applied, nil
}

// decodeManifests splits multi-document YAML into objects, skipping empty documents.
func decodeManifests(manifests string) ([]*unstructured.Unstructured, error) {
	decoder := utilyaml.NewYAMLOrJSONDecoder(bytes.NewReader([]byte(manifests)), 4096)
	var objects []*unstructured.Unstructured
	for {
		var raw map[string]any
		if err := decoder.Decode(&raw); errors.Is(err, io.EOF) {
			return objects, nil
		} else if err != nil {
			return nil, err
		}
		if len(raw) == 0 {
			continue
		}
		obj := &unstructured.Unstructured{Object: raw}
		if obj.GetKind() == "" || obj.GetName() == "" {
			return nil, fmt.Errorf("manifest without a kind or a name: %v", raw)
		}
		objects = append(objects, obj)
	}
}

// workloadDown deletes the workload's namespace, and everything in it, and waits for it to be gone: until
// then, an `up` would find it terminating.
func workloadDown(ctx context.Context, env *sandboxEnv, w workload) (map[string]any, error) {
	res := map[string]any{"namespace": w.namespace()}
	namespaces := env.KubernetesCluster.Client().CoreV1().Namespaces()
	if err := namespaces.Delete(ctx, w.namespace(), metav1.DeleteOptions{}); apierrors.IsNotFound(err) {
		return res, nil
	} else if err != nil {
		return res, err
	}
	err := wait.PollUntilContextTimeout(ctx, 2*time.Second, 5*time.Minute, true, func(ctx context.Context) (bool, error) {
		_, err := namespaces.Get(ctx, w.namespace(), metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return true, nil
		}
		return false, err
	})
	if err != nil {
		return res, fmt.Errorf("waiting for the namespace %s to be deleted: %w", w.namespace(), err)
	}
	return res, nil
}

// workloadCheck waits for the workload's evidence in fakeintake.
func workloadCheck(ctx context.Context, env *sandboxEnv, w workload, timeout time.Duration) (map[string]any, error) {
	client := env.FakeIntake.Client()
	start := time.Now()
	deadline := start.Add(timeout)
	ctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	var passAfter time.Time
	// The OOM kills seen so far: a container's status only keeps its last termination.
	killedSeen, agentKilledSeen, agentChangedSeen := map[string]bool{}, map[string]bool{}, map[string]bool{}
	var baseline map[string]int32
	if w.Evidence.OOMKills {
		// The Agent's containers and their restarts when the check starts: any later restart, or a pod that
		// replaced one, counts as a kill, whatever its last termination says by the next poll.
		agentPods, err := env.KubernetesCluster.Client().CoreV1().Pods(agentNamespace).List(ctx, metav1.ListOptions{})
		if err != nil {
			return nil, fmt.Errorf("listing the Agent's pods: %w", err)
		}
		baseline = agentRestarts(nodeAgentPods(agentPods.Items))
	}
	for {
		found, missing, err := observe(client, w.Evidence)
		if w.Evidence.OOMKills {
			kills, kerr := oomKilledContainers(ctx, env, w.namespace(), start, baseline)
			for _, k := range kills.workload {
				killedSeen[k] = true
			}
			for _, k := range kills.agent {
				agentKilledSeen[k] = true
			}
			for _, k := range kills.agentChanged {
				agentChangedSeen[k] = true
			}
			killed, agentKilled, agentChanged := sortedKeys(killedSeen), sortedKeys(agentKilledSeen), sortedKeys(agentChangedSeen)
			switch {
			case kerr != nil:
				// The observation starts again: the gap could hide an unready Agent.
				passAfter = time.Time{}
				err = errors.Join(err, kerr)
			case len(agentKilled) > 0 || len(agentChanged) > 0:
				res := map[string]any{"observed": found, "oom_killed_workload": len(killed)}
				var reasons []string
				if len(agentKilled) > 0 {
					res["oom_killed_agent"] = agentKilled
					reasons = append(reasons, "the kernel OOM-killed node Agent containers: "+strings.Join(agentKilled, ", "))
				}
				if len(agentChanged) > 0 {
					// Not confirmed OOM kills, but their last termination may no longer tell.
					res["restarted_or_replaced_agent"] = agentChanged
					reasons = append(reasons, "node Agent containers restarted or pods replaced: "+strings.Join(agentChanged, ", "))
				}
				return res, errors.New(strings.Join(reasons, "; "))
			case len(killed) == 0:
				missing = append(missing, "an OOM kill of the workload's containers")
			case !kills.agentOnWorkloadNode:
				// Without a ready node Agent where the workload ran the node out, the Agent isn't put to the
				// test: the observation starts again once there is one.
				passAfter = time.Time{}
				missing = append(missing, "a ready node Agent on the node of the workload's containers")
			case passAfter.IsZero():
				passAfter = time.Now().Add(oomKillSettle)
				missing = append(missing, fmt.Sprintf("%s without an OOM kill of the Agent's containers", oomKillSettle))
			case time.Now().Before(passAfter):
				missing = append(missing, fmt.Sprintf("%s without an OOM kill of the Agent's containers", oomKillSettle))
			default:
				found = append(found, fmt.Sprintf("OOM kills of %d workload containers, and none of the Agent's", len(killed)))
			}
		}
		if err == nil && len(missing) == 0 {
			return map[string]any{"observed": found}, nil
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			if err != nil {
				return map[string]any{"observed": found, "missing": missing}, fmt.Errorf("querying fakeintake: %w", err)
			}
			return map[string]any{"observed": found, "missing": missing}, fmt.Errorf("not observed within %s: %s", timeout, strings.Join(missing, ", "))
		}
		time.Sleep(min(10*time.Second, remaining))
	}
}

// oomKilledSince returns the containers of pods whose current or last termination is an OOM kill since
// since, as pod/container.
func oomKilledSince(pods []corev1.Pod, since time.Time) []string {
	var killed []string
	for _, pod := range pods {
		for _, cs := range pod.Status.ContainerStatuses {
			for _, t := range []*corev1.ContainerStateTerminated{cs.State.Terminated, cs.LastTerminationState.Terminated} {
				if t != nil && t.Reason == "OOMKilled" && !t.FinishedAt.Time.Before(since) {
					killed = append(killed, pod.Name+"/"+cs.Name)
					break
				}
			}
		}
	}
	return killed
}

// oomKills are the containers of a workload, and of the node Agent, whose last termination is an OOM kill
// since the check started, as pod/container, and the node Agent's that restarted or were replaced.
type oomKills struct {
	workload, agent, agentChanged []string
	// agentOnWorkloadNode tells whether a ready node Agent runs on a node of the workload's pods.
	agentOnWorkloadNode bool
}

// agentRestarts returns the restart count of every container of pods, by pod UID and container name.
func agentRestarts(pods []corev1.Pod) map[string]int32 {
	restarts := map[string]int32{}
	for _, p := range pods {
		for _, cs := range p.Status.ContainerStatuses {
			restarts[string(p.UID)+"/"+cs.Name] = cs.RestartCount
		}
	}
	return restarts
}

// agentChanges returns the containers of pods that restarted since baseline, and the pods that weren't there
// then, as pod/container or pod: under memory pressure, either can hide an OOM kill from the last termination.
func agentChanges(pods []corev1.Pod, baseline map[string]int32) []string {
	known := map[string]bool{}
	for key := range baseline {
		uid, _, _ := strings.Cut(key, "/")
		known[uid] = true
	}
	var changed []string
	for _, p := range pods {
		if !known[string(p.UID)] {
			changed = append(changed, p.Name+" (a pod created during the check)")
			continue
		}
		for _, cs := range p.Status.ContainerStatuses {
			if before, ok := baseline[string(p.UID)+"/"+cs.Name]; ok && cs.RestartCount > before {
				changed = append(changed, fmt.Sprintf("%s/%s (restarted %d times)", p.Name, cs.Name, cs.RestartCount-before))
			}
		}
	}
	return changed
}

func oomKilledContainers(ctx context.Context, env *sandboxEnv, namespace string, since time.Time, baseline map[string]int32) (oomKills, error) {
	var k oomKills
	pods, err := env.KubernetesCluster.Client().CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return k, err
	}
	agentPods, err := env.KubernetesCluster.Client().CoreV1().Pods(agentNamespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return k, err
	}
	// The node Agent only: the Operator and the Cluster Agent are deployments of their own resources, which
	// a change to the node Agent's leaves as they are.
	nodeAgent := nodeAgentPods(agentPods.Items)
	k.workload, k.agent, k.agentChanged = oomKilledSince(pods.Items, since), oomKilledSince(nodeAgent, since), agentChanges(nodeAgent, baseline)
	k.agentOnWorkloadNode = nodeAgentOnNodes(nodeAgent, nodesOf(pods.Items))
	return k, nil
}

func nodesOf(pods []corev1.Pod) map[string]bool {
	nodes := map[string]bool{}
	for _, p := range pods {
		if p.Spec.NodeName != "" {
			nodes[p.Spec.NodeName] = true
		}
	}
	return nodes
}

// nodeAgentPods returns the pods of a DaemonSet: the node Agent's, whichever installer.
func nodeAgentPods(pods []corev1.Pod) []corev1.Pod {
	var kept []corev1.Pod
	for _, p := range pods {
		for _, o := range p.OwnerReferences {
			if o.Kind == "DaemonSet" {
				kept = append(kept, p)
				break
			}
		}
	}
	return kept
}

// nodeAgentOnNodes tells whether one of the node Agent's pods is ready on one of nodes: a running pod can
// have a crash-looping container.
func nodeAgentOnNodes(pods []corev1.Pod, nodes map[string]bool) bool {
	for _, p := range nodeAgentPods(pods) {
		if podReady(p) && nodes[p.Spec.NodeName] {
			return true
		}
	}
	return false
}

func podReady(p corev1.Pod) bool {
	for _, c := range p.Status.Conditions {
		if c.Type == corev1.PodReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}

func sortedKeys(m map[string]bool) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// forProfile keeps the workloads an environment of the profile can run.
func forProfile(selected []workload, profile string) []workload {
	var kept []workload
	for _, w := range selected {
		if w.Profile == "" || w.Profile == profile {
			kept = append(kept, w)
		}
	}
	return kept
}

// needFakeintake tells whether one of the workloads' evidence comes from fakeintake.
func needFakeintake(selected []workload) bool {
	for _, w := range selected {
		if len(w.Evidence.Metrics) > 0 || w.Evidence.TraceService != "" || w.Evidence.LogService != "" {
			return true
		}
	}
	return false
}

// observe returns which of the evidence fakeintake has, and which it lacks.
func observe(client *fakeintakeclient.Client, e evidence) (found, missing []string, err error) {
	for _, m := range e.Metrics {
		series, err := client.FilterMetrics(m, fakeintakeclient.WithTags[*aggregator.MetricSeries](e.MetricTags))
		if err != nil {
			return found, missing, err
		}
		if len(series) > 0 {
			found = append(found, "metric "+m)
		} else {
			missing = append(missing, "metric "+m+" with "+strings.Join(e.MetricTags, ","))
		}
	}
	if e.TraceService != "" {
		payloads, err := client.GetTraces()
		if err != nil {
			return found, missing, err
		}
		spans := 0
		forEachSpan(payloads, func(service, _ string) {
			if service == e.TraceService {
				spans++
			}
		})
		if spans > 0 {
			found = append(found, fmt.Sprintf("%d spans of %s", spans, e.TraceService))
		} else {
			missing = append(missing, "spans of "+e.TraceService)
		}
	}
	if e.LogService != "" {
		logs, err := client.FilterLogs(e.LogService)
		if err != nil {
			return found, missing, err
		}
		if len(logs) > 0 {
			found = append(found, fmt.Sprintf("%d logs of %s", len(logs), e.LogService))
		} else {
			missing = append(missing, "logs of "+e.LogService)
		}
	}
	return found, missing, nil
}

// forEachSpan calls fn with the service and the resource of every span of payloads, whatever their
// format: recent Agents send the string-indexed one, older ones the legacy one.
func forEachSpan(payloads []*aggregator.TracePayload, fn func(service, resource string)) {
	for _, p := range payloads {
		for _, tp := range p.TracerPayloads {
			for _, chunk := range tp.Chunks {
				for _, span := range chunk.Spans {
					fn(span.Service, span.Resource)
				}
			}
		}
		for _, tp := range p.IdxTracerPayloads {
			for _, chunk := range tp.GetChunks() {
				for _, span := range chunk.GetSpans() {
					fn(fakeintakeclient.IdxStr(tp.GetStrings(), span.GetServiceRef()), fakeintakeclient.IdxStr(tp.GetStrings(), span.GetResourceRef()))
				}
			}
		}
	}
}
