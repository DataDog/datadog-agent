package main

import (
	"os"

	"github.com/DataDog/datadog-agent/pkg/dyninst/userspacepoc/goload"
)

// loadRuntime starts the probe runtime from a running program, while the
// workers are calling the probe targets. A tracer would embed the image.
func loadRuntime(path string) error {
	image, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return goload.Start(image)
}
