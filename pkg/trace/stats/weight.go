// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package stats

import (
	pb "github.com/DataDog/datadog-agent/pkg/proto/pbgo/trace"
	"github.com/DataDog/datadog-agent/pkg/proto/pbgo/trace/idx"
)

// keySamplingRateGlobal is a metric key holding the global sampling rate.
const keySamplingRateGlobal = "_sample_rate"

// minSampleRate is the lowest _sample_rate used to scale APM stats. A lower
// rate means more than about 1.05M hits for a single span, which is not a
// realistic sampling setup, and any client can send it: either as an explicit
// _sample_rate, or as a W3C tracestate ot=th / ot=p value that the OTLP path
// turns into _sample_rate. One such span could otherwise add 2^56 or more hits
// and saturate the weighted duration sums. 2^-20 (about 9.54e-7) still keeps
// every sampling setup of 1e-6 or more, and it is exact in both tracestate
// encodings (p:20 and th:fffff).
const minSampleRate = 0x1p-20

// This is a helper function to avoid duplicating the logic for calculating the weight.
// Rates outside [minSampleRate, 1] and NaN yield the default weight of 1, so a
// rate that is too low is ignored, not clamped.
func calculateWeight(sampleRate float64, ok bool) float64 {
	// Negated form so NaN, for which every comparison is false, is rejected.
	if !ok || !(sampleRate >= minSampleRate && sampleRate <= 1.0) {
		return 1
	}
	return 1.0 / sampleRate
}

// weight returns the weight of the span as defined for sampling, i.e. the
// inverse of the sampling rate.
func weight(s *pb.Span) float64 {
	if s == nil {
		return 1
	}
	sampleRate, ok := s.Metrics[keySamplingRateGlobal]
	return calculateWeight(sampleRate, ok)
}

// weightV1 returns the weight of the span as defined for sampling, i.e. the
// inverse of the sampling rate.
func weightV1(s *idx.InternalSpan) float64 {
	if s == nil {
		return 1
	}
	sampleRate, ok := s.GetAttributeAsFloat64(keySamplingRateGlobal)
	return calculateWeight(sampleRate, ok)
}
