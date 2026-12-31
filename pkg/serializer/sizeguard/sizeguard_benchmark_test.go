// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package sizeguard

import (
	"testing"
)

// BenchmarkEvaluateUnderTarget measures the cost the guard adds to a payload that fits: it must be
// a length comparison, with no allocation beyond the plan.
func BenchmarkEvaluateUnderTarget(b *testing.B) {
	p := &splitPayload{basePayload{Host: "h", Section: section(20, 20, 200)}}
	body := marshal(b, p)
	g := New()
	pol := Policy{Target: len(body), Mode: ModeReshape, MaxChunks: 32}
	b.ReportAllocs()
	for b.Loop() {
		if _, err := g.Evaluate(p, body, pol); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkTrim(b *testing.B) {
	newPayload := func() *trimPayload {
		return &trimPayload{basePayload: basePayload{Host: "h", Section: section(10, 10, 100), Optional: optional(8, 512<<10)}}
	}
	body := marshal(b, newPayload())
	g := New()
	pol := Policy{Target: len(body) / 2, Mode: ModeReshape, MaxChunks: 32}
	b.SetBytes(int64(len(body)))
	b.ReportAllocs()
	for b.Loop() {
		b.StopTimer()
		p := newPayload()
		b.StartTimer()
		pl, err := g.Evaluate(p, body, pol)
		if err != nil || pl.Decision != DecisionTrim {
			b.Fatalf("decision %s, err %v", pl.Decision, err)
		}
	}
}
