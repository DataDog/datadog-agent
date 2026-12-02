// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/standalone"
	"github.com/DataDog/datadog-agent/test/fakeintake/aggregator"
	fakeintakeclient "github.com/DataDog/datadog-agent/test/fakeintake/client"
)

// variant is an Agent version, and the chart version rendering it when the behavior
// depends on the chart too.
type variant struct {
	Agent string `json:"agent"`
	// ClusterAgent is the Cluster Agent's tag when it differs from the Agent's, e.g. for
	// -full or -fips-full Agent images, which have no Cluster Agent counterpart.
	ClusterAgent string `json:"cluster_agent,omitempty"`
	Chart        string `json:"chart,omitempty"`
}

// scenario reproduces one regression: `bad`, a version that has it, should fail the check, and
// `good`, the version that fixed it, pass it.
type scenario struct {
	name    string
	summary string
	// flavor is the environment shape the regression needs; empty means small.
	flavor string
	bad    variant
	good   variant
	values map[string]any
	// check drives the workload and reports whether the Agent behaved correctly.
	check func(env *sandboxEnv, runID string) (healthy bool, details map[string]any, err error)
	// evidence is a log line characteristic of the regression, counted in logContainer's logs.
	evidence     *regexp.Regexp
	logContainer string
}

var scenarios = map[string]scenario{
	"ad-short-lived-pod-logs": {
		name: "ad-short-lived-pod-logs",
		summary: "Autodiscovery reports annotation errors to the health platform synchronously; without a cluster ID " +
			"each report waits ~1s, AD stalls, workloadmeta drops event bundles and short-lived pods lose their logs.",
		bad:  variant{Agent: "7.85.3"},
		good: variant{Agent: "7.85.4"},
		// No Cluster Agent: the node Agent has no cluster ID, so every report waits for it.
		values: map[string]any{"clusterAgent": map[string]any{"enabled": false}},
		check: func(env *sandboxEnv, _ string) (bool, map[string]any, error) {
			res, err := podChurn(env, churnFlags{
				pods:        60,
				interval:    200 * time.Millisecond,
				lifetime:    3 * time.Second,
				deleteAfter: 8 * time.Second,
				timeout:     3 * time.Minute,
				minCoverage: 1,
				image:       defaultBusybox,
				// An annotation for a container the pod doesn't have: an AD configuration
				// error on every event of every pod.
				extraAnnotations: map[string]string{
					"ad.datadoghq.com/missing.check_names":  `["redisdb"]`,
					"ad.datadoghq.com/missing.init_configs": `[{}]`,
					"ad.datadoghq.com/missing.instances":    `[{"host":"%%host%%"}]`,
				},
			})
			if res == nil {
				return false, nil, err
			}
			return res["pass"] == true, res, nil
		},
		evidence:     regexp.MustCompile(`dropped \d+ event\(s\) after`),
		logContainer: "agent",
	},
	"trace-agent-container-env": {
		name: "trace-agent-container-env",
		summary: "With config streaming on, the trace-agent ignores the DD_* variables set on its own container " +
			"(here DD_APM_IGNORE_RESOURCES), so traces it should drop reach the intake.",
		// The charts up to 3.269.0 turn streaming on for 7.85.0+; 3.269.1 turns it off by default.
		bad:  variant{Agent: "7.85.0", Chart: "3.269.0"},
		good: variant{Agent: "7.85.2", Chart: "3.269.1"},
		values: map[string]any{
			"datadog": map[string]any{"apm": map[string]any{"portEnabled": true}},
			"agents": map[string]any{"containers": map[string]any{"traceAgent": map[string]any{
				"env": []any{map[string]any{"name": "DD_APM_IGNORE_RESOURCES", "value": "GET /environment-ignored"}},
			}}},
		},
		check:        checkIgnoredResources,
		evidence:     regexp.MustCompile(`local env-var layer disabled`),
		logContainer: "trace-agent",
	},
	"ad-kubelet-host-template-var": {
		name: "ad-kubelet-host-template-var",
		summary: "Autodiscovery rejects %%env_DD_KUBERNETES_KUBELET_HOST%% in check templates, so checks using it " +
			"are never scheduled.",
		bad:          variant{Agent: "7.86.0-rc.2"},
		good:         variant{Agent: "7.86.0"},
		check:        checkKubeletHostTemplate,
		evidence:     regexp.MustCompile(`envvar DD_KUBERNETES_KUBELET_HOST is not allowed in check configs`),
		logContainer: "agent",
	},
}

