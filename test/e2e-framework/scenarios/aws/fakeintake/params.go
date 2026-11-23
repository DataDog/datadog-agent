// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

package fakeintake

import (
	"github.com/DataDog/datadog-agent/test/e2e-framework/common"
	"github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/fakeintake"
)

type Params struct {
	LoadBalancerEnabled bool
	TaskFamilyName      string
	ImageURL            string
	CPU                 int
	Memory              int
	DDDevForwarding     bool
	RetentionPeriod     string
	// PathPrefixDisabled makes the fakeintake accept intake requests on any path, see WithoutPathPrefix
	PathPrefixDisabled bool
}

type Option = func(*Params) error

// NewParams returns a new instance of Fakeintake Params
func NewParams(options ...Option) (*Params, error) {
	// The fakeintake runs on Fargate, where the ECS control plane pulls the image as part
	// of the service definition, so the pull-through cache is unreachable.
	params := &Params{
		LoadBalancerEnabled: false,
		TaskFamilyName:      "fakeintake-ecs",
		ImageURL:            fakeintake.ImageURL("public.ecr.aws/datadog/fakeintake"),
		CPU:                 512,
		Memory:              1024,
		DDDevForwarding:     true,
		RetentionPeriod:     "15m",
	}
	return common.ApplyOption(params, options)
}

// WithLoadBalancer enable load balancer in front of the fakeintake
// Default is false
func WithLoadBalancer() Option {
	return func(p *Params) error {
		p.LoadBalancerEnabled = true
		return nil
	}
}

// WithTaskFamilyName sets the ECS task definition family name, which is prefixed by the stack name.
// Default is fakeintake-ecs. Use distinct names when provisioning multiple fakeintakes in the same stack.
func WithTaskFamilyName(name string) Option {
	return func(p *Params) error {
		p.TaskFamilyName = name
		return nil
	}
}

// WithImageURL sets the URL of the image to use to define the fakeintake
func WithImageURL(imageURL string) Option {
	return func(p *Params) error {
		p.ImageURL = imageURL
		return nil
	}
}

// WithCPU sets the number of CPU units to allocate to the fakeintake
// Default is 512 CPU units
func WithCPU(cpu int) Option {
	return func(p *Params) error {
		p.CPU = cpu
		return nil
	}
}

// WithMemory sets the amount (in MiB) of memory to allocate to the fakeintake
// Default is 1024 MiB
func WithMemory(memory int) Option {
	return func(p *Params) error {
		p.Memory = memory
		return nil
	}
}

// WithoutDDDevForwarding disables payload forwarding to dddev account.
// dddev forwarding is enabled by default
func WithoutDDDevForwarding() Option {
	return func(p *Params) error {
		p.DDDevForwarding = false
		return nil
	}
}

// WithDDDevForwarding enables payload forwarding to dddev account.
// Use it to override WithoutDDDevForwarding, or the default of NewHostDockerInstance.
func WithDDDevForwarding() Option {
	return func(p *Params) error {
		p.DDDevForwarding = true
		return nil
	}
}

// WithRetentionPeriod set the retention period for the fakeintake
// Default is 15 minutes
// Possible values are: 1m, 10s, 1h
func WithRetentionPeriod(retentionPeriod string) Option {
	return func(p *Params) error {
		p.RetentionPeriod = retentionPeriod
		return nil
	}
}

// WithoutPathPrefix makes the fakeintake accept intake requests on any path, rather than only under the random
// path prefix included in its URL. Use it when the Agent can't be given that URL, for instance when one intake
// hostname is switched between several fakeintakes. The fakeintake is then exposed to payloads of Agents left over
// from previous stacks that used the same address.
func WithoutPathPrefix() Option {
	return func(p *Params) error {
		p.PathPrefixDisabled = true
		return nil
	}
}
