// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package sender

import (
	"errors"
	"sync"
	"time"

	log "github.com/DataDog/datadog-agent/comp/core/log/def"
	sysprobeconfig "github.com/DataDog/datadog-agent/comp/core/sysprobeconfig/def"
	"github.com/DataDog/datadog-agent/pkg/eventmonitor"
	"github.com/DataDog/datadog-agent/pkg/process/procutil"
	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
	ddos "github.com/DataDog/datadog-agent/pkg/util/os"
)

// NewDirectSenderConsumer creates the direct sender consumer and returns it for event monitor registration
func NewDirectSenderConsumer(_ EventConsumerRegistry, _ log.Component, _ sysprobeconfig.Component) (eventmonitor.EventConsumer, error) {
	return nil, errors.New("direct sender consumer is not supported on this platform")
}

type directSenderConsumer struct {
	log       log.Component
	processes map[uint32]*process
	mtx       sync.Mutex
	procprobe procutil.Probe

	proxyFilter          *dockerProxyFilter
	extractor            *serviceExtractor
	processNameExtractor *processNameExtractor
	pidAliveFunc         func(pid int) bool
	fetchProcesses       bool
}

func newDirectSenderConsumer(log log.Component, sysprobeconfig sysprobeconfig.Component) *directSenderConsumer {
	return &directSenderConsumer{
		log:                  log,
		processes:            make(map[uint32]*process),
		procprobe:            procutil.NewProcessProbe(),
		proxyFilter:          newDockerProxyFilter(log),
		extractor:            newServiceExtractor(sysprobeconfig),
		processNameExtractor: newProcessNameExtractor(),
		pidAliveFunc:         ddos.PidExists,
	}
}

// Copy implements eventmonitor.EventConsumerHandler
func (d *directSenderConsumer) Copy(_ *model.Event) any {
	// not expected to use be used on darwin, because event_monitor is not supported
	return nil
}

func (d *directSenderConsumer) handleNewProcess(_ *process) {
}

func (d *directSenderConsumer) collectProcesses() error {
	if !d.fetchProcesses {
		return nil
	}
	return d.loadCurrentProcesses()
}

func (d *directSenderConsumer) loadCurrentProcesses() error {
	procs, err := d.procprobe.ProcessesByPID(time.Now(), false)
	if err != nil {
		return err
	}

	for _, pp := range procs {
		p := &process{
			Pid:       uint32(pp.Pid),
			PPid:      uint32(pp.Ppid),
			Cmdline:   pp.Cmdline,
			Comm:      pp.Comm,
			EventType: model.ExecEventType,
		}
		d.HandleEvent(p)
	}

	return nil
}