func cmdRepro(args []string) (err error) {
	fs := flag.NewFlagSet("repro", flag.ContinueOnError)
	var c commonFlags
	c.register(fs)
	name := fs.String("scenario", "", "Scenario to run, or `all`: "+strings.Join(scenarioNames(), ", "))
	only := fs.String("only", "", "Run only the `bad` or the `good` variant")
	agentVersion := fs.String("agent-version", "", "With --only, the Agent version to run instead of the scenario's (e.g. a fix candidate)")
	keep := fs.Bool("keep", false, "Keep an environment of a costly flavor (e.g. big-cpu) running after the run, instead of destroying it")
	if err := fs.Parse(args); err != nil {
		return err
	}
	var selected []scenario
	switch {
	case *name == "all":
		for _, n := range scenarioNames() {
			selected = append(selected, scenarios[n])
		}
	case scenarios[*name].name != "":
		selected = []scenario{scenarios[*name]}
	default:
		return fmt.Errorf("unknown --scenario %q, expected one of: all, %s", *name, strings.Join(scenarioNames(), ", "))
	}
	if *only != "" && *only != "bad" && *only != "good" {
		return fmt.Errorf("--only must be bad or good, got %q", *only)
	}
	if *agentVersion != "" && *only == "" {
		return errors.New("--agent-version requires --only")
	}

	// Without --name, the environment of the scenarios' flavor.
	wanted := scenarioFlavor(selected[0])
	c.resolve(sandboxNameFor(wanted))
	have := stateFlavor(c)
	var runnable []scenario
	for _, s := range selected {
		if scenarioFlavor(s) == have {
			runnable = append(runnable, s)
			continue
		}
		msg := fmt.Sprintf("%s needs a %s environment, and %s is %s: create one with `dda inv staging-lite.up --flavor %s`",
			s.name, scenarioFlavor(s), c.name, have, scenarioFlavor(s))
		if len(selected) == 1 {
			return errors.New(msg)
		}
		fmt.Fprintln(os.Stderr, "skipping", msg)
	}

	env, err := loadEnv(c)
	if err != nil {
		return err
	}
	if f, _ := lookupFlavor(have); f.autoDown && !*keep {
		// Costly flavors don't outlive the run; --keep keeps them.
		defer func() {
			fmt.Fprintf(os.Stderr, "destroying the %s environment %s (pass --keep to keep it)\n", have, c.name)
			ctx := standalone.NewContext(c.stateDir)
			if derr := standalone.Destroy(ctx, c.name, pulumiProvisioner(c.name, "")); derr != nil {
				// A costly environment left running must not look like a clean run.
				err = errors.Join(err, fmt.Errorf("destroying the %s environment %s: %w", have, c.name, derr))
				return
			}
			c.forget()
		}()
	}
	// After the teardown is set up, so that a costly environment doesn't outlive a key that couldn't be read.
	// Loading the environment doesn't read the API key, deploying does.
	if err := loadDDDevKey(); err != nil {
		return err
	}
	var failed []string
	for _, s := range runnable {
		res := map[string]any{"step": "repro", "scenario": s.name, "summary": s.summary}
		for _, label := range []string{"bad", "good"} {
			if *only != "" && *only != label {
				continue
			}
			v := s.bad
			if label == "good" {
				v = s.good
			}
			if *agentVersion != "" {
				v.Agent = *agentVersion
			}
			out, err := runVariant(env, c.name, s, v)
			if err != nil {
				out = map[string]any{"variant": v, "error": err.Error()}
			}
			// The bad variant is expected to fail the check: that's the regression. A candidate
			// version given with --agent-version is expected to pass it, as a fix would.
			wantHealthy := label == "good" || *agentVersion != ""
			if healthy, ok := out["healthy"].(bool); ok {
				out["as_expected"] = healthy == wantHealthy
			}
			res[label] = out
			if *only != "" && out["as_expected"] != true {
				failed = append(failed, s.name)
			}
		}
		bad, _ := res["bad"].(map[string]any)
		good, _ := res["good"].(map[string]any)
		if bad != nil && good != nil {
			res["reproduced"] = bad["as_expected"] == true && good["as_expected"] == true
			if res["reproduced"] != true {
				failed = append(failed, s.name)
			}
		}
		if err := report(res); err != nil {
			return err
		}
	}
	if len(failed) > 0 {
		return fmt.Errorf("not reproduced: %s", strings.Join(failed, ", "))
	}
	return nil
}

