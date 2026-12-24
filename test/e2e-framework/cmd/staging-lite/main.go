// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Command staging-lite keeps a kind-on-EC2 cluster warm so that a developer, or a
// coding agent, can deploy an Agent build under test, drive a workload against it and
// check the result in a loop of a few minutes, without provisioning a cluster per run.
//
//	staging-lite up       provision the VM, kind cluster and fakeintake once (Pulumi)
//	staging-lite deploy   install or upgrade the Agent with Helm or the Datadog Operator, from a
//	                       registry image, a local image, or a binary overlaid on a base image
//	staging-lite churn    run the pod-churn workload and check its logs reach fakeintake
//	staging-lite iterate  deploy then churn, and report how long each step took
//	staging-lite down     destroy everything
//
// `up` encrypts stack outputs in a state file, which the other subcommands decrypt and load with
// the StaticStackProvisioner: they talk to the cluster directly, without running Pulumi.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/DataDog/datadog-agent/test/e2e-framework/common/utils"
	"github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/agent"
	"github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/fakeintake"
	"github.com/DataDog/datadog-agent/test/e2e-framework/components/kubernetes"
	"github.com/DataDog/datadog-agent/test/e2e-framework/components/remote"
	"github.com/DataDog/datadog-agent/test/e2e-framework/resources/aws"
	"github.com/DataDog/datadog-agent/test/e2e-framework/scenarios/aws/ec2"
	fakeintakescenario "github.com/DataDog/datadog-agent/test/e2e-framework/scenarios/aws/fakeintake"
	"github.com/DataDog/datadog-agent/test/e2e-framework/scenarios/aws/kindvm"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/components"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/environments"
	helminstaller "github.com/DataDog/datadog-agent/test/e2e-framework/testing/installers/kubernetes/helm"
	operatorinstaller "github.com/DataDog/datadog-agent/test/e2e-framework/testing/installers/kubernetes/operator"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/provisioners"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/runner"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/runner/parameters"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/standalone"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/utils/infra"

	"github.com/pulumi/pulumi/sdk/v3/go/pulumi"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	// Public registries that need no credentials by default: an image of the internal ECRs gets an
	// image pull Secret from the token setImagePullCredentials mints for it. public.ecr.aws mirrors
	// Docker Hub's official images without its rate limits.
	defaultRegistry = "registry.datadoghq.com"
	defaultBusybox  = "public.ecr.aws/docker/library/busybox:1.36"
	agentNamespace  = "datadog"
	defaultName     = "staging-lite"
	// One kind node, with room for the Agent, fakeintake and the workloads next to it.
	defaultInstanceType = "t3.2xlarge"
)

// sandboxEnv is environments.Kubernetes plus the VM running kind, needed to side-load
// local images. Its fields are declared directly, as the StaticStackProvisioner only
// wires direct fields.
type sandboxEnv struct {
	KubernetesCluster *components.KubernetesCluster
	FakeIntake        *components.FakeIntake
	Agent             *components.KubernetesAgent
	RemoteHost        *components.RemoteHost
}

func (e *sandboxEnv) KubernetesClusterOutput() *kubernetes.ClusterOutput {
	if e.KubernetesCluster == nil {
		e.KubernetesCluster = &components.KubernetesCluster{}
	}
	return &e.KubernetesCluster.ClusterOutput
}

func (e *sandboxEnv) FakeIntakeOutput() *fakeintake.FakeintakeOutput {
	if e.FakeIntake == nil {
		e.FakeIntake = &components.FakeIntake{}
	}
	return &e.FakeIntake.FakeintakeOutput
}

func (e *sandboxEnv) KubernetesAgentOutput() *agent.KubernetesAgentOutput {
	if e.Agent == nil {
		e.Agent = &components.KubernetesAgent{}
	}
	return &e.Agent.KubernetesAgentOutput
}

func (e *sandboxEnv) RemoteHostOutput() *remote.HostOutput {
	if e.RemoteHost == nil {
		e.RemoteHost = &components.RemoteHost{}
	}
	return &e.RemoteHost.HostOutput
}

func (e *sandboxEnv) DisableFakeIntake() { e.FakeIntake = nil }
func (e *sandboxEnv) DisableAgent()      { e.Agent = nil }

func (e *sandboxEnv) kubernetes() *environments.Kubernetes {
	return &environments.Kubernetes{KubernetesCluster: e.KubernetesCluster, FakeIntake: e.FakeIntake, Agent: e.Agent}
}

