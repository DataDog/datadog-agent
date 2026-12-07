// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux

package modules

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/containerd/cgroups/v3"

	"github.com/DataDog/datadog-agent/pkg/config/env"
	"github.com/DataDog/datadog-agent/pkg/gpu/amd/sysfsroot"
	gpuconfig "github.com/DataDog/datadog-agent/pkg/gpu/config"
	gpu "github.com/DataDog/datadog-agent/pkg/gpu/probe"
	"github.com/DataDog/datadog-agent/pkg/gpu/trainium"
	"github.com/DataDog/datadog-agent/pkg/gpu/trainium/datastore"
	secutils "github.com/DataDog/datadog-agent/pkg/security/utils"
	secutilscgroup "github.com/DataDog/datadog-agent/pkg/security/utils/cgroup"
	"github.com/DataDog/datadog-agent/pkg/system-probe/api/module"
	sysconfigtypes "github.com/DataDog/datadog-agent/pkg/system-probe/config/types"
	"github.com/DataDog/datadog-agent/pkg/system-probe/utils"
	"github.com/DataDog/datadog-agent/pkg/util/kernel"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

func init() { registerModule(Neuron) }

// Neuron is the module serving the per-process counters of AWS Neuron devices
// (Trainium, Inferentia2) to the trainium check. Reading them needs root: the device
// nodes are opened read-write, and the open files of all processes are listed.
var Neuron = &module.Factory{
	Name: sysconfigtypes.NeuronModule,
	Fn: func(_ *sysconfigtypes.Config, _ module.FactoryDependencies) (module.Module, error) {
		return newNeuronModule(gpuconfig.New(), sysfsroot.DeviceSysFSRoot(), kernel.ProcFSRoot()), nil
	},
	NeedsEBPF: func() bool {
		return false
	},
}

var _ module.Module = &neuronModule{}

// maxNeuronRequestSize bounds the body of a /processes request: a host has at most 16
// Neuron devices.
const maxNeuronRequestSize = 64 << 10

// neuronModule serves the per-process counters of the Neuron devices of the host.
type neuronModule struct {
	reader      *datastore.Reader // reader is nil when the host has no Neuron device
	cancel      context.CancelFunc
	lastRequest atomic.Int64
}

func newNeuronModule(cfg *gpuconfig.Config, sysRoot, procRoot string) *neuronModule {
	ctx, cancel := context.WithCancel(context.Background())
	m := &neuronModule{cancel: cancel}
	if !trainium.HasDevices(sysRoot) {
		log.Debugf("No AWS Neuron device found under %s: the neuron module has nothing to serve", sysRoot)
		return m
	}
	hostRoot := neuronHostRoot()
	if cfg.ConfigureCgroupPerms {
		configureNeuronCgroupPermissions(ctx, defaultNeuronCgroupOps, hostRoot, procRoot, cfg.CgroupReapplyInterval, cfg.CgroupReapplyInfinitely)
	}
	m.reader = datastore.NewReader(datastore.DevRoots(hostRoot), procRoot, sysRoot)
	log.Infof("Serving per-process metrics of AWS Neuron devices: the Neuron devices used by processes are kept open while they are used")
	return m
}

// Register registers the endpoints of the module.
func (m *neuronModule) Register(httpMux *module.Router) error {
	httpMux.HandleFunc("POST /processes", utils.WithConcurrencyLimit(1, m.processesHandler))
	return nil
}

// processesHandler returns the raw cumulative counters of the processes using the
// requested devices. The caller computes the rates.
func (m *neuronModule) processesHandler(w http.ResponseWriter, req *http.Request) {
	if m.reader == nil {
		http.Error(w, "no AWS Neuron device on this host", http.StatusNotImplemented)
		return
	}
	var body datastore.ProcessesRequest
	if err := json.NewDecoder(io.LimitReader(req.Body, maxNeuronRequestSize)).Decode(&body); err != nil {
		http.Error(w, fmt.Sprintf("invalid request: %s", err), http.StatusBadRequest)
		return
	}
	m.lastRequest.Store(time.Now().Unix())
	utils.WriteAsJSON(req, w, m.reader.Processes(body), utils.CompactOutput)
}

