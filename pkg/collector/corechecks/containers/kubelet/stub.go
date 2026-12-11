// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build !kubelet

//nolint:revive // TODO(CINT) Fix revive linter
package kubelet

import (
	agenttelemetry "github.com/DataDog/datadog-agent/comp/core/agenttelemetry/def"
	tagger "github.com/DataDog/datadog-agent/comp/core/tagger/def"
	telemetry "github.com/DataDog/datadog-agent/comp/core/telemetry/def"
	workloadfilter "github.com/DataDog/datadog-agent/comp/core/workloadfilter/def"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	"github.com/DataDog/datadog-agent/pkg/collector/check"
	"github.com/DataDog/datadog-agent/pkg/util/option"
)

const (
	// CheckName is the name of the check
	CheckName = "kubelet"
)

func Factory(workloadmeta.Component, workloadfilter.Component, tagger.Component, telemetry.Component, agenttelemetry.Component) option.Option[func() check.Check] {
	return option.None[func() check.Check]()
}