func main() {
	// Under `bazel run`, relative paths (--overlay, --values, --datadog-agent) are the caller's.
	if dir := os.Getenv("BUILD_WORKING_DIRECTORY"); dir != "" {
		if err := os.Chdir(dir); err != nil {
			fmt.Fprintln(os.Stderr, "error:", err)
			os.Exit(1)
		}
	}
	cmds := commands()
	if len(os.Args) < 2 || os.Args[1] == "help" || os.Args[1] == "-h" || os.Args[1] == "--help" {
		printHelp(cmds)
		if len(os.Args) < 2 {
			os.Exit(2)
		}
		return
	}
	err := fmt.Errorf("unknown command %q: run `staging-lite help` for the commands and their flags", os.Args[1])
	for _, c := range cmds {
		if c.name == os.Args[1] {
			err = c.run(os.Args[2:])
		}
	}
	if errors.Is(err, flag.ErrHelp) {
		return
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

// ---------------------------------------------------------------------------
// up / down

type commonFlags struct {
	name     string
	stateDir string
}

func (c *commonFlags) register(fs *flag.FlagSet) {
	c.name = defaultName
	c.stateDir = defaultStateDir()
	fs.Func("name", "Environment `name`, also in the Pulumi stack name: lowercase letters, digits and dashes (default \""+defaultName+"\")", func(v string) error {
		if err := checkName(v); err != nil {
			// An environment created before names were checked stays reachable by its name.
			if _, statErr := os.Stat(filepath.Join(c.stateDir, v+".json")); statErr != nil {
				return err
			}
			fmt.Fprintf(os.Stderr, "warning: %v; using the existing environment %q, recreate it under a valid name\n", err, v)
		}
		c.name = v
		return nil
	})
}

// defaultStateDir holds the state files, and the markers of the environments that forward to dddev;
// STAGING_LITE_STATE_DIR overrides it.
func defaultStateDir() string {
	if dir := os.Getenv("STAGING_LITE_STATE_DIR"); dir != "" {
		return dir
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".cache", "staging-lite")
}

func (c *commonFlags) statePath() string { return filepath.Join(c.stateDir, c.name+".json") }

// forget removes the files of a destroyed environment, so that a later `up` of the same name starts afresh.
func (c *commonFlags) forget() {
	_ = os.Remove(c.statePath())
	_ = os.Remove(c.dddevMarker())
}

// resolve loads the environment's dddev setup.
func (c *commonFlags) resolve() { loadDDDevEnv(*c) }

func pulumiProvisioner(name, instanceType string, worker *kubernetes.KindWorkerNode) provisioners.Provisioner {
	// Internet access, like `dda inv aws.create-kind`: in the agent-sandbox account, the
	// no-internet security group also blocks the agent-qa ECR caches the kind node image
	// and the Agent images come from.
	runOpts := []kindvm.RunOption{
		kindvm.WithName(name),
		kindvm.WithInternetAccess(),
		// fakeintake runs as a container on the VM, rather than as an ECS task behind a load balancer:
		// one instance per environment, a faster up, and no per-stack API key parameter in SSM, which
		// test-infra-cleaner reaps on an environment that lives for days.
		kindvm.WithFakeintakeOnHost(),
		kindvm.WithFakeintakeOptions(fakeintakeOptions()...),
	}
	if instanceType != "" {
		runOpts = append(runOpts, kindvm.WithVMOptions(ec2.WithInstanceType(instanceType)))
	}
	if worker != nil {
		runOpts = append(runOpts, kindvm.WithKindWorkerNodes(*worker))
	}
	// test-infra-cleaner deletes instances whose "last-activity" tag is old: the VM keeps it fresh
	// while used over SSH, and every environment command opens an SSH session (touchActivity).
	cfg := runner.ConfigMap{}
	cfg.Set(runner.AWSTrackSSHActivity, "true", false)
	return provisioners.NewTypedPulumiProvisioner("aws-kind-staging-lite-"+name, func(ctx *pulumi.Context, env *sandboxEnv) error {
		awsEnv, err := aws.NewEnvironment(ctx)
		if err != nil {
			return err
		}
		// No Agent here: `deploy` installs it with Helm, so that changing it doesn't need Pulumi.
		return kindvm.RunWithEnv(ctx, awsEnv, env, kindvm.GetRunParams(runOpts...))
	}, cfg)
}

// fakeintakeOptions bounds fakeintake's memory with a retention period, as an environment lives for
// hours. It forwards to dddev only when `up --dddev` set the environment up for it: the fakeintake on
// the VM doesn't by default.
func fakeintakeOptions() []fakeintakescenario.Option {
	opts := []fakeintakescenario.Option{
		fakeintakescenario.WithMemory(4096),
		fakeintakescenario.WithRetentionPeriod("15m"),
	}
	if os.Getenv("STAGING_LITE_DDDEV_URL") != "" {
		opts = append(opts, fakeintakescenario.WithDDDevForwarding())
	}
	return opts
}

// savedFakeintakeURL returns the fakeintake URL of the environment's state, or "" without one.
func savedFakeintakeURL(c commonFlags) (string, error) {
	state, err := c.stateMetadata()
	if err != nil {
		return "", err
	}
	var fakeintake struct {
		URL string `json:"url"`
	}
	if raw, ok := state["fakeIntake"]; ok {
		if err := json.Unmarshal(raw, &fakeintake); err != nil {
			return "", errors.New("invalid fakeintake state")
		}
	}
	return fakeintake.URL, nil
}

func cmdUp(args []string) error {
	fs := newFlagSet("up")
	var c commonFlags
	c.register(fs)
	instanceType := fs.String("instance-type", defaultInstanceType, "EC2 instance type of the kind VM, with its single kind node")
	dddev := fs.Bool("dddev", false, "Forward what fakeintake receives to dddev, with the API key every staging-lite environment shares, and set up the dddev dashboard and log index (through dd-auth). Each up sets it: an up without it stops the forwarding")
	profileName := fs.String("profile", "", "Flavor of the environment, modeled on a kind of staging node: "+profileDenseNodeOOM+" ("+profiles[profileDenseNodeOOM].summary+"), or "+profileNone+". Empty: the environment's current one. Changing it recreates the kind cluster")
	if err := fs.Parse(args); err != nil {
		return err
	}
	// The profile stays as it is unless given: a change recreates the kind cluster.
	if *profileName == "" {
		var err error
		*profileName, err = savedProfile(c)
		if err != nil {
			return err
		}
	}
	prof, err := lookupProfile(*profileName)
	if err != nil {
		return err
	}
	if err := showPulumiProgress(); err != nil {
		return err
	}
	if err := setPulumiPassphrase(); err != nil {
		return err
	}
	previousFakeintake, err := savedFakeintakeURL(c)
	if err != nil {
		return err
	}
	if err := checkSSHKey(); err != nil {
		return err
	}
	if err := checkAWSCredentials(); err != nil {
		return err
	}
	if *dddev {
		// Before the environment is marked as forwarding to dddev: a failure leaves it as it was.
		if _, err := readDDDevKey(); err != nil {
			return err
		}
		if err := setupDDDev(c); err != nil {
			return err
		}
	}
	// Without --dddev, the environment stops forwarding: its mark goes once the update succeeded, so that a
	// failed one is retried with the warning below.
	_, markErr := os.Stat(c.dddevMarker())
	stoppingDDDev := !*dddev && markErr == nil
	if !stoppingDDDev {
		c.resolve()
	}
	if err := loadDDDevKey(); err != nil {
		return err
	}
	// Before anything runs against the VM of the state: it may be gone, and its IP someone else's.
	if _, err := forgetDeadVM(context.Background(), c.name); err != nil {
		return err
	}
	if err := os.MkdirAll(c.stateDir, 0o700); err != nil {
		return err
	}
	ctx := standalone.NewContext(c.stateDir)
	start := time.Now()
	env, err := standalone.Provision[sandboxEnv](ctx, c.name, pulumiProvisioner(c.name, *instanceType, prof.kindWorkerNode()))
	if err != nil {
		return err
	}
	if stoppingDDDev {
		if err := os.Remove(c.dddevMarker()); err != nil {
			return err
		}
	}
	state := map[string]any{
		"_source":           "staging-lite up " + c.name,
		"_profile":          profileOrEmpty(prof),
		"kubernetesCluster": env.KubernetesCluster.ClusterOutput,
		"fakeIntake":        env.FakeIntake.FakeintakeOutput,
		"remoteHost":        env.RemoteHost.HostOutput,
	}
	b, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	// The snapshot includes cluster credentials: persist only encrypted bytes.
	if err := c.writeState(b); err != nil {
		return err
	}
	res := map[string]any{"step": "up", "environment": c.name, "instance_type": *instanceType, "seconds": time.Since(start).Seconds(), "state": c.statePath(), "fakeintake": env.FakeIntake.URL}
	if prof != nil {
		res["profile"] = prof.name
	}
	if previousFakeintake != "" && previousFakeintake != env.FakeIntake.URL {
		// An Agent already deployed keeps sending to the previous fakeintake, e.g. the ECS one of an environment
		// created before fakeintake moved onto the VM, until the next deploy.
		res["redeploy_needed"] = fmt.Sprintf("fakeintake moved from %s: run deploy so that the Agent sends to it", previousFakeintake)
		fmt.Fprintln(os.Stderr, "warning:", res["redeploy_needed"])
	} else if stoppingDDDev {
		// The Agent sends its Kubernetes resources to dddev itself, with the key it started with.
		res["redeploy_needed"] = "fakeintake stopped forwarding to dddev (no --dddev): run deploy so that the Agent stops sending to dddev too"
		fmt.Fprintln(os.Stderr, "warning:", res["redeploy_needed"])
	}
	return report(res)
}

func cmdDown(args []string) error {
	fs := newFlagSet("down")
	var c commonFlags
	c.register(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if err := setPulumiPassphrase(); err != nil {
		return err
	}
	if err := showPulumiProgress(); err != nil {
		return err
	}
	if err := checkSSHKey(); err != nil {
		// A VM already gone needs none, and recovery handles it.
		fmt.Fprintln(os.Stderr, "warning:", err, "(the destroy may hang on the VM's remote commands)")
	}
	if err := checkAWSCredentials(); err != nil {
		return err
	}
	c.resolve()
	// Tearing down must work without the key: the stack only needs one for its configuration.
	if err := loadDDDevKey(); err != nil {
		fmt.Fprintln(os.Stderr, "warning:", err)
	}
	if _, err := forgetDeadVM(context.Background(), c.name); err != nil {
		return err
	}
	ctx := standalone.NewContext(c.stateDir)
	start := time.Now()
	if err := standalone.Destroy(ctx, c.name, pulumiProvisioner(c.name, "", nil)); err != nil {
		return err
	}
	c.forget()
	return report(map[string]any{"step": "down", "seconds": time.Since(start).Seconds()})
}

func loadEnv(c commonFlags) (*sandboxEnv, error) {
	data, err := c.readState()
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("no state for environment %q (%w): run `staging-lite up --name %s` first", c.name, err, c.name)
	}
	if err != nil {
		return nil, err
	}
	ctx := standalone.NewContext(c.stateDir)
	env, err := standalone.Provision[sandboxEnv](ctx, c.name, provisioners.NewStaticStackProvisionerFromJSON[sandboxEnv]("", data))
	if err != nil {
		return nil, err
	}
	touchActivity(env)
	return env, nil
}

// touchActivity opens an SSH session on the VM, whose PAM hook refreshes the instance's
// "last-activity" tag, so that test-infra-cleaner leaves an environment in use alone. An idle one
// still goes away, and `up` then recreates it. Best effort.
func touchActivity(env *sandboxEnv) {
	if env.RemoteHost == nil {
		return
	}
	if _, err := env.RemoteHost.Execute("true"); err != nil {
		fmt.Fprintln(os.Stderr, "refreshing the VM's last-activity tag:", err)
	}
}

// ---------------------------------------------------------------------------
// deploy

type deployFlags struct {
	commonFlags
	agentImage        string
	clusterAgentImage string
	localImage        string
	overlay           multiFlag
	overlayBase       string
	values            string
	chartVersion      string
	installer         string
	operatorChart     string
	datadogAgent      string
	// extraValues is deep-merged over the defaults, before --values (set by `repro`).
	extraValues map[string]any
	// profileDatadogAgent is the DatadogAgent of the environment's profile, merged over the defaults,
	// before --datadog-agent (applyProfile).
	profileDatadogAgent map[string]any
}

type multiFlag []string

func (m *multiFlag) String() string     { return strings.Join(*m, ",") }
func (m *multiFlag) Set(v string) error { *m = append(*m, v); return nil }

func (d *deployFlags) register(fs *flag.FlagSet) {
	d.commonFlags.register(fs)
	fs.StringVar(&d.agentImage, "agent-image", "", "Agent image to deploy, pulled by the cluster (default: build the local checkout with dda build docker and side-load it into kind)")
	fs.StringVar(&d.clusterAgentImage, "cluster-agent-image", defaultRegistry+"/cluster-agent:latest", "Cluster Agent image, pulled by the cluster")
	fs.StringVar(&d.localImage, "local-image", "", "Local Docker image to side-load into kind and deploy as the Agent, instead of --agent-image")
	fs.Var(&d.overlay, "overlay", "`src=dst`: copy a local file into --overlay-base at dst, build that image on the kind VM and load it into kind (repeatable), e.g. ./bin/agent/agent=/opt/datadog-agent/bin/agent/agent")
	fs.StringVar(&d.overlayBase, "overlay-base", "", "Base image of --overlay, pulled by the kind VM (default: the latest nightly of main, pinned to its commit)")
	fs.StringVar(&d.installer, "installer", installerHelm, "How to install the Agent: "+installerHelm+" (the datadog chart) or "+installerOperator+" (the Datadog Operator and a DatadogAgent); deploying with one removes the Agent the other installed. An environment with a profile (up --profile) always uses "+installerOperator)
	fs.StringVar(&d.values, "values", "", "Extra Helm values file, deep-merged over the defaults (--installer helm)")
	fs.StringVar(&d.chartVersion, "chart-version", "", "datadog Helm chart version to install (empty: the latest; --installer helm)")
	fs.StringVar(&d.operatorChart, "operator-chart-version", "", "datadog-operator Helm chart version to install (empty: the latest; --installer operator)")
	fs.StringVar(&d.datadogAgent, "datadog-agent", "", "Extra DatadogAgent YAML file, deep-merged over the defaults, e.g. {spec: {features: ...}} (--installer operator)")
}

const (
	installerHelm     = "helm"
	installerOperator = "operator"
)

// check rejects the flags of the installer that isn't used, which would otherwise be silently ignored.
func (d *deployFlags) check() error {
	switch d.installer {
	case installerHelm:
		if d.operatorChart != "" || d.datadogAgent != "" {
			return errors.New("--operator-chart-version and --datadog-agent need --installer operator")
		}
	case installerOperator:
		if d.values != "" || d.chartVersion != "" || d.extraValues != nil {
			return errors.New("--values and --chart-version are Helm values: with --installer operator, use --datadog-agent and --operator-chart-version")
		}
	default:
		return fmt.Errorf("unknown --installer %q: %s or %s", d.installer, installerHelm, installerOperator)
	}
	return nil
}

func cmdDeploy(args []string) error {
	fs := newFlagSet("deploy")
	var d deployFlags
	d.register(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if err := d.applyProfile(flagSet(fs, "installer")); err != nil {
		return err
	}
	d.resolve()
	if err := loadDDDevKey(); err != nil {
		return err
	}
	env, err := loadEnv(d.commonFlags)
	if err != nil {
		return err
	}
	start := time.Now()
	timings, err := deploy(env, d)
	if err != nil {
		return err
	}
	res := map[string]any{"step": "deploy", "seconds": timings}
	if links := dddevLinks(d.name, deployedTag(env, d), start, time.Now()); links != nil {
		res["dddev"] = links
	}
	return report(res)
}

// buildDefaultImage builds the local checkout only when no artifact was selected.
// Give each build a fresh tag so a redeploy cannot reuse pods running the previous image.
func (d *deployFlags) buildDefaultImage(build func(string, ...string) error) error {
	if d.agentImage != "" || d.localImage != "" || len(d.overlay) > 0 {
		return nil
	}
	tag := "local-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	// --registry only names the image: --no-push keeps it in the local Docker daemon.
	// A dedicated dev environment keeps amd64 selection away from the user's default one.
	if err := build("dda", "build", "docker", "--arch", "amd64", "--id", "staging-lite-build",
		"--registry", "staging-lite", "--tag", tag, "--no-push"); err != nil {
		return fmt.Errorf("building the local Agent image: %w", err)
	}
	d.localImage = "staging-lite/agent-e2e-tests:" + tag
	return nil
}

// deploy returns the time spent in each step, in seconds.
func deploy(env *sandboxEnv, d deployFlags) (map[string]float64, error) {
	timings := map[string]float64{}
	if err := d.check(); err != nil {
		return nil, err
	}
	// First: a bad flag or file must neither cost an image build nor remove the other installer's Agent.
	var extra map[string]any
	for _, path := range []string{d.values, d.datadogAgent} {
		if path == "" {
			continue
		}
		var err error
		if extra, err = readValues(path); err != nil {
			return nil, err
		}
	}
	if d.agentImage == "" && d.localImage == "" && len(d.overlay) == 0 {
		start := time.Now()
		if err := d.buildDefaultImage(runLocalImageBuild); err != nil {
			return nil, err
		}
		timings["local_build"] = time.Since(start).Seconds()
	}
	// Overlays still use a pinned nightly base unless an explicit base is supplied.
	if len(d.overlay) > 0 && d.overlayBase == "" {
		nightly, err := latestNightly(context.Background(), http.DefaultClient)
		if err != nil {
			return nil, err
		}
		d.overlayBase = nightly
	}
	// Before anything reads the runner profile's registry credentials.
	if err := setImagePullCredentials(context.Background(), d.agentImage, d.clusterAgentImage, d.overlayBase); err != nil {
		return nil, err
	}
	image := d.agentImage
	pullPolicy := "IfNotPresent"

	switch {
	case len(d.overlay) > 0:
		// Only the overlaid files travel: the VM pulls the base image and builds the overlay
		// itself. Shipping the whole image from here costs minutes per iteration.
		start := time.Now()
		built, err := remoteOverlay(env, d.overlayBase, d.overlay)
		if err != nil {
			return nil, err
		}
		timings["remote_build_and_import"] = time.Since(start).Seconds()
		image = built
		pullPolicy = "Never"
	case d.localImage != "":
		start := time.Now()
		if err := sideLoad(env, d.localImage); err != nil {
			return nil, err
		}
		timings["side_load"] = time.Since(start).Seconds()
		image = d.localImage
		pullPolicy = "Never"
	}

	if strings.Contains(image, "@") || strings.Contains(d.clusterAgentImage, "@") {
		return nil, errors.New("image digests (repo@sha256:...) aren't supported, use a tag")
	}
	repo, tag := splitImage(image)
	caRepo, caTag := splitImage(d.clusterAgentImage)
	orchestratorSecret, err := ensureDDDevOrchestratorSecret(env)
	if err != nil {
		return nil, err
	}
	if d.installer == installerOperator {
		if pullPolicy == "Never" && !strings.Contains(repo, "/") {
			// kind stores a short local name, e.g. my-agent:dev, as docker.io/library/my-agent:dev, while the
			// operator would prefix it with its own registry.
			repo = "docker.io/library/" + repo
		}
		return deployWithOperator(env, d, timings, operatorinstaller.Image{Repository: repo, Tag: tag, PullPolicy: pullPolicy},
			operatorinstaller.Image{Repository: caRepo, Tag: caTag}, orchestratorSecret, extra)
	}

	start := time.Now()
	if err := operatorinstaller.Uninstall(context.Background(), env.kubernetes(), agentNamespace); err != nil {
		return nil, fmt.Errorf("removing the Agent the operator installed: %w", err)
	}
	timings["remove_other_installer"] = time.Since(start).Seconds()
	agentImage := map[string]any{"repository": repo, "tag": tag, "pullPolicy": pullPolicy}
	if !isVersionTag(tag) {
		// The chart derives some defaults from the Agent version in the tag, which a local or a
		// CI tag (agent-qa:<pipeline-id>-<sha8>) doesn't carry, and refuses one it can't parse.
		// A released version keeps the chart's own logic, since a regression can depend on it.
		agentImage["doNotCheckTag"] = true
	}
	clusterAgentImage := map[string]any{"repository": caRepo, "tag": caTag}
	if !isVersionTag(caTag) {
		clusterAgentImage["doNotCheckTag"] = true
	}
	values := map[string]any{
		"agents": map[string]any{
			"image":      agentImage,
			"containers": map[string]any{"agent": map[string]any{"env": dogstatsdStreamEnv()}},
		},
		"clusterAgent": map[string]any{"image": clusterAgentImage},
		"datadog": map[string]any{
			"clusterName": agentClusterName(infra.StackName(d.name)),
			"logs":        map[string]any{"enabled": true, "containerCollectAll": true},
		},
	}
	// MergeValues, rather than deepMerge, adds a caller's env list to these, e.g. the DogStatsD stream socket.
	if d.extraValues != nil {
		helminstaller.MergeValues(values, d.extraValues)
	}
	if orchestratorSecret != "" {
		envFrom := []any{map[string]any{"secretRef": map[string]any{"name": orchestratorSecret}}}
		values = deepMerge(values, map[string]any{
			"datadog":      map[string]any{"envFrom": envFrom},
			"clusterAgent": map[string]any{"envFrom": envFrom},
		})
	}
	if extra != nil {
		helminstaller.MergeValues(values, extra)
	}

	start = time.Now()
	err = helminstaller.Install(context.Background(), env.kubernetes(), helminstaller.Params{
		AgentVersion:        tag,
		ClusterAgentVersion: caTag,
		Namespace:           agentNamespace,
		ChartVersion:        d.chartVersion,
		Values:              values,
	})
	if err != nil {
		return nil, fmt.Errorf("helm install: %w", err)
	}
	timings["helm_upgrade_and_ready"] = time.Since(start).Seconds()
	return timings, nil
}

// deployWithOperator installs the Agent with the Datadog Operator, with the same defaults as the Helm
// installation: the logs of every container, and the cluster name that the dddev links filter on.
func deployWithOperator(env *sandboxEnv, d deployFlags, timings map[string]float64, agentImage, clusterAgentImage operatorinstaller.Image, orchestratorSecret string, extra map[string]any) (map[string]float64, error) {
	start := time.Now()
	if err := helminstaller.Uninstall(context.Background(), env.kubernetes(), agentNamespace); err != nil {
		return nil, fmt.Errorf("removing the Agent Helm installed: %w", err)
	}
	timings["remove_other_installer"] = time.Since(start).Seconds()

	nodeAgent := map[string]any{"containers": map[string]any{"agent": map[string]any{"env": dogstatsdStreamEnv()}}}
	clusterAgent := map[string]any{}
	if orchestratorSecret != "" {
		envFrom := []any{map[string]any{"secretRef": map[string]any{"name": orchestratorSecret}}}
		nodeAgent["envFrom"] = envFrom
		clusterAgent["envFrom"] = envFrom
	}
	spec := map[string]any{
		"global": map[string]any{"clusterName": agentClusterName(infra.StackName(d.name))},
		"features": map[string]any{
			"logCollection": map[string]any{"enabled": true, "containerCollectAll": true},
		},
		"override": map[string]any{"nodeAgent": nodeAgent, "clusterAgent": clusterAgent},
	}
	dda := map[string]any{"spec": spec}
	if d.profileDatadogAgent != nil {
		// A copy: the merge inserts maps by reference, and --datadog-agent then merges into them, which would
		// change the profile for a later deploy of the same process (oom-experiment's next variant).
		profile, err := deepCopyValues(d.profileDatadogAgent)
		if err != nil {
			return nil, err
		}
		helminstaller.MergeValues(dda, profile)
	}
	// An env list of the overlay adds to these (the DogStatsD stream socket), as with Helm values.
	if extra != nil {
		helminstaller.MergeValues(dda, extra)
	}

	start = time.Now()
	err := operatorinstaller.Install(context.Background(), env.kubernetes(), operatorinstaller.Params{
		Namespace:         agentNamespace,
		ChartVersion:      d.operatorChart,
		AgentImage:        agentImage,
		ClusterAgentImage: clusterAgentImage,
		DatadogAgent:      dda,
	})
	if err != nil {
		return nil, fmt.Errorf("operator install: %w", err)
	}
	timings["operator_apply_and_ready"] = time.Since(start).Seconds()
	return timings, nil
}

// copyToVM copies a file to the VM. RemoteHost.CopyFile fails by panicking, through the
// standalone context's FailNow: turn that into an error.
func copyToVM(env *sandboxEnv, src, dst string) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("copying %s to the VM: %v", src, r)
		}
	}()
	env.RemoteHost.CopyFile(src, dst)
	return nil
}

