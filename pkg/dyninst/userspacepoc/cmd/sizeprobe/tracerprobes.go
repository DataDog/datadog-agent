//go:build linux && bpf && part_tracerprobes

package main

// The in-tracer probe applier, as a program that opts in links it.
import _ "github.com/DataDog/datadog-agent/pkg/dyninst/userspacepoc/tracerprobes"
