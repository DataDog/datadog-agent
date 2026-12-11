// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

package fakeintake

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"al.essio.dev/pkg/shellescape"
	"github.com/cenkalti/backoff/v7"
	"github.com/pulumi/pulumi/sdk/v3/go/pulumi"

	"github.com/DataDog/datadog-agent/test/e2e-framework/common/utils"
	"github.com/DataDog/datadog-agent/test/e2e-framework/components"
	"github.com/DataDog/datadog-agent/test/e2e-framework/components/command"
	"github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/fakeintake"
	"github.com/DataDog/datadog-agent/test/e2e-framework/components/remote"
	"github.com/DataDog/datadog-agent/test/e2e-framework/resources/aws"
)

// HostDockerPort is the port of the host that NewHostDockerInstance publishes the fakeintake on. It's an unprivileged
// port that is rarely used: on the kind AMI, Apache already listens on port 80.
const HostDockerPort = 9080

// hostHealthTimeout bounds the wait for the fakeintake to answer its health check, on the host and from the
// machine running Pulumi.
const hostHealthTimeout = 2 * time.Minute

// hostHealthCheckTimeout bounds each health check of the fakeintake.
const hostHealthCheckTimeout = 5 * time.Second

// NewHostDockerInstance runs the fakeintake as a Docker container on host, published on HostDockerPort of all its
// interfaces, instead of on ECS Fargate. It saves the minutes Fargate takes to schedule the task and to delete the
// service, and the fakeintake goes away with the host.
//
// Docker must be running on host and able to pull from the Datadog public registry: on AWS e2e AMIs, Docker is
// pre-baked and docker.SetupECRDockerAuth sets up the pull-through cache authentication. Run the instance after
// anything that restarts the Docker daemon, such as docker.NewManager.
//
// The returned component targets the private IP of host. The stack up fails if the fakeintake doesn't become
// healthy, or if the machine running Pulumi can't reach it, for example because the host security groups don't
// allow inbound TCP connections on HostDockerPort. A host runs a single instance: the container name and the host
// port are fixed.
//
// Of the Params, the image, the memory (as GOMEMLIMIT), the retention period and dddev forwarding apply. dddev
// forwarding is disabled by default, unlike on Fargate: the e2e test provisioners create VMs without internet access
// by default, and fakeintake forwards each payload synchronously. Pass WithDDDevForwarding to enable it on a VM with internet access. The load
// balancer, the CPU and the task family name only apply to Fargate and are ignored.
func NewHostDockerInstance(e aws.Environment, host *remote.Host, name string, options []Option, opts ...pulumi.ResourceOption) (*fakeintake.Fakeintake, error) {
	// The host defaults come first so that the options can override them.
	// The image comes from the pull-through cache of the Datadog public registry, which the host can reach without
	// internet access, unlike public.ecr.aws.
	defaults := []Option{
		WithImageURL(fakeintake.ImageURL(e.DatadogPublicRegistry() + "/fakeintake")),
		WithoutDDDevForwarding(),
	}
	params, err := NewParams(append(defaults, options...)...)
	if err != nil {
		return nil, err
	}

	return components.NewComponent(&e, e.Namer.ResourceName(name), func(fi *fakeintake.Fakeintake) error {
		if params.LoadBalancerEnabled {
			e.Ctx().Log.Warn("The fakeintake runs on the host, its load balancer option is ignored", nil)
		}

		create, deleteCmd := hostDockerCommands(params)
		// The API key is read from the command stdin, see hostDockerCommands.
		var stdin pulumi.StringPtrInput
		if params.DDDevForwarding {
			stdin = pulumi.Sprintf("%s\n", e.AgentAPIKey())
		}

		runCmd, err := host.OS.Runner().Command(
			e.CommonNamer().ResourceName(name, "fakeintake-docker-run"),
			&command.Args{
				Create: pulumi.String(create),
				Delete: pulumi.String(deleteCmd),
				Stdin:  stdin,
			},
			// The container goes away with the host: the destroy skips the delete of the command when it deletes the host.
			utils.MergeOptions[pulumi.ResourceOption](opts, pulumi.Parent(fi), pulumi.DeletedWith(host), pulumi.DeleteBeforeReplace(true))...,
		)
		if err != nil {
			return err
		}

		// The command ID is only used to wait for the container to be healthy on the host. Unlike its output, it isn't
		// secret when the command stdin holds the API key.
		runResource, ok := runCmd.(pulumi.CustomResource)
		if !ok {
			return fmt.Errorf("the fakeintake docker run command has no ID: %T isn't a pulumi.CustomResource", runCmd)
		}
		output := pulumi.All(host.Address, runResource.ID()).ApplyT(func(args []any) ([]string, error) {
			address := args[0].(string)
			url := buildFakeIntakeURL("http", address, "", HostDockerPort)
			if err := waitForHostFakeintake(e.Ctx().Context(), url); err != nil {
				return nil, fmt.Errorf("%s is unreachable from the machine running Pulumi: check that the fakeintake container is running on the host, and that the security groups of the host allow inbound TCP port %d: %w", url, HostDockerPort, err)
			}
			e.Ctx().Log.Info("fakeintake healthy at "+url, nil)
			return []string{address, url}, nil
		}).(pulumi.StringArrayOutput)

		fi.Scheme = pulumi.String("http").ToStringOutput()
		fi.Port = pulumi.Int(HostDockerPort).ToIntOutput()
		fi.Host = output.Index(pulumi.Int(0))
		fi.URL = output.Index(pulumi.Int(1))
		return nil
	}, opts...)
}

