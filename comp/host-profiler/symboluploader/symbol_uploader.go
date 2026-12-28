// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2024-present Datadog, Inc.

//go:build linux

// Package symboluploader is responsible for uploading symbols to the backend.
package symboluploader

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	lru "github.com/elastic/go-freelru"
	"go.opentelemetry.io/ebpf-profiler/libpf"
	"go.opentelemetry.io/ebpf-profiler/reporter"
	"golang.org/x/sync/errgroup"

	"github.com/DataDog/datadog-agent/comp/host-profiler/cgroup"
	"github.com/DataDog/datadog-agent/comp/host-profiler/symboluploader/pclntab"
	"github.com/DataDog/datadog-agent/comp/host-profiler/symboluploader/pipeline"
	"github.com/DataDog/datadog-agent/comp/host-profiler/symboluploader/symbol"
	"github.com/DataDog/datadog-agent/comp/host-profiler/symboluploader/symbolcopier"
	"github.com/DataDog/datadog-agent/pkg/util/elfstream"
	"github.com/DataDog/datadog-agent/pkg/zstd"
)

const (
	uploadCacheSize = 16384

	defaultSymbolRetrievalQueueSize = 1000
	defaultRetrievalWorkerCount     = 10

	defaultSymbolBatcherQueueSize  = 1000
	defaultSymbolQueryMaxBatchSize = 100

	defaultSymbolQueryQueueSize = 1000
	defaultQueryWorkerCount     = 10

	defaultUploadQueueSize   = 1000
	defaultUploadWorkerCount = 10

	sourceMapEndpoint = "/api/v2/srcmap"

	symbolCopyTimeout = 10 * time.Second
	uploadTimeout     = 15 * time.Second
	// DefaultMemoryBudget is the symbol upload memory budget used when the
	// process runs without a cgroup memory limit.
	//
	// This is not a single hard limit, binaries exceeding the set limit will still get uploaded. This is more about
	// having a size limit for concurrent uploads.
	defaultMemoryBudget = 1 * 1024 * 1024 * 1024 // 1 GB
)

type DatadogSymbolUploader struct {
	symbolEndpoints      []SymbolEndpoint
	intakeURLs           []string
	version              string
	name                 string
	dryRun               bool
	uploadDynamicSymbols bool
	uploadGoPCLnTab      bool
	streamSymbols        bool

	uploadCache         *lru.SyncedLRU[libpf.FileID, struct{}]
	client              *http.Client
	symbolQueriers      []SymbolQuerier
	symbolQueryInterval time.Duration
	retrievalQueue      chan *reporter.ExecutableMetadata
	pipeline            pipeline.Pipeline[*reporter.ExecutableMetadata]
	reporter            *uploadReporter
	mut                 sync.Mutex
	biggestBinarySize   int64
}

