// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package hostinfoimpl wraps the hostinfo inside a component. This is useful because it is relied on by other components.
package hostinfoimpl

import (
	"fmt"

	"github.com/DataDog/datadog-agent/comp/core/config"
	"github.com/DataDog/datadog-agent/comp/core/hostname/hostnameinterface/def"
	ipc "github.com/DataDog/datadog-agent/comp/core/ipc/def"
	log "github.com/DataDog/datadog-agent/comp/core/log/def"
	compdef "github.com/DataDog/datadog-agent/comp/def"
	hostinfoComp "github.com/DataDog/datadog-agent/comp/process/hostinfo/def"
	"github.com/DataDog/datadog-agent/pkg/process/hostinfo"
)

type dependencies struct {
	compdef.In

	Config   config.Component
	Hostname hostnameinterface.Component
	Logger   log.Component
	IPC      ipc.Component
}

type info struct {
	info *hostinfo.HostInfo
}

// NewComponent creates a new hostinfo component.
func NewComponent(deps dependencies) (hostinfoComp.Component, error) {
	// TODO processing this synchronously on creation seems non-ideal
	hinfo, err := hostinfo.CollectHostInfo(deps.Config, deps.Hostname, deps.IPC)
	if err != nil {
		_ = deps.Logger.Critical("Error collecting host details:", err)
		return nil, fmt.Errorf("error collecting host details: %w", err)
	}
	return &info{info: hinfo}, nil
}

func (h *info) Object() *hostinfo.HostInfo {
	return h.info
}
