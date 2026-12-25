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
		p, _ := plan.ARM64At(f.Addr, f.Code, 0)
		fx, _ := plan.PrologueARM64(f.Addr, f.Code, p.HandlerPC(false), 0)
		_, _ = p.StubARM64(0, 0, uint32(len(fx.Stores)))
		_, _ = p.PatchARM64(0)
	})
}
