// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build tracer && linux && bpf

package main

import (
	"fmt"

	"github.com/DataDog/datadog-agent/pkg/dyninst/userspacepoc/tracerprobes"
)

// The import registers the in-process probe applier with the tracer.
func init() {
	afterTracer = func() {
		s := tracerprobes.CurrentStats()
		fmt.Printf("tracer probes: updates %d, installs %d, sites %d, "+
			"snapshots %d, decode errors %d\n", s.Updates, s.Installs,
			s.Sites, s.Snapshots, s.DecodeErrors)
	}
}
