//go:build linux && bpf && part_plan

package main

import (
	"github.com/DataDog/datadog-agent/pkg/dyninst/userspacepoc/internal/binfo"
	"github.com/DataDog/datadog-agent/pkg/dyninst/userspacepoc/internal/plan"
)

// The patch planner for arm64 only, as a build for one architecture would
// link it.
func init() {
	parts = append(parts, func() {
		b, _ := binfo.Open("", 0)
		f, _ := b.LookupFuncCode("x")
		p, _ := plan.ARM64(f.Addr, f.Code, 0)
		_, _ = p.StubARM64(0, 0, 0)
		_, _ = p.PatchARM64(0)
	})
}
