// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build !linux

package procnetsocket

import (
	"context"
	"strings"
	"testing"
)

func TestVulnHuntSubsystemPlatformDivergence_NonLinuxReadersDoNotOpenProc(t *testing.T) {
	readers := []struct {
		name string
		fn   func(context.Context, string) error
	}{
		{"tcp4", func(ctx context.Context, p string) error { _, err := ReadTCP4(ctx, p); return err }},
		{"tcp6", func(ctx context.Context, p string) error { _, err := ReadTCP6(ctx, p); return err }},
		{"udp4", func(ctx context.Context, p string) error { _, err := ReadUDP4(ctx, p); return err }},
		{"udp6", func(ctx context.Context, p string) error { _, err := ReadUDP6(ctx, p); return err }},
		{"unix", func(ctx context.Context, p string) error { _, err := ReadUnix(ctx, p); return err }},
		{"sockstat", func(ctx context.Context, p string) error { _, err := ReadSockstat(ctx, p); return err }},
		{"sockstat6", func(ctx context.Context, p string) error { _, err := ReadSockstat6(ctx, p); return err }},
		{"snmp", func(ctx context.Context, p string) error { _, err := ReadSNMPTCPCurrEstab(ctx, p); return err }},
	}

	for _, reader := range readers {
		t.Run(reader.name, func(t *testing.T) {
			err := reader.fn(t.Context(), DefaultProcPath)
			if err == nil {
				t.Fatalf("expected non-Linux platform error")
			}
			if !strings.Contains(err.Error(), "not supported on this platform") {
				t.Fatalf("expected platform error, got %v", err)
			}
			if strings.Contains(err.Error(), "open ") {
				t.Fatalf("non-Linux reader attempted direct open: %v", err)
			}
		})
	}
}
