//go:build linux && bpf && part_compile

package main

import "github.com/DataDog/datadog-agent/pkg/dyninst/userspacepoc/internal/driver"

// Everything but the decoder: the app compiles and installs probes and ships
// the raw events.
func init() {
	parts = append(parts, func() {
		defs, _ := driver.ProbeDefs(nil, 0)
		cp, _ := driver.Compile("", 0, defs)
		c, _ := driver.Open(0, nil)
		ses, _ := driver.Attach(c, cp, driver.Options{})
		_, _ = ses.Poll(1, func([]byte) {})
	})
}
