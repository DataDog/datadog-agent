// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build trivy

package host

import (
	"context"
	"sync/atomic"

	"github.com/DataDog/datadog-agent/comp/core/config"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	"github.com/DataDog/datadog-agent/pkg/sbom"
	"github.com/DataDog/datadog-agent/pkg/util/log"
	"github.com/DataDog/datadog-agent/pkg/util/option"
	"github.com/DataDog/datadog-agent/pkg/util/trivy"
)

// Collector defines a host collector
type Collector struct {
	trivyCollector *trivy.Collector
	resChan        chan sbom.ScanResult
	opts           sbom.ScanOptions

	closed bool

	// timedOut is set once an application scan of the host ran out of time.
	timedOut atomic.Bool
}

// Init initialize the host collector
func (c *Collector) Init(cfg config.Component, _ option.Option[workloadmeta.Component]) error {
	trivyCollector, err := trivy.GetGlobalCollector(cfg)
	if err != nil {
		return err
	}
	c.trivyCollector = trivyCollector
	c.opts = sbom.ScanOptionsFromConfigForHosts(cfg)
	c.opts.Products = true
	return nil
}

// Scan performs a scan
func (c *Collector) Scan(ctx context.Context, request sbom.ScanRequest) sbom.ScanResult {
	path := request.ID() // for host request, ID == path
	log.Infof("host scan request [%v]", path)

	opts := c.opts
	opts.AfterTimeout = c.timedOut.Load()
	report, err := c.trivyCollector.ScanFilesystem(ctx, path, opts, true)
	return sbom.ScanResult{
		Error:            err,
		Report:           report,
		GenerationMethod: "filesystem",
	}
}

// ScanOSOnly makes the later scans of the host read its OS packages alone,
// until the Agent restarts: its application scan ran out of time, and the
// next one would too.
func (c *Collector) ScanOSOnly() {
	if !c.timedOut.Swap(true) {
		log.Warnf("The application scan of the host ran out of time: the host SBOM lists its OS packages alone until the Agent restarts")
	}
}

// RecordResult keeps result, the result of a scan that the scanner's queue
// ran, for flares. The Windows collector reads the host from WMI fast enough
// for a flare to scan it.
func (c *Collector) RecordResult(result sbom.ScanResult) {
	if err := recordScan(result); err != nil {
		log.Debugf("unable to keep the host SBOM for flares: %v", err)
	}
}
