// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package stream encodes and decodes columnar metric payloads.
//
// A payload is a dogstatsd http Payload
// (pkg/proto/datadog/dogstatsdhttp/payload.proto) holding a sequence of
// MetricData messages, each with a packed field per column; empty columns are
// omitted. Names, tags, tagsets, resource sets, source type names and origin
// infos are referenced by their index in the dictionaries of their MetricData,
// and metric references are delta encoded. Absent per-metric columns hold
// zeros, except numPoints, where an absent column means one point per metric.
// Timestamps are delta encoded across the whole column.
//
// MetricData messages use a subset of the proto, and a spool extension column:
//   - metric types Count, Rate, Gauge, MergeableGauge and Sketch, and value
//     types Zero, Sint64, Float32 and Float64. Float32 values are read as
//     float64.
//   - without timestamps, a metric has at most one point.
//   - sketch bin keys are within ±math.MaxInt16, the range of the agent's
//     sketch keys. Reader.SketchCols reports other keys as malformed.
//   - containerTagsetRefs, the tagger tagset of each metric.
//   - origin info elements are read as uint32, as they are written.
//   - metricData is repeated.
//
// Unknown fields, Payload fields other than metricData, metric flags and the
// bits of the types column above the tag cardinality are ignored, and reserved
// tag cardinalities read as Unset.
package stream

import "slices"

// Column identifies a column of a MetricData message.
type Column int

// Columns of a MetricData message.
const (
	ColDictName            Column = 1 + iota // length prefixed strings, index 0 is the empty string
	ColDictTags                              // length prefixed strings, index 0 is the empty string
	ColDictTagsets                           // number of tags, delta encoded tag indices; tagset 0 is empty
	ColDictResourceStr                       // length prefixed strings, index 0 is the empty string
	ColDictResourceLen                       // number of resources in each set; set 0 is empty
	ColDictResourceType                      // delta encoded within each set
	ColDictResourceName                      // delta encoded within each set
	ColDictSourceTypeName                    // length prefixed strings, index 0 is the empty string
	ColDictOriginInfo                        // (product, category, service) triples; index 0 is all zeros
	ColTypes                                 // metric type, value type, flags and cardinality
	ColNameRefs                              // name index
	ColTagsetRefs                            // client tagset index
	ColResourcesRefs                         // resource set index
	ColSourceTypeNameRefs                    // source type name index
	ColOriginInfoRefs                        // origin info index
	ColContainerTagsetRefs                   // tagger tagset index
	ColIntervals                             // interval of each metric
	ColNumPoints                             // number of points of each metric
	ColTimestamps                            // timestamp of each point
	ColValsSint64                            // integer values and sketch counts
	ColValsFloat32                           // values of value type Float32
	ColValsFloat64                           // values of value type Float64
	ColValsUint64                            // gauge offsets
	ColSketchNumBins
	ColSketchBinKeys // delta encoded within each sketch
	ColSketchBinCnts
	numCols
)

// field numbers of the columns in MetricData
var colFields = [numCols]uint64{
	ColDictName:            1,
	ColDictTags:            2,
	ColDictTagsets:         3,
	ColDictResourceStr:     4,
	ColDictResourceLen:     5,
	ColDictResourceType:    6,
	ColDictResourceName:    7,
	ColDictSourceTypeName:  8,
	ColDictOriginInfo:      9,
	ColTypes:               10,
	ColNameRefs:            11,
	ColTagsetRefs:          12,
	ColResourcesRefs:       13,
	ColSourceTypeNameRefs:  23,
	ColOriginInfoRefs:      24,
	ColContainerTagsetRefs: 101,
	ColIntervals:           14,
	ColNumPoints:           15,
	ColTimestamps:          16,
	ColValsSint64:          17,
	ColValsFloat32:         18,
	ColValsFloat64:         19,
	ColValsUint64:          31,
	ColSketchNumBins:       20,
	ColSketchBinKeys:       21,
	ColSketchBinCnts:       22,
}

var colNames = [numCols]string{
	ColDictName:            "dictNameStr",
	ColDictTags:            "dictTagStr",
	ColDictTagsets:         "dictTagsets",
	ColDictResourceStr:     "dictResourceStr",
	ColDictResourceLen:     "dictResourceLen",
	ColDictResourceType:    "dictResourceType",
	ColDictResourceName:    "dictResourceName",
	ColDictSourceTypeName:  "dictSourceTypeName",
	ColDictOriginInfo:      "dictOriginInfo",
	ColTypes:               "types",
	ColNameRefs:            "nameRefs",
	ColTagsetRefs:          "tagsetRefs",
	ColResourcesRefs:       "resourcesRefs",
	ColSourceTypeNameRefs:  "sourceTypeNameRefs",
	ColOriginInfoRefs:      "originInfoRefs",
	ColContainerTagsetRefs: "containerTagsetRefs",
	ColIntervals:           "intervals",
	ColNumPoints:           "numPoints",
	ColTimestamps:          "timestamps",
	ColValsSint64:          "valsSint64",
	ColValsFloat32:         "valsFloat32",
	ColValsFloat64:         "valsFloat64",
	ColValsUint64:          "valsUint64",
	ColSketchNumBins:       "sketchNumBins",
	ColSketchBinKeys:       "sketchBinKeys",
	ColSketchBinCnts:       "sketchBinCnts",
}

func (c Column) String() string {
	if c <= 0 || c >= numCols {
		return "unknown"
	}
	return colNames[c]
}

// column of each field number, 0 for unsupported fields
var fieldCols = func() []Column {
	f := make([]Column, slices.Max(colFields[:])+1)
	for c := Column(1); c < numCols; c++ {
		f[colFields[c]] = c
	}
	return f
}()

// payloadMetricData is the field number of metricData in Payload.
const payloadMetricData = 3

// Nibbles of an element of the types column.
const (
	typeMetricMask = 0x000f
	typeValueMask  = 0x00f0
	typeCardMask   = 0xf000
)
