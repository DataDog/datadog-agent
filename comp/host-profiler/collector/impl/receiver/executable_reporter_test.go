// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

//go:build linux

package receiver

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/component"
	"go.opentelemetry.io/collector/component/componenttest"
	"go.opentelemetry.io/collector/receiver/xreceiver"
	ebpfreporter "go.opentelemetry.io/ebpf-profiler/reporter"
)

type fakeSymbolUploader struct {
	starts, stops int
	ctx           context.Context
}

func (f *fakeSymbolUploader) Start(ctx context.Context) {
	f.starts++
	f.ctx = ctx
}

func (f *fakeSymbolUploader) Stop() { f.stops++ }

func (f *fakeSymbolUploader) UploadSymbols(*ebpfreporter.ExecutableMetadata) {}

func TestExecutableReporterStopWithoutStart(t *testing.T) {
	uploader := &fakeSymbolUploader{}
	r := &executableReporter{symbolUploader: uploader}

	require.NoError(t, r.Stop())
	assert.Zero(t, uploader.starts)
	assert.Zero(t, uploader.stops)
}

func TestExecutableReporterStartStopIdempotent(t *testing.T) {
	uploader := &fakeSymbolUploader{}
	r := &executableReporter{symbolUploader: uploader}

	r.Start()
	r.Start()
	assert.Equal(t, 1, uploader.starts)
	require.NoError(t, uploader.ctx.Err())

	require.NoError(t, r.Stop())
	require.NoError(t, r.Stop())
	assert.Equal(t, 1, uploader.stops)
	assert.ErrorIs(t, uploader.ctx.Err(), context.Canceled)
}

type fakeProfilesReceiver struct {
	xreceiver.Profiles
	startErr error
	onStart  func()
	onStop   func() error
}

func (f *fakeProfilesReceiver) Start(context.Context, component.Host) error {
	f.onStart()
	return f.startErr
}

func (f *fakeProfilesReceiver) Shutdown(context.Context) error { return f.onStop() }

func TestProfilesReceiverStartsUploaderBeforeProfiler(t *testing.T) {
	uploader := &fakeSymbolUploader{}
	reporter := &executableReporter{symbolUploader: uploader}
	inner := &fakeProfilesReceiver{onStop: reporter.Stop}
	inner.onStart = func() { assert.Equal(t, 1, uploader.starts, "uploader must run before the profiler starts") }
	r := &profilesReceiver{Profiles: inner, executableReporter: reporter}

	assert.Zero(t, uploader.starts, "creation must not start the uploader")
	require.NoError(t, r.Start(context.Background(), componenttest.NewNopHost()))
	require.NoError(t, r.Shutdown(context.Background()))
	assert.Equal(t, 1, uploader.stops)
}

func TestProfilesReceiverShutdownWithoutStart(t *testing.T) {
	uploader := &fakeSymbolUploader{}
	reporter := &executableReporter{symbolUploader: uploader}
	r := &profilesReceiver{Profiles: &fakeProfilesReceiver{onStop: reporter.Stop}, executableReporter: reporter}

	require.NoError(t, r.Shutdown(context.Background()))
	assert.Zero(t, uploader.starts)
	assert.Zero(t, uploader.stops)
}

func TestProfilesReceiverStartErrorThenShutdown(t *testing.T) {
	uploader := &fakeSymbolUploader{}
	reporter := &executableReporter{symbolUploader: uploader}
	inner := &fakeProfilesReceiver{startErr: errors.New("boom"), onStart: func() {}, onStop: reporter.Stop}
	r := &profilesReceiver{Profiles: inner, executableReporter: reporter}

	require.Error(t, r.Start(context.Background(), componenttest.NewNopHost()))
	// The collector calls Shutdown after a start error.
	require.NoError(t, r.Shutdown(context.Background()))
	assert.Equal(t, 1, uploader.stops)
	assert.ErrorIs(t, uploader.ctx.Err(), context.Canceled)
}