// setPulumiPassphrase exposes the resolved E2E passphrase to Pulumi Automation.
// The same value encrypts the separate staging-lite snapshot.
func setPulumiPassphrase() error {
	passphrase, err := statePassphrase()
	if err != nil {
		return err
	}
	return os.Setenv("PULUMI_CONFIG_PASSPHRASE", passphrase)
}

// dogstatsdStreamSocket is where the Agent listens for DogStatsD over a Unix stream socket, next to its
// datagram socket, in the socket directory both installers mount from the host: most of staging's
// DogStatsD traffic uses it, and the Agent doesn't listen there by default.
const dogstatsdStreamSocket = "/var/run/datadog/dsd-stream.socket"

func dogstatsdStreamEnv() []any {
	return []any{map[string]any{"name": "DD_DOGSTATSD_STREAM_SOCKET", "value": dogstatsdStreamSocket}}
}

// versionTag matches the tags the datadog chart reads an Agent version from: 7.86.0, 7.86.0-rc.2,
// 7.86.0-jmx, and the floating latest, 7 and 7-jmx.
var versionTag = regexp.MustCompile(`^(latest|\d+(-jmx)?|\d+\.\d+\.\d+([-.].*)?)$`)

func isVersionTag(tag string) bool { return versionTag.MatchString(tag) }

