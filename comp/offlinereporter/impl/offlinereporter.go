// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2024-present Datadog, Inc.

// Package offlinereporterimpl implements the offlinereporter component.
//
// The implementation only depends on the filesystem, a clock and a
// offlinereporter.Sender, so that processes without a demultiplexer (the trace
// agent) can use it without linking the aggregator.
package offlinereporterimpl

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/benbjohnson/clock"
	"github.com/spf13/afero"

	"github.com/DataDog/datadog-agent/comp/core/config"
	log "github.com/DataDog/datadog-agent/comp/core/log/def"
	compdef "github.com/DataDog/datadog-agent/comp/def"
	offlinereporter "github.com/DataDog/datadog-agent/comp/offlinereporter/def"
	logutil "github.com/DataDog/datadog-agent/pkg/util/log"
)

const (
	// AgentHeartbeatFile is the core agent's heartbeat file name in run_path.
	AgentHeartbeatFile = "agent_heartbeat"
	// TraceAgentHeartbeatFile is the trace agent's heartbeat file name in
	// run_path. The core agent and the trace agent share run_path, so each
	// needs its own file.
	TraceAgentHeartbeatFile = "trace_agent_heartbeat"
)

// ReportOfflineDuration sends the gauge once, then ResendCount more times,
// ResendInterval apart, so ResendCount*ResendInterval (2 minutes) after the
// first send.
//
// The trace agent's DogStatsD server is the core agent in the same pod, which
// restarts at the same time and usually listens within seconds, but can take
// tens of seconds on a loaded node. Two minutes covers that with margin; if
// DogStatsD is still down by then, the core agent's own offline metric shows
// it. 10s is DogStatsD's flush interval, so each flush gets at most one copy,
// and 13 packets per restart cost nothing. The whole window falls in at most
// two buckets of the consumer's rollup(max, 300).
const (
	ResendInterval = 10 * time.Second
	ResendCount    = 12
)

// Params allows overriding the filesystem, the clock and the heartbeat file.
type Params struct {
	Fs  afero.Fs
	Clk clock.Clock
	// FileName is the heartbeat file name in run_path.
	FileName string
}

// NewParams returns the core agent's Params: the real OS filesystem and
// clock, and AgentHeartbeatFile.
func NewParams() Params {
	return Params{Fs: afero.NewOsFs(), Clk: clock.New(), FileName: AgentHeartbeatFile}
}

// NewTraceAgentParams returns the trace agent's Params: the real OS
// filesystem and clock, and TraceAgentHeartbeatFile.
func NewTraceAgentParams() Params {
	return Params{Fs: afero.NewOsFs(), Clk: clock.New(), FileName: TraceAgentHeartbeatFile}
}

// Requires defines the dependencies for the offlinereporter component.
type Requires struct {
	Lifecycle compdef.Lifecycle
	Config    config.Component
	Log       log.Component
	Params    Params
	// Sender is the in-process sender SendOfflineDuration uses. The core
	// agent's fx module provides one backed by the demultiplexer; the trace
	// agent's doesn't, and uses ReportOfflineDuration instead.
	Sender offlinereporter.Sender `optional:"true"`
}

// Provides defines the output of the offlinereporter component.
type Provides struct {
	Comp offlinereporter.Component
}

type offlinereporterImpl struct {
	log               log.Component
	fs                afero.Fs
	clk               clock.Clock
	filePath          string
	heartbeatInterval time.Duration
	sender            offlinereporter.Sender
	lastHeartbeat     time.Time
	hasLastBeat       bool
	writeErrLimit     *logutil.Limit

	// mu guards stopped, so that ReportOfflineDuration never adds to wg
	// once onStop has started waiting on it.
	mu      sync.Mutex
	stopped bool
	stopCh  chan struct{}
	wg      sync.WaitGroup
}

// NewComponent creates a new offlinereporter component.
func NewComponent(reqs Requires) (Provides, error) {
	fileName := reqs.Params.FileName
	if fileName == "" {
		fileName = AgentHeartbeatFile
	}
	h := &offlinereporterImpl{
		log:               reqs.Log,
		fs:                reqs.Params.Fs,
		clk:               reqs.Params.Clk,
		filePath:          filepath.Join(reqs.Config.GetString("run_path"), fileName),
		heartbeatInterval: reqs.Config.GetDuration("telemetry.offlinereporter.heartbeat_interval"),
		sender:            reqs.Sender,
		stopCh:            make(chan struct{}),
		writeErrLimit:     logutil.NewLogLimit(1, time.Minute),
	}
	if reqs.Config.GetBool("telemetry.offlinereporter.enabled") {
		if h.heartbeatInterval <= 0 {
			reqs.Log.Warnf("offlinereporter: heartbeat_interval must be greater than zero (got %v); offline reporter is disabled", h.heartbeatInterval)
		} else {
			reqs.Lifecycle.Append(compdef.Hook{
				OnStart: func(ctx context.Context) error { return h.onStart(ctx) },
				OnStop:  func(_ context.Context) error { h.onStop(); return nil },
			})
		}
	}
	return Provides{Comp: h}, nil
}

