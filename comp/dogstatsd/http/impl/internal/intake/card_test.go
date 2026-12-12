// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package intake

import (
	"testing"

	"github.com/stretchr/testify/require"

	pb "github.com/DataDog/datadog-agent/pkg/proto/pbgo/dogstatsdhttp"
)

func TestCardinality(t *testing.T) {
	for _, c := range []pb.TagCardinality{
		pb.TagCardinality_Unset,
		pb.TagCardinality_None,
		pb.TagCardinality_Low,
		pb.TagCardinality_Orch,
		pb.TagCardinality_High,
	} {
		require.Equal(t, c, cardFromPB(c).pb(), c)
	}
	require.Equal(t, cardUnset, cardFromPB(pb.TagCardinality(5<<12)))
}