// registryCredential returns the runner profile's credential for the registry of image, if it has one
// (see setImagePullCredentials), e.g. for an --overlay-base built by CI.
func registryCredential(image string) (*utils.ImagePullCredential, error) {
	store := runner.GetProfile().ParamStore()
	registry, err := store.GetWithDefault(parameters.ImagePullRegistry, "")
	if err != nil || registry == "" {
		return nil, err
	}
	username, err := store.GetWithDefault(parameters.ImagePullUsername, "")
	if err != nil {
		return nil, err
	}
	password, err := store.Get(parameters.ImagePullPassword)
	if err != nil {
		return nil, fmt.Errorf("resolving the image pull password: %w", err)
	}
	credentials, err := utils.ParseImagePullCredentials(registry, username, password)
	if err != nil {
		return nil, err
	}
	for _, c := range credentials {
		if strings.HasPrefix(image, c.Registry+"/") {
			return &c, nil
		}
	}
	return nil, nil
}

// remoteOverlay copies the overlaid files to the kind VM, builds `FROM base` + those files
// there, imports the result into every kind node and returns the image name.
func remoteOverlay(env *sandboxEnv, base string, overlays []string) (string, error) {
	if env.RemoteHost == nil {
		return "", errors.New("the environment state has no remote host: recreate it with `staging-lite up`")
	}
	credential, err := registryCredential(base)
	if err != nil {
		return "", err
	}
	stamp := strconv.FormatInt(time.Now().Unix(), 10)
	dir := "/tmp/staging-lite-overlay-" + stamp
	if err := env.RemoteHost.MkdirAll(dir); err != nil {
		return "", err
	}
	dockerfile := []string{"FROM " + base}
	for i, o := range overlays {
		src, dst, ok := strings.Cut(o, "=")
		if !ok || src == "" || dst == "" {
			return "", fmt.Errorf("invalid --overlay %q, expected src=dst", o)
		}
		if _, err := os.Stat(src); err != nil {
			return "", err
		}
		name := fmt.Sprintf("overlay-%d", i)
		if err := copyToVM(env, src, dir+"/"+name); err != nil {
			_, _ = env.RemoteHost.Execute("rm -rf " + shellQuote(dir))
			return "", err
		}
		// Keep the files' mode: only what's executable locally becomes executable in the image.
		mode := "644"
		if info, err := os.Stat(src); err == nil && info.Mode()&0o111 != 0 {
			mode = "755"
		}
		dockerfile = append(dockerfile, fmt.Sprintf("COPY --chmod=%s %s %s", mode, name, dst))
	}
	if _, err := env.RemoteHost.WriteFile(dir+"/Dockerfile", []byte(strings.Join(dockerfile, "\n")+"\n")); err != nil {
		return "", err
	}
	image := "staging-lite/agent:overlay-" + stamp
	if err := buildAndImport(env, dir, image, credential); err != nil {
		return "", err
	}
	return image, nil
}