func (h *offlinereporterImpl) readLastHeartbeat() {
	data, err := afero.ReadFile(h.fs, h.filePath)
	if os.IsNotExist(err) {
		return
	}
	if err != nil {
		h.log.Warnf("offlinereporter: failed to read heartbeat file %q: %v", h.filePath, err)
		return
	}
	secs, err := strconv.ParseInt(strings.TrimSpace(string(data)), 10, 64)
	if err != nil {
		h.log.Warnf("offlinereporter: failed to parse previous timestamp in %q: %v", h.filePath, err)
		return
	}
	h.lastHeartbeat = time.Unix(secs, 0)
	h.hasLastBeat = true
}

func (h *offlinereporterImpl) onStart(_ context.Context) error {
	h.readLastHeartbeat()
	if err := h.writeNow(); err != nil {
		h.log.Errorf("offlinereporter: failed to write heartbeat file %q: %v", h.filePath, err)
	}
	// The ticker is created here rather than in the goroutine so that a test
	// advancing a mock clock right after start can't miss the first tick.
	ticker := h.clk.Ticker(h.heartbeatInterval)
	h.wg.Add(1)
	go h.loop(ticker)
	return nil
}

func (h *offlinereporterImpl) onStop() {
	h.mu.Lock()
	h.stopped = true
	close(h.stopCh)
	h.mu.Unlock()
	h.wg.Wait()
}

func (h *offlinereporterImpl) writeNow() error {
	ts := strconv.FormatInt(h.clk.Now().Unix(), 10)
	return afero.WriteFile(h.fs, h.filePath, []byte(ts), 0600)
}

func (h *offlinereporterImpl) loop(ticker *clock.Ticker) {
	defer h.wg.Done()
	defer ticker.Stop()
	for {
		select {
		case <-h.stopCh:
			return
		case <-ticker.C:
			if err := h.writeNow(); err != nil {
				if h.writeErrLimit.ShouldLog() {
					h.log.Errorf("offlinereporter: failed to write heartbeat file %q: %v", h.filePath, err)
				}
			}
		}
	}
}

// offlineSeconds returns the seconds since the previous run's last heartbeat,
// and false if there was no previous run.
func (h *offlinereporterImpl) offlineSeconds() (float64, bool) {
	if !h.hasLastBeat {
		return 0, false
	}
	return h.clk.Since(h.lastHeartbeat).Seconds(), true
}

func (h *offlinereporterImpl) send(sender offlinereporter.Sender, metricName string, value float64, tags []string) {
	if err := sender.Gauge(metricName, value, tags, 1.0); err != nil {
		h.log.Debugf("offlinereporter: failed to send %s: %v", metricName, err)
	}
}

// SendOfflineDuration sends a gauge metric representing how long the process
// was offline between the previous run and the current startup, through the
// in-process sender. It is a no-op if no previous heartbeat file was found
// (first run) or if there is no in-process sender.
func (h *offlinereporterImpl) SendOfflineDuration(metricName string, tags []string) {
	value, ok := h.offlineSeconds()
	if !ok {
		return
	}
	if h.sender == nil {
		h.log.Debugf("offlinereporter: no in-process sender, not sending %s", metricName)
		return
	}
	h.send(h.sender, metricName, value, tags)
}

// ReportOfflineDuration sends the offline duration through sender now and
// re-sends the same value ResendCount times, ResendInterval apart, unless the
// component stops first.
func (h *offlinereporterImpl) ReportOfflineDuration(sender offlinereporter.Sender, metricName string, tags []string) {
	value, ok := h.offlineSeconds()
	if !ok || sender == nil {
		return
	}

	h.mu.Lock()
	defer h.mu.Unlock()
	if h.stopped {
		return
	}
	h.send(sender, metricName, value, tags)
	h.log.Infof("offlinereporter: %s = %.0fs since the previous run's last heartbeat", metricName, value)

	ticker := h.clk.Ticker(ResendInterval)
	h.wg.Add(1)
	go func() {
		defer h.wg.Done()
		defer ticker.Stop()
		for range ResendCount {
			select {
			case <-h.stopCh:
				return
			case <-ticker.C:
				h.send(sender, metricName, value, tags)
			}
		}
	}()
}
