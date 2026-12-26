//go:build linux && bpf && (part_runtime || part_plan || part_decoder || part_all)

package main

import (
	"context"

	"github.com/DataDog/datadog-agent/pkg/dyninst/userspacepoc/goload"
	"github.com/DataDog/datadog-agent/pkg/dyninst/userspacepoc/handoff"
)

// What a tracer links: the loader and the handoff to the agent.
func init() {
	parts = append(parts, func() {
		rt, _ := goload.Start(nil)
		_ = handoff.Offer(context.Background(), "", handoff.Hello{}, rt, nil, nil)
	})
}
