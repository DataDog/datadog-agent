// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package observerimpl

import (
	"fmt"
	"testing"

	observer "github.com/DataDog/datadog-agent/comp/anomalydetection/observer/def"
	"github.com/DataDog/datadog-agent/pkg/metrics"
	"github.com/DataDog/datadog-agent/pkg/tagset"
	"github.com/stretchr/testify/require"
)

func filterTestDetectors() map[string]func() observer.Detector {
	return map[string]func() observer.Detector{
		"bocpd": func() observer.Detector {
			cfg := DefaultBOCPDConfig()
			cfg.WarmupPoints, cfg.MaxRunLength = 4, 24
			return NewBOCPDDetector(cfg)
		},
		"scanmw": func() observer.Detector {
			cfg := DefaultScanMWConfig()
			cfg.MinPoints, cfg.MinSegment, cfg.MaxPoints = 6, 2, 24
			return NewScanMWDetector(cfg)
		},
		"scanwelch": func() observer.Detector {
			dCfg := DefaultScanWelchConfig()
			dCfg.MinPoints, dCfg.MinSegment, dCfg.MaxPoints = 6, 2, 24
			d := NewScanWelchDetector(dCfg)
			return d
		},
		"holt_residual": func() observer.Detector {
			dCfg := DefaultHoltResidualConfig()
			dCfg.WarmupPoints, dCfg.ResidualWindow = 4, 8
			d := NewHoltResidualDetector(dCfg)
			return d
		},
		"tukey_biweight": func() observer.Detector {
			dCfg := DefaultTukeyBiweightConfig()
			dCfg.MinPoints, dCfg.WindowSize, dCfg.ScoreEvery = 6, 8, 1
			d := NewTukeyBiweightDetector(dCfg)
			return d
		},
		"adapter": func() observer.Detector {
			return newSeriesDetectorAdapter(&filterSeriesDetector{})
		},
	}
}

type filterSeriesDetector struct{ ready bool }

func (*filterSeriesDetector) Name() string  { return "filter_series" }
func (d *filterSeriesDetector) Ready() bool { return d.ready }
func (d *filterSeriesDetector) Reset()      { d.ready = false }
func (d *filterSeriesDetector) Detect(series observer.Series) observer.DetectionResult {
	d.ready = true
	return observer.DetectionResult{Anomalies: []observer.Anomaly{{Timestamp: series.Points[len(series.Points)-1].Timestamp}}}
}

// Snapshot values, not state pointers, to detect changes to excluded state.
func filterTestState(detector observer.Detector) map[observer.SeriesRef]string {
	states := make(map[observer.SeriesRef]string)
	add := func(ref observer.SeriesRef, state any) {
		states[ref] = fmt.Sprintf("%#v", state)
	}
	switch d := detector.(type) {
	case *BOCPDDetector:
		for ref, state := range d.series {
			add(ref, *state)
		}
	case *ScanMWDetector:
		for ref, state := range d.series {
			add(ref, *state)
		}
	case *ScanWelchDetector:
		for ref, state := range d.series {
			add(ref, *state)
		}
	case *HoltResidualDetector:
		for ref, state := range d.series {
			add(ref, *state)
		}
	case *TukeyBiweightDetector:
		for ref, state := range d.series {
			add(ref, *state)
		}
	case *seriesDetectorAdapter:
		for ref, count := range d.lastVisibleCount {
			add(ref, count)
		}
	default:
		panic(fmt.Sprintf("unhandled detector %T", detector))
	}
	return states
}

type filterTestStorage struct {
	*timeSeriesStorage
	listCalls int
}

func (s *filterTestStorage) ListSeries(filter observer.SeriesFilter) []observer.SeriesMeta {
	s.listCalls++
	return s.timeSeriesStorage.ListSeries(filter)
}
func (s *filterTestStorage) ListSeriesRefsInto(filter observer.SeriesFilter, dst []observer.SeriesRef) []observer.SeriesRef {
	s.listCalls++
	return s.timeSeriesStorage.ListSeriesRefsInto(filter, dst)
}

func addFilterTestSeries(s *filterTestStorage, key uint64, namespace string, mt metrics.MetricType, kind observer.MetricKind) observer.SeriesRef {
	var ref observer.SeriesRef
	for ts := int64(1); ts <= 20; ts++ {
		ref = s.AddWithKeyAndHostComposite(namespace, fmt.Sprintf("metric_%d", key), "", 100, ts, tagset.CompositeTags{}, key, mt).Ref
	}
	s.SetSeriesKind(ref, kind)
	return ref
}