func NewDatadogSymbolUploader(ctx context.Context, cfg *SymbolUploaderConfig) (*DatadogSymbolUploader, error) {
	var err error
	if !cfg.StreamSymbols {
		if err = exec.CommandContext(ctx, "objcopy", "--version").Run(); err != nil {
			return nil, fmt.Errorf("objcopy is not available: %w", err)
		}
	}
	if len(cfg.SymbolEndpoints) == 0 {
		return nil, errors.New("no endpoints to upload symbols to")
	}

	var intakeURLs = make([]string, len(cfg.SymbolEndpoints))
	var symbolQueriers = make([]SymbolQuerier, len(cfg.SymbolEndpoints))

	for i, endpoints := range cfg.SymbolEndpoints {
		var symbolQuerier SymbolQuerier
		intakeURLs[i] = buildSourcemapIntakeURL(endpoints.Site)

		if symbolQuerier, err = NewDatadogSymbolQuerier(endpoints.Site, endpoints.APIKey); err != nil {
			return nil, fmt.Errorf("failed to create Datadog symbol querier: %w", err)
		}
		symbolQueriers[i] = symbolQuerier
	}

	uploadCache, err := lru.NewSynced[libpf.FileID, struct{}](uploadCacheSize, libpf.FileID.Hash32)
	if err != nil {
		return nil, fmt.Errorf("failed to create cache: %w", err)
	}

	httpClient := &http.Client{Timeout: uploadTimeout}
	defaultTransport, ok := http.DefaultTransport.(*http.Transport)
	if ok && !cfg.UseHTTP2 {
		// This is a copy of http.DefaultTransport, but with the TLSNextProto map removed
		// to disable HTTP/2 as documented in https://pkg.go.dev/net/http#hdr-HTTP_2.
		// We cannot clone http.DefaultTransport because of https://github.com/golang/go/issues/39302
		httpClient.Transport = &http.Transport{
			Proxy:                 defaultTransport.Proxy,
			DialContext:           defaultTransport.DialContext,
			MaxIdleConns:          defaultTransport.MaxIdleConns,
			IdleConnTimeout:       defaultTransport.IdleConnTimeout,
			TLSHandshakeTimeout:   defaultTransport.TLSHandshakeTimeout,
			ExpectContinueTimeout: defaultTransport.ExpectContinueTimeout,
			// Different from http.DefaultTransport
			TLSNextProto:      make(map[string]func(authority string, c *tls.Conn) http.RoundTripper),
			ForceAttemptHTTP2: false,
		}
	}

	return &DatadogSymbolUploader{
		symbolEndpoints:      cfg.SymbolEndpoints,
		intakeURLs:           intakeURLs,
		version:              cfg.Version,
		name:                 cfg.Name,
		dryRun:               cfg.DryRun,
		uploadDynamicSymbols: cfg.UploadDynamicSymbols,
		uploadGoPCLnTab:      cfg.UploadGoPCLnTab,
		streamSymbols:        cfg.StreamSymbols,
		client:               httpClient,
		uploadCache:          uploadCache,
		symbolQueriers:       symbolQueriers,
		symbolQueryInterval:  cfg.SymbolQueryInterval,
		reporter:             newUploadReporter(cfg.Report),
	}, nil
}

func buildSourcemapIntakeURL(site string) string {
	return fmt.Sprintf("https://sourcemap-intake.%s%s", site, sourceMapEndpoint)
}

func (d *DatadogSymbolUploader) Start(ctx context.Context) {
	d.reporter.StartFlushTicker()
	symbolRetrievalQueue := make(chan *reporter.ExecutableMetadata, defaultSymbolRetrievalQueueSize)

	queryWorkerCount := defaultQueryWorkerCount
	symbolQueryMaxBatchSize := defaultSymbolQueryMaxBatchSize
	if d.symbolQueryInterval > 0 {
		queryWorkerCount = 1
	} else {
		symbolQueryMaxBatchSize = 1
	}

	memoryBudget, err := cgroup.GetMemoryBudget()
	// Couldn't read the budget from cgroups
	if err != nil {
		slog.Warn("Failed to fetch cgroup memory limit", slog.String("error", err.Error()))
	}

	symbolRetrievalStage := pipeline.NewStage(symbolRetrievalQueue,
		d.symbolRetrievalWorker,
		pipeline.WithConcurrency(defaultRetrievalWorkerCount),
		pipeline.WithOutputChanSize(defaultSymbolBatcherQueueSize))
	batchingStage := pipeline.NewBatchingStage(symbolRetrievalStage.GetOutputChannel(),
		d.symbolQueryInterval, symbolQueryMaxBatchSize,
		pipeline.WithOutputChanSize(defaultSymbolQueryQueueSize))
	queryStage := pipeline.NewStage(batchingStage.GetOutputChannel(),
		d.queryWorker,
		pipeline.WithConcurrency(queryWorkerCount),
		pipeline.WithOutputChanSize(defaultUploadQueueSize))

	// Always use budgeted processing to track binary sizes via GetSize()
	// If no memory limit, use MaxInt64 for effectively unlimited budget
	if memoryBudget == -1 {
		slog.Debug("No memory limit found in cgroup, unlimited budget for symbol upload")
		memoryBudget = defaultMemoryBudget
	} else {
		slog.Debug("Memory budget for symbol upload", slog.Int64("budget", memoryBudget))
	}

	uploadWorker := pipeline.NewBudgetedProcessingFunc(memoryBudget,
		func(elfSymbols ElfWithBackendSources) int64 {
			size := elfSymbols.GetSize()
			if size > memoryBudget {
				slog.Warn("Upload size is larger than memory limit, attempting upload anyway", slog.String("elf", elfSymbols.String()))
				size = memoryBudget
			}
			return size
		},
		d.uploadWorker)

	uploadStage := pipeline.NewSinkStage(queryStage.GetOutputChannel(),
		uploadWorker, pipeline.WithConcurrency(defaultUploadWorkerCount))

	d.pipeline = pipeline.NewPipeline(symbolRetrievalQueue,
		symbolRetrievalStage, batchingStage, queryStage, uploadStage)
	d.pipeline.Start(ctx)

	d.mut.Lock()
	d.retrievalQueue = symbolRetrievalQueue
	d.mut.Unlock()
}

