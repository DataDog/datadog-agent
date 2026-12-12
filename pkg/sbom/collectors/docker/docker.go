// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build docker && trivy

package docker

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/DataDog/datadog-agent/comp/core/config"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	"github.com/DataDog/datadog-agent/pkg/sbom"
	"github.com/DataDog/datadog-agent/pkg/sbom/collectors"
	"github.com/DataDog/datadog-agent/pkg/util/docker"
	"github.com/DataDog/datadog-agent/pkg/util/log"
	"github.com/DataDog/datadog-agent/pkg/util/option"
	"github.com/DataDog/datadog-agent/pkg/util/trivy"

	"github.com/moby/moby/client"
)

// errNoContainerdStore reports that the Agent has no containerd image store to
// read a Docker image from: the daemon keeps its images with a graph driver,
// or the Agent is built without containerd.
var errNoContainerdStore = errors.New("the Docker daemon has no containerd image store")

// resultChanSize defines the result channel size
// 1000 is already a very large default value
const resultChanSize = 1000

// scanRequest defines a scan request. This struct should be
// hashable to be pushed in the work queue for processing.
type scanRequest struct {
	imageID string
}

// NewScanRequest creates a new scan request
func NewScanRequest(imageID string) sbom.ScanRequest {
	return scanRequest{imageID: imageID}
}

// Collector returns the collector name
func (r scanRequest) Collector() string {
	return collectors.DockerCollector
}

// Type returns the scan request type
func (r scanRequest) Type() string {
	return sbom.ScanDaemonType
}

// ID returns the scan request ID
func (r scanRequest) ID() string {
	return r.imageID
}

// Collector defines a collector
type Collector struct {
	trivyCollector *trivy.Collector
	resChan        chan sbom.ScanResult
	opts           sbom.ScanOptions
	cl             client.ImageAPIClient
	wmeta          option.Option[workloadmeta.Component]

	// warnContainerdStore logs, once, that the Agent exports the images of
	// the daemon's containerd image store.
	warnContainerdStore sync.Once

	closed bool
}

// Init initializes the collector
func (c *Collector) Init(cfg config.Component, wmeta option.Option[workloadmeta.Component]) error {
	trivyCollector, err := trivy.GetGlobalCollector(cfg)
	if err != nil {
		return err
	}
	c.wmeta = wmeta
	c.trivyCollector = trivyCollector
	c.opts = sbom.ScanOptionsFromConfigForContainers(cfg)
	return nil
}

// Scan performs a scan
func (c *Collector) Scan(ctx context.Context, request sbom.ScanRequest) sbom.ScanResult {
	imageID := request.ID()

	if c.cl == nil {
		cl, err := docker.GetDockerUtil()
		if err != nil {
			return sbom.ScanResult{Error: fmt.Errorf("error creating docker client: %s", err)}
		}
		c.cl = cl.RawClient()
	}

	wmeta, ok := c.wmeta.Get()
	if !ok {
		return sbom.ScanResult{Error: errors.New("workloadmeta store is not initialized")}
	}

	imageMeta, err := wmeta.GetImage(imageID)
	if err != nil {
		return sbom.ScanResult{Error: fmt.Errorf("image metadata not found for image id %s: %s", imageID, err)}
	}

	report, method, err := c.trivyCollector.ScanDockerImage(ctx, imageMeta, c.cl, c.opts, func(ctx context.Context) (sbom.Report, error) {
		return c.readContainerdStore(ctx, imageMeta)
	})

	return sbom.ScanResult{
		Error:            err,
		Report:           report,
		ImgMeta:          imageMeta,
		GenerationMethod: method,
	}
}

// readContainerdStore reads imgMeta in place from the daemon's containerd
// image store.
func (c *Collector) readContainerdStore(ctx context.Context, imgMeta *workloadmeta.ContainerImageMetadata) (sbom.Report, error) {
	report, err := c.scanContainerdStore(ctx, imgMeta)
	if err != nil && ctx.Err() == nil && !errors.Is(err, errNoContainerdStore) {
		log.Debugf("Unable to scan image %s in place from the containerd image store: %v", imgMeta.ID, err)
		c.warnContainerdStore.Do(func() {
			log.Warnf("Exporting the images of the Docker containerd image store for SBOM scans, since the Agent cannot read them in place: %v", err)
		})
	}
	return report, err
}

// Type returns the container image scan type
func (c *Collector) Type() collectors.ScanType {
	return collectors.ContainerImageScanType
}

// Channel returns the channel to send scan results
func (c *Collector) Channel() chan sbom.ScanResult {
	return c.resChan
}

// Options returns the collector options
func (c *Collector) Options() sbom.ScanOptions {
	return c.opts
}

// Shutdown shuts down the collector
func (c *Collector) Shutdown() {
	if c.resChan != nil && !c.closed {
		close(c.resChan)
	}
	c.closed = true
}

func init() {
	collectors.RegisterCollector(collectors.DockerCollector, &Collector{
		resChan: make(chan sbom.ScanResult, resultChanSize),
	})
}
