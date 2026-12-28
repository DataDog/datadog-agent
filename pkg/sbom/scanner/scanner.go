// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package scanner holds scanner related files
package scanner

import (
	"context"
	"errors"
	"fmt"
	"runtime/debug"
	"sync"
	"time"

	"k8s.io/client-go/util/workqueue"

	"github.com/DataDog/datadog-agent/comp/core/config"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	"github.com/DataDog/datadog-agent/pkg/sbom"
	"github.com/DataDog/datadog-agent/pkg/sbom/collectors"
	"github.com/DataDog/datadog-agent/pkg/sbom/telemetry"
	"github.com/DataDog/datadog-agent/pkg/util/filesystem"
	"github.com/DataDog/datadog-agent/pkg/util/log"
	"github.com/DataDog/datadog-agent/pkg/util/option"
)

const (
	defaultScanTimeout = 30 * time.Second
	sendTimeout        = 5 * time.Second
)

var (
	globalScanner *Scanner
)

// A deprecatedSetting is a setting that SBOM scans ignore, for reason.
type deprecatedSetting struct {
	key    string
	reason string
}

const (
	cacheReason = "SBOM scans keep their cache in memory"
	dirsReason  = "SBOM scans read the files their analyzers need"
	mountReason = "sbom.container_image.overlayfs_direct_scan replaces it"
)

// deprecatedSettings lists the settings that SBOM scans ignore.
var deprecatedSettings = []deprecatedSetting{
	{"sbom.cache_directory", cacheReason},
	{"sbom.cache.clean_interval", cacheReason},
	{"sbom.cache.max_disk_size", cacheReason},
	{"sbom.clear_cache_on_exit", cacheReason},
	{"sbom.container_image.overlayfs_disable_cache", cacheReason},
	{"sbom.container_image.additional_directories", dirsReason},
	{"sbom.host.additional_directories", dirsReason},
	{"sbom.container_image.use_mount", mountReason},
}

// Scanner defines the scanner
type Scanner struct {
	startOnce sync.Once
	disk      filesystem.Disk
	// scanQueue is the workqueue used to process scan requests
	scanQueue workqueue.TypedRateLimitingInterface[sbom.ScanRequest]

	wmeta      option.Option[workloadmeta.Component]
	collectors map[string]collectors.Collector

	guard *guard
	// hostOSOnly is set once an application scan of the host ran out of time.
	// The scan worker alone uses it.
	hostOSOnly bool
}

// NewScanner creates a new SBOM scanner. Call Start to start the store and its
// collectors.
func NewScanner(cfg config.Component, collectors map[string]collectors.Collector, wmeta option.Option[workloadmeta.Component]) *Scanner {
	return &Scanner{
		scanQueue: workqueue.NewTypedRateLimitingQueueWithConfig(
			workqueue.NewTypedItemExponentialFailureRateLimiter[sbom.ScanRequest](
				cfg.GetDuration("sbom.scan_queue.base_backoff"),
				cfg.GetDuration("sbom.scan_queue.max_backoff"),
			),
			workqueue.TypedRateLimitingQueueConfig[sbom.ScanRequest]{
				Name:            telemetry.Subsystem,
				MetricsProvider: telemetry.QueueMetricsProvider,
			},
		),
		disk:       filesystem.NewDisk(),
		wmeta:      wmeta,
		collectors: collectors,
		guard:      new(guard),
	}
}

// CreateGlobalScanner creates a SBOM scanner, sets it as the default
// global one, and returns it. Start() needs to be called before any data
// collection happens.
func CreateGlobalScanner(cfg config.Component, wmeta option.Option[workloadmeta.Component]) (*Scanner, error) {
	if globalScanner != nil {
		return nil, errors.New("global SBOM scanner already set, should only happen once")
	}

	for _, s := range configuredDeprecatedSettings(cfg) {
		log.Warnf("%s is deprecated and ignored because %s. Remove it from the configuration.", s.key, s.reason)
	}

	for name, collector := range collectors.Collectors {
		if err := collector.Init(cfg, wmeta); err != nil {
			return nil, fmt.Errorf("failed to initialize SBOM collector '%s': %w", name, err)
		}
	}

	globalScanner = NewScanner(cfg, collectors.Collectors, wmeta)
	globalScanner.guard = agentGuard
	return globalScanner, nil
}

// configuredDeprecatedSettings returns the deprecated settings set in cfg.
func configuredDeprecatedSettings(cfg config.Component) []deprecatedSetting {
	var settings []deprecatedSetting
	for _, s := range deprecatedSettings {
		if cfg.IsConfigured(s.key) {
			settings = append(settings, s)
		}
	}
	return settings
}