func runVariant(env *sandboxEnv, sandbox string, s scenario, v variant) (map[string]any, error) {
	start := time.Now()
	timings, err := deploy(env, deployFlags{
		commonFlags:       commonFlags{name: sandbox},
		agentImage:        defaultRegistry + "/agent:" + v.Agent,
		clusterAgentImage: defaultRegistry + "/cluster-agent:" + clusterAgentTag(v),
		chartVersion:      v.Chart,
		extraValues:       s.values,
		// The scenarios are written as Helm values, and the chart version is part of some of them.
		installer: installerHelm,
	})
	if err != nil {
		return nil, err
	}
	// Each variant only looks at its own payloads: querying everything a cluster sent over
	// the retention period makes fakeintake queries time out.
	if err := env.FakeIntake.Client().FlushServerAndResetAggregators(); err != nil {
		return nil, fmt.Errorf("flushing fakeintake: %w", err)
	}
	runID := strconv.FormatInt(time.Now().Unix(), 36)
	healthy, details, err := s.check(env, runID)
	if err != nil {
		return nil, err
	}
	evidence, err := countAgentLogLines(env, s.logContainer, s.evidence, start)
	if err != nil {
		fmt.Fprintln(os.Stderr, "reading the Agent logs:", err)
	}
	out := map[string]any{
		"variant":         v,
		"healthy":         healthy,
		"details":         details,
		"evidence_lines":  evidence,
		"evidence":        s.evidence.String(),
		"deploy_seconds":  timings,
		"variant_seconds": time.Since(start).Seconds(),
	}
	if links := dddevLinks(sandbox, v.Agent, start, time.Now()); links != nil {
		out["dddev"] = links
	}
	return out, nil
}