func (d *DatadogSymbolUploader) Stop() {
	d.mut.Lock()
	d.retrievalQueue = nil
	d.mut.Unlock()

	d.pipeline.Stop()
	d.reporter.Stop()
}

func (d *DatadogSymbolUploader) UploadSymbols(execMeta *reporter.ExecutableMetadata) {
	mf := execMeta.MappingFile.Value()
	_, ok := d.uploadCache.Get(mf.FileID)
	if ok {
		d.reporter.Info(reasonAlreadyUploaded, 1)
		return
	}

	d.mut.Lock()
	// if pipeline is not started, we can't upload symbols
	if d.retrievalQueue == nil {
		d.mut.Unlock()
		return
	}

	// For short-lived processes, executable file might disappear from under our feet by the time we
	// try to upload symbols. It would be better to open the file here and enqueue the opened file.
	// We still need the file to exist later when we extract the debug symbols with objcopy though.
	// The alternative would be to dump the file to a temporary file through the opened reader and use
	// objcopy on that temporary file. The downside would be more disk I/O and more disk space used, and
	// do not seem to be worth it.
	// We can revisit this choice later if we switch to a different symbol extraction method.
	queued := true
	select {
	case d.retrievalQueue <- execMeta:
	default:
		queued = false
	}
	d.mut.Unlock()

	if !queued {
		d.reporter.Error(reasonQueueFull, 1, execMeta.Mapping.Path)
	}
}

func (d *DatadogSymbolUploader) symbolRetrievalWorker(_ context.Context, execMeta *reporter.ExecutableMetadata, outputChan chan<- *symbol.Elf) {
	// Record immediately to avoid duplicate uploads
	mf := execMeta.MappingFile.Value()
	d.uploadCache.Add(mf.FileID, struct{}{})
	elfSymbols := d.getSymbolsFromDisk(execMeta)
	if elfSymbols == nil {
		// Remove from cache because we might have symbols for this exe in another context
		d.uploadCache.Remove(mf.FileID)
		return
	}
	outputChan <- elfSymbols
}

func (d *DatadogSymbolUploader) queryWorker(ctx context.Context, batch []*symbol.Elf, outputChan chan<- ElfWithBackendSources) {
	for _, e := range ExecuteSymbolQueryBatch(ctx, batch, d.symbolQueriers, d.reporter) {
		outputChan <- e
	}
}

func (d *DatadogSymbolUploader) uploadWorker(ctx context.Context, elfSymbols ElfWithBackendSources) {
	var endpointIndices []int
	removeFromCache := false
	defer func() {
		if removeFromCache {
			d.uploadCache.Remove(elfSymbols.FileID())
		}
		elfSymbols.Close()
	}()

	skippedByError := false
	hasExistingSymbols := false
	var pclntabErr error
	for i, backendSymbolSource := range elfSymbols.BackendSymbolSources {
		if backendSymbolSource.Err != nil {
			slog.Debug("Symbol query failed for executable",
				slog.String("executable", elfSymbols.String()),
				slog.Int("endpoint", i),
				slog.String("error", backendSymbolSource.Err.Error()))
			skippedByError = true
			removeFromCache = true
			continue
		}

		if backendSymbolSource.SymbolSource != symbol.SourceNone {
			hasExistingSymbols = true
		}

		upload, symbolSource, err := d.shouldUpload(elfSymbols.Elf, backendSymbolSource.SymbolSource)
		if err != nil {
			pclntabErr = err
		}

		if upload {
			endpointIndices = append(endpointIndices, i)
		}
		if symbolSource == symbol.SourceNone {
			// Remove from cache because we might have symbols for this exe in another context
			removeFromCache = true
		}
	}

	if len(endpointIndices) == 0 {
		switch {
		case pclntabErr != nil:
			d.reporter.Error(reasonGoPCLnTabError, 1, elfSymbols.Path())
		case skippedByError:
			// Query failures are already counted by invokeQuerier.
		case hasExistingSymbols:
			d.reporter.Info(reasonExistingSymbols, 1, elfSymbols.Path())
		default:
			d.reporter.Info(reasonNoDebugSymbols, 1, elfSymbols.Path())
		}
		return
	}

	if !d.upload(ctx, elfSymbols.Elf, endpointIndices) {
		// Remove from cache to retry later
		removeFromCache = true
	}
}

