//go:build linux && bpf && part_all

package main

import "github.com/DataDog/datadog-agent/pkg/dyninst/userspacepoc/internal/driver"

func init() {
	parts = append(parts, func() {
		defs, _ := driver.ProbeDefs(nil, 0)
		cp, _ := driver.Compile("", 0, defs)
		k, _ := driver.NewSink(cp.IR, "", "")
		c, _ := driver.Open(0, nil)
		ses, _ := driver.Attach(c, cp, driver.Options{})
		_, _ = ses.Poll(1, k.Handle)
	})
}
