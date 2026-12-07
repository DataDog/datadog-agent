// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package stream

import (
	"fmt"
	"io"
	"testing"

	pb "github.com/DataDog/datadog-agent/pkg/proto/pbgo/dogstatsdhttp"
)

// benchMetrics returns n metrics of type typ with distinct names, in groups
// sharing tags, as an aggregation-ordered payload has them.
func benchMetrics(typ pb.MetricType, n int) []written {
	ms := make([]written, n)
	for i := range ms {
		m := &ms[i]
		m.Name = fmt.Sprintf("app.metric.%d", i%500)
		m.ClientTags = []string{"env:prod", "service:web", fmt.Sprintf("endpoint:/api/v%d", i/500)}
		m.TaggerTags = []string{"kube_namespace:default", "pod_name:web-1", "image_tag:1.2.3", "container_name:web"}
		m.Resources = []Resource{{"host", "host-1"}}
		m.Type = typ
		switch typ {
		case pb.MetricType_Count:
			m.Value = float64(i % 100)
		case pb.MetricType_MergeableGauge:
			m.Value = float64(i) * 0.25
			m.Offset = uint16(i % 10000)
		case pb.MetricType_Sketch:
			m.Sum, m.Min, m.Max, m.Cnt = 123.5, 1, 20, 40
			for k := range 20 {
				m.Keys = append(m.Keys, int32(1300+k*3))
				m.Cnts = append(m.Cnts, uint32(1+k%3))
			}
		}
	}
	return ms
}

func BenchmarkWriter(b *testing.B) {
	for _, typ := range []pb.MetricType{pb.MetricType_Count, pb.MetricType_MergeableGauge, pb.MetricType_Sketch} {
		b.Run(typ.String(), func(b *testing.B) {
			benchmarkWriter(b, benchMetrics(typ, 10000))
		})
		b.Run(typ.String()+"/tagset_ids", func(b *testing.B) {
			benchmarkWriter(b, withTagsetIDs(benchMetrics(typ, 10000)))
		})
	}
}

func benchmarkWriter(b *testing.B, ms []written) {
	w, err := NewWriter(io.Discard, 256<<10, maxTagsetID(ms))
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		for i := range ms {
			if err := ms[i].write(w); err != nil {
				b.Fatal(err)
			}
		}
		if err := w.Flush(); err != nil {
			b.Fatal(err)
		}
	}
	b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N*len(ms)), "ns/metric")
}
