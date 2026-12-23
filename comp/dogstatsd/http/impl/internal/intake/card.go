// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package intake

import pb "github.com/DataDog/datadog-agent/pkg/proto/pbgo/dogstatsdhttp"

// cardinality is a tag cardinality, numbered from 0 to index arrays.
type cardinality uint8

const (
	cardUnset cardinality = iota
	cardNone
	cardLow
	cardOrch
	cardHigh
	numCards
)

var pbCards = [numCards]pb.TagCardinality{
	cardUnset: pb.TagCardinality_Unset,
	cardNone:  pb.TagCardinality_None,
	cardLow:   pb.TagCardinality_Low,
	cardOrch:  pb.TagCardinality_Orch,
	cardHigh:  pb.TagCardinality_High,
}

// cardFromPB returns the cardinality of c, and Unset for a reserved value.
func cardFromPB(c pb.TagCardinality) cardinality {
	switch c {
	case pb.TagCardinality_None:
		return cardNone
	case pb.TagCardinality_Low:
		return cardLow
	case pb.TagCardinality_Orch:
		return cardOrch
	case pb.TagCardinality_High:
		return cardHigh
	}
	return cardUnset
}

// pb returns the protobuf value of c.
func (c cardinality) pb() pb.TagCardinality {
	return pbCards[c]
}
