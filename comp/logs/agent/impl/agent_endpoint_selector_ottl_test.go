// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build otlp && !serverless

package agentimpl

import (
	"errors"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/comp/logs-library/processor/ottl"
	"github.com/DataDog/datadog-agent/comp/logs-library/routing"
	"github.com/DataDog/datadog-agent/comp/logs/agent/config"
	"github.com/DataDog/datadog-agent/pkg/logs/message"
	"github.com/DataDog/datadog-agent/pkg/logs/sources"
)

func TestEndpointSelectorMatchesWithoutDeliverySettings(t *testing.T) {
	severity, err := ottl.CompileEndpointCondition(`attributes["severity"] == "notice"`)
	require.NoError(t, err)
	tagAndBody, err := ottl.CompileEndpointCondition(`agent["tags"]["env:prod"] == true and attributes["message"] == "example log record"`)
	require.NoError(t, err)
	miss, err := ottl.CompileEndpointCondition(`attributes["severity"] == "debug"`)
	require.NoError(t, err)
	s := endpointSelector{
		{id: "always"},
		{id: "severity", match: severity},
		{id: "error", match: func(*ottl.EndpointContext) (bool, error) { return true, errors.New("private log content") }},
		{id: "tag-and-body", match: tagAndBody},
		{id: "miss", match: miss},
	}
	matches, err := s.selectMatches(endpointSelectorTestRecord())
	require.Equal(t, []string{"always", "severity", "tag-and-body"}, matches)
	require.ErrorIs(t, err, routing.ErrInvalidSelection)
	require.ErrorContains(t, err, `endpoint "error" selector failed`)
	require.NotContains(t, err.Error(), "private log content")
}

func BenchmarkEndpointSelectors(b *testing.B) {
	match, err := ottl.CompileEndpointCondition(`attributes["severity"] == "notice"`)
	require.NoError(b, err)
	view := endpointSelectorTestRecord()
	for _, count := range []int{1, 4} {
		b.Run("endpoints="+strconv.Itoa(count), func(b *testing.B) {
			s := make(endpointSelector, count)
			for i := range s {
				s[i] = endpointCondition{id: strconv.Itoa(i), match: match}
			}
			b.ReportAllocs()
			for b.Loop() {
				matches, err := s.selectMatches(view)
				if err != nil || len(matches) != count {
					b.Fatalf("expected %d matches, got %d: %v", count, len(matches), err)
				}
			}
		})
	}
}

func endpointSelectorTestRecord() routing.RecordView {
	origin := message.NewOrigin(sources.NewLogSource("app", &config.LogsConfig{Tags: []string{"env:prod"}}))
	return routing.NewRecordView(message.NewMessage([]byte(`{"severity":"notice","message":"example log record"}`), origin, message.StatusNotice, 0))
}