// GetStats returns the stats of the module.
func (m *neuronModule) GetStats() map[string]interface{} {
	return map[string]interface{}{
		"neuron_devices": m.reader != nil,
		"last_request":   m.lastRequest.Load(),
	}
}

// Close closes the Neuron devices and stops re-applying the cgroup permissions.
func (m *neuronModule) Close() {
	m.cancel()
	if m.reader != nil {
		m.reader.Close()
	}
}

// neuronHostRoot returns where the host root filesystem is mounted, as the GPU module
// finds it.
func neuronHostRoot() string {
	if root := os.Getenv("HOST_ROOT"); root != "" {
		return root
	}
	if env.IsContainerized() {
		return "/host"
	}
	return "/"
}

// neuronSystemdDeviceAllow allows the Neuron character devices in a systemd unit, with
// the permissions of the cgroup v1 line (read, write and mknod, as for the NVIDIA
// devices). The driver's major number is dynamic: systemd resolves char-neuron from
// /proc/devices.
const neuronSystemdDeviceAllow = "DeviceAllow=char-neuron rwm"

// neuronDropIn is the systemd drop-in that allows the Neuron devices, next to the
// 50-DeviceAllow.conf that the container runtime writes and that the GPU module edits
// for NVIDIA devices. Drop-ins apply in the lexical order of their names, so this one
// applies after 50-DeviceAllow.conf: a "DeviceAllow=" reset there does not drop it.
const (
	neuronDropIn        = "60-neuron-DeviceAllow.conf"
	neuronDropInContent = "[Scope]\n" + neuronSystemdDeviceAllow + "\n"
)

// errNoNeuronMajor is returned when /proc/devices has no Neuron character device: the
// Neuron driver is not loaded yet.
var errNoNeuronMajor = errors.New("no neuron character device")

// errNoSystemdUnit is returned when a cgroup has no transient systemd unit, such as a
// container of a runtime that manages cgroups without systemd.
var errNoSystemdUnit = errors.New("no transient systemd unit")

// neuronCgroupOps are the cgroup operations of configureNeuronCgroupPermissions,
// replaced in tests.
type neuronCgroupOps struct {
	mode          func() cgroups.CGMode
	cgroupPath    func(hostRoot string) (string, error)   // cgroupPath returns the cgroup of system-probe, as seen from the host
	devicesCgroup func() (string, error)                  // devicesCgroup returns the cgroup v1 of system-probe in the devices hierarchy
	detach        func(hostRoot, cgroupPath string) error // detach detaches the device programs of a cgroup v2
}

var defaultNeuronCgroupOps = neuronCgroupOps{
	mode: cgroups.Mode,
	cgroupPath: func(hostRoot string) (string, error) {
		return gpu.CgroupPathForProcess(gpu.SelfHostPID(), hostRoot)
	},
	devicesCgroup: func() (string, error) {
		pid := gpu.SelfHostPID()
		groups, err := secutils.GetProcControlGroups(pid, pid)
		if err != nil {
			return "", err
		}
		return devicesControllerPath(groups)
	},
	detach: gpu.DetachDeviceCgroupPrograms,
}

// devicesControllerPath returns the cgroup of the devices controller among the cgroups
// of a process. In cgroup v1, each hierarchy can place the process in a different cgroup.
func devicesControllerPath(groups []secutilscgroup.ControlGroup) (string, error) {
	for _, g := range groups {
		if slices.Contains(g.Controllers, "devices") {
			return g.Path, nil
		}
	}
	return "", errors.New("no devices controller in the cgroups of system-probe")
}