// SetGlobalScanner sets a global instance of the SBOM scanner. It should be
// used only for testing purposes.
func SetGlobalScanner(s *Scanner) {
	globalScanner = s
}

// GetGlobalScanner returns a global instance of the SBOM scanner. It does
// not create one if it's not already set (see CreateGlobalScanner) and returns
// nil in that case.
func GetGlobalScanner() *Scanner {
	return globalScanner
}

// Start starts the scanner. When ctx is done, the scanner drops the requests
// left in its queue, shuts its collectors down once the scan in progress
// returns, and removes the temporary directory of Trivy. No Trivy scan may run
// in this process after that.
func (s *Scanner) Start(ctx context.Context) {
	s.startOnce.Do(func() {
		s.startScanRequestHandler(ctx)
	})
}

// Scan enqueues a scan request to the scanner
func (s *Scanner) Scan(request sbom.ScanRequest) error {
	if s.scanQueue == nil {
		return errors.New("scanner not started")
	}
	s.scanQueue.Add(request)
	return nil
}

// enoughDiskSpace returns an error when the disk holds less than
// opts.MinAvailableDisk. The export of an image checks the room for the image
// itself.
func (s *Scanner) enoughDiskSpace(opts sbom.ScanOptions) error {
	if !opts.CheckDiskUsage {
		return nil
	}

	usage, err := s.disk.GetUsage("/")
	if err != nil {
		return err
	}

	if usage.Available < opts.MinAvailableDisk {
		return fmt.Errorf("not enough disk space to safely collect sbom, %d available, %d required", usage.Available, opts.MinAvailableDisk)
	}

	return nil
}

// sendResult sends a ScanResult to the channel associated with the collector.
// It adds an error in the scan result if the operation fails.
func sendResult(ctx context.Context, requestID string, result *sbom.ScanResult, collector collectors.Collector) {
	if result == nil {
		log.Errorf("nil result for '%s'", requestID)
		return
	}
	channel := collector.Channel()
	if channel == nil {
		result.Error = fmt.Errorf("nil channel for '%s'", requestID)
		log.Errorf("%s", result.Error)
		return
	}
	select {
	case channel <- *result:
	case <-ctx.Done():
		result.Error = fmt.Errorf("context cancelled while sending scan result for '%s'", requestID)
	case <-time.After(sendTimeout):
		result.Error = fmt.Errorf("timeout while sending scan result for '%s'", requestID)
		log.Errorf("%s", result.Error)
	}
}

func (s *Scanner) startScanRequestHandler(ctx context.Context) {
	go func() {
		<-ctx.Done()
		// A kill can end a slow stop of the Agent before it stops the guard.
		s.guard.stop()
		s.scanQueue.ShutDown()
	}()
	go func() {
		for {
			r, shutdown := s.scanQueue.Get()
			if shutdown {
				break
			}
			// The queue hands out the requests left in it after ShutDown.
			if ctx.Err() == nil {
				s.handleScanRequest(ctx, r)
			}
			s.scanQueue.Done(r)
		}
		for _, collector := range s.collectors {
			collector.Shutdown()
		}
		removeTrivyTempDir()
	}()
}

func (s *Scanner) handleScanRequest(ctx context.Context, request sbom.ScanRequest) {
	collector := s.collectors[request.Collector()]
	if collector == nil {
		log.Errorf("invalid collector '%s'", request.Collector())
		s.scanQueue.Forget(request)
		return
	}

	var imgMeta *workloadmeta.ContainerImageMetadata
	switch collector.Type() {
	case collectors.ContainerImageScanType:
		if imgMeta = s.getImageMetadata(request); imgMeta == nil {
			s.scanQueue.Forget(request)
			return
		}
		// The collectors request scans of images whose SBOM is missing or
		// pending, and the queue retries the scans that failed or whose
		// application scan failed, so a request for an image with its full
		// SBOM is a stale retry or a duplicate.
		if hasFullSBOM(imgMeta.SBOM) {
			log.Debugf("skipping the SBOM scan of image %s, which has its full SBOM", request.ID())
			s.scanQueue.Forget(request)
			return
		}
	case collectors.ProcfsScanType:
		// A procfs scan reads the root of a process of the container.
		if !s.containerRunning(request.ID()) {
			log.Debugf("skipping the SBOM scan of container %s, which is missing or stopped", request.ID())
			s.scanQueue.Forget(request)
			return
		}
	}

	telemetry.SBOMAttempts.Inc(request.Collector(), request.Type())
	s.processScan(ctx, request, imgMeta, collector)
	waitAfterScanIfNecessary(ctx, collector)
}

