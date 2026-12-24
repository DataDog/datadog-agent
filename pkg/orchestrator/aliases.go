// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package orchestrator provides functions and stats for container orchestrators
package orchestrator

import (
	pkgorchestratormodel "github.com/DataDog/datadog-agent/pkg/orchestrator/model"
)

var (
	// ExtraLogContext is used to add check name into log context
	ExtraLogContext = pkgorchestratormodel.ExtraLogContext
)

const (
	// CheckName is the cluster check name of the orchestrator check
	CheckName = pkgorchestratormodel.CheckName
	// NoExpiration maps to go-cache corresponding value
	NoExpiration = pkgorchestratormodel.NoExpiration
	// ECSTask alias for pkgorchestratormodel.ECSTask
	ECSTask = pkgorchestratormodel.ECSTask
)
