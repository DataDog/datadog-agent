// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package expvars contains the logic to collect the expvars.
package expvars

import (
	"expvar"
	"sync"
	"time"

	haagent "github.com/DataDog/datadog-agent/comp/haagent/def"
	"github.com/DataDog/datadog-agent/pkg/collector/check"
	checkid "github.com/DataDog/datadog-agent/pkg/collector/check/id"
	checkstats "github.com/DataDog/datadog-agent/pkg/collector/check/stats"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

const (
	// runnerExpvarKey - the top-level key for the runner expvars
	runnerExpvarKey = "runner"

	// Nested keys
	checksExpvarKey        = "Checks"
	errorsExpvarKey        = "Errors"
	runningChecksExpvarKey = "RunningChecks"
	runsExpvarKey          = "Runs"
	runningExpvarKey       = "Running"
	warningsExpvarKey      = "Warnings"
)

var (
	runnerStats        *expvar.Map
	runningChecksStats *expvar.Map
	checkStats         *expCheckStats
)

// expCheckStats holds the stats from the running checks
type expCheckStats struct {
	stats     map[string]map[checkid.ID]*checkstats.Stats
	statsLock sync.RWMutex
}

func init() {
	runningChecksStats = &expvar.Map{}

	runnerStats = expvar.NewMap(runnerExpvarKey)
	runnerStats.Set(checksExpvarKey, expvar.Func(expCheckStatsFunc))
	runnerStats.Set(runningExpvarKey, runningChecksStats)

	newWorkersExpvar(runnerStats)

	checkStats = &expCheckStats{
		stats: make(map[string]map[checkid.ID]*checkstats.Stats),
	}
}

// Helpers

func expCheckStatsFunc() interface{} {
	return GetCheckStats()
}

// Reset clears all stats collected so far (useful in testing)
func Reset() {
	log.Warnf("Resetting all check stats")

	checkStats.statsLock.Lock()
	defer checkStats.statsLock.Unlock()

	// Clear checks stats
	for key := range checkStats.stats {
		delete(checkStats.stats, key)
	}

	// Clear running checks map
	runningChecksStats.Init()

	// Clear top-level expvars on the runner
	for _, key := range []string{
		errorsExpvarKey,
		runsExpvarKey,
		runningChecksExpvarKey,
		warningsExpvarKey,
	} {
		runnerStats.Delete(key)
	}

	resetWorkersExpvar(runnerStats)
}

// Functions relating to check run stats (`checkStats`)

// GetCheckStats returns the check stats map
func GetCheckStats() map[string]map[checkid.ID]*checkstats.Stats {
	checkStats.statsLock.RLock()
	defer checkStats.statsLock.RUnlock()

	// Clone to avoid race conditions on the stats later
	result := make(map[string]map[checkid.ID]*checkstats.Stats, len(checkStats.stats))
	for name, perCheckID := range checkStats.stats {
		cloned := make(map[checkid.ID]*checkstats.Stats, len(perCheckID))
		for id, stats := range perCheckID {
			cloned[id] = stats.Clone()
		}
		result[name] = cloned
	}
	return result
}

// AddCheckStats adds runtime stats to the check's expvars
func AddCheckStats(c check.Check,
	execTime time.Duration,
	err error,
	warnings []error,
	mStats checkstats.SenderStats,
	haagent haagent.Component,
) {
	checkStats.statsLock.Lock()
	defer checkStats.statsLock.Unlock()

	addCheckStatsLocked(c, execTime, err, warnings, mStats, haagent)
}

// AddCheckStatsIfScheduled adds runtime stats to the check's expvars, unless isScheduled reports
// that the check is no longer scheduled. isScheduled is evaluated while holding the stats lock.
// Unscheduling cancels the check's schedule before calling RemoveCheckStats, so a run that
// finishes while its check is being unscheduled either publishes before the removal (and is
// cleaned up by it) or sees the check unscheduled and publishes nothing. Without this, the run
// could recreate the stats, and their check_id telemetry series, after RemoveCheckStats.
func AddCheckStatsIfScheduled(isScheduled func(checkid.ID) bool,
	c check.Check,
	execTime time.Duration,
	err error,
	warnings []error,
	mStats checkstats.SenderStats,
	haagent haagent.Component,
) {
	checkStats.statsLock.Lock()
	defer checkStats.statsLock.Unlock()

	if !isScheduled(c.ID()) {
		log.Tracef("Not adding stats for %s: check is no longer scheduled", string(c.ID()))
		return
	}
	addCheckStatsLocked(c, execTime, err, warnings, mStats, haagent)
}

// addCheckStatsLocked must be called with checkStats.statsLock held
func addCheckStatsLocked(c check.Check,
	execTime time.Duration,
	err error,
	warnings []error,
	mStats checkstats.SenderStats,
	haagent haagent.Component,
) {
	var s *checkstats.Stats

	log.Tracef("Adding stats for %s", string(c.ID()))

	checkName := checkid.IDToCheckName(c.ID())
	stats, found := checkStats.stats[checkName]
	if !found {
		stats = make(map[checkid.ID]*checkstats.Stats)
		checkStats.stats[checkName] = stats
	}

	s, found = stats[c.ID()]
	if !found {
		s = checkstats.NewStats(c)
		stats[c.ID()] = s
	}

	s.Add(execTime, err, warnings, mStats, haagent)
}

// RemoveCheckStats removes a check from the check stats map
func RemoveCheckStats(checkID checkid.ID) {
	checkStats.statsLock.Lock()
	defer checkStats.statsLock.Unlock()

	log.Debugf("Removing stats for %s", string(checkID))

	checkName := checkid.IDToCheckName(checkID)
	stats, found := checkStats.stats[checkName]

	if !found {
		log.Warnf("Stats for check %s not found", string(checkID))
		return
	}

	if s, ok := stats[checkID]; ok {
		s.RemoveTelemetry()
	}
	delete(stats, checkID)

	if len(stats) == 0 {
		delete(checkStats.stats, checkName)
	}
}

// CheckStats returns the check stats of a check, if they can be found
func CheckStats(id checkid.ID) (*checkstats.Stats, bool) {
	checkStats.statsLock.RLock()
	defer checkStats.statsLock.RUnlock()

	checkName := checkid.IDToCheckName(id)
	stats, nameFound := checkStats.stats[checkName]

	if !nameFound {
		return nil, false
	}

	check, checkFound := stats[id]
	if !checkFound {
		return nil, false
	}

	return check, true
}

// Functions relating to running checks state map (`runningChecksStats`)

// SetRunningStats sets the start time of a running check
func SetRunningStats(id checkid.ID, t time.Time) {
	runningChecksStats.Set(string(id), timestamp(t))
}

// GetRunningStats gets the start time of a running check
func GetRunningStats(id checkid.ID) time.Time {
	startTimeExpvar := runningChecksStats.Get(string(id))
	if startTimeExpvar == nil {
		// "Zero" time
		return time.Time{}
	}
	return time.Time(startTimeExpvar.(timestamp))
}

// DeleteRunningStats clears the start time of a check when it's complete
func DeleteRunningStats(id checkid.ID) {
	runningChecksStats.Delete(string(id))
}

// AddRunningCheckCount is used to increment and decrement the 'RunningChecks' expvar
func AddRunningCheckCount(amount int) {
	runnerStats.Add(runningChecksExpvarKey, int64(amount))
}

// GetRunningCheckCount is used to get the value of 'RunningChecks' expvar
func GetRunningCheckCount() int64 {
	count := runnerStats.Get(runningChecksExpvarKey)
	if count == nil {
		return 0
	}

	return count.(*expvar.Int).Value()
}

// AddRunsCount is used to increment and decrement the 'Runs' expvar
func AddRunsCount(amount int) {
	runnerStats.Add(runsExpvarKey, int64(amount))
}

// GetRunsCount is used to get the value of 'Runs' expvar
func GetRunsCount() int64 {
	count := runnerStats.Get(runsExpvarKey)
	if count == nil {
		return 0
	}
	return count.(*expvar.Int).Value()
}

// AddWarningsCount is used to increment the 'Warnings' expvar
func AddWarningsCount(amount int) {
	runnerStats.Add(warningsExpvarKey, int64(amount))
}

// GetWarningsCount is used to get the value of 'Warnings' expvar
func GetWarningsCount() int64 {
	count := runnerStats.Get(warningsExpvarKey)
	if count == nil {
		return 0
	}
	return count.(*expvar.Int).Value()
}

// AddErrorsCount is used to increment the 'Errors' expvar
func AddErrorsCount(amount int) {
	runnerStats.Add(errorsExpvarKey, int64(amount))
}

// GetErrorsCount is used to get the value of 'Errors' expvar
func GetErrorsCount() int64 {
	count := runnerStats.Get(errorsExpvarKey)
	if count == nil {
		return 0
	}
	return count.(*expvar.Int).Value()
}

// GetRunner returns the runner expvar Map
func GetRunner() *expvar.Map {
	return expvar.Get(runnerExpvarKey).(*expvar.Map)
}
