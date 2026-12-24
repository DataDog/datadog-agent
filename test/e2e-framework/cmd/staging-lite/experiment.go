// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"sort"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// The OOM experiment compares how the kernel's OOM killer shares out its kills between the node Agent and
// the workloads, by QoS class, under two Agent configurations: e.g. today's, and one that protects the
// Agent's containers. It has no verdict: protecting the Agent moves the kills onto other pods, and the
// question is how far that is acceptable, cluster by cluster, depending on the pods they run.

const experimentWorkload = "dense-node-oom"

// variantResult is what one Agent configuration got, over the same window and workload mix.
type variantResult struct {
	AgentConfig string  `json:"agent_config"`
	Minutes     float64 `json:"minutes"`
	// OOMKills counts the OOM kills of the workload's containers by their pod's QoS class.
	OOMKills map[string]int `json:"oom_kills_by_qos"`
	// OOMKillsPerMinute is OOMKills over the window.
	OOMKillsPerMinute map[string]float64 `json:"oom_kills_per_minute_by_qos"`
	// ByWorkload counts them by deployment.
	ByWorkload map[string]int `json:"oom_kills_by_workload"`
	// NodeAgent counts the OOM kills of the node Agent's containers, by container.
	NodeAgent map[string]int `json:"node_agent_oom_kills"`
	// OtherRestarts counts the restarts that weren't OOM kills, by namespace/container: e.g. a node Agent
	// container failing its liveness probe under pressure.
	OtherRestarts map[string]int `json:"other_restarts,omitempty"`
	// Mix is the workload's pods by deployment, as wanted and as running after the warm-up and at the end:
	// fewer running pods, e.g. Pending next to an Agent that requests more, mean less memory pressure.
	Mix map[string]mixCount `json:"mix"`
	// MixDiffers tells whether fewer pods ran than wanted, which makes the comparison unequal.
	MixDiffers bool `json:"mix_differs,omitempty"`
	// IncompleteWindow tells whether the observed window differs from the requested one by more than 30
	// seconds, e.g. while the API server didn't answer: the change from the baseline is then left out.
	IncompleteWindow bool `json:"incomplete_window,omitempty"`
}

type mixCount struct {
	Wanted       int `json:"wanted"`
	RunningStart int `json:"running_at_start"`
	RunningEnd   int `json:"running_at_end"`
}