const hostContainerName = "fakeintake"

// hostDockerCommands returns the create and delete commands of the fakeintake container on the host.
//
// With dddev forwarding, the create reads the API key from its stdin and passes it to docker run by name, so that
// it's in neither the remote command nor the docker run arguments: the command environment (command.Args.Environment)
// would export it in the remote command.
func hostDockerCommands(params *Params) (create, deleteCmd string) {
	runArgs := []string{
		"docker", "run", "--detach",
		"--name", hostContainerName,
		"--restart", "unless-stopped",
		"--publish", fmt.Sprintf("%d:%d", HostDockerPort, httpPort),
		"--env", fmt.Sprintf("GOMEMLIMIT=%dMiB", params.Memory),
		"--env", "STORAGE_DRIVER=memory",
	}
	readAPIKey := ""
	if params.DDDevForwarding {
		readAPIKey = "IFS= read -r DD_API_KEY || [ -n \"$DD_API_KEY\" ] || exit 1; export DD_API_KEY; "
		runArgs = append(runArgs, "--env", "DD_API_KEY")
	}
	runArgs = append(runArgs, params.ImageURL)
	runArgs = append(runArgs, serverArgs(params)...)

	healthURL := buildFakeIntakeURL("http", "localhost", "/fakeintake/health", HostDockerPort)
	// An update runs the create again without the delete, so the create removes the previous container first. Each
	// health check is bounded, and so is the whole wait. When the create fails, Pulumi doesn't record the command, so
	// its delete never runs: the create removes the container itself, which would otherwise keep restarting.
	create = fmt.Sprintf(
		"%[1]sdocker rm --force %[2]s >/dev/null 2>&1; "+
			"%[3]s >/dev/null || { docker rm --force %[2]s >/dev/null 2>&1; exit 1; }; "+
			"deadline=$(($(date +%%s) + %[4]d)); "+
			"while [ \"$(date +%%s)\" -lt \"$deadline\" ]; do "+
			"curl --fail --silent --output /dev/null --max-time %[5]d %[6]s && exit 0; sleep %[7]d; done; "+
			"echo 'fakeintake is not healthy:' >&2; docker logs --tail 50 %[2]s >&2; docker rm --force %[2]s >/dev/null 2>&1; exit 1",
		readAPIKey, hostContainerName, shellescape.QuoteCommand(runArgs), int(hostHealthTimeout.Seconds()),
		int(hostHealthCheckTimeout.Seconds()), shellescape.Quote(healthURL), int(sleepInterval.Seconds()))
	// The delete succeeds if the container is already gone, for example when a destroy is retried after the
	// connection dropped, and fails on any other error.
	deleteCmd = fmt.Sprintf(
		"out=$(docker rm --force %[1]s 2>&1) || case \"$out\" in *'No such container'*) ;; *) echo \"$out\" >&2; exit 1 ;; esac",
		hostContainerName)
	return create, deleteCmd
}

// serverArgs returns the fakeintake server arguments for params, the same on the host as on Fargate.
func serverArgs(params *Params) []string {
	var args []string
	if params.DDDevForwarding {
		args = append(args, "--dddev-forward")
	}
	if params.RetentionPeriod != "" {
		args = append(args, "-retention-period="+params.RetentionPeriod)
	}
	// Always supply the global RC signing key so fakeintake's TUF root is
	// deterministic and matches what the agent is configured with at provision time.
	return append(args, "--rc-key-data="+fakeintake.DefaultRCSigningKeySeed)
}

func waitForHostFakeintake(ctx context.Context, url string) error {
	client := &http.Client{Timeout: hostHealthCheckTimeout}
	healthURL := strings.TrimSuffix(url, "/") + "/fakeintake/health"
	_, err := backoff.Retry(ctx, func() (any, error) {
		resp, err := client.Get(healthURL)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("unexpected status %s", resp.Status)
		}
		return nil, nil
	}, backoff.WithBackOff(backoff.NewConstantBackOff(sleepInterval)), backoff.WithMaxElapsedTime(hostHealthTimeout))
	return err
}
