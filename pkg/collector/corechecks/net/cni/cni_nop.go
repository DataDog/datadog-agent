// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build !kubelet

// Package cni implements the cni check. It is empty without the kubelet
// build tag: the check only runs in the node agent.
package cni

import (
	tagger "github.com/DataDog/datadog-agent/comp/core/tagger/def"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	"github.com/DataDog/datadog-agent/pkg/collector/check"
	"github.com/DataDog/datadog-agent/pkg/util/option"
)

const (
	// CheckName is the name of the check
	CheckName = "cni"
)

// Factory returns no check without the kubelet build tag.
func Factory(workloadmeta.Component, tagger.Component) option.Option[func() check.Check] {
	return option.None[func() check.Check]()
}