// buildAndImport builds the image of the build context dir on the kind VM, imports it into every kind
// node, and removes dir. credential, if any, logs the build in to the registry of its base image.
func buildAndImport(env *sandboxEnv, dir, image string, credential *utils.ImagePullCredential) error {
	// A Docker config of its own for the build, outside the build context, so that a registry token
	// it logs in with never outlives the build.
	dockerConfig := dir + "-docker"
	login, password := "", ""
	if credential != nil {
		// The password comes on stdin, never on a command line.
		login = fmt.Sprintf("sudo env DOCKER_CONFIG=%s docker login --username %s --password-stdin %s >/dev/null\n",
			shellQuote(dockerConfig), shellQuote(credential.Username), shellQuote(credential.Registry))
		password = credential.Password
	}
	script := fmt.Sprintf(`set -e
exec 2>&1
trap 'sudo rm -rf %[2]s %[4]s' EXIT
%[5]ssudo env DOCKER_CONFIG=%[4]s docker build -q -t %[1]s %[2]s
for node in $(sudo docker ps -q --filter label=io.x-k8s.kind.cluster=%[3]s); do
  sudo docker save %[1]s | sudo docker exec -i "$node" ctr -n k8s.io images import --all-platforms -
done`, shellQuote(image), shellQuote(dir), shellQuote(env.KubernetesCluster.ClusterName), shellQuote(dockerConfig), login)
	if out, err := runWithStdin(env, script, password); err != nil {
		return fmt.Errorf("building %s on the kind VM: %w\n%s", image, err, out)
	}
	return nil
}

