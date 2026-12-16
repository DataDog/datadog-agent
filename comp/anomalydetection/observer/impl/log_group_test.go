// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package observerimpl

import (
	"testing"

	"github.com/stretchr/testify/assert"

	observerdef "github.com/DataDog/datadog-agent/comp/anomalydetection/observer/def"
)

type groupProbeExtractor struct {
	name         string
	processCalls int
	groupedCalls int
	groups       []TagGroupByKey
}

func (e *groupProbeExtractor) Name() string { return e.name }

func (e *groupProbeExtractor) ProcessLog(log observerdef.LogView) observerdef.LogMetricsExtractorOutput {
	e.processCalls++
	return e.processLogWithGroup(log, resolveLogGroupFn(log))
}

func (e *groupProbeExtractor) processLogWithGroup(_ observerdef.LogView, group TagGroupByKey) observerdef.LogMetricsExtractorOutput {
	e.groupedCalls++
	e.groups = append(e.groups, group)
	return observerdef.LogMetricsExtractorOutput{}
}

type plainLogExtractor struct {
	name         string
	processCalls int
}

func (e *plainLogExtractor) Name() string { return e.name }

func (e *plainLogExtractor) ProcessLog(observerdef.LogView) observerdef.LogMetricsExtractorOutput {
	e.processCalls++
	return observerdef.LogMetricsExtractorOutput{}
}

func instrumentResolveLogGroup(t *testing.T) func() int {
	t.Helper()
	calls := 0
	previous := resolveLogGroupFn
	resolveLogGroupFn = func(log observerdef.LogView) TagGroupByKey {
		calls++
		return previous(log)
	}
	t.Cleanup(func() { resolveLogGroupFn = previous })
	return func() int { return calls }
}

func TestResolveLogGroup(t *testing.T) {
	tests := []struct {
		name string
		log  *mockLogView
		want TagGroupByKey
	}{
		{
			name: "origin service overrides tag",
			log: &mockLogView{
				tags:        []string{"service:tag-service", "env:prod"},
				service:     "origin-service",
				hostname:    "fallback-host",
				timestampMs: 1000,
			},
			want: TagGroupByKey{Service: "origin-service", Env: "prod", Host: "fallback-host"},
		},
		{
			name: "last service tag wins",
			log: &mockLogView{
				tags:        []string{"service:first", "service:second"},
				hostname:    "fallback-host",
				timestampMs: 1000,
			},
			want: TagGroupByKey{Service: "second", Host: "fallback-host"},
		},
		{
			name: "host tag wins over hostname",
			log: &mockLogView{
				tags:        []string{"host:tag-host"},
				hostname:    "fallback-host",
				timestampMs: 1000,
			},
			want: TagGroupByKey{Host: "tag-host"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, resolveLogGroup(tt.log))
		})
	}
}

func TestResolveLogService(t *testing.T) {
	tests := []struct {
		name string
		log  *mockLogView
		want string
	}{
		{name: "origin service wins", log: &mockLogView{service: "origin-service"}, want: "origin-service"},
		{name: "first service tag wins", log: &mockLogView{tags: []string{"service:first", "service:second"}}, want: "first"},
		{name: "no service", log: &mockLogView{tags: []string{"env:prod"}}, want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, resolveLogService(tt.log, tt.log.Tags()))
		})
	}
}

func TestIngestLogSharesGroupAcrossGroupedExtractors(t *testing.T) {
	log := &logObs{
		tags:        []string{"service:tag-service", "env:prod"},
		service:     "origin-service",
		hostname:    "fallback-host",
		timestampMs: 1000,
	}
	first := &groupProbeExtractor{name: "grouped-one"}
	second := &groupProbeExtractor{name: "grouped-two"}
	engine := mustNewEngine(engineConfig{extractors: []observerdef.LogMetricsExtractor{first, second}})
	resolveCalls := instrumentResolveLogGroup(t)

	engine.IngestLog("logs", log)

	want := TagGroupByKey{Service: "origin-service", Env: "prod", Host: "fallback-host"}
	assert.Equal(t, 1, resolveCalls())
	assert.Equal(t, 0, first.processCalls)
	assert.Equal(t, 0, second.processCalls)
	assert.Equal(t, 1, first.groupedCalls)
	assert.Equal(t, 1, second.groupedCalls)
	assert.Equal(t, []TagGroupByKey{want}, first.groups)
	assert.Equal(t, []TagGroupByKey{want}, second.groups)
}

func TestIngestLogSkipsGroupForNonGroupedExtractors(t *testing.T) {
	log := &logObs{timestampMs: 1000}
	first := &plainLogExtractor{name: "plain-one"}
	second := &plainLogExtractor{name: "plain-two"}
	engine := mustNewEngine(engineConfig{extractors: []observerdef.LogMetricsExtractor{first, second}})
	resolveCalls := instrumentResolveLogGroup(t)

	engine.IngestLog("logs", log)

	assert.Equal(t, 0, resolveCalls())
	assert.Equal(t, 1, first.processCalls)
	assert.Equal(t, 1, second.processCalls)
}
