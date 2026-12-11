// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package connectionscheckimpl implements a component to handle Connections data collection in the Process Agent.
package connectionscheckimpl

import (
	compdef "github.com/DataDog/datadog-agent/comp/def"

	"github.com/DataDog/datadog-agent/comp/core/config"
	sysprobeconfig "github.com/DataDog/datadog-agent/comp/core/sysprobeconfig/def"
	tagger "github.com/DataDog/datadog-agent/comp/core/tagger/def"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	npcollector "github.com/DataDog/datadog-agent/comp/networkpath/npcollector/def"
	connectionscheck "github.com/DataDog/datadog-agent/comp/process/connectionscheck/def"
	"github.com/DataDog/datadog-agent/comp/process/types"
	"github.com/DataDog/datadog-agent/pkg/process/checks"
	"github.com/DataDog/datadog-agent/pkg/process/checks/connections"
)

var _ types.CheckComponent = (*check)(nil)

type check struct {
	connectionsCheck *connections.ConnectionsCheck
}

type dependencies struct {
	compdef.In

	Sysconfig   sysprobeconfig.Component
	Config      config.Component
	WMeta       workloadmeta.Component
	NpCollector npcollector.Component
	Tagger      tagger.Component
}

// Provides defines the output of the connectionscheck component.
type Provides struct {
	compdef.Out

	Check     types.ProvidesCheck
	Component connectionscheck.Component
}

// NewComponent creates a new connectionscheck component.
func NewComponent(deps dependencies) Provides {
	c := &check{
		connectionsCheck: connections.NewConnectionsCheck(deps.Config, deps.Sysconfig, deps.Sysconfig.SysProbeObject(), deps.WMeta, deps.NpCollector, deps.Tagger),
	}
	return Provides{
		Check: types.ProvidesCheck{
			CheckComponent: c,
		},
		Component: c,
	}
}

func (c *check) Object() checks.Check {
	return c.connectionsCheck
}
