// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package stream

import (
	"bufio"
	"bytes"
	"fmt"
	"math/rand"
	"slices"
	"testing"

	"github.com/DataDog/datadog-agent/comp/dogstatsd/http/impl/internal/reader"
	pb "github.com/DataDog/datadog-agent/pkg/proto/pbgo/dogstatsdhttp"
)

// tagsetOrder is how the metrics of a benchmark payload refer to tagsets.
type tagsetOrder string

const (
	tagsetsRandom  tagsetOrder = "random"  // 100 tagsets, a random one per metric
	tagsetsGrouped tagsetOrder = "grouped" // 100 tagsets, metrics grouped by tagset
	tagsetsSingle  tagsetOrder = "single"  // a distinct tagset per metric, in random order
)

// benchPayload builds a series or sketches payload with n metrics, with every
// per-metric column internal/reader requires.
func benchPayload(n int, sketches bool, order tagsetOrder) []byte {
	rng := rand.New(rand.NewSource(1))
	const numNames, numTags = 200, 500
	numTagsets := 100
	if order == tagsetsSingle {
		numTagsets = n
	}
	var names, tags []string
	for i := range numNames {
		names = append(names, fmt.Sprintf("app.metric.name_%d", i))
	}
	for i := range numTags {
		tags = append(tags, fmt.Sprintf("tag_key_%d:some_value_%d", i%40, i))
	}
	md := &pb.MetricData{
		DictNameStr:      dict(names...),
		DictTagStr:       dict(tags...),
		DictResourceStr:  dict("host", "host-a"),
		DictResourceLen:  []int64{1},
		DictResourceType: []int64{1},
		DictResourceName: []int64{2},
	}
	for range numTagsets {
		k := 3 + rng.Intn(6)
		ids := map[int]bool{}
		for len(ids) < k {
			ids[1+rng.Intn(numTags)] = true
		}
		sorted := make([]int, 0, k)
		for id := range ids {
			sorted = append(sorted, id)
		}
		slices.Sort(sorted)
		md.DictTagsets = append(md.DictTagsets, int64(k))
		prev := 0
		for _, id := range sorted {
			md.DictTagsets = append(md.DictTagsets, int64(id-prev))
			prev = id
		}
	}
	tagsetRefs := make([]int64, n)
	for i := range tagsetRefs {
		tagsetRefs[i] = int64(rng.Intn(numTagsets + 1))
	}
	switch order {
	case tagsetsGrouped:
		slices.Sort(tagsetRefs)
	case tagsetsSingle:
		for i := range tagsetRefs {
			tagsetRefs[i] = int64(i + 1)
		}
		rng.Shuffle(n, func(i, j int) { tagsetRefs[i], tagsetRefs[j] = tagsetRefs[j], tagsetRefs[i] })
	}
	var name, tagset, ts int64
	for i := range n {
		newName, newTagset := int64(1+rng.Intn(numNames)), tagsetRefs[i]
		md.NameRefs = append(md.NameRefs, newName-name)
		md.TagsetRefs = append(md.TagsetRefs, newTagset-tagset)
		name, tagset = newName, newTagset
		md.ResourcesRefs = append(md.ResourcesRefs, int64(i%2)*(1-2*int64((i/2)%2)))
		md.SourceTypeNameRefs = append(md.SourceTypeNameRefs, 0)
		md.OriginInfoRefs = append(md.OriginInfoRefs, 0)
		md.Intervals = append(md.Intervals, 10)
		md.NumPoints = append(md.NumPoints, 1)
		newTs := int64(1_700_000_000 + i/100)
		md.Timestamps = append(md.Timestamps, newTs-ts)
		ts = newTs
		if sketches {
			md.Types = append(md.Types, uint64(pb.MetricType_Sketch)|uint64(pb.ValueType_Float64))
			md.ValsFloat64 = append(md.ValsFloat64, rng.Float64()*100, rng.Float64(), 1+rng.Float64()*10)
			bins := 4 + rng.Intn(12)
			md.SketchNumBins = append(md.SketchNumBins, uint64(bins))
			cnt := int64(0)
			key := int32(1000 + rng.Intn(100))
			for b := range bins {
				d := int32(1 + rng.Intn(5))
				if b == 0 {
					d = key
				}
				md.SketchBinKeys = append(md.SketchBinKeys, d)
				c := uint32(1 + rng.Intn(20))
				md.SketchBinCnts = append(md.SketchBinCnts, c)
				cnt += int64(c)
			}
			md.ValsSint64 = append(md.ValsSint64, cnt)
			continue
		}
		switch i % 3 {
		case 0:
			md.Types = append(md.Types, uint64(pb.MetricType_Count)|uint64(pb.ValueType_Sint64))
			md.ValsSint64 = append(md.ValsSint64, int64(rng.Intn(1000)))
		case 1:
			md.Types = append(md.Types, uint64(pb.MetricType_Gauge)|uint64(pb.ValueType_Float64))
			md.ValsFloat64 = append(md.ValsFloat64, rng.Float64()*1000)
		case 2:
			md.Types = append(md.Types, uint64(pb.MetricType_Rate)|uint64(pb.ValueType_Float32))
			md.ValsFloat32 = append(md.ValsFloat32, rng.Float32()*10)
		}
	}
	b, err := (&pb.Payload{MetricData: md}).MarshalVT()
	if err != nil {
		panic(err)
	}
	return b
}

