// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package intake

import (
	"bufio"
	"bytes"
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/comp/dogstatsd/http/impl/internal/stream"
	pb "github.com/DataDog/datadog-agent/pkg/proto/pbgo/dogstatsdhttp"
)

// spooled is a metric read back from a spool file.
type spooled struct {
	metricType     pb.MetricType
	name           string
	client, tagger []string
	resources      []stream.Resource
	origin         stream.OriginInfo
	value          float64
	offset         uint16
	sum, min, max  float64
	cnt            int64
	keys           []int32
	cnts           []uint32
}

func readSpooled(t *testing.T, in *bufio.Reader) []spooled {
	t.Helper()
	var r stream.Reader
	var out []spooled
	for {
		err := r.ReadPayload(in, spoolChunkSize)
		if err == io.EOF {
			return out
		}
		require.NoError(t, err)
		for r.NextMetric() {
			require.True(t, r.NextPoint())
			// copies, as the strings of the reader live until the next
			// ReadPayload
			m := spooled{
				metricType: r.Type(),
				name:       strings.Clone(r.Name()),
				client:     cloneStrings(r.ClientTags()),
				tagger:     cloneStrings(r.TaggerTags()),
				origin:     r.OriginInfo(),
			}
			for _, res := range r.Resources() {
				m.resources = append(m.resources, stream.Resource{Type: strings.Clone(res.Type), Name: strings.Clone(res.Name)})
			}
			switch m.metricType {
			case pb.MetricType_Count:
				m.value = r.Value()
			case pb.MetricType_MergeableGauge:
				m.value, m.offset = r.Value(), r.GaugeOffset()
			case pb.MetricType_Sketch:
				m.sum, m.min, m.max, m.cnt = r.SketchSummary()
				m.keys, m.cnts, err = r.SketchCols(nil, nil)
				require.NoError(t, err)
			}
			out = append(out, m)
		}
		require.NoError(t, r.Err())
	}
}

func cloneStrings(s []string) []string {
	var c []string
	for _, v := range s {
		c = append(c, strings.Clone(v))
	}
	return c
}

func TestProcess(t *testing.T) {
	origin := fakeOrigin{pb.TagCardinality_Low: {"o"}, pb.TagCardinality_High: {"o", "h"}}
	md := clientPayload()
	// a second sketch, bar, with the tagset of the first
	md.Types = append(md.Types, 0x4014)
	md.NameRefs = append(md.NameRefs, 1)
	md.TagsetRefs = append(md.TagsetRefs, 0)
	md.ResourcesRefs = append(md.ResourcesRefs, 0)
	md.SourceTypeNameRefs = append(md.SourceTypeNameRefs, 0)
	md.OriginInfoRefs = append(md.OriginInfoRefs, 0)
	md.ValsSint64 = append(md.ValsSint64, 4, 4, 4, 1)
	md.SketchNumBins = append(md.SketchNumBins, 1)
	md.SketchBinKeys = append(md.SketchBinKeys, 3)
	md.SketchBinCnts = append(md.SketchBinCnts, 1)
	var out bytes.Buffer
	require.NoError(t, Process(read(t, md, nil), origin.get, &out))

	host := []stream.Resource{{Type: "host", Name: "h"}}
	// by tagset, then by resources, then by name
	require.Equal(t, []spooled{
		{metricType: pb.MetricType_MergeableGauge, name: "bar", client: []string{"a"}, tagger: []string{"o"}, origin: stream.OriginInfo{Product: 10, Category: 11, Service: 12}, value: 1.5, offset: 250},
		{metricType: pb.MetricType_Count, name: "foo", client: []string{"a"}, tagger: []string{"o"}, resources: host, origin: stream.OriginInfo{Product: 10, Category: 11, Service: 12}, value: 5},
		{metricType: pb.MetricType_Count, name: "foo", client: []string{"a"}, tagger: []string{"h", "o"}},
		{metricType: pb.MetricType_Sketch, name: "bar", client: []string{"a", "b"}, tagger: []string{"h", "o"}, sum: 4, min: 4, max: 4, cnt: 1, keys: []int32{3}, cnts: []uint32{1}},
		{metricType: pb.MetricType_Sketch, name: "foo", client: []string{"a", "b"}, tagger: []string{"h", "o"}, sum: 10, min: 1, max: 6, cnt: 3, keys: []int32{5, 7}, cnts: []uint32{1, 2}},
	}, readSpooled(t, bufio.NewReader(&out)))
}

func TestProcessMalformedSketch(t *testing.T) {
	md := clientPayload()
	md.SketchBinKeys = []int32{1 << 20, 0}
	err := Process(read(t, md, nil), fakeOrigin{}.get, io.Discard)
	require.ErrorIs(t, err, stream.ErrMalformed)
}