// hasFullSBOM reports whether s lists all the packages of its image, or those
// that the size limit leaves.
func hasFullSBOM(s *workloadmeta.CompressedSBOM) bool {
	return s != nil && s.Status == workloadmeta.Success && !s.OSFallback
}

// containerRunning reports whether workloadmeta holds container id as running.
// A scanner created with option.None reports true.
func (s *Scanner) containerRunning(id string) bool {
	store, ok := s.wmeta.Get()
	if !ok {
		return true
	}
	ctr, err := store.GetContainer(id)
	return err == nil && ctr.State.Running
}

// getImageMetadata returns the image metadata if the collector is a container image collector
// and the metadata is found in the store.
func (s *Scanner) getImageMetadata(request sbom.ScanRequest) *workloadmeta.ContainerImageMetadata {
	store, ok := s.wmeta.Get()
	if !ok {
		log.Errorf("workloadmeta store is not initialized")
		s.scanQueue.AddRateLimited(request)
		return nil
	}
	img, err := store.GetImage(request.ID())
	if err != nil || img == nil {
		log.Debugf("image metadata not found for image id %s: %s", request.ID(), err)
		s.scanQueue.Forget(request)
		return nil
	}
	return img
}

func (s *Scanner) processScan(ctx context.Context, request sbom.ScanRequest, imgMeta *workloadmeta.ContainerImageMetadata, collector collectors.Collector) {
	result := s.checkDiskSpace(imgMeta, collector)
	errorType := "disk_space"

	if result == nil {
		scanContext, cancel := context.WithTimeout(ctx, timeout(collector))
		defer cancel()
		result = s.performScan(scanContext, request, collector)
		// The image collectors file a result under ImgMeta, which a scan that
		// fails before it reads the image leaves nil.
		if result.ImgMeta == nil {
			result.ImgMeta = imgMeta
		}
		errorType = "scan"
	}
	osFallback := result.Error == nil && sbom.IsOSFallback(result.Report)
	if s.keepPublishedSBOM(request, collector, result, osFallback, errorType) {
		return
	}
	sendResult(ctx, request.ID(), result, collector)
	s.handleScanResult(result, collector, request, errorType, osFallback)
}

// keepPublishedSBOM reports whether the image SBOM workloadmeta holds lists
// more than the failed or OS-only scan in result, which then goes unsent: a
// full SBOM published since the request was queued, which makes the scan
// stale, or an OS-only SBOM that a failed retry would replace with a failure.
// It forgets the stale request, and retries the failed one.
func (s *Scanner) keepPublishedSBOM(request sbom.ScanRequest, collector collectors.Collector, result *sbom.ScanResult, osFallback bool, errorType string) bool {
	if collector.Type() != collectors.ContainerImageScanType || (result.Error == nil && !osFallback) || errors.Is(result.Error, sbom.ErrScanNotSupported) {
		return false
	}
	published := s.publishedSBOM(request)
	switch {
	case hasFullSBOM(published):
		log.Debugf("dropping a stale SBOM scan of image %s, which has its full SBOM", request.ID())
		s.scanQueue.Forget(request)
		return true
	case result.Error != nil && published != nil && published.Status == workloadmeta.Success:
		log.Warnf("SBOM scan of image %s failed, keeping the SBOM of its OS packages: %v", request.ID(), result.Error)
		telemetry.SBOMFailures.Inc(request.Collector(), request.Type(), errorType)
		s.scanQueue.AddRateLimited(request)
		return true
	}
	return false
}

// publishedSBOM returns the SBOM workloadmeta holds for the image of request,
// or nil.
func (s *Scanner) publishedSBOM(request sbom.ScanRequest) *workloadmeta.CompressedSBOM {
	store, ok := s.wmeta.Get()
	if !ok {
		return nil
	}
	img, err := store.GetImage(request.ID())
	if err != nil || img == nil {
		return nil
	}
	return img.SBOM
}

// checkDiskSpace checks if there is enough disk space to perform the scan
// It sends a scan result wrapping an error if there is not enough space
// If everything is correct it returns nil.
func (s *Scanner) checkDiskSpace(imgMeta *workloadmeta.ContainerImageMetadata, collector collectors.Collector) *sbom.ScanResult {
	err := s.enoughDiskSpace(collector.Options())
	if err == nil {
		return nil
	}
	result := &sbom.ScanResult{
		ImgMeta: imgMeta,
		Error:   fmt.Errorf("failed to check current disk usage: %w", err),
	}
	return result
}

