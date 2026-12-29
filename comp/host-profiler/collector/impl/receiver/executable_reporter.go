// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

//go:build linux

// Package receiver implements the receiver for the host profiler.
package receiver

import (
	"context"
	"sync"

	ebpfreporter "go.opentelemetry.io/ebpf-profiler/reporter"

	"github.com/DataDog/datadog-agent/comp/host-profiler/symboluploader"
)

var _ ebpfreporter.ExecutableReporter = (*executableReporter)(nil)

// symbolUploader is the subset of symboluploader.DatadogSymbolUploader that executableReporter uses.
type symbolUploader interface {
	Start(ctx context.Context)
	Stop()
	UploadSymbols(args *ebpfreporter.ExecutableMetadata)
}

var _ symbolUploader = (*symboluploader.DatadogSymbolUploader)(nil)

// executableReporter starts the symbol uploader only when the receiver starts.
// Thus, a receiver that is created but not started does not leak goroutines.
type executableReporter struct {
	symbolUploader symbolUploader

	mu     sync.Mutex
	cancel context.CancelFunc
}

func newExecutableReporter(config *symboluploader.SymbolUploaderConfig) (*executableReporter, error) {
	symbolUploader, err := symboluploader.NewDatadogSymbolUploader(context.Background(), config)
	if err != nil {
		return nil, err
	}
	return &executableReporter{symbolUploader: symbolUploader}, nil
}

// Start starts the symbol uploader. Calls after the first have no effect until Stop.
func (m *executableReporter) Start() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.cancel != nil {
		return
	}
	// The uploader outlives the Start call, so do not use the context of the caller.
	ctx, cancel := context.WithCancel(context.Background())
	m.symbolUploader.Start(ctx)
	m.cancel = cancel
}

// Stop stops the symbol uploader. It has no effect if the uploader is not running.
// The receiver can call it more than once, for example when it ignores a start error.
func (m *executableReporter) Stop() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.cancel == nil {
		return nil
	}
	m.symbolUploader.Stop()
	m.cancel()
	m.cancel = nil
	return nil
}

func (m *executableReporter) ReportExecutable(args *ebpfreporter.ExecutableMetadata) {
	m.symbolUploader.UploadSymbols(args)
}
