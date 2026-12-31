// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build windows

package servicemain

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestWaitExitGateHoldsUntilGateWithoutStop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		waitExitGate(runTimeExitGate(), make(chan struct{}))
		assert.Equal(t, 5*time.Second, time.Since(start))
	})
}

func TestWaitExitGateReturnsWhenStopAlreadyRequested(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stop := make(chan struct{})
		close(stop)
		start := time.Now()
		waitExitGate(runTimeExitGate(), stop)
		assert.Equal(t, time.Duration(0), time.Since(start))
	})
}

func TestWaitExitGateReturnsWhenStopArrivesDuringGate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stop := make(chan struct{})
		go func() {
			time.Sleep(2 * time.Second)
			close(stop)
		}()
		start := time.Now()
		waitExitGate(runTimeExitGate(), stop)
		assert.Equal(t, 2*time.Second, time.Since(start))
	})
}
