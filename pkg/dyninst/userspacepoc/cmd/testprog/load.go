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

// printGoSTW prints the stops that Go's stop of the world served for the
// runtime (DYNPOC_GOSTW=1), if any.
func printGoSTW() {
	st := goload.GoSTWStats()
	if st.Stops == 0 && st.Timeouts == 0 {
		return
	}
	n := max(st.Stops, 1)
	fmt.Printf("runtime stops through Go's stop of the world %d (requests "+
		"not taken in time %d, over 10ms %d): mean take %dµs, wait %dµs, "+
		"stop %dµs; longest take %dµs, wait %dµs, stop %dµs\n",
		st.Stops, st.Timeouts, st.Over10ms, st.TotalTake/n/1000,
		st.TotalWait/n/1000, st.TotalStop/n/1000, st.MaxTake/1000,
		st.MaxWait/1000, st.MaxStop/1000)
}
