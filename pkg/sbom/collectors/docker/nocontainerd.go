// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build docker && trivy && !containerd

package docker

import (
	"context"

	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	"github.com/DataDog/datadog-agent/pkg/sbom"
)

func (c *Collector) scanContainerdStore(context.Context, *workloadmeta.ContainerImageMetadata) (sbom.Report, error) {
	return nil, errNoContainerdStore
}
