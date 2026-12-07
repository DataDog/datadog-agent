// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && nvml

package trainium

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// The Neuron driver (aws-neuronx-dkms) exposes one directory per device under
// /sys/class/neuron_device/neuron<N>, with the layout of driver 2.31 and later.
// Files are probed individually: Inferentia2 and Trainium (driver arch v2) have no
// health_status directory and no temperature file, and firmware-backed files can
// return ENODATA or EOPNOTSUPP.

var (
	deviceDirRegex = regexp.MustCompile(`^neuron[0-9]+$`)
	coreDirRegex   = regexp.MustCompile(`^neuron_core[0-9]+$`)
	serialRegex    = regexp.MustCompile(`^[0-9a-f]+$`)
)

// minDriverVersion is the first driver with the sysfs layout read here (2.31 moved
// the power and platform nodes), and with counters that keep accumulating across
// processes (2.30.2).
var minDriverVersion = [2]int{2, 31}

// eccCounter is one ECC counter file under stats/hardware.
type eccCounter struct {
	file      string
	location  string // location is the memory_location tag value
	corrected bool
}

// eccCounters are read from stats/hardware, which every driver arch has; the copies
// under health_status/ecc_counters only exist on Trainium2 and later.
var eccCounters = []eccCounter{
	{file: "mem_ecc_corrected", location: "device_memory", corrected: true},
	{file: "mem_ecc_uncorrected", location: "device_memory"},
	{file: "sram_ecc_corrected", location: "sram", corrected: true},
	{file: "sram_ecc_uncorrected", location: "sram"},
}

// memRepairableUncorrected counts the uncorrected device memory (HBM) errors that the
// hardware can repair. On Trainium2 and later, mem_ecc_uncorrected counts only the
// unrepairable ones (driver 2.32.6, v3/neuron_dhal_v3.c): the two are summed into the
// uncorrected device memory total. Earlier chips have the file, always reading 0.
const memRepairableUncorrected = "mem_ecc_repairable_uncorrected"

// eccValue is the value of one ECC counter.
type eccValue struct {
	eccCounter
	value uint64
}

// device holds what one read of a Neuron device's sysfs directory returned.
type device struct {
	index        int
	serial       string   // serial is the lowercase hex serial number, "" when it could not be read
	name         string   // name is the raw device name, such as "Trainium2"
	cores        int      // cores is the number of physical NeuronCores
	busyPS       []uint64 // busyPS is the busy time of each core, in picoseconds; nil if a core could not be read
	memUsed      uint64   // memUsed is the device memory in use summed over the cores, in bytes
	hasMemUsed   bool
	ecc          []eccValue
	temperatureC float64 // temperatureC is the hottest die, in degrees Celsius
	hasTemp      bool
	unreachable  bool // unreachable is set when health_status reports device_unreachable
}

// driverVersion returns the major and minor version of the loaded Neuron driver,
// from <sysRoot>/module/neuron/version such as "2.32.6.0".
func driverVersion(sysRoot string) ([2]int, string, error) {
	raw, err := readString(filepath.Join(sysRoot, "module", "neuron", "version"))
	if err != nil {
		return [2]int{}, "", err
	}
	parts := strings.SplitN(raw, ".", 3)
	if len(parts) < 2 {
		return [2]int{}, raw, fmt.Errorf("unexpected Neuron driver version %q", raw)
	}
	major, err1 := strconv.Atoi(parts[0])
	minor, err2 := strconv.Atoi(parts[1])
	if err1 != nil || err2 != nil {
		return [2]int{}, raw, fmt.Errorf("unexpected Neuron driver version %q", raw)
	}
	return [2]int{major, minor}, raw, nil
}

// supportedDriver reports whether a driver version has the sysfs layout read here.
func supportedDriver(v [2]int) bool {
	return v[0] > minDriverVersion[0] || (v[0] == minDriverVersion[0] && v[1] >= minDriverVersion[1])
}

