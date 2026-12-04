// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package stats contains the stats for a check
package stats

import (
	"maps"
	"strings"
	"sync"
	"time"

	"github.com/go-viper/mapstructure/v2"
	"github.com/mohae/deepcopy"

	telemetry "github.com/DataDog/datadog-agent/comp/core/telemetry/def"
	telemetryimpl "github.com/DataDog/datadog-agent/comp/core/telemetry/impl"
	haagent "github.com/DataDog/datadog-agent/comp/haagent/def"
	checkid "github.com/DataDog/datadog-agent/pkg/collector/check/id"
	pkgconfigsetup "github.com/DataDog/datadog-agent/pkg/config/setup"
	"github.com/DataDog/datadog-agent/pkg/config/utils"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

const (
	runCheckFailureTag = "fail"
	runCheckSuccessTag = "ok"
)

// EventPlatformNameTranslations contains human readable translations for event platform event types
var EventPlatformNameTranslations = map[string]string{
	"dbm-samples":                "Database Monitoring Query Samples",
	"dbm-metrics":                "Database Monitoring Query Metrics",
	"dbm-activity":               "Database Monitoring Activity Samples",
	"dbm-metadata":               "Database Monitoring Metadata Samples",
	"dbm-health":                 "Database Monitoring Health Events",
	"genresources":               "Generic Resources",
	"network-devices-metadata":   "Network Devices Metadata",
	"network-devices-netflow":    "Network Devices NetFlow",
	"network-devices-snmp-traps": "SNMP Traps",
	"network-path":               "Network Path",
}

var (
	tlmRuns = telemetryimpl.GetCompatComponent().NewCounter("checks", "runs",
		[]string{"check_name", "state"}, "Check runs")
	tlmWarnings = telemetryimpl.GetCompatComponent().NewCounter("checks", "warnings",
		[]string{"check_name"}, "Check warnings")
	tlmMetricsSamples = telemetryimpl.GetCompatComponent().NewCounter("checks", "metrics_samples",
		[]string{"check_name"}, "Metrics count")
	tlmEvents = telemetryimpl.GetCompatComponent().NewCounter("checks", "events",
		[]string{"check_name"}, "Events count")
	tlmServices = telemetryimpl.GetCompatComponent().NewCounter("checks", "services_checks",
		[]string{"check_name"}, "Service checks count")
	tlmHistogramBuckets = telemetryimpl.GetCompatComponent().NewCounter("checks", "histogram_buckets",
		[]string{"check_name"}, "Histogram buckets count")
	tlmCheckDelay = telemetryimpl.GetCompatComponent().NewGauge("checks",
		"delay",
		[]string{"check_name"},
		"Check start time delay relative to the previous check run")
	tlmHaAgentIntegrationRuns = telemetryimpl.GetCompatComponent().NewCounter(
		"checks",
		"ha_agent_integration_runs",
		[]string{"integration", "config_id"},
		"Tracks number of HA integrations runs.",
	)
)

// The execution time gauges are created on first use rather than at package init, because
// whether they carry a check_id label depends on telemetry.checks_instance_id, which isn't
// loaded yet when package variables are initialized. A gauge's label set can't change once
// it's registered, so the setting is read once per process.
var (
	execTimeTelemetryOnce sync.Once
	tlmTagCheckID         bool
	tlmExecutionTime      telemetry.Gauge
	tlmFirstExecutionTime telemetry.Gauge
)

func initExecutionTimeTelemetry() {
	initExecutionTimeTelemetryWith(pkgconfigsetup.Datadog().GetBool("telemetry.checks_instance_id"))
}

func initExecutionTimeTelemetryWith(tagCheckID bool) {
	execTimeTelemetryOnce.Do(func() {
		tlmTagCheckID = tagCheckID
		tags := executionTimeTagNames(tagCheckID)
		tlmExecutionTime = telemetryimpl.GetCompatComponent().NewGauge("checks", "execution_time",
			tags, "Check execution time")
		tlmFirstExecutionTime = telemetryimpl.GetCompatComponent().NewGauge("checks", "first_execution_time",
			tags, "Check first execution time")
	})
}

func executionTimeTagNames(tagCheckID bool) []string {
	if tagCheckID {
		return []string{"check_name", "check_loader", "check_id"}
	}
	return []string{"check_name", "check_loader"}
}

func (cs *Stats) executionTimeTagValues(tagCheckID bool) []string {
	if tagCheckID {
		return []string{cs.CheckName, cs.CheckLoader, checkIDTagValue(cs.CheckID)}
	}
	return []string{cs.CheckName, cs.CheckLoader}
}

// shadowCheckIDSuffix mirrors the suffix check.ShadowID appends to a shadow check's source ID.
// It's duplicated here because pkg/collector/check imports this package.
const shadowCheckIDSuffix = ":shadow"

// checkIDTagValue returns the opaque part of a check ID to use as the check_id tag. IDs built by
// checkid.BuildID end with a digest of the instance configuration, but may also contain the
// instance's configured name or namespace (check:name:digest), which must not be sent in
// telemetry. Only the digest is kept, plus the shadow suffix for shadow checks so they don't
// share a series with each other. IDs without a digest are a constant check name, which is
// returned as is.
func checkIDTagValue(id checkid.ID) string {
	s := string(id)
	shadow := strings.HasSuffix(s, shadowCheckIDSuffix)
	s = strings.TrimSuffix(s, shadowCheckIDSuffix)
	if i := strings.LastIndexByte(s, ':'); i >= 0 {
		s = s[i+1:]
	}
	if shadow {
		s += shadowCheckIDSuffix
	}
	return s
}

// SenderStats contains statistics showing the count of various types of telemetry sent by a check sender
type SenderStats struct {
	MetricSamples    int64
	Events           int64
	ServiceChecks    int64
	HistogramBuckets int64
	// EventPlatformEvents tracks the number of events submitted for each eventType
	EventPlatformEvents map[string]int64
	// LongRunningCheck is a field that is only set for long running checks
	// converted to a normal check
	LongRunningCheck bool
}

// NewSenderStats creates a new SenderStats
func NewSenderStats() SenderStats {
	return SenderStats{
		EventPlatformEvents: make(map[string]int64),
	}
}

// Copy creates a copy of the current SenderStats
func (s SenderStats) Copy() (result SenderStats) {
	result = s
	result.EventPlatformEvents = make(map[string]int64, len(s.EventPlatformEvents))
	maps.Copy(result.EventPlatformEvents, s.EventPlatformEvents)
	return result
}

// stats holds Stats' fields, split out to ease deep-copy without touching the mutex
type stats struct {
	CheckName         string
	CheckVersion      string
	CheckConfigSource string
	CheckLoader       string
	CheckID           checkid.ID
	Interval          time.Duration
	// LongRunning is true if the check is a long running check
	// converted to a normal check
	LongRunning              bool
	Cancelling               bool
	TotalRuns                uint64
	TotalErrors              uint64
	TotalWarnings            uint64
	MetricSamples            int64
	Events                   int64
	ServiceChecks            int64
	HistogramBuckets         int64
	TotalMetricSamples       uint64
	TotalEvents              uint64
	TotalServiceChecks       uint64
	TotalHistogramBuckets    uint64
	EventPlatformEvents      map[string]int64
	TotalEventPlatformEvents map[string]int64
	ExecutionTimes           [32]int64     // circular buffer of recent run durations, most recent at [(TotalRuns+31) % 32]
	FirstExecutionTime       int64         // duration of the first run in milliseconds
	AverageExecutionTime     int64         // average run duration
	LastExecutionTime        time.Duration // most recent run duration, provided for convenience
	LastSuccessDate          int64         // most recent successful execution date, unix timestamp in seconds
	LastError                string        // error that occurred in the last run, if any
	LastDelay                float64       // most recent check start time delay relative to the previous check run, in seconds
	LastWarnings             []string      // warnings that occurred in the last run, if any
	UpdateTimestamp          time.Time     // latest update to this instance, unix timestamp in seconds
	Telemetry                bool          // do we want telemetry on this Check
	HASupported              bool
}

// Stats holds basic runtime statistics about check instances
type Stats struct {
	stats
	m sync.Mutex
}

//nolint:revive
type StatsCheck interface {
	// String provides a printable version of the check name
	String() string
	// ID provides a unique identifier for every check instance
	ID() checkid.ID
	// Version returns the version of the check if available
	Version() string
	//Interval returns the interval time for the check
	Interval() time.Duration
	// ConfigSource returns the configuration source of the check
	ConfigSource() string
	// Loader returns the name of the check loader
	Loader() string
	// IsHASupported returns if the check is HA enabled
	IsHASupported() bool
}

// NewStats returns a new check stats instance
func NewStats(c StatsCheck) *Stats {
	cs := &Stats{
		stats: stats{
			CheckID:                  c.ID(),
			CheckName:                c.String(),
			CheckLoader:              c.Loader(),
			CheckVersion:             c.Version(),
			CheckConfigSource:        c.ConfigSource(),
			Interval:                 c.Interval(),
			Telemetry:                utils.IsCheckTelemetryEnabled(c.String(), pkgconfigsetup.Datadog()),
			EventPlatformEvents:      make(map[string]int64),
			TotalEventPlatformEvents: make(map[string]int64),
			HASupported:              c.IsHASupported(),
		},
	}

	// We are interested in a check's run state values even when they are 0 so we
	// initialize them here explicitly
	if cs.Telemetry {
		initExecutionTimeTelemetry()
	}

	if cs.Telemetry && utils.IsTelemetryEnabled(pkgconfigsetup.Datadog()) {
		tlmRuns.InitializeToZero(cs.CheckName, runCheckFailureTag)
		tlmRuns.InitializeToZero(cs.CheckName, runCheckSuccessTag)
	}

	return cs
}

// RemoveTelemetry deletes the telemetry series tagged with this check instance's ID, so a
// stopped instance doesn't keep reporting its last value. It's a noop unless
// telemetry.checks_instance_id is enabled: without check_id, the series are shared by every
// instance of the check and must outlive any single one.
func (cs *Stats) RemoveTelemetry() {
	if !cs.Telemetry || !tlmTagCheckID {
		return
	}
	tags := cs.executionTimeTagValues(true)
	tlmExecutionTime.Delete(tags...)
	tlmFirstExecutionTime.Delete(tags...)
}

// Add tracks a new execution time
func (cs *Stats) Add(t time.Duration, err error, warnings []error, metricStats SenderStats, haagent haagent.Component) {
	cs.m.Lock()
	defer cs.m.Unlock()

	cs.LastDelay = calculateCheckDelay(time.Now(), cs, t)
	if cs.Telemetry {
		tlmCheckDelay.Set(cs.LastDelay, cs.CheckName)
	}

	// store execution times in Milliseconds
	tms := t.Nanoseconds() / 1e6
	cs.LongRunning = metricStats.LongRunningCheck
	cs.LastExecutionTime = t
	cs.ExecutionTimes[cs.TotalRuns%uint64(len(cs.ExecutionTimes))] = tms
	cs.TotalRuns++
	if cs.TotalRuns == 1 {
		cs.FirstExecutionTime = tms
		if cs.Telemetry {
			tlmFirstExecutionTime.Set(float64(tms), cs.executionTimeTagValues(tlmTagCheckID)...)
		}
	} else if cs.Telemetry {
		tlmExecutionTime.Set(float64(tms), cs.executionTimeTagValues(tlmTagCheckID)...)
	}
	var totalExecutionTime int64
	ringSize := min(cs.TotalRuns, uint64(len(cs.ExecutionTimes)))
	for i := uint64(0); i < ringSize; i++ {
		totalExecutionTime += cs.ExecutionTimes[i]
	}
	cs.AverageExecutionTime = totalExecutionTime / int64(ringSize)
	if err != nil {
		cs.TotalErrors++
		if cs.Telemetry {
			tlmRuns.Inc(cs.CheckName, runCheckFailureTag)
		}
		cs.LastError = err.Error()
	} else {
		if cs.Telemetry {
			tlmRuns.Inc(cs.CheckName, runCheckSuccessTag)
		}
		cs.LastError = ""
		cs.LastSuccessDate = time.Now().Unix()
	}
	cs.LastWarnings = []string{}
	if len(warnings) != 0 {
		if cs.Telemetry {
			tlmWarnings.Add(float64(len(warnings)), cs.CheckName)
		}
		for _, w := range warnings {
			cs.TotalWarnings++
			cs.LastWarnings = append(cs.LastWarnings, w.Error())
		}
	}
	cs.UpdateTimestamp = time.Now()

	if metricStats.MetricSamples > 0 {
		cs.MetricSamples = metricStats.MetricSamples
		cs.TotalMetricSamples += uint64(metricStats.MetricSamples)
		if cs.Telemetry {
			tlmMetricsSamples.Add(float64(metricStats.MetricSamples), cs.CheckName)
		}
	}
	if metricStats.Events > 0 {
		cs.Events = metricStats.Events
		cs.TotalEvents += uint64(metricStats.Events)
		if cs.Telemetry {
			tlmEvents.Add(float64(metricStats.Events), cs.CheckName)
		}
	}
	if metricStats.ServiceChecks > 0 {
		cs.ServiceChecks = metricStats.ServiceChecks
		cs.TotalServiceChecks += uint64(metricStats.ServiceChecks)
		if cs.Telemetry {
			tlmServices.Add(float64(metricStats.ServiceChecks), cs.CheckName)
		}
	}
	if metricStats.HistogramBuckets > 0 {
		cs.HistogramBuckets = metricStats.HistogramBuckets
		cs.TotalHistogramBuckets += uint64(metricStats.HistogramBuckets)
		if cs.Telemetry {
			tlmHistogramBuckets.Add(float64(metricStats.HistogramBuckets), cs.CheckName)
		}
	}
	for k, v := range metricStats.EventPlatformEvents {
		// translate event types into more descriptive names
		if humanName, ok := EventPlatformNameTranslations[k]; ok {
			k = humanName
		}
		cs.TotalEventPlatformEvents[k] = cs.TotalEventPlatformEvents[k] + v
		cs.EventPlatformEvents[k] = v
	}
	if haagent != nil && haagent.Enabled() && cs.HASupported {
		tlmHaAgentIntegrationRuns.Inc(cs.CheckName, pkgconfigsetup.Datadog().GetString("config_id"))
	}
}

// SetStateCancelling sets the check stats to be in a cancelling state
func (cs *Stats) SetStateCancelling() {
	cs.m.Lock()
	defer cs.m.Unlock()
	cs.Cancelling = true
}

// Clone returns a copy of the check stats, safe to read after the lock is released.
func (cs *Stats) Clone() *Stats {
	cs.m.Lock()
	defer cs.m.Unlock()

	return &Stats{stats: deepcopy.Copy(cs.stats).(stats)}
}

type aggStats struct {
	EventPlatformEvents       map[string]interface{}
	EventPlatformEventsErrors map[string]interface{}
	Other                     map[string]interface{} `mapstructure:",remain"`
}

func translateEventTypes(original map[string]interface{}) map[string]interface{} {
	result := make(map[string]interface{})
	if original == nil {
		return result
	}
	for k, v := range original {
		if translated, ok := EventPlatformNameTranslations[k]; ok {
			result[translated] = v
			log.Debugf("successfully translated event platform event type from '%s' to '%s'", original, translated)
		} else {
			result[k] = v
		}
	}
	return result
}

// TranslateEventPlatformEventTypes translates the event platform event types in aggregator stats to human readable names
func TranslateEventPlatformEventTypes(aggregatorStats interface{}) (interface{}, error) {
	var aggStats aggStats
	err := mapstructure.Decode(aggregatorStats, &aggStats)
	if err != nil {
		return nil, err
	}
	result := make(map[string]interface{})
	result["EventPlatformEvents"] = translateEventTypes(aggStats.EventPlatformEvents)
	result["EventPlatformEventsErrors"] = translateEventTypes(aggStats.EventPlatformEventsErrors)
	maps.Copy(result, aggStats.Other)
	return result, nil
}
