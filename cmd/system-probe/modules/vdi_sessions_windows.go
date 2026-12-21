// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build windows

package modules

import (
	"github.com/DataDog/datadog-agent/pkg/system-probe/api/module"
	"github.com/DataDog/datadog-agent/pkg/system-probe/config/types"
	"github.com/DataDog/datadog-agent/pkg/system-probe/utils"
	"github.com/DataDog/datadog-agent/pkg/vdi/workspaces"
)

func init() { registerModule(VDISessions) }

// VDISessions serves sanitized Amazon DCV log records on Windows.
var VDISessions = &module.Factory{
	Name: types.VDISessionsModule,
	Fn: func(_ *types.Config, _ module.FactoryDependencies) (module.Module, error) {
		return &vdiSessionsModule{}, nil
	},
}

type vdiSessionsModule struct{}

func (*vdiSessionsModule) Register(httpMux *module.Router) error {
	httpMux.HandleFunc("POST /dcv/read", utils.WithConcurrencyLimit(1, workspaces.ServeDCVRead(workspaces.ReadDCVServerLog)))
	return nil
}

func (*vdiSessionsModule) GetStats() map[string]interface{} { return nil }

func (*vdiSessionsModule) Close() {}
