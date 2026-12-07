// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package datasecurity

import (
	_ "embed"
	"fmt"

	"github.com/pulumi/pulumi/sdk/v3/go/pulumi"

	"github.com/DataDog/datadog-agent/test/e2e-framework/common/utils"
	"github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/agent"
	"github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/agentparams"
	"github.com/DataDog/datadog-agent/test/e2e-framework/components/docker"
	"github.com/DataDog/datadog-agent/test/e2e-framework/resources/aws"
	"github.com/DataDog/datadog-agent/test/e2e-framework/scenarios/aws/ec2"
	"github.com/DataDog/datadog-agent/test/e2e-framework/scenarios/aws/fakeintake"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/environments"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/provisioners"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/utils/common"
)

// mysqlLabAssetDir is where init.sql is staged; fixtures/mysql/docker-compose.yaml binds it from there.
const mysqlLabAssetDir = "/opt/datadog-mysql-lab"

//go:embed fixtures/mysql/docker-compose.yaml
var mysqlComposeYAML string

//go:embed fixtures/mysql/init.sql
var mysqlInitSQL string

var _ common.Diagnosable = (*mysqlScanEnv)(nil)

// Diagnose downloads an agent flare (agent.log, status, config-check) into outputDir when a test fails.
func (e *mysqlScanEnv) Diagnose(outputDir string) (string, error) {
	flarePath, err := environments.GenerateAndDownloadAgentFlare(e.Agent, e.RemoteHost, outputDir)
	if err != nil {
		return "", fmt.Errorf("failed to generate and download agent flare: %w", err)
	}
	return "Flare archive downloaded to " + flarePath, nil
}

// mysqlScanProvisioner provisions the host Agent and MySQL server, with extra agent options.
func mysqlScanProvisioner(agentOpts ...agentparams.Option) provisioners.PulumiEnvRunFunc[mysqlScanEnv] {
	return func(ctx *pulumi.Context, env *mysqlScanEnv) error {
		awsEnv, err := aws.NewEnvironment(ctx)
		if err != nil {
			return err
		}

		// No Internet access: the mysql image comes from the ECR pull-through cache (DD_REGISTRY).
		host, err := ec2.NewVM(awsEnv, "agent-host")
		if err != nil {
			return err
		}
		if err := host.Export(ctx, &env.RemoteHost.HostOutput); err != nil {
			return err
		}

		fi, err := fakeintake.NewECSFargateInstance(awsEnv, "", fakeintake.WithoutDDDevForwarding())
		if err != nil {
			return err
		}
		if err := fi.Export(ctx, &env.FakeIntake.FakeintakeOutput); err != nil {
			return err
		}

		manager, err := docker.NewAWSManager(&awsEnv, host)
		if err != nil {
			return err
		}
		if err := manager.Export(ctx, &env.Docker.ManagerOutput); err != nil {
			return err
		}

		fm := host.OS.FileManager()
		mkdir, err := fm.CreateDirectory(mysqlLabAssetDir, true)
		if err != nil {
			return err
		}
		initCmd, err := fm.CopyInlineFile(pulumi.String(mysqlInitSQL), mysqlLabAssetDir+"/init.sql", utils.PulumiDependsOn(mkdir))
		if err != nil {
			return err
		}
		mysqlManifest := docker.ComposeInlineManifest{Name: "mysql", Content: pulumi.String(mysqlComposeYAML)}
		mysqlStack, err := manager.ComposeStrUp("mysql", []docker.ComposeInlineManifest{mysqlManifest}, pulumi.StringMap{}, utils.PulumiDependsOn(manager, initCmd))
		if err != nil {
			return err
		}

		opts := append([]agentparams.Option{
			agentparams.WithFakeintake(fi),
			agentparams.WithAgentConfig(agentConfig),
			agentparams.WithPulumiResourceOptions(utils.PulumiDependsOn(mysqlStack)),
		}, agentOpts...)
		agentComp, err := agent.NewHostAgent(&awsEnv, host, opts...)
		if err != nil {
			return err
		}
		return agentComp.Export(ctx, &env.Agent.HostAgentOutput)
	}
}
