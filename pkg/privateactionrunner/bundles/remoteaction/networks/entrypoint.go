// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package com_datadoghq_remoteaction_networks

import (
	eventplatform "github.com/DataDog/datadog-agent/comp/forwarder/eventplatform/def"
	traceroute "github.com/DataDog/datadog-agent/comp/networkpath/traceroute/def"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/types"
)

// Dependencies supplies the services used by this bundle.
type Dependencies interface {
	GetTraceroute() traceroute.Component
	GetEventPlatform() eventplatform.Component
}

type NetworksBundle struct {
	actions map[string]types.Action
}

func NewNetworks(deps Dependencies) types.Bundle {
	traceroute := deps.GetTraceroute()
	eventPlatform := deps.GetEventPlatform()
	return &NetworksBundle{
		actions: map[string]types.Action{
			"runNetworkPath": NewRunNetworkPathHandler(traceroute, eventPlatform),
		},
	}
}

func (h *NetworksBundle) GetAction(actionName string) types.Action {
	return h.actions[actionName]
}