func newFilterTestStorage() (*filterTestStorage, []observer.SeriesRef) {
	s := &filterTestStorage{timeSeriesStorage: newTimeSeriesStorage()}
	refs := []observer.SeriesRef{
		addFilterTestSeries(s, 1, "work", metrics.GaugeType, observer.STABLE),
		addFilterTestSeries(s, 2, "work", metrics.GaugeType, observer.LINEAR),
		addFilterTestSeries(s, 3, "work", metrics.CountType, observer.STABLE),
		addFilterTestSeries(s, 4, "work", observer.UnknownType, observer.UNSET),
	}
	addFilterTestSeries(s, 5, observer.TelemetryNamespace, metrics.GaugeType, observer.STABLE)
	return s, refs
}

func TestDetectorFilterSelection(t *testing.T) {
	stable, linear, unset := observer.STABLE, observer.LINEAR, observer.UNSET
	gauge, count, unknownType := metrics.GaugeType, metrics.CountType, observer.UnknownType
	for name, factory := range filterTestDetectors() {
		t.Run(name, func(t *testing.T) {
			for _, tc := range []struct {
				name    string
				filter  observer.DetectionFilter
				indices []int
			}{
				{"zero", observer.DetectionFilter{}, []int{0, 1, 2, 3}},
				{"kind", observer.DetectionFilter{MetricKind: &stable}, []int{0, 2}},
				{"type", observer.DetectionFilter{MetricType: &gauge}, []int{0, 1}},
				{"combined", observer.DetectionFilter{MetricKind: &stable, MetricType: &count}, []int{2}},
				{"unset", observer.DetectionFilter{MetricKind: &unset}, []int{3}},
				{"unknown type", observer.DetectionFilter{MetricType: &unknownType}, []int{3}},
				{"no series", observer.DetectionFilter{MetricKind: &linear, MetricType: &count}, nil},
				{"metric types", observer.DetectionFilter{MetricTypes: []metrics.MetricType{gauge, count}}, []int{0, 1, 2}},
				{"metric type and types", observer.DetectionFilter{MetricType: &count, MetricTypes: []metrics.MetricType{gauge, count}}, []int{2}},
			} {
				t.Run(tc.name, func(t *testing.T) {
					s, refs := newFilterTestStorage()
					d := factory()
					borrowed := append([]metrics.MetricType{}, tc.filter.MetricTypes...)
					result := d.Detect(s, 20, tc.filter)
					require.Equal(t, borrowed, append([]metrics.MetricType{}, tc.filter.MetricTypes...))
					var want, got []observer.SeriesRef
					for _, index := range tc.indices {
						want = append(want, refs[index])
					}
					for key := range filterTestState(d) {
						got = append(got, key)
					}
					require.ElementsMatch(t, want, got)
					for _, anomaly := range result.Anomalies {
						require.Contains(t, want, *anomaly.SourceRef)
					}
					if name == "adapter" {
						require.Len(t, result.Anomalies, len(want), "one call per eligible series")
						if len(tc.indices) == 1 {
							for i, anomaly := range result.Anomalies {
								require.Equal(t, want[i], *anomaly.SourceRef)
							}
						}
					}
					require.Equal(t, int64(100), s.TotalSampleCount(""), "filtering must retain history")
				})
			}
		})
	}
}

func TestDetectorFilterConstantSelectionAndFreshness(t *testing.T) {
	for name, factory := range filterTestDetectors() {
		t.Run(name, func(t *testing.T) {
			s, refs := newFilterTestStorage()
			d := factory()
			kind, mt := observer.STABLE, metrics.GaugeType
			filter := observer.DetectionFilter{MetricKind: &kind, MetricType: &mt}
			d.Detect(s, 20, filter)
			require.Len(t, filterTestState(d), 1)
			require.True(t, d.Ready())
			calls := s.listCalls
			// Equal values reuse the series selection.
			otherKind, otherType := kind, mt
			filter.MetricKind, filter.MetricType = &otherKind, &otherType
			result := d.Detect(s, 20, filter)
			require.Equal(t, calls, s.listCalls, "equal restrictions must reuse selection")
			require.Empty(t, result.Anomalies, "unchanged inputs must not re-emit")
			selected := refs[0]
			require.Contains(t, filterTestState(d), selected)
			before := filterTestState(d)
			for i, ref := range refs {
				meta := s.GetSeriesMeta(ref)
				s.AddWithKeyAndHostComposite(meta.Namespace, meta.Name, meta.Host, 110, 21, meta.Tags, uint64(i+1), meta.MetricType)
			}
			result = d.Detect(s, 21, filter)
			require.Equal(t, calls, s.listCalls, "point writes must not invalidate selection")
			if name == "adapter" {
				require.Len(t, result.Anomalies, 1)
				require.Equal(t, selected, *result.Anomalies[0].SourceRef)
			}
			after := filterTestState(d)
			for key, state := range before {
				if key != selected {
					require.Equal(t, state, after[key], "excluded state advanced: %v", key)
				}
			}
			require.NotEqual(t, before[selected], after[selected])
			require.True(t, d.Ready(), "filtering does not clear readiness")
		})
	}
}