// runWithStdin runs script on the kind VM with input on its stdin, and returns its output.
func runWithStdin(env *sandboxEnv, script, input string) (string, error) {
	session, stdin, stdout, err := env.RemoteHost.Start(script)
	if err != nil {
		return "", err
	}
	defer session.Close()
	_, werr := io.WriteString(stdin, input)
	stdin.Close()
	out, rerr := io.ReadAll(stdout)
	return string(out), errors.Join(werr, rerr, session.Wait())
}

// sideLoad copies a local image to the kind VM and imports it into every kind node's containerd.
func sideLoad(env *sandboxEnv, image string) error {
	if err := checkLocalDocker(); err != nil {
		return err
	}
	if env.RemoteHost == nil {
		return errors.New("the environment state has no remote host: recreate it with `staging-lite up`")
	}
	tar, err := os.CreateTemp("", "staging-lite-image-*.tar")
	if err != nil {
		return err
	}
	tar.Close()
	defer os.Remove(tar.Name())
	if err := run("docker", "save", "-o", tar.Name(), image); err != nil {
		return err
	}
	remoteTar := "/tmp/" + filepath.Base(tar.Name())
	if err := copyToVM(env, tar.Name(), remoteTar); err != nil {
		return err
	}
	cluster := env.KubernetesCluster.ClusterName
	script := fmt.Sprintf(`set -e
trap 'rm -f %[2]s' EXIT
for node in $(sudo docker ps -q --filter label=io.x-k8s.kind.cluster=%[1]s); do
  sudo docker exec -i "$node" ctr -n k8s.io images import --all-platforms - < %[2]s
done`, shellQuote(cluster), shellQuote(remoteTar))
	if out, err := env.RemoteHost.Execute(script); err != nil {
		return fmt.Errorf("importing %s into kind: %w\n%s", image, err, out)
	}
	return nil
}