func (d *DatadogSymbolUploader) getSymbolSource(e *symbol.Elf) symbol.Source {
	source := e.SymbolSource()

	if source == symbol.SourceDynamicSymbolTable && !d.uploadDynamicSymbols {
		source = symbol.SourceNone
	}

	return source
}

func (d *DatadogSymbolUploader) getSymbolSourceIfGoPCLnTab(e *symbol.Elf) symbol.Source {
	symbolSource := d.getSymbolSource(e)
	if !e.IsGolang() || !d.uploadGoPCLnTab {
		return symbolSource
	}
	return max(symbolSource, symbol.SourceGoPCLnTab)
}

func (d *DatadogSymbolUploader) getSymbolSourceWithGoPCLnTab(e *symbol.Elf) (symbol.Source, *pclntab.GoPCLnTabInfo, error) {
	symbolSource := d.getSymbolSource(e)
	if !e.IsGolang() || !d.uploadGoPCLnTab {
		return symbolSource, nil, nil
	}
	goPCLnTabInfo, err := e.GoPCLnTab()
	if err != nil {
		slog.Debug("Failed to extract GoPCLnTab for executable",
			slog.String("executable", e.String()),
			slog.String("error", err.Error()))
		return symbolSource, nil, err
	}
	return max(symbolSource, symbol.SourceGoPCLnTab), goPCLnTabInfo, nil
}

func (d *DatadogSymbolUploader) getSymbolsFromDisk(execMeta *reporter.ExecutableMetadata) *symbol.Elf {
	mf := execMeta.MappingFile.Value()
	elfSymbols, err := symbol.NewElfFromMapping(execMeta.Mapping, mf.GnuBuildID, mf.GoBuildID, mf.FileID, execMeta.Process)
	if err != nil {
		d.reporter.Error(reasonElfReadError, 1, execMeta.Mapping.Path)
		slog.Debug("Skipping symbol upload for executable",
			slog.String("path", execMeta.Mapping.Path),
			slog.String("error", err.Error()))
		return nil
	}

	symbolSource := d.getSymbolSourceIfGoPCLnTab(elfSymbols)
	if symbolSource == symbol.SourceNone {
		d.reporter.Info(reasonNoDebugSymbols, 1, elfSymbols.Path())
		elfSymbols.Close()
		return nil
	}

	return elfSymbols
}

func (d *DatadogSymbolUploader) shouldUpload(e *symbol.Elf, existingSymbolSource symbol.Source) (upload bool, symbolSource symbol.Source, pclntabErr error) {
	symbolSource = d.getSymbolSourceIfGoPCLnTab(e)
	if existingSymbolSource >= symbolSource {
		return false, symbolSource, nil
	}
	symbolSource, _, pclntabErr = d.getSymbolSourceWithGoPCLnTab(e)
	return symbolSource != symbol.SourceNone && existingSymbolSource < symbolSource, symbolSource, pclntabErr
}

