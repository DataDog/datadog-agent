// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

//go:build windows && npm

package sender

import (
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
func NewDirectSenderConsumer(em EventConsumerRegistry, log log.Component, sysprobeconfig sysprobeconfig.Component) (eventmonitor.EventConsumer, error) {
	dsc := newDirectSenderConsumer(log, sysprobeconfig)
	err := em.AddEventConsumerHandler(dsc)
	if err != nil {
		return nil, err
	}
	directSenderConsumerInstance.Store(dsc)
	return dsc, nil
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
		procprobe:            procutil.NewWindowsToolhelpProbe(),
		proxyFilter:          newDockerProxyFilter(log),
		extractor:            newServiceExtractor(sysprobeconfig),
		processNameExtractor: newProcessNameExtractor(),
		pidAliveFunc:         ddos.PidExists,
	}
}

// Copy implements eventmonitor.EventConsumerHandler
func (d *directSenderConsumer) Copy(ev *model.Event) any {
	p := &process{
		Pid:       ev.GetProcessPid(),
		PPid:      ev.GetProcessPpid(),
		EventType: ev.GetEventType(),
		Exe:       ev.GetExecFilePath(),
		Cmdline:   procutil.ParseCmdLineArgs(ev.FieldHandlers.ResolveProcessCmdLine(ev, &ev.ProcessContext.Process)),
	}
	return p
}

func (d *directSenderConsumer) handleNewProcess(p *process) {
	if p.Exe != "" && len(p.Cmdline) > 0 {
		return
	}

	pp, err := d.procprobe.ProcessFromPID(int32(p.Pid))
	if pp == nil || err != nil {
		return
	}

	if p.Exe == "" {
		p.Exe = pp.Exe
	}
	if len(p.Cmdline) == 0 {
		p.Cmdline = pp.Cmdline
	}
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
			Exe:       pp.Exe,
			EventType: model.ExecEventType,
		}
		d.HandleEvent(p)
	}

	return nil
}
