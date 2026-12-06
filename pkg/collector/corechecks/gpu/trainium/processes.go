// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && nvml

package trainium

import (
	"errors"
	"net/http"

	pkgconfigsetup "github.com/DataDog/datadog-agent/pkg/config/setup"
	"github.com/DataDog/datadog-agent/pkg/gpu/trainium/datastore"
	sysprobeclient "github.com/DataDog/datadog-agent/pkg/system-probe/api/client"
	sysconfigtypes "github.com/DataDog/datadog-agent/pkg/system-probe/config/types"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

// processesEndpoint is the endpoint of the system-probe neuron module that returns the
// per-process counters of Neuron devices.
const processesEndpoint = "/processes"

// processSource returns the per-process counters of Neuron devices.
type processSource interface {
	// processes returns the processes using each requested device, by host device index.
	processes(devices []datastore.Device) (map[int][]datastore.Process, error)
}

// procID identifies a process across runs: a pid, and the start time of the process
// so that a reused pid is a different process.
type procID struct {
	pid   int
	start uint64 // start is the start time of the process, in clock ticks after boot
}

// sysprobeProcesses reads the per-process counters from the system-probe neuron module,
// which reads the Neuron driver's per-process datastores: that needs root.
type sysprobeProcesses struct {
	client *sysprobeclient.CheckClient
}

func newSysprobeProcesses() *sysprobeProcesses {
	timeout := pkgconfigsetup.Datadog().GetDuration("gpu.sp_process_metrics_request_timeout")
	return &sysprobeProcesses{client: sysprobeclient.GetCheckClient(
		sysprobeclient.WithSocketPath(pkgconfigsetup.SystemProbe().GetString("system_probe_config.sysprobe_socket")),
		sysprobeclient.WithCheckTimeout(timeout),
		sysprobeclient.WithStartupCheckTimeout(timeout),
	)}
}

func (s *sysprobeProcesses) processes(devices []datastore.Device) (map[int][]datastore.Process, error) {
	resp, err := sysprobeclient.Post[datastore.ProcessesResponse](s.client, processesEndpoint, datastore.ProcessesRequest{Devices: devices}, sysconfigtypes.NeuronModule)
	if err != nil {
		return nil, err
	}
	byDevice := make(map[int][]datastore.Process, len(resp.Devices))
	for _, d := range resp.Devices {
		byDevice[d.Index] = append(byDevice[d.Index], d.Processes...)
	}
	return byDevice, nil
}

// logProcessesError logs a failure to get per-process counters, once per kind of
// failure: it repeats at every run while it lasts. system-probe not started yet is not
// logged, as the core Agent usually starts first.
func (c *Check) logProcessesError(err error) {
	if errors.Is(err, sysprobeclient.ErrNotStartedYet) {
		log.Debugf("Not collecting per-process metrics of Neuron devices yet: %s", err)
		return
	}
	kind, warn := "other", true
	msg := "Could not get per-process metrics of Neuron devices from system-probe: %s"
	var statusErr *sysprobeclient.StatusCodeError
	if errors.As(err, &statusErr) {
		switch statusErr.StatusCode {
		case http.StatusNotFound:
			kind, warn = "module_not_loaded", false
			msg = "Not collecting per-process metrics of Neuron devices: the system-probe neuron module is not loaded (%s): check that system-probe runs with gpu_monitoring.enabled: true and is the same version as the Agent"
		case http.StatusNotImplemented:
			kind, warn = "no_devices", false
			msg = "Not collecting per-process metrics of Neuron devices: system-probe found no Neuron device (%s)"
		case http.StatusServiceUnavailable, http.StatusTooManyRequests:
			kind, warn = "busy", false
			msg = "Skipping per-process metrics of Neuron devices for this run: the system-probe neuron module is busy (%s)"
		}
	}
	if c.loggedProcessErrors[kind] {
		log.Debugf(msg, err)
		return
	}
	c.loggedProcessErrors[kind] = true
	if warn {
		_ = log.Warnf(msg, err)
	} else {
		log.Infof(msg, err)
	}
}
