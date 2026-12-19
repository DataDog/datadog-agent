// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

//go:build linux || (windows && npm) || darwin

package sender

import (
	"sync/atomic"

	log "github.com/DataDog/datadog-agent/comp/core/log/def"
	sysprobeconfig "github.com/DataDog/datadog-agent/comp/core/sysprobeconfig/def"
	"github.com/DataDog/datadog-agent/comp/core/telemetry/def"
	telemetryimpl "github.com/DataDog/datadog-agent/comp/core/telemetry/impl"
	"github.com/DataDog/datadog-agent/pkg/eventmonitor"
	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
)

const eventConsumerSubsystem = "sender__event_consumer"

var eventConsumerTelemetry = struct {
	eventsReceived telemetry.Counter
	processCount   telemetry.Gauge
}{
	telemetryimpl.GetCompatComponent().NewCounter(eventConsumerSubsystem, "events_received", []string{"event_type"}, ""),
	telemetryimpl.GetCompatComponent().NewGauge(eventConsumerSubsystem, "process_count", nil, ""),
}

var _ eventmonitor.EventConsumerHandler = &directSenderConsumer{}
var _ eventmonitor.EventConsumer = &directSenderConsumer{}

// directSenderConsumerInstance contains the instance of the direct sender consumer (if there is one).
// this is necessary due to the out-of-order initialization between CNM and Event Monitor.
var directSenderConsumerInstance atomic.Pointer[directSenderConsumer]

// NewDirectSenderPoller creates the direct sender consumer using manual process polling
func NewDirectSenderPoller(log log.Component, sysprobeconfig sysprobeconfig.Component) (eventmonitor.EventConsumer, error) {
	dsc := newDirectSenderConsumer(log, sysprobeconfig)
	dsc.fetchProcesses = true
	directSenderConsumerInstance.Store(dsc)
	return dsc, nil
}

// ID implements eventmonitor.EventConsumer and eventmonitor.EventConsumerHandler
func (d *directSenderConsumer) ID() string {
	return "networkdirectsender"
}

// ChanSize implements eventmonitor.EventConsumerHandler
func (d *directSenderConsumer) ChanSize() int {
	return 100
}

type process struct {
	Pid       uint32
	PPid      uint32
	Cmdline   []string
	Cwd       string
	Comm      string
	Exe       string
	EventType model.EventType
}

// EventTypes implements eventmonitor.EventConsumerHandler
func (d *directSenderConsumer) EventTypes() []model.EventType {
	return []model.EventType{
		model.ExecEventType,
		model.ExitEventType,
		model.ForkEventType,
	}
}

// Start implements eventmonitor.EventConsumer
func (d *directSenderConsumer) Start() error {
	d.log.Debug("direct sender consumer started")
	if err := d.loadCurrentProcesses(); err != nil {
		d.log.Warnf("error loading current processes: %s", err)
	}
	return nil
}

// Stop implements eventmonitor.EventConsumer
func (d *directSenderConsumer) Stop() {}

// HandleEvent implements eventmonitor.EventConsumerHandler
func (d *directSenderConsumer) HandleEvent(ev any) {
	p, ok := ev.(*process)
	if !ok {
		return
	}
	eventConsumerTelemetry.eventsReceived.Inc(p.EventType.String())
	if p.EventType == model.ExecEventType || p.EventType == model.ForkEventType {
		d.handleNewProcess(p)
	}
	d.process(p)
	d.proxyFilter.process(p)
	d.extractor.process(p)
	d.processNameExtractor.process(p)
}

func (d *directSenderConsumer) process(p *process) {
	d.mtx.Lock()
	defer d.mtx.Unlock()

	if p.EventType == model.ForkEventType && p.PPid > 0 {
		if parent, ok := d.processes[p.PPid]; ok && parent != nil {
			p.Cmdline = parent.Cmdline
		}
	}

	if _, seen := d.processes[p.Pid]; seen {
		if p.EventType == model.ExitEventType {
			// mark process as dead so it will be removed after next set of connections are collected
			d.processes[p.Pid] = nil
		}
	}

	if p.EventType == model.ExecEventType || p.EventType == model.ForkEventType {
		d.processes[p.Pid] = p
	}
	eventConsumerTelemetry.processCount.Set(float64(len(d.processes)))
}

// cleanupProcesses is called after connections have been collected, so stale process entries can be cleaned up.
func (d *directSenderConsumer) cleanupProcesses() {
	d.mtx.Lock()
	defer d.mtx.Unlock()

	for pid, p := range d.processes {
		alive := p != nil
		if alive {
			alive = d.pidAliveFunc(int(pid))
		}

		if !alive {
			d.extractor.handleDeadProcess(pid)
			d.processNameExtractor.handleDeadProcess(pid)
			delete(d.processes, pid)
		}
	}
	eventConsumerTelemetry.processCount.Set(float64(len(d.processes)))
}