func TestDetectorFilterMetadataAndCleanup(t *testing.T) {
	for name, factory := range filterTestDetectors() {
		t.Run(name, func(t *testing.T) {
			s, refs := newFilterTestStorage()
			d := factory()
			kind, mt := observer.STABLE, metrics.GaugeType
			filter := observer.DetectionFilter{MetricKind: &kind, MetricType: &mt}
			s.SetSeriesKind(refs[3], observer.STABLE)
			d.Detect(s, 20, filter)
			calls := s.listCalls
			s.SetSeriesKind(refs[1], observer.STABLE)
			d.Detect(s, 20, filter)
			require.Equal(t, calls+1, s.listCalls)
			s.AddWithKeyAndHostComposite("work", "metric_4", "", 100, 20, tagset.CompositeTags{}, 4, metrics.GaugeType)
			d.Detect(s, 20, filter)
			require.Equal(t, calls+2, s.listCalls)
			newRef := addFilterTestSeries(s, 6, "work", metrics.GaugeType, observer.STABLE)
			d.Detect(s, 20, filter)
			require.Equal(t, calls+3, s.listCalls)
			require.Len(t, filterTestState(d), 4, "newly eligible series must be processed")
			before := filterTestState(d)
			s.SetSeriesKind(refs[0], observer.LINEAR)
			s.AddWithKeyAndHostComposite("work", "metric_1", "", 110, 21, tagset.CompositeTags{}, 1, metrics.GaugeType)
			d.Detect(s, 21, filter)
			require.Equal(t, calls+4, s.listCalls, "kind changes invalidate selection")
			require.Equal(t, before, filterTestState(d), "kind-excluded state must not advance with fresh data")

			d.(observer.SeriesRemover).RemoveSeries([]observer.SeriesRef{newRef})
			for key := range filterTestState(d) {
				require.NotEqual(t, newRef, key)
			}
			require.Equal(t, 20, s.PointCountUpTo(newRef, 20), "detector cleanup retains storage history")
			d.Detect(s, 20, filter)
			require.Len(t, filterTestState(d), 4, "reactivation can reuse stored observations")
			d.(interface{ Reset() }).Reset()
			require.Empty(t, filterTestState(d))
			require.False(t, d.Ready())
			d.Detect(s, 20, filter)
			require.Len(t, filterTestState(d), 3, "reset must rebuild the current selection")
			calls = s.listCalls
			s.RemoveSeriesByRefs([]observer.SeriesRef{newRef})
			d.Detect(s, 21, filter)
			require.Equal(t, calls+1, s.listCalls, "storage removal invalidates selection")
			d.Detect(s, 21, filter)
			require.Equal(t, calls+1, s.listCalls, "unchanged membership reuses selection")
			d.(observer.SeriesRemover).RemoveSeries([]observer.SeriesRef{newRef})
			require.Len(t, filterTestState(d), 2)
		})
	}
}

