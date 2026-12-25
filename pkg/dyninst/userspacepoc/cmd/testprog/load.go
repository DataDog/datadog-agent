package main

import (
	"context"
	"fmt"
	"os"

	"github.com/DataDog/datadog-agent/pkg/dyninst/userspacepoc/goload"
	"github.com/DataDog/datadog-agent/pkg/dyninst/userspacepoc/handoff"
)

// loadRuntime starts the probe runtime from a running program, while the
// workers are calling the probe targets, and hands it to the agent at
// socket, as a tracer does. A tracer would embed the image.
func loadRuntime(path, socket string) error {
	image, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	shm, err := goload.Start(image)
	if err != nil {
		return err
	}
	if socket != "" {
		h := handoff.Hello{
			RuntimeID: fmt.Sprintf("testprog-%d", os.Getpid()), Service: "testprog",
		}
		go func() {
			_ = handoff.Offer(context.Background(), socket, h, shm,
				nil /* connected */, nil /* logf */)
		}()
	}
	return nil
}