func scenarioNames() []string {
	names := make([]string, 0, len(scenarios))
	for n := range scenarios {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// countAgentLogLines counts the lines matching re in the node Agent's container logs since `since`.
func countAgentLogLines(env *sandboxEnv, container string, re *regexp.Regexp, since time.Time) (int, error) {
	ctx := context.Background()
	k8s := env.KubernetesCluster.Client()
	pods, err := k8s.CoreV1().Pods(agentNamespace).List(ctx, metav1.ListOptions{LabelSelector: "app=dda-linux-datadog"})
	if err != nil {
		return 0, err
	}
	total := 0
	for _, p := range pods.Items {
		sinceTime := metav1.NewTime(since)
		stream, err := k8s.CoreV1().Pods(agentNamespace).GetLogs(p.Name, &corev1.PodLogOptions{Container: container, SinceTime: &sinceTime}).Stream(ctx)
		if err != nil {
			return total, err
		}
		b, err := io.ReadAll(stream)
		stream.Close()
		if err != nil {
			return total, err
		}
		total += len(re.FindAll(b, -1))
	}
	return total, nil
}

func ensureNamespace(env *sandboxEnv, name string) error {
	_, err := env.KubernetesCluster.Client().CoreV1().Namespaces().Create(context.Background(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}}, metav1.CreateOptions{})
	if err != nil && !apierrors.IsAlreadyExists(err) {
		return err
	}
	return nil
}

// ---------------------------------------------------------------------------
// trace-agent-container-env: per-container env of the trace-agent

// checkIgnoredResources sends traces for an ignored and a kept resource to the trace-agent
// of the node, and checks that only the kept one reaches fakeintake.
func checkIgnoredResources(env *sandboxEnv, runID string) (bool, map[string]any, error) {
	const ns = "environment-apm"
	if err := ensureNamespace(env, ns); err != nil {
		return false, nil, err
	}
	service := "environment-apm-" + runID
	// One trace per resource every 2s, for 90s. _sampling_priority_v1=2 (user keep) takes
	// sampling out of the picture: only the ignore_resources filter can drop the trace.
	script := fmt.Sprintf(`i=0
while [ $i -lt 45 ]; do
  now=$(date +%%s)000000000
  for r in ignored kept; do
    id=$(( (RANDOM << 16) + RANDOM + i ))
    body="[[{\"trace_id\":$id,\"span_id\":$id,\"parent_id\":0,\"name\":\"environment.request\",\"resource\":\"GET /environment-$r\",\"service\":\"%s\",\"type\":\"web\",\"start\":$now,\"duration\":1000000,\"metrics\":{\"_sampling_priority_v1\":2}}]]"
    wget -q -O /dev/null --header 'Content-Type: application/json' --post-data "$body" "http://$HOST_IP:8126/v0.4/traces" || echo "send failed"
  done
  i=$((i+1)); sleep 2
done`, service)
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "trace-sender-" + runID, Labels: map[string]string{"run": runID}},
		Spec: corev1.PodSpec{
			RestartPolicy: corev1.RestartPolicyNever,
			Containers: []corev1.Container{{
				Name: "sender", Image: defaultBusybox, Command: []string{"sh", "-c", script},
				Env: []corev1.EnvVar{{Name: "HOST_IP", ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{FieldPath: "status.hostIP"}}}},
			}},
		},
	}
	k8s := env.KubernetesCluster.Client()
	ctx := context.Background()
	if _, err := k8s.CoreV1().Pods(ns).Create(ctx, pod, metav1.CreateOptions{}); err != nil {
		return false, nil, err
	}
	defer func() {
		_ = k8s.CoreV1().Pods(ns).Delete(ctx, pod.Name, metav1.DeleteOptions{})
	}()

	var kept, ignored int
	deadline := time.Now().Add(150 * time.Second)
	for time.Now().Before(deadline) {
		time.Sleep(10 * time.Second)
		kept, ignored = 0, 0
		payloads, err := env.FakeIntake.Client().GetTraces()
		if err != nil {
			fmt.Fprintln(os.Stderr, "querying fakeintake:", err)
			continue
		}
		count := func(spanService, resource string) {
			if spanService != service {
				return
			}
			switch resource {
			case "GET /environment-kept":
				kept++
			case "GET /environment-ignored":
				ignored++
			}
		}
		// Recent Agents send the string-indexed format, older ones the legacy one.
		for _, p := range payloads {
			for _, tp := range p.TracerPayloads {
				for _, chunk := range tp.Chunks {
					for _, span := range chunk.Spans {
						count(span.Service, span.Resource)
					}
				}
			}
			for _, tp := range p.IdxTracerPayloads {
				for _, chunk := range tp.GetChunks() {
					for _, span := range chunk.GetSpans() {
						count(fakeintakeclient.IdxStr(tp.GetStrings(), span.GetServiceRef()), fakeintakeclient.IdxStr(tp.GetStrings(), span.GetResourceRef()))
					}
				}
			}
		}
		// Enough traces to tell: the kept ones show the pipeline works.
		if kept >= 10 {
			break
		}
	}
	details := map[string]any{"kept_spans": kept, "ignored_spans": ignored, "service": service}
	if kept == 0 {
		return false, details, errors.New("no trace reached fakeintake at all: the trace pipeline itself is broken, not only the filter")
	}
	return ignored == 0, details, nil
}

