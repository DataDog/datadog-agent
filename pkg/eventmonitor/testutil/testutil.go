// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

// Package testutil provides utilities for using the event monitor in tests
package testutil

import (
	"os"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/eventmonitor"
	emconfig "github.com/DataDog/datadog-agent/pkg/eventmonitor/config"
	secconfig "github.com/DataDog/datadog-agent/pkg/security/config"
	secmodule "github.com/DataDog/datadog-agent/pkg/security/module"
	sysconfig "github.com/DataDog/datadog-agent/pkg/system-probe/config"
)

// PreStartCallback is a callback to register clients to the event monitor before starting it
type PreStartCallback func(tb testing.TB, evm *eventmonitor.EventMonitor)

// StartEventMonitor creates and starts an event monitor for use in tests
func StartEventMonitor(tb testing.TB, callback PreStartCallback) {
	if !sysconfig.ProcessEventDataStreamSupported() {
		tb.Skip("Process event data stream not supported on this kernel")
	}
	evm, err := newEventMonitor()
	require.NoError(tb, err)
	require.NoError(tb, evm.Init())
	callback(tb, evm)
	require.NoError(tb, evm.Start())
	tb.Cleanup(evm.Close)
}

// NewStartedEventMonitor creates and starts an event monitor that is not tied to
// any test. The caller owns it and must close it, or let it live until the test
// binary exits. callback runs after Init and before Start, to register clients.
//
// Callers must check sysconfig.ProcessEventDataStreamSupported first.
func NewStartedEventMonitor(callback func(evm *eventmonitor.EventMonitor) error) (*eventmonitor.EventMonitor, error) {
	evm, err := newEventMonitor()
	if err != nil {
		return nil, err
	}
	if err := evm.Init(); err != nil {
		return nil, err
	}
	if err := callback(evm); err != nil {
		evm.Close()
		return nil, err
	}
	if err := evm.Start(); err != nil {
		evm.Close()
		return nil, err
	}
	return evm, nil
}

func newEventMonitor() (*eventmonitor.EventMonitor, error) {
	emconfig := emconfig.NewConfig()
	secconfig, err := secconfig.NewConfig()
	if err != nil {
		return nil, err
	}

	// disable the CWS part (similar to running USM/CNM only)
	secmodule.DisableRuntimeSecurity(secconfig)

	// Needed for the socket creation to work
	if err := os.MkdirAll("/opt/datadog-agent/run/", 0755); err != nil {
		return nil, err
	}

	return eventmonitor.NewEventMonitor(emconfig, secconfig, "test-hostname", eventmonitor.Opts{})
}
