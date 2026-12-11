// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build trivy && (docker || containerd || crio)

// Package trivy holds the scan components
package trivy

import (
	"context"
	"fmt"
	"time"

	trivycache "github.com/aquasecurity/trivy/pkg/cache"
	"github.com/aquasecurity/trivy/pkg/fanal/applier"
	"github.com/aquasecurity/trivy/pkg/fanal/artifact"
	image2 "github.com/aquasecurity/trivy/pkg/fanal/artifact/image"
	ftypes "github.com/aquasecurity/trivy/pkg/fanal/types"
	"github.com/aquasecurity/trivy/pkg/types"

	"github.com/DataDog/datadog-agent/pkg/sbom"
)

func (c *Collector) scanImage(ctx context.Context, fanalImage ftypes.Image, scanOptions sbom.ScanOptions) (*Report, error) {
	start := time.Now()
	trivyReport, fb, err := scanWithOSFallback(ctx, fanalImage.Name(), scanOptions, func(ctx context.Context, artifactOption artifact.Option) (*types.Report, error) {
		cache := trivycache.NewMemoryCache()
		imageArtifact, err := image2.NewArtifact(fanalImage, cache, artifactOption)
		if err != nil {
			return nil, fmt.Errorf("unable to create artifact from image, err: %w", err)
		}
		return c.scan(ctx, imageArtifact, applier.NewApplier(cache))
	})
	if err != nil {
		return nil, fmt.Errorf("unable to marshal report to sbom format, err: %w", err)
	}

	// An image scan reads its layers from archives, so the sbin alias stays
	// off.
	return c.buildReport(trivyReport, trivyReport.Metadata.ImageID, fb, start, false)
}