// Returns true if the upload was successful, false otherwise
func (d *DatadogSymbolUploader) upload(ctx context.Context, e *symbol.Elf, endpointIndices []int) bool {
	if d.streamSymbols {
		writeSymbolFile, release, err := d.streamSymbolFile(ctx, e, len(endpointIndices))
		if err != nil {
			d.reportExtractError(e, err)
			return false
		}
		defer release()
		// The compressed size is only known once the stream ends, so the part
		// has no Content-Length.
		return d.uploadSymbolFile(ctx, e, writeSymbolFile, -1, endpointIndices)
	}
	symbolFilePath, err := d.createSymbolFile(ctx, e)
	if err != nil {
		d.reportExtractError(e, err)
		return false
	}
	defer os.Remove(symbolFilePath)
	info, err := os.Stat(symbolFilePath)
	if err != nil {
		d.reportExtractError(e, err)
		return false
	}
	return d.uploadSymbolFile(ctx, e, copySymbolFile(symbolFilePath), info.Size(), endpointIndices)
}

// copySymbolFile returns a function that writes the file at path. Each call
// opens the file, so every endpoint reads it at its own pace.
func copySymbolFile(path string) func(io.Writer) error {
	return func(w io.Writer) error {
		symbolFile, err := os.Open(path)
		if err != nil {
			return fmt.Errorf("failed to open symbol file: %w", err)
		}
		defer symbolFile.Close()
		_, err = io.Copy(w, symbolFile)
		return err
	}
}

func (d *DatadogSymbolUploader) reportExtractError(e *symbol.Elf, err error) {
	reason := reasonExtractError
	if errors.Is(err, elfstream.ErrUnsupported) {
		reason = reasonUnsupportedELF
	}
	d.reporter.Error(reason, 1, e.Path())
	slog.Error("Failed to create symbol file",
		slog.String("executable", e.String()),
		slog.String("error", err.Error()))
}

// uploadSymbolFile uploads the compressed symbol file that writeSymbolFile
// writes to every endpoint. Returns true if the upload was successful.
func (d *DatadogSymbolUploader) uploadSymbolFile(ctx context.Context, e *symbol.Elf, writeSymbolFile func(io.Writer) error, size int64, endpointIndices []int) bool {
	symbolSource, _, _ := d.getSymbolSourceWithGoPCLnTab(e)
	metadata := newSymbolUploadRequestMetadata(e, symbolSource, d.name, d.version)

	if d.dryRun {
		slog.Info("Dry run: would upload symbols for executable", slog.String("executable", e.String()))
		return true
	}

	var g errgroup.Group
	for _, ind := range endpointIndices {
		g.Go(func() error {
			return d.uploadSymbols(ctx, writeSymbolFile, size, metadata, ind)
		})
	}

	if err := g.Wait(); err != nil {
		d.reporter.Error(reasonIntakeError, 1, e.Path())
		slog.Error("Failed to upload symbols",
			slog.String("error", err.Error()),
			slog.String("executable", e.String()))
		return false
	}

	d.reporter.Info(reasonUploaded, 1, e.Path())
	return true
}

type symbolUploadRequestMetadata struct {
	Arch          string `json:"arch"`
	GNUBuildID    string `json:"gnu_build_id"`
	GoBuildID     string `json:"go_build_id"`
	FileHash      string `json:"file_hash"`
	Type          string `json:"type"`
	SymbolSource  string `json:"symbol_source"`
	Origin        string `json:"origin"`
	OriginVersion string `json:"origin_version"`
	FileName      string `json:"filename"`
}

func newSymbolUploadRequestMetadata(e *symbol.Elf, symbolSource symbol.Source, profilerName, profilerVersion string) *symbolUploadRequestMetadata {
	return &symbolUploadRequestMetadata{
		Arch:          runtime.GOARCH,
		GNUBuildID:    e.GnuBuildID(),
		GoBuildID:     e.GoBuildID(),
		FileHash:      e.FileHash(),
		Type:          "elf_symbol_file",
		Origin:        profilerName,
		OriginVersion: profilerVersion,
		SymbolSource:  symbolSource.String(),
		FileName:      filepath.Base(e.Path()),
	}
}

func (d *DatadogSymbolUploader) updateBiggestBinarySize(size int64) {
	for {
		current := atomic.LoadInt64(&d.biggestBinarySize)
		if current >= size {
			break
		}
		if atomic.CompareAndSwapInt64(&d.biggestBinarySize, current, size) {
			break
		}
	}
}