func TestDetectorFilterOutputsMatchUnfiltered(t *testing.T) {
	for _, entry := range defaultCatalog().Entries() {
		// This fixture exercises arbitrary numeric series and all aggregations.
		// log_failure has dedicated typed-signal replay tests.
		if entry.kind != componentDetector || entry.name == LogFailureDetectorName {
			continue
		}
		t.Run(entry.name, func(t *testing.T) {
			scoped := entry.factory(entry.defaultConfig).(observer.Detector)
			unfiltered := entry.factory(entry.defaultConfig).(observer.Detector)
			replayed := entry.factory(entry.defaultConfig).(observer.Detector)
			s := newTimeSeriesStorage()
			preloaded := newDetectorTestStorage()
			kind, mt := observer.STABLE, metrics.GaugeType
			filter := observer.DetectionFilter{MetricKind: &kind, MetricType: &mt}
			valueAt := func(i int64) float64 { return float64(100 + (i/101)%3*20 + i%3) }
			for i := int64(1); i <= 500; i++ {
				ref := preloaded.AddWithKeyAndHostComposite("work", "metric", "", valueAt(i), i, tagset.CompositeTags{}, 1, metrics.GaugeType).Ref
				preloaded.SetSeriesKind(ref, kind)
			}
			found := 0
			for i := int64(1); i <= 500; i++ {
				ref := s.AddWithKeyAndHostComposite("work", "metric", "", valueAt(i), i, tagset.CompositeTags{}, 1, metrics.GaugeType).Ref
				s.SetSeriesKind(ref, kind)
				want := unfiltered.Detect(s, i, observer.DetectionFilter{}).Anomalies
				got := scoped.Detect(s, i, filter).Anomalies
				require.ElementsMatch(t, want, got, "at observation %d", i)
				require.ElementsMatch(t, got, replayed.Detect(preloaded, i, filter).Anomalies, "replay at observation %d", i)
				require.Empty(t, scoped.Detect(s, i, filter).Anomalies, "unchanged advances must not reemit")
				found += len(got)
			}
			require.Positive(t, found, "fixture must exercise anomaly output")
		})
	}
}

func TestDetectorFilterRemovalClearsSeries(t *testing.T) {
	for name, factory := range filterTestDetectors() {
		t.Run(name, func(t *testing.T) {
			s, refs := newFilterTestStorage()
			d := factory()
			d.Detect(s, 20, observer.DetectionFilter{})
			require.Len(t, filterTestState(d), 4)
			d.(observer.SeriesRemover).RemoveSeries([]observer.SeriesRef{refs[0]})
			states := filterTestState(d)
			require.Len(t, states, 3)
			for key := range states {
				require.NotEqual(t, refs[0], key)
			}
			require.Equal(t, 20, s.PointCountUpTo(refs[0], 20), "cleanup retains history")
			d.Detect(s, 20, observer.DetectionFilter{})
			require.Len(t, filterTestState(d), 4, "live series reactivate")
			d.(interface{ Reset() }).Reset()
			require.Empty(t, filterTestState(d))
		})
	}
}

func TestDetectorReplayParity(t *testing.T) {
	for _, entry := range defaultCatalog().Entries() {
		// This fixture exercises arbitrary numeric series.
		// log_failure has dedicated typed-signal replay tests.
		if entry.kind != componentDetector || entry.name == LogFailureDetectorName {
			continue
		}
		t.Run(entry.name, func(t *testing.T) {
			live := entry.factory(entry.defaultConfig).(observer.Detector)
			replay := entry.factory(entry.defaultConfig).(observer.Detector)
			streaming, preloaded := newDetectorTestStorage(), newDetectorTestStorage()
			add := func(storage *timeSeriesStorage, ts int64) {
				level := (ts / 101) % 3
				for sample := int64(0); sample < 10+20*level+ts%3; sample++ {
					storage.Add("work", "metric", float64(100+20*level+ts%3), ts, nil)
				}
			}
			for ts := int64(1); ts <= 500; ts++ {
				add(preloaded, ts)
			}
			filter := observer.DetectionFilter{}
			found := 0
			for ts := int64(1); ts <= 500; ts++ {
				add(streaming, ts)
				got := live.Detect(streaming, ts, filter).Anomalies
				require.ElementsMatch(t, got, replay.Detect(preloaded, ts, filter).Anomalies, "at observation %d", ts)
				require.Empty(t, live.Detect(streaming, ts, filter).Anomalies)
				found += len(got)
			}
			require.Positive(t, found, "fixture must exercise anomaly output")
		})
	}
}

func TestDetectorMetricTypes(t *testing.T) {
	for name, factory := range filterTestDetectors() {
		t.Run(name, func(t *testing.T) {
			s, refs := newFilterTestStorage()
			stable := observer.STABLE
			filter := observer.DetectionFilter{
				MetricKind:  &stable,
				MetricTypes: []metrics.MetricType{metrics.GaugeType, metrics.CountType},
			}
			d := factory()
			d.Detect(s, 20, filter)
			states := filterTestState(d)
			want := []observer.SeriesRef{refs[0], refs[2]}
			var keys []observer.SeriesRef
			for key := range states {
				keys = append(keys, key)
			}
			require.ElementsMatch(t, want, keys)
			calls := s.listCalls
			d.Detect(s, 20, filter)
			require.Equal(t, calls, s.listCalls, "mixed-type selection must remain cached")
			require.Equal(t, states, filterTestState(d), "unchanged inputs must not advance any series")
		})
	}
}