// ---------------------------------------------------------------------------
// churn and iterate

type churnFlags struct {
	commonFlags
	pods        int
	interval    time.Duration
	lifetime    time.Duration
	timeout     time.Duration
	minCoverage float64
	image       string
	// extraAnnotations are added to every pod (set by `repro`).
	extraAnnotations map[string]string
	// deleteAfter, if set, deletes each pod that long after its creation.
	deleteAfter time.Duration
}

func (c *churnFlags) register(fs *flag.FlagSet) {
	c.commonFlags.register(fs)
	fs.IntVar(&c.pods, "pods", 30, "Number of short-lived pods to create")
	fs.DurationVar(&c.interval, "interval", time.Second, "Delay between two pod creations")
	fs.DurationVar(&c.lifetime, "lifetime", 3*time.Second, "How long each pod runs after writing its log line")
	fs.DurationVar(&c.timeout, "timeout", 3*time.Minute, "How long to wait for the logs in fakeintake")
	fs.Float64Var(&c.minCoverage, "min-coverage", 1.0, "Minimum fraction of pods whose log line must reach fakeintake")
	fs.StringVar(&c.image, "image", defaultBusybox, "Image of the short-lived pods")
	fs.DurationVar(&c.deleteAfter, "delete-after", 0, "Delete each pod this long after creating it, removing its log files (0: keep them until the end)")
}

