// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build tracer

package main

import (
	"os"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
)

// With the tracer tag the program links dd-trace-go and starts it when
// DYNPOC_START_TRACER is set. With the bpf tag too, the tracer runs Live
// Debugger probes in process (tracerprobes.go).
func init() {
	if os.Getenv("DYNPOC_START_TRACER") != "" {
		_ = tracer.Start()
		stopTracer = tracer.Stop
	}
}
