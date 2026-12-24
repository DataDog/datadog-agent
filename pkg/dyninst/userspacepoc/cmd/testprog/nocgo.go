//go:build !cgo

package main

import (
	"os"

	"github.com/DataDog/datadog-agent/pkg/dyninst/userspacepoc/goload"
)

const loadMethod = "the Go loader"

// cgoAdd stands in for the cgo call of cgo builds.
//
//go:noinline
func cgoAdd(a, b int) int { return a + b }

// loadRuntime starts the probe runtime from a running program, while the
// workers are calling the probe targets. A tracer would embed the image.
func loadRuntime(path string) error {
	image, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return goload.Start(image)
}
