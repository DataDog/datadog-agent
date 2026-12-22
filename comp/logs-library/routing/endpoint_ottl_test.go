// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build otlp

package routing

import (
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/comp/logs-library/processor/ottl"
	"github.com/DataDog/datadog-agent/comp/logs/agent/config"
	"github.com/DataDog/datadog-agent/pkg/logs/message"
	"github.com/DataDog/datadog-agent/pkg/logs/sources"
)

func BenchmarkEndpointSelectors(b *testing.B) {
	match, err := ottl.CompileEndpointCondition(`attributes["severity"] == "notice"`)
	require.NoError(b, err)
	origin := message.NewOrigin(sources.NewLogSource("app", &config.LogsConfig{Tags: []string{"env:prod"}}))
	view := NewRecordView(message.NewMessage([]byte(`{"severity":"notice","message":"example log record"}`), origin, message.StatusNotice, 0))
	for _, count := range []int{1, 4} {
		for _, reuse := range []bool{false, true} {
			name := "separate"
			if reuse {
				name = "shared"
			}
			b.Run(name+"/endpoints="+strconv.Itoa(count), func(b *testing.B) {
				var evaluator Evaluator = OTTLEvaluator{Condition: match}
				if !reuse {
					evaluator = EvaluatorFunc(func(v RecordView) (bool, error) {
						content := append([]byte(nil), v.msg.GetContent()...)
						tags := v.LocalTags()
						c := ottl.AcquireEndpointContext(content, func() []string { return tags }, v.Source(), v.Service())
						defer ottl.ReleaseEndpointContext(c)
						return match(c)
					})
				}
				var targets []EndpointTarget
				for i := 0; i < count; i++ {
					id := strconv.Itoa(i)
					targets = append(targets, EndpointTarget{ID: id, Endpoints: testSingleHTTPEndpoint(id+".example", "key", true), Evaluator: evaluator})
				}
				defs, err := NewEndpointDefinitions(targets)
				require.NoError(b, err)
				b.ReportAllocs()
				for b.Loop() {
					reliable, _, _, err := defs.Evaluate(view)
					if err != nil || len(reliable) != count {
						b.Fatalf("expected %d matches, got %d: %v", count, len(reliable), err)
					}
				}
			})
		}
	}
}