// performScan runs request with collector, within the limit that the guard sets
// on its target, and stamps the result with the start and the duration of the
// scan.
func (s *Scanner) performScan(ctx context.Context, request sbom.ScanRequest, collector collectors.Collector) *sbom.ScanResult {
	createdAt := time.Now()
	l := s.guard.begin(guardTarget(request))
	if l == skipLimit {
		return &sbom.ScanResult{
			RequestID: request.ID(),
			CreatedAt: createdAt,
			Error:     fmt.Errorf("%w: the Agent ended during a scan of the OS packages of %s", sbom.ErrScanNotSupported, request.ID()),
		}
	}
	opts := collector.Options()
	opts.AfterTimeout = l == osLimit || (s.hostOSOnly && collector.Type() == collectors.HostScanType)
	scanResult := collector.Scan(ctx, request, opts)
	scanResult.CreatedAt = createdAt
	scanResult.Duration = time.Since(createdAt)
	// The heap can double before the next collection, so the garbage of this scan
	// could take the memory of the next one, whose target the guard would hold back.
	debug.FreeOSMemory()
	s.guard.end()
	return &scanResult
}

// handleScanResult counts scanResult and retries request when it failed, or
// when it lists the OS packages alone, as osFallback reports, because its
// application scan failed. A target whose application scan ran out of time
// keeps its OS packages until the Agent restarts, since a retry would run out
// of time too: the queue drops the request, and the later scans of the host,
// which the SBOM check requests again, read its OS packages alone. A target that
// the guard holds back takes the same path until its limit ends.
func (s *Scanner) handleScanResult(scanResult *sbom.ScanResult, collector collectors.Collector, request sbom.ScanRequest, errorType string, osFallback bool) {
	if scanResult == nil {
		telemetry.SBOMFailures.Inc(request.Collector(), request.Type(), "nil_scan_result")
		log.Errorf("nil scan result for '%s'", request.ID())
		return
	}
	if scanResult.Error != nil {
		telemetry.SBOMFailures.Inc(request.Collector(), request.Type(), errorType)
		if errors.Is(scanResult.Error, sbom.ErrScanNotSupported) {
			// The OS scan that follows a timeout can fail, as the host collector
			// fails one that finds no OS package, and still holds its report.
			if sbom.IsOSFallbackAfterTimeout(scanResult.Report) {
				s.keepOSOnly(collector, request)
			}
			// This request can never succeed, so retrying it would keep the scan
			// worker busy forever. Drop it.
			log.Infof("dropping unsupported SBOM scan for '%s': %v", request.ID(), scanResult.Error)
			s.scanQueue.Forget(request)
			return
		}
		s.scanQueue.AddRateLimited(request)
		return
	}

	telemetry.SBOMGenerationDuration.Observe(scanResult.Duration.Seconds(), request.Collector(), request.Type())
	if osFallback {
		if sbom.IsOSFallbackAfterTimeout(scanResult.Report) {
			s.keepOSOnly(collector, request)
		} else {
			telemetry.SBOMOSFallbacks.Inc(request.Collector(), request.Type(), "error")
			s.scanQueue.AddRateLimited(request)
			return
		}
	} else if sbom.IsOSFallbackForSize(scanResult.Report) {
		telemetry.SBOMOSFallbacks.Inc(request.Collector(), request.Type(), "size")
	}
	s.scanQueue.Forget(request)
}

// keepOSOnly counts a scan of request that read the OS packages alone because
// the application scan of its target ran out of time, or the Agent ended during
// it. After a timeout, the later scans of the host read its OS packages alone.
func (s *Scanner) keepOSOnly(collector collectors.Collector, request sbom.ScanRequest) {
	reason := "timeout"
	if s.guard.holds(guardTarget(request)) {
		reason = "crash"
	} else if collector.Type() == collectors.HostScanType && !s.hostOSOnly {
		s.hostOSOnly = true
		log.Warnf("The application scan of the host ran out of time: the host SBOM lists its OS packages alone until the Agent restarts")
	}
	telemetry.SBOMOSFallbacks.Inc(request.Collector(), request.Type(), reason)
}

func waitAfterScanIfNecessary(ctx context.Context, collector collectors.Collector) {
	wait := collector.Options().WaitAfter
	if wait == 0 {
		return
	}
	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

func timeout(collector collectors.Collector) time.Duration {
	opts := collector.Options()
	scanTimeout := opts.Timeout
	if scanTimeout <= 0 {
		scanTimeout = defaultScanTimeout
	}
	// The reserve past Timeout is for the OS-only fallback of a scan with
	// application analyzers that runs out of time.
	if !opts.OSOnly() {
		scanTimeout += sbom.OSFallbackTimeout
	}
	return scanTimeout
}