// readDevices reads every Neuron device under <sysRoot>/class/neuron_device.
func readDevices(sysRoot string) ([]*device, error) {
	classDir := filepath.Join(sysRoot, "class", "neuron_device")
	entries, err := os.ReadDir(classDir)
	if err != nil {
		return nil, err
	}
	var devices []*device
	for _, entry := range entries {
		if !deviceDirRegex.MatchString(entry.Name()) {
			continue // neuron_soc, platform, efa and plain files
		}
		index, err := strconv.Atoi(strings.TrimPrefix(entry.Name(), "neuron"))
		if err != nil {
			continue
		}
		devices = append(devices, readDevice(filepath.Join(classDir, entry.Name()), index))
	}
	return devices, nil
}

// readDevice reads one device directory. Missing or unreadable files leave the
// corresponding value unset.
func readDevice(dir string, index int) *device {
	d := &device{index: index}
	if serial, err := readString(filepath.Join(dir, "info", "serial_number")); err == nil {
		// The serial reads as an empty line while the device resets.
		if serial = strings.ToLower(serial); serialRegex.MatchString(serial) {
			d.serial = serial
		}
	}
	d.name, _ = readString(filepath.Join(dir, "info", "architecture", "device_name"))

	if health, err := readString(filepath.Join(dir, "health_status", "unhealthy_components")); err == nil {
		d.unreachable = strings.Contains(health, "device_unreachable")
	}

	// Cores are read in index order, so that counters compare across runs core by core.
	var coreIndexes []int
	coreDirs, _ := os.ReadDir(dir)
	for _, entry := range coreDirs {
		if entry.IsDir() && coreDirRegex.MatchString(entry.Name()) {
			if i, err := strconv.Atoi(strings.TrimPrefix(entry.Name(), "neuron_core")); err == nil {
				coreIndexes = append(coreIndexes, i)
			}
		}
	}
	slices.Sort(coreIndexes)
	d.cores = len(coreIndexes)
	busyOK, memOK := true, true
	for _, i := range coreIndexes {
		core := filepath.Join(dir, "neuron_core"+strconv.Itoa(i), "stats")
		busy, err := readUint(filepath.Join(core, "application", "other_info", "nc_time_in_use", "total"))
		busyOK = busyOK && err == nil
		d.busyPS = append(d.busyPS, busy)
		used, err := readUint(filepath.Join(core, "memory_usage", "device_mem", "total"))
		memOK = memOK && err == nil
		d.memUsed += used
	}
	if !busyOK || d.cores == 0 {
		d.busyPS = nil
	}
	d.hasMemUsed = d.cores > 0 && memOK

	// Firmware-backed reads of an unreachable device return 0 and log a kernel
	// error each: skip them.
	if d.unreachable {
		return d
	}
	hardware := filepath.Join(dir, "stats", "hardware")
	repairable, repairableErr := readUint(filepath.Join(hardware, memRepairableUncorrected))
	for _, counter := range eccCounters {
		if v, err := readUint(filepath.Join(hardware, counter.file)); err == nil {
			if counter.location == "device_memory" && !counter.corrected && repairableErr == nil {
				v += repairable
			}
			d.ecc = append(d.ecc, eccValue{eccCounter: counter, value: v})
		}
	}
	if pct, err := readTemperaturePercent(filepath.Join(hardware, "temperature")); err == nil {
		d.temperatureC = temperatureCelsius(pct)
		d.hasTemp = true
	}
	return d
}

// readTemperaturePercent returns the hottest die of a temperature file, which has
// one line per die. Trainium2 and later only, with driver 2.32 or later.
func readTemperaturePercent(path string) (int, error) {
	raw, err := readString(path)
	if err != nil {
		return 0, err
	}
	hottest := -1
	for _, line := range strings.Fields(raw) {
		pct, err := strconv.Atoi(line)
		if err != nil || pct < 0 || pct > 100 {
			return 0, fmt.Errorf("unexpected temperature value %q", line)
		}
		hottest = max(hottest, pct)
	}
	if hottest < 0 {
		return 0, errors.New("empty temperature file")
	}
	return hottest, nil
}

// temperatureCelsius converts a driver temperature percent to degrees Celsius: the
// driver maps 0 to 50°C (or below) and 100 to 105°C (or above).
func temperatureCelsius(pct int) float64 {
	return 50 + float64(pct)*0.55
}

func readString(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(data)), nil
}

func readUint(path string) (uint64, error) {
	raw, err := readString(path)
	if err != nil {
		return 0, err
	}
	return strconv.ParseUint(raw, 10, 64)
}
