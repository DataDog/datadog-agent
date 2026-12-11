// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package processdiscoverycheckimpl implements a component to handle Process Discovery data collection in the Process Agent for customers who do not pay for live processes.
package processdiscoverycheckimpl

import (
	compdef "github.com/DataDog/datadog-agent/comp/def"
	"github.com/DataDog/datadog-agent/pkg/process/checks/processdiscovery"

	"github.com/DataDog/datadog-agent/comp/core/config"
	sysprobeconfig "github.com/DataDog/datadog-agent/comp/core/sysprobeconfig/def"
	processdiscoverycheck "github.com/DataDog/datadog-agent/comp/process/processdiscoverycheck/def"
	"github.com/DataDog/datadog-agent/comp/process/types"
	"github.com/DataDog/datadog-agent/pkg/process/checks"
)

var _ types.CheckComponent = (*check)(nil)

type check struct {
	processDiscoveryCheck *processdiscovery.ProcessDiscoveryCheck
}

type dependencies struct {
	compdef.In

	Config    config.Component
	Sysconfig sysprobeconfig.Component
}

type Provides struct {
	compdef.Out

	Check     types.ProvidesCheck
	Component processdiscoverycheck.Component
}

// NewComponent creates a new processdiscoverycheck component.
func NewComponent(deps dependencies) Provides {
	c := &check{
		processDiscoveryCheck: processdiscovery.NewProcessDiscoveryCheck(deps.Config, deps.Sysconfig),
	}
	return Provides{
		Check: types.ProvidesCheck{
			CheckComponent: c,
		},
		Component: c,
	}
}

func (c *check) Object() checks.Check {
	return c.processDiscoveryCheck
}