func cmdOOMExperiment(args []string) error {
	fs := newFlagSet("oom-experiment")
	var d deployFlags
	d.register(fs)
	baseline := fs.String("baseline", "", "DatadogAgent overlay of the baseline, as --datadog-agent (empty: the profile's own, today's resources)")
	candidate := fs.String("candidate", "", "DatadogAgent overlay of the candidate, as --datadog-agent, e.g. larger memory requests for the node Agent's containers (required)")
	duration := fs.Duration("duration", 10*time.Minute, "How long to count the OOM kills of each variant")
	warmup := fs.Duration("warmup", time.Minute, "How long the workload runs before the count starts, to reach its memory")
	guaranteed := fs.Int("guaranteed", 15, "Replicas of the Guaranteed pods of the workload (1 GiB each, request = limit)")
	burstable := fs.Int("burstable", 15, "Replicas of the Burstable pods of the workload (1 GiB requested, 32 MiB more used)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *candidate == "" {
		return errors.New("--candidate is required: the DatadogAgent overlay to compare with the baseline")
	}
	if d.datadogAgent != "" {
		return errors.New("--datadog-agent: give each variant's overlay with --baseline and --candidate")
	}
	if *guaranteed < 0 || *burstable < 0 || *guaranteed+*burstable == 0 {
		return errors.New("--guaranteed and --burstable: at least one pod, none negative")
	}
	for _, path := range []string{*baseline, *candidate} {
		if path == "" {
			continue
		}
		if _, err := readValues(path); err != nil {
			return err
		}
	}
	p, err := savedProfile(d.commonFlags)
	if err != nil {
		return err
	}
	if p != profileDenseNodeOOM {
		return fmt.Errorf("the OOM experiment needs an environment with the %s profile: run `staging-lite up --name %s --profile %s` first", profileDenseNodeOOM, d.name, profileDenseNodeOOM)
	}
	if err := d.applyProfile(flagSet(fs, "installer")); err != nil {
		return err
	}
	d.resolve()
	if err := loadDDDevKey(); err != nil {
		return err
	}
	catalog, err := loadCatalog()
	if err != nil {
		return err
	}
	w := catalog[experimentWorkload]
	env, err := loadEnv(d.commonFlags)
	if err != nil {
		return err
	}
	ctx := context.Background()
	// Resolve once so both configurations run the same build, even if local sources
	// or the latest nightly base change while the experiment is running.
	if err := d.check(); err != nil {
		return err
	}
	if err := d.buildDefaultImage(runLocalImageBuild); err != nil {
		return err
	}
	if len(d.overlay) > 0 && d.overlayBase == "" {
		nightly, err := latestNightly(ctx, http.DefaultClient)
		if err != nil {
			return err
		}
		d.overlayBase = nightly
	}
	image := d.agentImage
	if d.localImage != "" {
		image = d.localImage
	}
	res := map[string]any{"step": "oom-experiment", "mix": map[string]int{"guaranteed": *guaranteed, "burstable": *burstable}, "agent_image": image}
	results := map[string]variantResult{}
	for _, v := range []struct{ name, overlay string }{{"baseline", *baseline}, {"candidate", *candidate}} {
		fmt.Fprintf(os.Stderr, "oom-experiment: %s\n", v.name)
		r, err := runOOMVariant(ctx, env, d, w, v.overlay, *guaranteed, *burstable, *warmup, *duration)
		if err != nil {
			// What was measured stays in the report, and the node is freed all the same.
			res["error"] = fmt.Sprintf("%s: %v", v.name, err)
			if cerr := freeNode(ctx, env, w); cerr != nil {
				res["cleanup_error"] = cerr.Error()
			}
			if rerr := report(res); rerr != nil {
				return rerr
			}
			return fmt.Errorf("%s: %w", v.name, err)
		}
		results[v.name], res[v.name] = r, r
		fmt.Fprintf(os.Stderr, "oom-experiment: %s: OOM kills by QoS %v, of the node Agent %v\n", v.name, r.OOMKills, r.NodeAgent)
	}
	if b, c := results["baseline"], results["candidate"]; b.Minutes > 0 && c.Minutes > 0 && !b.IncompleteWindow && !c.IncompleteWindow {
		res["change_per_minute_by_qos"] = changePerMinute(b, c)
	} else {
		res["change_per_minute_by_qos"] = "omitted: a variant's window wasn't fully observed"
	}
	cleanupErr := freeNode(ctx, env, w)
	if cleanupErr != nil {
		res["cleanup_error"] = cleanupErr.Error()
	}
	if err := report(res); err != nil {
		return err
	}
	return cleanupErr
}

// freeNode removes the workload from a node out of memory: its pods first stop holding memory, and go at
// once, as they have nothing to shut down, then the namespace goes. Under memory pressure, pods with a
// grace period can take longer to go than deleting the namespace waits for.
func freeNode(ctx context.Context, env *sandboxEnv, w workload) error {
	for _, name := range []string{"guaranteed", "burstable"} {
		if err := scaleDeployments(ctx, env, w.namespace(), map[string]int{name: 0}); err != nil && !apierrors.IsNotFound(err) {
			return err
		}
	}
	pods := env.KubernetesCluster.Client().CoreV1().Pods(w.namespace())
	if err := pods.DeleteCollection(ctx, metav1.DeleteOptions{GracePeriodSeconds: new(int64)}, metav1.ListOptions{}); err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	_, err := workloadDown(ctx, env, w)
	return err
}

