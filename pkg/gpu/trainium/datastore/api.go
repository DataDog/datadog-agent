// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux

package datastore

import (
	"path/filepath"
	"sync"
	"time"
)

// idleCheckInterval is how often a reader closes the devices left idle, when no read
// does it: the caller can stop asking (Agent stopped, Trainium check disabled).
const idleCheckInterval = time.Minute

// DevRoots returns the directories searched for Neuron device nodes: /dev, then the dev
// directory of the host root filesystem when it is mounted elsewhere, as in a container.
func DevRoots(hostRoot string) []string {
	roots := []string{"/dev"}
	if hostDev := filepath.Join(hostRoot, "dev"); hostDev != "/dev" {
		roots = append(roots, hostDev)
	}
	return roots
}

// Device is a Neuron device to read the processes of.
type Device struct {
	// Index is the host device index, N of /sys/class/neuron_device/neuronN.
	Index int `json:"index"`
	// Cores is the number of physical NeuronCores of the device.
	Cores int `json:"cores"`
}

// ProcessesRequest asks for the processes of Neuron devices.
type ProcessesRequest struct {
	// Devices are the devices to read. Unreachable devices should not be listed: the
	// driver makes an open of a device wait while it resets, so a device that the
	// reader does not have open yet would get an open blocked in the background (the
	// datastore ioctl and mmap of a device already open do not wait).
	Devices []Device `json:"devices"`
	// IntervalSeconds is the collection interval of the caller, in seconds, or 0 when
	// unknown (older callers). A device stays open for 3 intervals with no read when
	// that is longer than 5 minutes, so that the read after the one that opened it
	// still finds it open.
	IntervalSeconds int `json:"interval_seconds,omitempty"`
}

// Process holds the counters a process reported for one device. The counters are
// cumulative: rates are computed by the caller.
type Process struct {
	PID int `json:"pid"`
	// StartTime is the start time of the process, in clock ticks after boot, so that a
	// reused pid is a different process.
	StartTime uint64 `json:"start_time"`
	// BusyPS is the busy time of each physical core of the device, in picoseconds.
	BusyPS []uint64 `json:"busy_ps"`
	// DeviceMemory is the device memory in use, in bytes.
	DeviceMemory uint64 `json:"device_memory"`
}

// DeviceProcesses are the processes that have a datastore on a device.
type DeviceProcesses struct {
	Index     int       `json:"index"`
	Processes []Process `json:"processes"`
}

// ProcessesResponse holds the processes of the requested devices that use them. A
// device that is still being opened, or that no process uses, is not listed.
type ProcessesResponse struct {
	Devices []DeviceProcesses `json:"devices"`
}

// Reader reads the per-process counters of Neuron devices. It keeps the devices that
// processes use open between reads. A device is closed once it has been neither read
// nor used by a process for 5 minutes, or 3 collection intervals of the caller when
// that is longer, also when reads stop altogether: a background goroutine checks every
// minute, until Close.
type Reader struct {
	mu        sync.Mutex // mu serializes the reads: the /proc scan keeps state
	r         *processReader
	stop      chan struct{}
	stopped   chan struct{}
	closeOnce sync.Once
}

// NewReader returns a reader that finds device nodes under devRoots, processes under
// procRoot (the host procfs) and devices under sysRoot (the host sysfs).
func NewReader(devRoots []string, procRoot, sysRoot string) *Reader {
	r := &Reader{r: newProcessReader(devRoots, procRoot, sysRoot), stop: make(chan struct{}), stopped: make(chan struct{})}
	go r.closeIdleLoop()
	return r
}

// closeIdleLoop closes the devices left idle, until Close.
func (r *Reader) closeIdleLoop() {
	defer close(r.stopped)
	ticker := time.NewTicker(idleCheckInterval)
	defer ticker.Stop()
	for {
		select {
		case <-r.stop:
			return
		case <-ticker.C:
			// No device is active here: the ones processes use are kept open by reads,
			// which refresh their last use.
			r.r.closeIdle(nil)
		}
	}
}

// Processes returns the counters of the processes using the requested devices. A
// request without devices only closes the devices left idle: the caller sends one when
// it has no device to read, and /proc is not scanned for it.
func (r *Reader) Processes(req ProcessesRequest) ProcessesResponse {
	r.mu.Lock()
	defer r.mu.Unlock()
	// Clamped before the conversion, which would overflow for a huge value.
	seconds := min(max(req.IntervalSeconds, 0), int(maxCollectionInterval/time.Second))
	r.r.noteInterval(time.Duration(seconds) * time.Second)
	resp := ProcessesResponse{Devices: []DeviceProcesses{}}
	if len(req.Devices) == 0 {
		r.r.closeIdle(nil)
		return resp
	}
	devicePIDs := r.r.devicePIDs()
	requested := make(map[int]bool, len(req.Devices))
	for _, d := range req.Devices {
		// devicePIDs only has the devices of the host's sysfs: other indexes, and
		// devices that no process uses, are not read (nor opened).
		procs := devicePIDs[d.Index]
		if len(procs) == 0 || requested[d.Index] {
			continue
		}
		requested[d.Index] = true
		counters := r.r.readProcesses(d.Index, procs, d.Cores)
		if len(counters) == 0 {
			continue
		}
		dp := DeviceProcesses{Index: d.Index, Processes: make([]Process, 0, len(counters))}
		for _, p := range procs { // in /proc order, for a stable output
			if c, ok := counters[p]; ok {
				dp.Processes = append(dp.Processes, Process{PID: p.PID, StartTime: p.Start, BusyPS: c.busyPS, DeviceMemory: c.deviceMem})
			}
		}
		resp.Devices = append(resp.Devices, dp)
	}
	active := make(map[int]bool, len(devicePIDs))
	for index := range devicePIDs {
		active[index] = true
	}
	r.r.closeIdle(active)
	return resp
}

// Close stops the reader and closes the devices. It waits for a read in progress.
func (r *Reader) Close() {
	r.closeOnce.Do(func() {
		close(r.stop)
		<-r.stopped
	})
	r.r.close()
}
