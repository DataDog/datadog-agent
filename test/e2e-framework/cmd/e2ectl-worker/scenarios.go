// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package main

import (
	"fmt"

	ec2config "github.com/DataDog/datadog-agent/test/e2e-framework/cmd/internal/envconfig/ec2host"
	"github.com/DataDog/datadog-agent/test/e2e-framework/cmd/internal/envconfig/fixtures"
	"github.com/DataDog/datadog-agent/test/e2e-framework/cmd/e2ectl/workerclient"
	oscomp "github.com/DataDog/datadog-agent/test/e2e-framework/components/os"
	"github.com/DataDog/datadog-agent/test/e2e-framework/scenarios/aws/ec2"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/environments"
	awshost "github.com/DataDog/datadog-agent/test/e2e-framework/testing/provisioners/aws/host"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/runner"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/runner/parameters"
)

// Explicit scenario registration. Only this binary imports Pulumi run
// functions. Each builder strict-decodes its shared typed config (the same
// schema, defaults and semantic rules the CLI used) and wraps one existing
// framework provisioner with fromTyped — never a second provisioning program.
var scenarios = map[string]Builder{
	workerclient.BaseEC2Host: buildEC2Host,
}

func buildEC2Host(params string, fixtureConfig fixtures.Config) (Executor, error) {
	// Same type, annotations, defaults and semantic rules as the CLI.
	p, err := ec2config.Decode([]byte(params), "environment.ec2-host")
	if err != nil {
		return Executor{}, err
	}
	desc, err := osDescriptor(p.OS)
	if err != nil {
		return Executor{}, err
	}
	// Agent installation is not provisioning (see #55936): the VM and the
	// optional fakeintake come up agent-less; installing happens in a later,
	// Pulumi-free command.
	opts := []ec2.Option{
		ec2.WithoutAgent(),
		ec2.WithEC2InstanceOptions(ec2.WithOSArch(desc, oscomp.ArchitectureFromString(p.Arch))),
	}
	if p.InstanceType != "" {
		opts = append(opts, ec2.WithEC2InstanceOptions(ec2.WithInstanceType(p.InstanceType)))
	}
	if !fixtureConfig.FakeIntake {
		opts = append(opts, ec2.WithoutFakeIntake())
	}
	return fromTyped[environments.Host](
		awshost.Provisioner(awshost.WithRunOptions(opts...)),
		sshKeyPathMeta,
	), nil
}

// sshKeyPathMeta records the private key path the runner profile resolved at
// provision time, so the Pulumi-free core can print and configure ssh access
// without linking (or re-reading) the profile itself. The path is metadata,
// not the key material; the snapshot stays private all the same.
func sshKeyPathMeta(_ *environments.Host) (map[string]any, error) {
	keyPath, err := awsPrivateKeyPath()
	if err != nil {
		return nil, err
	}
	if keyPath == "" {
		return nil, nil
	}
	return map[string]any{"sshPrivateKeyPath": keyPath}, nil
}

// awsPrivateKeyPath resolves the profile's AWS private key path. GetProfile
// panics when the profile cannot initialize; that becomes an honest error
// instead of a crash half-way through provisioning.
func awsPrivateKeyPath() (keyPath string, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("initializing the runner profile: %v", r)
		}
	}()
	return runner.GetProfile().ParamStore().GetWithDefault(parameters.AWSPrivateKeyPath, "")
}

// osDescriptor maps the typed OS names onto the framework descriptors the
// scenario provisions. It must cover exactly the values ec2config.OSes lists:
// TestOSMappingCoversSharedList pins the two sides together.
func osDescriptor(name string) (oscomp.Descriptor, error) {
	switch name {
	case "ubuntu-24.04":
		return oscomp.Ubuntu2404, nil
	case "ubuntu-22.04":
		return oscomp.Ubuntu2204, nil
	default:
		return oscomp.Descriptor{}, fmt.Errorf("no EC2 OS mapping for %q", name)
	}
}
