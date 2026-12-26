//go:build linux && part_tracerprobes

package main

// The tracer's hook, as a program that opts in links it.
import _ "github.com/DataDog/datadog-agent/pkg/dyninst/userspacepoc/tracerprobes"
