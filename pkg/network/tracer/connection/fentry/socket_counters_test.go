// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && bpf

package fentry

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/DataDog/datadog-agent/pkg/network/config"
)

// An invalid socket-counters option falls back to its default instead of failing the fentry tracer.
func TestSocketCountersModes(t *testing.T) {
	tests := []struct {
		name            string
		sent, recv, pid string
		wantSent        uint64
		wantRecv        uint64
		wantPid         uint64
	}{
		{"defaults", "", "", "", socketCountersSentApp, socketCountersRecvApp, socketCountersPidConnect},
		{"explicit", "acked", "received", "closer", socketCountersSentAcked, socketCountersRecvReceived, socketCountersPidCloser},
		{"wire", "sent", "app", "connect", socketCountersSentWire, socketCountersRecvApp, socketCountersPidConnect},
		{"invalid", "bogus", "bogus", "bogus", socketCountersSentApp, socketCountersRecvApp, socketCountersPidConnect},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := &config.Config{TCPSocketCountersSentBytes: tt.sent, TCPSocketCountersRecvBytes: tt.recv, TCPSocketCountersPid: tt.pid}
			sent, recv := socketCountersModes(c)
			assert.Equal(t, tt.wantSent, sent)
			assert.Equal(t, tt.wantRecv, recv)
			assert.Equal(t, tt.wantPid, socketCountersPidMode(c))
		})
	}
}