// configureNeuronCgroupPermissions allows the cgroup of system-probe to open the Neuron
// character devices, which a container runtime does not allow unless the container is
// privileged or was given the devices. Like the NVIDIA permissions of the GPU module, it
// is re-applied every reapplyInterval (once, or until ctx is done when
// reapplyInfinitely), as systemd can rewrite the device permissions of a cgroup. On
// cgroup v1, it is also re-applied until the Neuron driver is loaded, which can happen
// after system-probe starts: the devices.allow line needs the driver's major number.
// Each kind of failure is logged as a warning once, until it succeeds again.
func configureNeuronCgroupPermissions(ctx context.Context, ops neuronCgroupOps, hostRoot, procRoot string, reapplyInterval time.Duration, reapplyInfinitely bool) {
	warned := map[string]bool{}
	// apply configures the permissions, and reports whether the Neuron driver is still
	// missing for the cgroup v1 step.
	apply := func() bool {
		results := ops.configure(hostRoot, procRoot)
		for step, err := range results {
			switch {
			case err == nil:
				delete(warned, step)
			case warned[step]:
				log.Debugf("Failed to allow the Neuron devices for system-probe (%s): %v", step, err)
			default:
				warned[step] = true
				log.Warnf("Failed to allow the Neuron devices for system-probe (%s): %v. Per-process metrics of Neuron devices might not be collected", step, err)
			}
		}
		return errors.Is(results["cgroup v1"], errNoNeuronMajor)
	}
	driverMissing := apply()
	if reapplyInterval <= 0 {
		return
	}
	go func() {
		ticker := time.NewTicker(reapplyInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				driverMissing = apply()
				if !reapplyInfinitely && !driverMissing {
					return
				}
			}
		}
	}()
}

// configure allows the Neuron character devices for the cgroup of system-probe, and
// returns the result of each step:
//   - "systemd": in its transient systemd unit, if any, so that a systemd reload keeps
//     them allowed;
//   - "cgroup v1": in the devices.allow file of the cgroup;
//   - "cgroup v2": there is no devices.allow file, the runtime attaches BPF device
//     programs to the cgroup instead. They are detached, which allows every device, as
//     the GPU module does for NVIDIA devices. It is done here too: the GPU module skips
//     it when the cgroup has no systemd unit (cgroupfs driver), and is a stub in builds
//     without NVML.
//
// On cgroup v1, each hierarchy can place system-probe in another cgroup: the devices
// hierarchy gives both the systemd unit and the devices.allow file.
func (o neuronCgroupOps) configure(hostRoot, procRoot string) map[string]error {
	unified := o.mode() == cgroups.Unified
	var cgroupPath string
	var err error
	if unified {
		cgroupPath, err = o.cgroupPath(hostRoot)
	} else {
		cgroupPath, err = o.devicesCgroup()
	}
	if err != nil {
		return map[string]error{"cgroup": fmt.Errorf("cannot get the system-probe cgroup: %w", err)}
	}
	results := map[string]error{"cgroup": nil}
	err = allowNeuronInSystemdUnit(hostRoot, filepath.Base(cgroupPath))
	if errors.Is(err, errNoSystemdUnit) {
		log.Debugf("Not allowing the Neuron devices in systemd for cgroup %s: %v", cgroupPath, err)
		err = nil
	}
	results["systemd"] = err
	if unified {
		if err := o.detach(hostRoot, cgroupPath); err != nil {
			results["cgroup v2"] = fmt.Errorf("cannot detach the device programs of cgroup %s: %w", cgroupPath, err)
		} else {
			results["cgroup v2"] = nil
		}
		return results
	}
	major, err := neuronDeviceMajor(filepath.Join(procRoot, "devices"))
	if err == nil {
		// The line written ("c <major>:* rwm") also allows mknod, as the GPU module
		// writes it for the NVIDIA devices of the same cgroup.
		err = gpu.ConfigureCgroupV1DeviceAllow(hostRoot, cgroupPath, major)
	}
	results["cgroup v1"] = err
	return results
}

