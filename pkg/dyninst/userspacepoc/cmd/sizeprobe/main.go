//go:build linux && bpf

// Command sizeprobe links chosen parts of the probe machinery (the tracer's
// loader and handoff, and the compiler and decoder the agent runs), so that
// their binary size can be measured. It is not meant to be run.
package main

import (
	"fmt"
	"os"
)

var parts []func()

func main() {
	fmt.Println(len(parts))
	// Never true: it keeps the parts reachable for the linker.
	if len(os.Args) > 1000 {
		for _, p := range parts {
			p()
		}
	}
}
