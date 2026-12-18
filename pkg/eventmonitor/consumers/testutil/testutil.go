// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2024-present Datadog, Inc.

//go:build linux && test

// Package testutil provides utilities for using the event monitor in tests
package testutil

import (
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/eventmonitor"
	"github.com/DataDog/datadog-agent/pkg/eventmonitor/consumers"
	eventtestutil "github.com/DataDog/datadog-agent/pkg/eventmonitor/testutil"
	sysconfig "github.com/DataDog/datadog-agent/pkg/system-probe/config"
)

const defaultChanSize = 100

// NewTestProcessConsumer creates a new ProcessConsumer for testing, registering itself with an event monitor
// created for testing. This function should be called in tests that require a ProcessConsumer.
func NewTestProcessConsumer(tb testing.TB) *consumers.ProcessConsumer {
	var pc *consumers.ProcessConsumer
	eventtestutil.StartEventMonitor(tb, func(tb testing.TB, evm *eventmonitor.EventMonitor) {
		var err error
		eventTypes := []consumers.ProcessConsumerEventTypes{consumers.ExecEventType, consumers.ExitEventType}
		pc, err = consumers.NewProcessConsumer("test", defaultChanSize, eventTypes, evm)
		require.NoError(tb, err, "failed to create process consumer")
	})

	return pc
}

var (
	sharedConsumerOnce sync.Once
	sharedConsumer     *consumers.ProcessConsumer
	sharedConsumerErr  error
)

// SharedTestProcessConsumer returns a ProcessConsumer backed by a single event
// monitor that is shared by every caller in the test binary. Unlike
// NewTestProcessConsumer, the event monitor is not closed when the test ends: it
// lives until the test binary exits.
//
// Use it in suites that would otherwise start and close an event monitor in every
// test. Closing an event monitor frees hundreds of BPF programs at once, and on
// some 6.9+ kernels a BPF program load that overlaps that burst can deadlock the
// whole machine (bpf_prog_pack_mutex vs. a full system_wq).
//
// Callers share the consumer, so they must unsubscribe the callbacks they
// register when their test ends.
func SharedTestProcessConsumer(tb testing.TB) *consumers.ProcessConsumer {
	if !sysconfig.ProcessEventDataStreamSupported() {
		tb.Skip("Process event data stream not supported on this kernel")
	}
	sharedConsumerOnce.Do(func() {
		_, sharedConsumerErr = eventtestutil.NewStartedEventMonitor(func(evm *eventmonitor.EventMonitor) error {
			var err error
			eventTypes := []consumers.ProcessConsumerEventTypes{consumers.ExecEventType, consumers.ExitEventType}
			sharedConsumer, err = consumers.NewProcessConsumer("test-shared", defaultChanSize, eventTypes, evm)
			return err
		})
	})
	require.NoError(tb, sharedConsumerErr, "failed to start the shared event monitor")
	return sharedConsumer
}
