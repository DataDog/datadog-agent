// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux

package module

import "github.com/DataDog/datadog-agent/pkg/system-probe/config/types"

func newRegistrationTestFactory(name types.ModuleName, m Module) *Factory {
	return &Factory{
		Name:      name,
		NeedsEBPF: func() bool { return false },
		Fn:        func(*types.Config, FactoryDependencies) (Module, error) { return m, nil },
	}
}