// neuronDeviceMajor returns the major number of the Neuron character devices, which the
// driver gets dynamically, from /proc/devices.
func neuronDeviceMajor(procDevices string) (int, error) {
	f, err := os.Open(procDevices)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	inCharacter := false
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		switch {
		case strings.HasSuffix(line, "devices:"):
			inCharacter = line == "Character devices:"
		case inCharacter:
			fields := strings.Fields(line)
			if len(fields) == 2 && fields[1] == "neuron" {
				return strconv.Atoi(fields[0])
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return 0, err
	}
	return 0, fmt.Errorf("%w in %s: is the Neuron driver loaded?", errNoNeuronMajor, procDevices)
}

// allowNeuronInSystemdUnit allows the Neuron devices in the transient systemd unit of a
// cgroup (unit is the last element of the cgroup path, such as
// cri-containerd-<id>.scope): with a drop-in of its own when the unit has a drop-in
// directory, so that it never rewrites the 50-DeviceAllow.conf that the GPU module also
// edits, or else in the unit file. Files are only written when they change, and are
// replaced atomically.
func allowNeuronInSystemdUnit(hostRoot, unit string) error {
	transient := filepath.Join(hostRoot, "run/systemd/transient")
	unit = filepath.Base(filepath.Clean("/" + unit))
	if unit == "/" {
		return fmt.Errorf("%w: no unit name", errNoSystemdUnit)
	}
	if info, err := os.Stat(filepath.Join(transient, unit+".d")); err == nil && info.IsDir() {
		return writeFileIfChanged(filepath.Join(transient, unit+".d", neuronDropIn), neuronDropInContent)
	}
	path := filepath.Join(transient, unit)
	if info, err := os.Stat(path); err != nil || !info.Mode().IsRegular() {
		return fmt.Errorf("%w for %s under %s", errNoSystemdUnit, unit, transient)
	}
	content, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	updated, changed, err := addDeviceAllow(string(content), neuronSystemdDeviceAllow)
	if err != nil {
		return fmt.Errorf("cannot allow the Neuron devices in %s: %w", path, err)
	}
	if !changed {
		return nil
	}
	return writeFileIfChanged(path, updated)
}

// writeFileIfChanged replaces a file with content, through a temporary file renamed
// over it, unless it already has that content. The temporary file's name does not end
// with .conf, so that systemd never reads it as a drop-in.
func writeFileIfChanged(path, content string) error {
	if current, err := os.ReadFile(path); err == nil && string(current) == content {
		return nil
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) // a no-op once renamed
	if _, err := tmp.WriteString(content); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o644); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// addDeviceAllow adds a DeviceAllow line at the end of the last [Scope] section of a
// systemd unit, unless the section already has it after its last reset (an empty
// "DeviceAllow=").
func addDeviceAllow(content, line string) (string, bool, error) {
	lines := strings.Split(content, "\n")
	section := -1
	for i, l := range lines {
		if strings.TrimSpace(l) == "[Scope]" {
			section = i
		}
	}
	if section < 0 {
		return "", false, errors.New("no [Scope] section")
	}
	end := len(lines)
	for i := section + 1; i < len(lines); i++ {
		if strings.HasPrefix(strings.TrimSpace(lines[i]), "[") {
			end = i
			break
		}
	}
	present := false
	for _, l := range lines[section+1 : end] {
		switch normalizeUnitLine(l) {
		case "DeviceAllow=":
			present = false
		case line:
			present = true
		}
	}
	if present {
		return content, false, nil
	}
	insert := end
	for insert > section+1 && strings.TrimSpace(lines[insert-1]) == "" {
		insert--
	}
	return strings.Join(slices.Insert(lines, insert, line), "\n"), true, nil
}

// normalizeUnitLine trims a systemd unit line and the whitespace around its "=" and
// between its values: "DeviceAllow = char-neuron  rwm" is "DeviceAllow=char-neuron rwm".
func normalizeUnitLine(line string) string {
	key, value, found := strings.Cut(strings.TrimSpace(line), "=")
	if !found {
		return strings.TrimSpace(line)
	}
	return strings.TrimSpace(key) + "=" + strings.Join(strings.Fields(value), " ")
}