var sink float64

// runOld decodes body with internal/reader, reading every field.
func runOld(b *testing.B, body []byte) {
	for b.Loop() {
		var p pb.Payload
		if err := p.UnmarshalVT(body); err != nil {
			b.Fatal(err)
		}
		r := reader.NewMetricDataReader(p.MetricData)
		if err := r.Initialize(); err != nil {
			b.Fatal(err)
		}
		for r.HaveMoreMetrics() {
			if err := r.NextMetric(); err != nil {
				b.Fatal(err)
			}
			sink += float64(len(r.Name()) + len(r.Tags()) + len(r.Resources()) + int(r.Interval()))
			for r.HaveMorePoints() {
				if err := r.NextPoint(); err != nil {
					b.Fatal(err)
				}
				sink += float64(r.Timestamp())
				if r.Type() == pb.MetricType_Sketch {
					sum, min, max, cnt := r.SketchSummary()
					k, n := r.SketchCols()
					sink += sum + min + max + float64(cnt) + float64(len(k)+len(n))
				} else {
					sink += r.Value()
				}
			}
		}
	}
}

// runNew decodes body with Reader, reading every field, as the handler does.
func runNew(b *testing.B, body []byte) {
	for b.Loop() {
		var r Reader
		if err := r.ReadPayload(bufio.NewReader(bytes.NewReader(body)), unlimited); err != nil {
			b.Fatal(err)
		}
		for r.NextMetric() {
			sink += float64(len(r.Name()) + len(r.ClientTags()) + len(r.Resources()) + int(r.Interval()))
			for r.NextPoint() {
				sink += float64(r.Timestamp())
				if r.Type() == pb.MetricType_Sketch {
					sum, min, max, cnt := r.SketchSummary()
					k, n, err := r.SketchCols(nil, nil)
					if err != nil {
						b.Fatal(err)
					}
					sink += sum + min + max + float64(cnt) + float64(len(k)+len(n))
				} else {
					sink += r.Value()
				}
			}
		}
		if err := r.Err(); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkReader compares Reader with internal/reader on series and sketches
// payloads, from the request body to every field read.
func BenchmarkReader(b *testing.B) {
	for _, kind := range []string{"series", "sketches"} {
		for _, order := range []tagsetOrder{tagsetsRandom, tagsetsGrouped, tagsetsSingle} {
			for _, n := range []int{1000, 20000} {
				body := benchPayload(n, kind == "sketches", order)
				name := fmt.Sprintf("%s/tagsets=%s/n=%d", kind, order, n)
				b.Run(name+"/reader=old", func(b *testing.B) {
					b.SetBytes(int64(len(body)))
					runOld(b, body)
				})
				b.Run(name+"/reader=new", func(b *testing.B) {
					b.SetBytes(int64(len(body)))
					runNew(b, body)
				})
			}
		}
	}
}
