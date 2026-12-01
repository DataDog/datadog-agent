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
// port that is rarely used: port 80 is already taken on the kind VM.
const HostDockerPort = 9080

// hostHealthTimeout bounds the wait for the fakeintake to answer its health check, on the host and from the
// machine running Pulumi.
const hostHealthTimeout = 2 * time.Minute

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
// allow inbound TCP connections on HostDockerPort.
//
// Of the Params, the image, the memory (as GOMEMLIMIT), the retention period and dddev forwarding apply. dddev
// forwarding is disabled by default, unlike on Fargate: e2e VMs have no internet access by default, and fakeintake
// forwards each payload synchronously. Pass WithDDDevForwarding to enable it on a VM with internet access. The load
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

		runArgs := []string{
			"docker", "run", "--detach",
			"--name", hostContainerName,
			"--restart", "unless-stopped",
			"--publish", fmt.Sprintf("%d:%d", HostDockerPort, httpPort),
			"--env", fmt.Sprintf("GOMEMLIMIT=%dMiB", params.Memory),
			"--env", "STORAGE_DRIVER=memory",
		}
		environment := pulumi.StringMap{}
		if params.DDDevForwarding {
			// Passed by name, so that the key isn't in the command line.
			runArgs = append(runArgs, "--env", "DD_API_KEY")
			environment["DD_API_KEY"] = e.AgentAPIKey()
		}
		runArgs = append(runArgs, params.ImageURL)
		runArgs = append(runArgs, serverArgs(params)...)

		healthURL := buildFakeIntakeURL("http", "localhost", "/fakeintake/health", HostDockerPort)
		healthChecks := int(hostHealthTimeout / sleepInterval)
		// A replacement can run before the delete of the previous container, so the create removes it first.
		create := fmt.Sprintf(
			"docker rm --force %[1]s >/dev/null 2>&1; %[2]s >/dev/null || exit 1; "+
				"for i in $(seq %[3]d); do curl --fail --silent --output /dev/null %[4]s && exit 0; sleep %[5]d; done; "+
				"echo 'fakeintake is not healthy:' >&2; docker logs --tail 50 %[1]s >&2; exit 1",
			hostContainerName, shellescape.QuoteCommand(runArgs), healthChecks, shellescape.Quote(healthURL), int(sleepInterval.Seconds()))

		runCmd, err := host.OS.Runner().Command(
			e.CommonNamer().ResourceName(name, "fakeintake-docker-run"),
			&command.Args{
				Create:      pulumi.String(create),
				Delete:      pulumi.String("docker rm --force " + hostContainerName),
				Environment: environment,
			},
			utils.MergeOptions[pulumi.ResourceOption](opts, pulumi.Parent(fi), pulumi.DeleteBeforeReplace(true))...,
		)
		if err != nil {
			return err
		}

		// The command ID is only used to wait for the container to be healthy on the host. Unlike its output, it isn't
		// secret when the command environment holds the API key.
		runResource, ok := runCmd.(pulumi.CustomResource)
		if !ok {
			return fmt.Errorf("the fakeintake docker run command has no ID: %T isn't a pulumi.CustomResource", runCmd)
		}
		output := pulumi.All(host.Address, runResource.ID()).ApplyT(func(args []any) ([]string, error) {
			address := args[0].(string)
			url := buildFakeIntakeURL("http", address, "", HostDockerPort)
			if err := waitForHostFakeintake(e.Ctx().Context(), url); err != nil {
				return nil, fmt.Errorf("the fakeintake is healthy on the host, but %s is unreachable from the machine running Pulumi, check that the security groups of the host allow inbound TCP port %d: %w", url, HostDockerPort, err)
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
	client := &http.Client{Timeout: 5 * time.Second}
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
