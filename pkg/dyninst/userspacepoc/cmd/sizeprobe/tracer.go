//go:build linux && bpf && tracer

package main

import "github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"

func init() { parts = append(parts, func() { _ = tracer.Start() }) }