// ---------------------------------------------------------------------------
// ad-kubelet-host-template-var: %%env_DD_KUBERNETES_KUBELET_HOST%% in check templates

// checkKubeletHostTemplate schedules an http_check through a pod annotation whose URL uses
// %%env_DD_KUBERNETES_KUBELET_HOST%%, next to a control one that doesn't, and checks both run.
func checkKubeletHostTemplate(env *sandboxEnv, runID string) (bool, map[string]any, error) {
	const ns = "environment-ad"
	if err := ensureNamespace(env, ns); err != nil {
		return false, nil, err
	}
	instances := map[string]string{
		"control": "http://%%host%%:8080/",
		"target":  "http://%%env_DD_KUBERNETES_KUBELET_HOST%%:10255/healthz",
	}
	k8s := env.KubernetesCluster.Client()
	ctx := context.Background()
	for role, url := range instances {
		// An explicit tag to find the series: http_check doesn't tag its metrics with the instance name.
		annotation := fmt.Sprintf(`{"http_check":{"init_config":{},"instances":[{"name":"sbx-%[1]s-%[2]s","url":"%[3]s","timeout":2,"tags":["sbx_check:%[1]s-%[2]s"]}]}}`, role, runID, url)
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:        fmt.Sprintf("http-%s-%s", role, runID),
				Labels:      map[string]string{"run": runID},
				Annotations: map[string]string{"ad.datadoghq.com/web.checks": annotation},
			},
			Spec: corev1.PodSpec{
				TerminationGracePeriodSeconds: new(int64),
				Containers: []corev1.Container{{
					Name: "web", Image: defaultBusybox,
					Command: []string{"sh", "-c", "mkdir -p /www && echo ok > /www/index.html && httpd -f -p 8080 -h /www"},
				}},
			},
		}
		if _, err := k8s.CoreV1().Pods(ns).Create(ctx, pod, metav1.CreateOptions{}); err != nil {
			return false, nil, err
		}
	}
	defer func() {
		_ = k8s.CoreV1().Pods(ns).DeleteCollection(ctx, metav1.DeleteOptions{}, metav1.ListOptions{LabelSelector: "run=" + runID})
	}()

	seen := map[string]bool{}
	deadline := time.Now().Add(150 * time.Second)
	for time.Now().Before(deadline) && !(seen["control"] && seen["target"]) {
		time.Sleep(10 * time.Second)
		for role := range instances {
			series, err := env.FakeIntake.Client().FilterMetrics("network.http.can_connect",
				fakeintakeclient.WithTags[*aggregator.MetricSeries]([]string{"sbx_check:" + role + "-" + runID}))
			if err != nil {
				fmt.Fprintln(os.Stderr, "querying fakeintake:", err)
				continue
			}
			if len(series) > 0 {
				seen[role] = true
			}
		}
	}
	details := map[string]any{"control_check_ran": seen["control"], "target_check_ran": seen["target"]}
	if !seen["control"] {
		return false, details, errors.New("the control http_check never ran: the check pipeline itself is broken")
	}
	return seen["target"], details, nil
}

func scenarioFlavor(s scenario) string {
	if s.flavor == "" {
		return defaultFlavor
	}
	return s.flavor
}

func clusterAgentTag(v variant) string {
	if v.ClusterAgent != "" {
		return v.ClusterAgent
	}
	return v.Agent
}
