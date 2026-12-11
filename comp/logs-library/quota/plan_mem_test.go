// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package quota

import (
	"fmt"
	"runtime"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// planMemoryCases are quota shapes whose plans used to grow with tailers × quotas.
var planMemoryCases = []struct {
	name  string
	scope func(i int) []string
}{
	{"plain", func(i int) []string { return []string{"team:t" + strconv.Itoa(i), "service:svc" + strconv.Itoa(i)} }},
	{"plain-shared-tag", func(i int) []string { return []string{"env:prod", "team:t" + strconv.Itoa(i)} }},
	{"expr", func(i int) []string {
		return []string{"team:t" + strconv.Itoa(i) + " AND (env:a" + strconv.Itoa(i) + " OR env:b" + strconv.Itoa(i) + ")"}
	}},
	{"expr-shared-tag", func(i int) []string {
		return []string{"env:prod AND (team:a" + strconv.Itoa(i) + " OR team:b" + strconv.Itoa(i) + ")"}
	}},
}

func heapAlloc() uint64 {
	var m runtime.MemStats
	runtime.GC()
	runtime.GC()
	runtime.ReadMemStats(&m)
	return m.HeapAlloc
}

// BenchmarkPlanMemory reports the heap that plans for 1,000 tailers hold, each with its own container tags,
// with host tags set and logs from both the agent's and another hostname.
func BenchmarkPlanMemory(b *testing.B) {
	const tailers = 1000
	for _, n := range []int{100, 1000} {
		for _, c := range planMemoryCases {
			b.Run(fmt.Sprintf("%s/quotas=%d", c.name, n), func(b *testing.B) {
				tagLists := make([][]string, n)
				for i := range tagLists {
					tagLists[i] = c.scope(i)
				}
				quotas, _, err := parseSnapshot(snap(t0.Add(time.Hour), tagLists...))
				require.NoError(b, err)
				rs := newRuleSet(quotas, t0, "agent-host", normalizeHostTags([]string{"region:us"}))
				var held uint64
				for b.Loop() {
					// Fresh tailers each round, so every snapshot builds its plan.
					srcs := make([]*snapshotSource, tailers)
					for i := range srcs {
						srcs[i] = newSnapshotSource([]string{"env:prod"}, []string{"container_id:" + strconv.Itoa(i)}, "")
					}
					before := heapAlloc()
					msgs := make([]any, 0, 2*tailers)
					for i, s := range srcs {
						m := s.msg([]string{"kube_namespace:ns" + strconv.Itoa(i%10)}, nil)
						rs.match(m.Origin, "")
						rs.match(m.Origin, "other-host")
						msgs = append(msgs, m)
					}
					held = heapAlloc() - before
					runtime.KeepAlive(msgs)
					runtime.KeepAlive(srcs)
				}
				runtime.KeepAlive(rs)
				b.ReportMetric(float64(held)/(1<<20), "MiB")
			})
		}
	}
}

// BenchmarkPlanMemoryPerPodTags reports the heap that plans hold when quotas name a per-tailer tag (pod_name), so
// tailers past maxDeltas can't share a delta, alongside quotas naming a tag every tailer has.
func BenchmarkPlanMemoryPerPodTags(b *testing.B) {
	for _, tailers := range []int{200, 1000, 2000} {
		b.Run(fmt.Sprintf("tailers=%d", tailers), func(b *testing.B) {
			const shared = 500
			var tagLists [][]string
			for i := range tailers {
				tagLists = append(tagLists, []string{"pod_name:p" + strconv.Itoa(i), "team:none"})
			}
			for i := range shared {
				tagLists = append(tagLists, []string{"env:prod", "team:t" + strconv.Itoa(i)})
			}
			quotas, _, err := parseSnapshot(snap(t0.Add(time.Hour), tagLists...))
			require.NoError(b, err)
			rs := newRuleSet(quotas, t0, "agent-host", nil)
			var held uint64
			for b.Loop() {
				srcs := make([]*snapshotSource, tailers)
				for i := range srcs {
					srcs[i] = newSnapshotSource([]string{"env:prod"}, []string{"pod_name:p" + strconv.Itoa(i)}, "")
				}
				before := heapAlloc()
				msgs := make([]any, 0, tailers)
				for _, s := range srcs {
					m := s.msg(nil, nil)
					rs.match(m.Origin, "")
					msgs = append(msgs, m)
				}
				held = heapAlloc() - before
				runtime.KeepAlive(msgs)
				runtime.KeepAlive(srcs)
			}
			runtime.KeepAlive(rs)
			b.ReportMetric(float64(held)/(1<<20), "MiB")
			b.ReportMetric(float64(held)/float64(tailers), "B/tailer")
		})
	}
}
