//go:build linux && bpf && (part_runtime || part_plan || part_decoder || part_all)

package main

import (
	"os"
	"time"

	"github.com/DataDog/datadog-agent/pkg/dyninst/userspacepoc/goload"
	"github.com/DataDog/datadog-agent/pkg/dyninst/userspacepoc/internal/proto"
)

func init() {
	parts = append(parts, func() {
		_ = goload.Start(nil)
		c, _ := proto.Open(os.Getpid(), time.Second)
		_, _ = c.Do(proto.OpPatch, 0, 0, 0, 0, nil)
		proto.PollRing(&c.S.OutRing, c.S.OutRingData[:], 1, func([]byte) {})
	})
}