// runOOMVariant deploys one Agent configuration on a node freed of the workload, then runs the workload and
// counts the OOM kills over the window.
func runOOMVariant(ctx context.Context, env *sandboxEnv, d deployFlags, w workload, overlay string, guaranteed, burstable int, warmup, duration time.Duration) (variantResult, error) {
	// The workload keeps the node out of memory: the Agent's pods couldn't start next to it.
	if err := freeNode(ctx, env, w); err != nil {
		return variantResult{}, err
	}
	d.datadogAgent = overlay
	if _, err := deploy(env, d); err != nil {
		return variantResult{}, err
	}
	if _, err := workloadUp(ctx, env, d.commonFlags, w); err != nil {
		return variantResult{}, err
	}
	wanted := map[string]int{"guaranteed": guaranteed, "burstable": burstable}
	if err := scaleDeployments(ctx, env, w.namespace(), wanted); err != nil {
		return variantResult{}, err
	}
	time.Sleep(warmup)

	listPods := func() ([]corev1.Pod, error) {
		var all []corev1.Pod
		for _, ns := range []string{w.namespace(), agentNamespace} {
			pods, err := env.KubernetesCluster.Client().CoreV1().Pods(ns).List(ctx, metav1.ListOptions{})
			if err != nil {
				return nil, err
			}
			all = append(all, pods.Items...)
		}
		return all, nil
	}
	pods, err := listPods()
	if err != nil {
		return variantResult{}, err
	}
	counter := newOOMCounter(pods)
	mixAtStart := runningByApp(pods, w.namespace())
	start := time.Now()
	lastObserved := start
	var lastPods []corev1.Pod
	for time.Since(start) < duration {
		time.Sleep(min(10*time.Second, duration-time.Since(start)))
		pods, err := listPods()
		if err != nil {
			// A missed poll only delays the count: restart counts keep growing.
			fmt.Fprintln(os.Stderr, "warning: listing pods:", err)
			continue
		}
		counter.observe(pods, w.namespace())
		lastObserved, lastPods = time.Now(), pods
	}
	// The count covers the window up to the last observation: try to make it the end of the window, within a
	// minute of it, so that the variants' windows stay comparable.
	end := start.Add(duration)
	for time.Since(lastObserved) > 15*time.Second && time.Since(end) < time.Minute {
		if pods, err := listPods(); err == nil {
			counter.observe(pods, w.namespace())
			lastObserved, lastPods = time.Now(), pods
			break
		}
		time.Sleep(10 * time.Second)
	}
	label := overlay
	if label == "" {
		label = "the " + profileDenseNodeOOM + " profile's"
	}
	observed := lastObserved.Sub(start)
	r := counter.result(label, observed)
	// More than 30 seconds off the window, either way.
	r.IncompleteWindow = observed < duration-30*time.Second || observed > duration+30*time.Second
	r.Mix, r.MixDiffers = mixReport(wanted, mixAtStart, runningByApp(lastPods, w.namespace()))
	return r, nil
}

// runningByApp counts the pods of namespace whose containers all run, by their app label: a pod stays
// Running while its container waits in CrashLoopBackOff, holding no memory.
func runningByApp(pods []corev1.Pod, namespace string) map[string]int {
	running := map[string]int{}
	for _, p := range pods {
		if p.Namespace != namespace || p.Status.Phase != corev1.PodRunning || len(p.Status.ContainerStatuses) == 0 {
			continue
		}
		all := true
		for _, cs := range p.Status.ContainerStatuses {
			all = all && cs.State.Running != nil
		}
		if all {
			running[p.Labels["app"]]++
		}
	}
	return running
}

func mixReport(wanted, atStart, atEnd map[string]int) (map[string]mixCount, bool) {
	mix, differs := map[string]mixCount{}, false
	for app, n := range wanted {
		mix[app] = mixCount{Wanted: n, RunningStart: atStart[app], RunningEnd: atEnd[app]}
		differs = differs || atStart[app] < n || atEnd[app] < n
	}
	return mix, differs
}

func scaleDeployments(ctx context.Context, env *sandboxEnv, namespace string, replicas map[string]int) error {
	for name, n := range replicas {
		patch := fmt.Sprintf(`{"spec":{"replicas":%d}}`, n)
		if _, err := env.KubernetesCluster.Client().AppsV1().Deployments(namespace).Patch(ctx, name, types.MergePatchType, []byte(patch), metav1.PatchOptions{}); err != nil {
			return fmt.Errorf("scaling %s to %d: %w", name, n, err)
		}
	}
	return nil
}

// oomCounter counts container restarts from the restart counts of the kubelet's statuses, which keep growing
// whatever the polls miss, and tells the OOM kills by their last termination.
type oomCounter struct {
	restarts map[string]int32
	// counted are the terminations already counted, by container and end time: one seen dead at a poll
	// isn't counted again once the container restarted.
	counted       map[string]bool
	since         time.Time
	workload      map[string]int
	byWorkload    map[string]int
	nodeAgent     map[string]int
	otherRestarts map[string]int
}

func newOOMCounter(pods []corev1.Pod) *oomCounter {
	c := &oomCounter{restarts: map[string]int32{}, counted: map[string]bool{}, since: time.Now(), workload: map[string]int{}, byWorkload: map[string]int{}, nodeAgent: map[string]int{}, otherRestarts: map[string]int{}}
	for _, p := range pods {
		for _, cs := range p.Status.ContainerStatuses {
			c.restarts[string(p.UID)+"/"+cs.Name] = cs.RestartCount
		}
	}
	return c
}

