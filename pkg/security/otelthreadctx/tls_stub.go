// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

//go:build linux

package otelthreadctx

import (
	"go.opentelemetry.io/ebpf-profiler/libpf"
	"go.opentelemetry.io/ebpf-profiler/libpf/pfelf"
	"go.opentelemetry.io/ebpf-profiler/remotememory"
)

type tlsLocStub struct {
	ModuleID uint64
	Offset   int64
}

type tlsVarStub struct{}

func (tlsVarStub) Locate(remotememory.RemoteMemory, libpf.Address) (tlsLocStub, error) {
	return tlsLocStub{}, ErrUnsupported
}

func tlsResolveStub(*pfelf.File, *libpf.Symbol) (tlsVarStub, error) {
	return tlsVarStub{}, ErrUnsupported
}
