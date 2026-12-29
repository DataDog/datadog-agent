// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build !kubeapiserver

// Package gputopology implements the gpu_topology check of the Cluster Agent.
package gputopology

import (
	"github.com/DataDog/datadog-agent/comp/core/config"
	tagger "github.com/DataDog/datadog-agent/comp/core/tagger/def"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	"github.com/DataDog/datadog-agent/pkg/collector/check"
	"github.com/DataDog/datadog-agent/pkg/util/option"
)

const (
	// CheckName is the name of the check
	CheckName = "gpu_topology"
)

// SyncGate tells whether the workloadmeta stores the check reads finished
// their initial LIST.
type SyncGate interface {
	Synced() bool
}

// Factory creates a new check factory
func Factory(_ workloadmeta.Component, _ tagger.Component, _ config.Component, _ SyncGate) option.Option[func() check.Check] {
	return option.None[func() check.Check]()
}