// observe counts the restarts since the last poll. A pod created since counts from zero.
func (c *oomCounter) observe(pods []corev1.Pod, workloadNamespace string) {
	isNodeAgent := map[types.UID]bool{}
	for _, p := range nodeAgentPods(pods) {
		isNodeAgent[p.UID] = true
	}
	for _, p := range pods {
		for _, cs := range p.Status.ContainerStatuses {
			key := string(p.UID) + "/" + cs.Name
			delta := int(cs.RestartCount - c.restarts[key])
			c.restarts[key] = cs.RestartCount
			t := cs.LastTerminationState.Terminated
			if delta <= 0 {
				// Dead, not restarted yet: counted now, and not again at its restart.
				t = cs.State.Terminated
				if t == nil || t.FinishedAt.Time.Before(c.since) {
					continue
				}
				delta = 1
			}
			if t != nil {
				done := key + "@" + t.FinishedAt.UTC().Format(time.RFC3339Nano)
				if c.counted[done] {
					continue
				}
				c.counted[done] = true
			}
			if delta > 1 {
				// The status only tells the last termination's reason: the earlier ones are unknown.
				c.otherRestarts[p.Namespace+"/"+cs.Name+" (cause unknown)"] += delta - 1
				delta = 1
			}
			oom := t != nil && t.Reason == "OOMKilled"
			// When the whole node runs out, the kubelet can report the kill as a SIGKILL (exit code 137) rather
			// than an OOM kill. The workload's pods have no probe that could kill them: that's the OOM killer.
			sigkill := t != nil && t.ExitCode == 137
			switch {
			case p.Namespace == workloadNamespace && (oom || sigkill):
				c.workload[string(p.Status.QOSClass)] += delta
				c.byWorkload[p.Labels["app"]] += delta
			case isNodeAgent[p.UID] && oom:
				c.nodeAgent[cs.Name] += delta
			case oom:
				c.otherRestarts[p.Namespace+"/"+cs.Name+" (OOM)"] += delta
			case sigkill:
				// The Agent's containers have liveness probes, which also end with a SIGKILL.
				c.otherRestarts[p.Namespace+"/"+cs.Name+" (SIGKILL: OOM or probe)"] += delta
			default:
				c.otherRestarts[p.Namespace+"/"+cs.Name] += delta
			}
		}
	}
}

func (c *oomCounter) result(agentConfig string, window time.Duration) variantResult {
	minutes := window.Minutes()
	r := variantResult{AgentConfig: agentConfig, Minutes: minutes, OOMKills: map[string]int{}, OOMKillsPerMinute: map[string]float64{},
		ByWorkload: c.byWorkload, NodeAgent: c.nodeAgent, OtherRestarts: c.otherRestarts}
	for _, qos := range []corev1.PodQOSClass{corev1.PodQOSGuaranteed, corev1.PodQOSBurstable, corev1.PodQOSBestEffort} {
		n := c.workload[string(qos)]
		r.OOMKills[string(qos)] = n
		if minutes > 0 {
			r.OOMKillsPerMinute[string(qos)] = float64(n) / minutes
		}
	}
	agentKills := 0
	for _, n := range c.nodeAgent {
		agentKills += n
	}
	r.OOMKills["NodeAgent"] = agentKills
	if minutes > 0 {
		r.OOMKillsPerMinute["NodeAgent"] = float64(agentKills) / minutes
	}
	return r
}

// changePerMinute is the candidate's OOM kills per minute minus the baseline's, by QoS class and for the
// node Agent.
func changePerMinute(baseline, candidate variantResult) map[string]float64 {
	keys := map[string]bool{}
	for k := range baseline.OOMKillsPerMinute {
		keys[k] = true
	}
	for k := range candidate.OOMKillsPerMinute {
		keys[k] = true
	}
	sorted := make([]string, 0, len(keys))
	for k := range keys {
		sorted = append(sorted, k)
	}
	sort.Strings(sorted)
	change := map[string]float64{}
	for _, k := range sorted {
		change[k] = candidate.OOMKillsPerMinute[k] - baseline.OOMKillsPerMinute[k]
	}
	return change
}
