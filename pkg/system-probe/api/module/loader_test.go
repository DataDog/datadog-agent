// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package module

import (
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	sysconfigtypes "github.com/DataDog/datadog-agent/pkg/system-probe/config/types"
)

type healthTestModule struct {
	Module
	reports     []HealthReport
	requestedAt time.Time
}

func (m *healthTestModule) HealthReports(now time.Time) []HealthReport {
	m.requestedAt = now
	return m.reports
}

func resetTestLoader(t *testing.T) {
	t.Helper()
	previous := l
	l = &loader{
		modules:                  make(map[sysconfigtypes.ModuleName]Module),
		errors:                   make(map[sysconfigtypes.ModuleName]error),
		routers:                  make(map[sysconfigtypes.ModuleName]*Router),
		loadErrorHealthReporters: make(map[sysconfigtypes.ModuleName]func(error) []HealthReport),
	}
	t.Cleanup(func() { l = previous })
}

func TestHealthReportsOrdering(t *testing.T) {
	resetTestLoader(t)
	now := time.Unix(100, 0)
	alpha := &healthTestModule{reports: []HealthReport{{IssueName: "z-issue"}, {IssueName: "a-issue"}}}
	zeta := &healthTestModule{reports: []HealthReport{{IssueName: "last-issue"}}}
	l.registerModule("zeta", zeta, nil)
	l.registerModule("alpha", alpha, nil)
	l.registerModule("non-reporter", struct{ Module }{}, nil)
	loadErr := errors.New("failed to load")
	l.moduleError(&Factory{
		Name: "beta",
		LoadErrorHealthReports: func(err error) []HealthReport {
			require.ErrorIs(t, err, loadErr)
			return []HealthReport{{IssueName: "load-issue"}}
		},
	}, loadErr)

	want := []HealthReport{{IssueName: "z-issue"}, {IssueName: "a-issue"}, {IssueName: "load-issue"}, {IssueName: "last-issue"}}
	for range 10 {
		require.Equal(t, want, HealthReports(now))
	}
	require.Equal(t, now, alpha.requestedAt)
	require.Equal(t, now, zeta.requestedAt)

	alpha.reports = nil
	zeta.reports = nil
	require.Equal(t, []HealthReport{{IssueName: "load-issue"}}, HealthReports(now.Add(time.Minute)))
	require.Equal(t, now.Add(time.Minute), alpha.requestedAt)
}

func TestHealthReportsCopies(t *testing.T) {
	for _, source := range []string{"module", "load error"} {
		t.Run(source, func(t *testing.T) {
			resetTestLoader(t)
			reports := []HealthReport{{
				IssueName: "test-issue",
				Context:   map[string]string{"source": "reader"},
				Tags:      []string{"module:test"},
			}}
			if source == "module" {
				l.registerModule("test", &healthTestModule{reports: reports}, nil)
			} else {
				l.moduleError(&Factory{
					Name:                   "test",
					LoadErrorHealthReports: func(error) []HealthReport { return reports },
				}, errors.New("failed to load"))
			}

			first := HealthReports(time.Time{})
			second := HealthReports(time.Time{})
			require.Len(t, first, 1)
			require.Equal(t, reports, first)
			require.Equal(t, reports, second)
			first[0].IssueName = "changed-issue"
			first[0].Context["source"] = "changed-source"
			first[0].Tags[0] = "changed-tag"
			require.Equal(t, "test-issue", reports[0].IssueName)
			require.Equal(t, "reader", reports[0].Context["source"])
			require.Equal(t, "module:test", reports[0].Tags[0])
			require.Equal(t, reports, second)

			reports[0].IssueName = "producer-change"
			reports[0].Context["source"] = "producer-change"
			reports[0].Tags[0] = "producer-change"
			require.Equal(t, "test-issue", second[0].IssueName)
			require.Equal(t, "reader", second[0].Context["source"])
			require.Equal(t, "module:test", second[0].Tags[0])
		})
	}
}

func TestHealthReportsRecovery(t *testing.T) {
	resetTestLoader(t)
	const name sysconfigtypes.ModuleName = "test"
	require.Empty(t, HealthReports(time.Time{}))
	l.moduleError(&Factory{
		Name: name,
		LoadErrorHealthReports: func(error) []HealthReport {
			return []HealthReport{{IssueName: "load-issue"}}
		},
	}, errors.New("failed to load"))
	require.Equal(t, []HealthReport{{IssueName: "load-issue"}}, HealthReports(time.Time{}))

	l.registerModule(name, struct{ Module }{}, nil)
	require.Empty(t, HealthReports(time.Time{}))
	require.NotContains(t, l.errors, name)
}

func TestHealthReportsOptional(t *testing.T) {
	resetTestLoader(t)
	l.registerModule("non-reporter", struct{ Module }{}, nil)
	l.moduleError(&Factory{Name: "no-callback"}, errors.New("failed to load"))
	l.moduleError(&Factory{
		Name:                   "empty-callback",
		LoadErrorHealthReports: func(error) []HealthReport { return nil },
	}, errors.New("failed to load"))
	require.Empty(t, HealthReports(time.Time{}))
}
