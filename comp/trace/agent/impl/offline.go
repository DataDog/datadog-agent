// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package agentimpl

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	ddgostatsd "github.com/DataDog/datadog-go/v5/statsd"

	pkgconfigsetup "github.com/DataDog/datadog-agent/pkg/config/setup"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

// offlineDurationMetric is how long trace intake was down across a restart:
// from the last heartbeat of the previous run until the receiver serves again.
const offlineDurationMetric = "datadog.trace_agent.offline_duration_seconds"

// offlineReporter is the trace agent's counterpart of comp/offlinereporter,
// which needs the core agent's demultiplexer. Enabled by the same
// telemetry.offlinereporter.* settings.
type offlineReporter struct {
	// path is the heartbeat file. The core agent writes agent_heartbeat in
	// the same run_path, so the trace agent uses its own file.
	path              string
	heartbeatInterval time.Duration
	// The gauge goes to the core agent's DogStatsD, which restarts at the
	// same time and may not be listening yet. The statsd client drops failed
	// writes rather than retrying them, so the gauge is re-sent every
	// resendInterval, resendCount times (1 minute). Duplicates are harmless:
	// consumers take the max.
	resendInterval time.Duration
	resendCount    int
	statsd         ddgostatsd.ClientInterface
}

// newOfflineReporter returns nil if the reporter is disabled.
func newOfflineReporter(statsd ddgostatsd.ClientInterface) *offlineReporter {
	cfg := pkgconfigsetup.Datadog()
	if !cfg.GetBool("telemetry.offlinereporter.enabled") {
		return nil
	}
	interval := cfg.GetDuration("telemetry.offlinereporter.heartbeat_interval")
	if interval <= 0 {
		log.Warnf("telemetry.offlinereporter.heartbeat_interval must be greater than zero (got %v), not reporting the offline duration", interval)
		return nil
	}
	return &offlineReporter{
		path:              filepath.Join(cfg.GetString("run_path"), "trace_agent_heartbeat"),
		heartbeatInterval: interval,
		resendInterval:    5 * time.Second,
		resendCount:       12,
		statsd:            statsd,
	}
}

// run is called once the receiver serves. It sends the time since the
// previous run's last heartbeat, if any, then keeps the heartbeat file
// current until ctx is done.
func (r *offlineReporter) run(ctx context.Context) {
	previous, hasPrevious := r.readHeartbeat()
	r.writeHeartbeat()

	heartbeat := time.NewTicker(r.heartbeatInterval)
	defer heartbeat.Stop()

	var resend <-chan time.Time
	remaining := 0
	var offline float64
	if hasPrevious {
		// Measured once, now that the trace agent is back. The re-sends below
		// reuse this value, so time spent waiting for DogStatsD isn't counted.
		offline = time.Since(previous).Seconds()
		log.Infof("Trace agent was offline for %.0fs since its previous run", offline)
		r.send(offline)
		ticker := time.NewTicker(r.resendInterval)
		defer ticker.Stop()
		resend, remaining = ticker.C, r.resendCount
	}

	for {
		select {
		case <-ctx.Done():
			return
		case <-heartbeat.C:
			r.writeHeartbeat()
		case <-resend:
			r.send(offline)
			if remaining--; remaining == 0 {
				resend = nil
			}
		}
	}
}

func (r *offlineReporter) send(offline float64) {
	if err := r.statsd.Gauge(offlineDurationMetric, offline, nil, 1); err != nil {
		log.Debugf("Failed to send %s: %v", offlineDurationMetric, err)
	}
}

func (r *offlineReporter) readHeartbeat() (time.Time, bool) {
	data, err := os.ReadFile(r.path)
	if err != nil {
		if !os.IsNotExist(err) {
			log.Warnf("Failed to read heartbeat file %s: %v", r.path, err)
		}
		return time.Time{}, false
	}
	secs, err := strconv.ParseInt(strings.TrimSpace(string(data)), 10, 64)
	if err != nil {
		log.Warnf("Failed to parse heartbeat file %s: %v", r.path, err)
		return time.Time{}, false
	}
	return time.Unix(secs, 0), true
}

func (r *offlineReporter) writeHeartbeat() {
	ts := strconv.FormatInt(time.Now().Unix(), 10)
	if err := os.WriteFile(r.path, []byte(ts), 0600); err != nil {
		log.Debugf("Failed to write heartbeat file %s: %v", r.path, err)
	}
}