func (d *DatadogSymbolUploader) createSymbolFile(ctx context.Context, e *symbol.Elf) (string, error) {
	symbolFile, err := os.CreateTemp("", "objcopy-debug")
	if err != nil {
		return "", fmt.Errorf("failed to create temp file to extract symbols: %w", err)
	}
	defer func() {
		symbolFile.Close()
		os.Remove(symbolFile.Name())
	}()

	ctx, cancel := context.WithTimeout(ctx, symbolCopyTimeout)
	defer cancel()

	symbolSource, goPCLnTabInfo, _ := d.getSymbolSourceWithGoPCLnTab(e)

	elfPath := e.SymbolPathOnDisk()
	if elfPath == "" {
		// No associated file -> probably vdso, dump the ELF data to a file
		elfPath, err = e.DumpElfData()
		if err != nil {
			return "", fmt.Errorf("failed to dump ELF data: %w", err)
		}
		// Temporary file will be cleaned by the symbol.Elf.Close()
	}

	var sectionsToKeep []symbol.SectionInfo
	if symbolSource == symbol.SourceDynamicSymbolTable {
		sectionsToKeep = e.GetSectionsRequiredForDynamicSymbols()
	}

	// keep track of the biggest binary size we try to upload for logging purposes
	d.updateBiggestBinarySize(e.GetSize())
	err = symbolcopier.CopySymbols(ctx, elfPath, symbolFile.Name(), goPCLnTabInfo, sectionsToKeep)

	if err != nil {
		var ExitError *exec.ExitError
		if errors.As(err, &ExitError) && ExitError.ExitCode() == -1 { // killed by signal
			return "", fmt.Errorf("failed to copy symbols: got killed. Consider increasing memory limits to at least %v (biggest uncompressed elf file size found)", atomic.LoadInt64(&d.biggestBinarySize))
		}

		return "", fmt.Errorf("failed to copy symbols: failed to extract debug symbols: %w", cleanCmdError(err))
	}

	extractedFile, err := os.Open(symbolFile.Name())
	if err != nil {
		return "", fmt.Errorf("failed to open extracted symbol file: %w", err)
	}
	defer extractedFile.Close()

	stat, err := extractedFile.Stat()
	if err != nil {
		return "", fmt.Errorf("failed to stat extracted symbol file: %w", err)
	}

	// Compress once before uploading the same file to all endpoints.
	compressedFile, err := os.CreateTemp("", "symbol-zstd")
	if err != nil {
		return "", fmt.Errorf("failed to create compressed symbol file: %w", err)
	}
	defer func() {
		compressedFile.Close()
		if err != nil {
			os.Remove(compressedFile.Name())
		}
	}()

	err = compressSymbolFile(compressedFile, stat.Size(), func(w io.Writer) error {
		_, err := io.Copy(w, extractedFile)
		return err
	})
	if err != nil {
		return "", err
	}

	return compressedFile.Name(), nil
}

// compressSymbolFile zstd-compresses the ELF that write produces into w.
func compressSymbolFile(w io.Writer, size int64, write func(io.Writer) error) error {
	compressed, err := zstd.NewWriterLevelWithOptions(w, zstd.BestSpeed,
		zstd.WithWindowLogSize(symbolCompressionWindowLog(size)),
		zstd.WithDisableLowerEncoderMem(),
	)
	if err != nil {
		return fmt.Errorf("failed to create symbol encoder: %w", err)
	}
	if err := errors.Join(write(compressed), compressed.Close()); err != nil {
		return fmt.Errorf("failed to compress symbol file: %w", err)
	}
	return nil
}