func cmdChurn(args []string) error {
	fs := newFlagSet("churn")
	var c churnFlags
	c.register(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	c.resolve()
	env, err := loadEnv(c.commonFlags)
	if err != nil {
		return err
	}
	res, err := podChurn(env, c)
	if res != nil {
		if rerr := report(res); rerr != nil {
			return rerr
		}
	}
	return err
}

func cmdIterate(args []string) error {
	fs := newFlagSet("iterate")
	var d deployFlags
	d.register(fs)
	var c churnFlags
	fs.IntVar(&c.pods, "pods", 30, "Number of short-lived pods to create")
	fs.DurationVar(&c.interval, "interval", time.Second, "Delay between two pod creations")
	fs.DurationVar(&c.lifetime, "lifetime", 3*time.Second, "How long each pod runs after writing its log line")
	fs.DurationVar(&c.timeout, "timeout", 3*time.Minute, "How long to wait for the logs in fakeintake")
	fs.Float64Var(&c.minCoverage, "min-coverage", 1.0, "Minimum fraction of pods whose log line must reach fakeintake")
	fs.StringVar(&c.image, "image", defaultBusybox, "Image of the short-lived pods")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if err := d.applyProfile(flagSet(fs, "installer")); err != nil {
		return err
	}
	d.resolve()
	c.commonFlags = d.commonFlags
	if err := loadDDDevKey(); err != nil {
		return err
	}

	start := time.Now()
	env, err := loadEnv(d.commonFlags)
	if err != nil {
		return err
	}
	loadSeconds := time.Since(start).Seconds()
	deployTimings, err := deploy(env, d)
	if err != nil {
		return err
	}
	res, err := podChurn(env, c)
	if res == nil {
		return err
	}
	res["step"] = "iterate"
	res["load_state_seconds"] = loadSeconds
	res["deploy_seconds"] = deployTimings
	res["total_seconds"] = time.Since(start).Seconds()
	if links := dddevLinks(d.name, deployedTag(env, d), start, time.Now()); links != nil {
		res["dddev"] = links
	}
	if rerr := report(res); rerr != nil {
		return rerr
	}
	return err
}

// deployedTag is the image tag of the Agent `deploy` installed, from the running DaemonSet:
// overlays get a generated tag.
func deployedTag(env *sandboxEnv, d deployFlags) string {
	// The Agent DaemonSet of the Helm installer, or of the operator's.
	for _, name := range []string{"dda-linux-datadog", "dda-agent"} {
		ds, err := env.KubernetesCluster.Client().AppsV1().DaemonSets(agentNamespace).Get(context.Background(), name, metav1.GetOptions{})
		if err != nil {
			continue
		}
		for _, c := range ds.Spec.Template.Spec.Containers {
			if c.Name == "agent" {
				_, tag := splitImage(c.Image)
				return tag
			}
		}
	}
	_, tag := splitImage(d.agentImage)
	return tag
}

func report(v map[string]any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	fmt.Println(string(b))
	return nil
}

// ---------------------------------------------------------------------------
// helpers

func splitImage(image string) (repo, tag string) {
	// Digests (repo@sha256:...) aren't supported: the chart takes a tag.
	// A tag follows the last ':' after the last '/', so registry ports aren't mistaken for tags.
	slash := strings.LastIndex(image, "/")
	if colon := strings.LastIndex(image, ":"); colon > slash {
		return image[:colon], image[colon+1:]
	}
	return image, "latest"
}

func run(name string, args ...string) error {
	cmd := exec.Command(name, args...)
	cmd.Stdout = os.Stderr
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s %s: %w", name, strings.Join(args, " "), err)
	}
	return nil
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
