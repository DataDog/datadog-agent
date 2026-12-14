// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package containercheckimpl implements a component to handle Container data collection in the Process Agent.
package containercheckimpl

import (
	"github.com/DataDog/datadog-go/v5/statsd"

	"github.com/DataDog/datadog-agent/comp/core/config"
	sysprobeconfig "github.com/DataDog/datadog-agent/comp/core/sysprobeconfig/def"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	compdef "github.com/DataDog/datadog-agent/comp/def"
	containercheck "github.com/DataDog/datadog-agent/comp/process/containercheck/def"
	"github.com/DataDog/datadog-agent/comp/process/types"
	"github.com/DataDog/datadog-agent/pkg/process/checks"
	"github.com/DataDog/datadog-agent/pkg/process/checks/container"
)

var _ types.CheckComponent = (*check)(nil)

type check struct {
	containerCheck *container.ContainerCheck
}

type dependencies struct {
	compdef.In

	Config    config.Component
	Sysconfig sysprobeconfig.Component
	WMmeta    workloadmeta.Component
	Statsd    statsd.ClientInterface
}

type Provides struct {
	compdef.Out

	Check     types.ProvidesCheck
	Component containercheck.Component
}

// NewComponent creates a new containercheck component.
func NewComponent(deps dependencies) Provides {
	c := &check{
		containerCheck: container.NewContainerCheck(deps.Config, deps.Sysconfig, deps.WMmeta, deps.Statsd),
	}
	return Provides{
		Check: types.ProvidesCheck{
			CheckComponent: c,
		},
		Component: c,
	}
}

func (c *check) Object() checks.Check {
	return c.containerCheck
}