// uploadSymbols sends the compressed symbol file that writeSymbolFile writes to
// one endpoint.
func (d *DatadogSymbolUploader) uploadSymbols(ctx context.Context, writeSymbolFile func(io.Writer) error, size int64, e *symbolUploadRequestMetadata, endpointIdx int) error {
	pipeR, pipeW := io.Pipe()
	mw := multipart.NewWriter(pipeW)

	req, err := d.buildSymbolUploadRequest(ctx, pipeR, mw.FormDataContentType(), endpointIdx)
	if err != nil {
		pipeR.Close()
		return fmt.Errorf("failed to build symbol upload request: %w", err)
	}

	var wg sync.WaitGroup
	wg.Go(func() {
		defer pipeW.Close()
		innerErr := streamRequestBody(writeSymbolFile, size, e, mw)
		if innerErr != nil {
			pipeW.CloseWithError(fmt.Errorf("failed to stream request body: %w", innerErr))
			return
		}
		innerErr = mw.Close()
		if innerErr != nil {
			pipeW.CloseWithError(fmt.Errorf("failed to close multipart writer: %w", innerErr))
			return
		}
	})

	resp, err := d.client.Do(req)
	// Unblock the writer if the server or transport stopped reading early.
	pipeR.Close()
	wg.Wait()

	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		respBody, _ := io.ReadAll(resp.Body)

		return fmt.Errorf("error while uploading symbols to %s: %s, %s", d.intakeURLs[endpointIdx], resp.Status, string(respBody))
	}

	return nil
}

// symbolCompressionWindowLog rounds up to cover the ELF, keeping at least
// SpeedFastest's 64 KiB block size and capping at its default 4 MiB window.
func symbolCompressionWindowLog(size int64) int {
	const (
		minWindowLog = 16 // 64 KiB
		maxWindowLog = 22 // 4 MiB
	)
	windowLog := minWindowLog
	for windowLog < maxWindowLog && int64(1)<<windowLog < size {
		windowLog++
	}
	return windowLog
}

// streamRequestBody writes the already-compressed ELF part, then the JSON event part.
// size is the compressed size, or -1 if it isn't known before writing.
// The caller closes mw to write the final multipart boundary.
func streamRequestBody(writeSymbolFile func(io.Writer) error, size int64, e *symbolUploadRequestMetadata, mw *multipart.Writer) error {
	header := textproto.MIMEHeader{
		"Content-Disposition": []string{multipart.FileContentDisposition("elf_symbol_file", "elf_symbol_file")},
		"Content-Type":        []string{"application/octet-stream"},
	}
	// Netty's multipart decoder can append a trailing CR to parts without a
	// Content-Length when the CRLF before the next boundary is split across
	// reads (https://github.com/netty/netty/issues/14532).
	if size >= 0 {
		header.Set("Content-Length", strconv.FormatInt(size, 10))
	}
	filePart, err := mw.CreatePart(header)
	if err != nil {
		return fmt.Errorf("failed to create form file: %w", err)
	}
	// Symbol Platform detects the zstd frame magic in the stored ELF blob.
	// Multipart framing and JSON stay unencoded.
	if err := writeSymbolFile(filePart); err != nil {
		return fmt.Errorf("failed to copy symbol file: %w", err)
	}

	// Write the event metadata into the multipart writer
	eventPart, err := mw.CreatePart(textproto.MIMEHeader{
		"Content-Disposition": []string{`form-data; name="event"; filename="event.json"`},
		"Content-Type":        []string{"application/json"},
	})
	if err != nil {
		return fmt.Errorf("failed to create event part: %w", err)
	}

	err = json.NewEncoder(eventPart).Encode(e)
	if err != nil {
		return fmt.Errorf("failed to write JSON metadata: %w", err)
	}

	return nil
}

func (d *DatadogSymbolUploader) buildSymbolUploadRequest(ctx context.Context, body io.Reader, contentType string, ind int) (*http.Request, error) {
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, d.intakeURLs[ind], body)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	r.Header.Set("Dd-Api-Key", d.symbolEndpoints[ind].APIKey)
	r.Header.Set("Dd-Evp-Origin", d.name)
	r.Header.Set("Dd-Evp-Origin-Version", d.version)
	r.Header.Set("Content-Type", contentType)
	return r, nil
}

// cleanCmdError simplifies error messages from os/exec.Cmd.Run.
// For ExitErrors, it trims and returns stderr. By default, ExitError prints the exit
// status but not stderr.
//
// cleanCmdError returns other errors unmodified.
func cleanCmdError(err error) error {
	var xerr *exec.ExitError
	if errors.As(err, &xerr) {
		if stderr := strings.TrimSpace(string(xerr.Stderr)); stderr != "" {
			return fmt.Errorf("%w: %s", err, stderr)
		}
	}
	return err
}
