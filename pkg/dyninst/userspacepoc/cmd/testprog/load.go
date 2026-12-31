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
	rt, err := goload.Start(image)
	if err != nil {
		return err
	}
	if socket != "" {
		h := handoff.Hello{
			RuntimeID: fmt.Sprintf("testprog-%d", os.Getpid()), Service: "testprog",
		}
		go func() {
			_ = handoff.Offer(context.Background(), socket, h, rt,
				nil /* connected */, nil /* logf */)
		}()
	}
	return nil
}

// printGoSTW prints the runtime's stops of Go's world, if any.
func printGoSTW() {
	st := goload.GoSTWStats()
	if st.Stops == 0 {
		return
	}
	n := st.Stops
	fmt.Printf("runtime stops through Go's stop of the world %d (over 10ms "+
		"%d): mean wait %dµs, stop %dµs; longest wait %dµs, stop %dµs\n",
		st.Stops, st.Over10ms, st.TotalWait/n/1000, st.TotalStop/n/1000,
		st.MaxWait/1000, st.MaxStop/1000)
}
