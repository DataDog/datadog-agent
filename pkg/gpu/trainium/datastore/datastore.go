// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux

// Package datastore reads the per-process counters that the AWS Neuron driver keeps for
// each process using a Neuron device (Trainium, Inferentia2), as neuron-monitor does.
// Reading them needs root: system-probe serves them to the trainium check.
package datastore

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"

	"github.com/DataDog/datadog-agent/pkg/gpu/trainium"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

// The Neuron driver keeps a 128 KiB datastore per process and device, which the Neuron
// runtime fills with per-NeuronCore counters and that monitoring tools map read-only
// (neuron-monitor does the same). The layout below is the one of the driver's
// share/neuron_driver_shared.h (aws-neuron-driver 2.32): a header, device counters,
// the base counters of NeuronCores 0-3, and a section for NeuronCores 4-15.
const (
	// ioctlAcquireDatastore is NEURON_IOCTL_ACQUIRE_NEURON_DS: _IOR('N', 71, pointer).
	ioctlAcquireDatastore = 0x80084e47

	dsSignature        = "nds\x00"
	dsCoreCounters     = 256 // NDS_NEURONCORE_COUNTERS_START
	dsCoreCounterCount = 31  // NDS_NC_COUNTER_COUNT
	dsBaseCores        = 4   // NDS_MAX_NEURONCORE_COUNT
	dsExtCoreData      = 57984
	dsExtCoreStride    = 96 // NDS_EXT_NEURONCORE_NC_DATA_COUNT
	dsMaxCores         = 16

	ncTimeInUse = 0  // picoseconds
	ncMemFirst  = 22 // code, tensors, constants, scratchpad, misc device memory, in bytes
	ncMemLast   = 26

	// openRetryDelay is how long a device that could not be opened is left alone.
	openRetryDelay = 5 * time.Minute
	// idleCloseDelay is how long a device stays open at least with no process using it:
	// while it is open, the driver's reset file does nothing and its cleanup after the
	// last workload is delayed.
	idleCloseDelay = 5 * time.Minute
	// idleIntervals is how many collection intervals of the caller a device stays open
	// with no read, when that is longer than idleCloseDelay: a device opened by a read
	// only has counters at the next read, which must find it still open.
	idleIntervals = 3
	// maxCollectionInterval bounds the collection interval of a request.
	maxCollectionInterval = 24 * time.Hour
)

// errNoDatastore is returned when a process has no datastore to read on a device: it
// opened the device without running a model, its runtime did not fill the datastore
// yet, or the datastore was reset while it was read. It is not logged.
var errNoDatastore = errors.New("no datastore")

// errUnsigned is the errNoDatastore of a datastore without the runtime's signature. It
// is logged once per device at debug level.
var errUnsigned = fmt.Errorf("%w: datastore not initialized by the runtime", errNoDatastore)

// datastoreError is a failure to read a datastore other than errNoDatastore, such as a
// datastore format this reader does not decode or an ioctl the driver refused. It is
// logged once per device and kind.
type datastoreError struct {
	kind string // kind is "ioctl", "mmap", "version" or "layout"
	err  error
}

func (e *datastoreError) Error() string { return e.err.Error() }
func (e *datastoreError) Unwrap() error { return e.err }

// pendingOpens are the devices with an open in progress, across all the readers. An
// open waits in the driver while the device resets, and a blocked open(2) can't be
// cancelled: a reader that is closed and created again must not stack another open of
// the same device on it.
var pendingOpens sync.Map // host device index → struct{}

// verifiedDatastoreVersions are the datastore format versions (written by the Neuron
// runtime in the header) whose layout was checked on hardware: Neuron runtime 2.36 on
// Inferentia2 and Trainium2. Datastores of other versions are not decoded.
var verifiedDatastoreVersions = map[uint32]bool{100000: true}

// datastoreInfo is struct neuron_ioctl_neuron_ds_info.
type datastoreInfo struct {
	pid        int32
	_          [4]byte
	mmapOffset uint64
	size       uint32
	_          [4]byte
}

// supportedVersions returns the datastore versions decoded, such as "100000".
func supportedVersions() string {
	versions := make([]string, 0, len(verifiedDatastoreVersions))
	for v := range verifiedDatastoreVersions {
		versions = append(versions, strconv.FormatUint(uint64(v), 10))
	}
	slices.Sort(versions)
	return strings.Join(versions, ", ")
}

// processCounters holds the counters a process reported for one device.
type processCounters struct {
	busyPS    []uint64 // busyPS is the busy time of each core of the device, in picoseconds
	deviceMem uint64   // deviceMem is the device memory in use, in bytes
}

// decodeDatastore reads the counters of the first cores NeuronCores of a datastore.
func decodeDatastore(ds []byte, cores int) (processCounters, error) {
	if len(ds) < dsExtCoreData+(dsMaxCores-dsBaseCores)*dsExtCoreStride*8 {
		return processCounters{}, &datastoreError{kind: "layout", err: fmt.Errorf("datastore too small: %d bytes", len(ds))}
	}
	if string(ds[:4]) != dsSignature {
		return processCounters{}, errUnsigned
	}
	if version := binary.LittleEndian.Uint32(ds[4:8]); !verifiedDatastoreVersions[version] {
		return processCounters{}, &datastoreError{kind: "version", err: fmt.Errorf("unsupported datastore version %d, written by the Neuron runtime: the Agent decodes version %s", version, supportedVersions())}
	}
	if cores <= 0 || cores > dsMaxCores {
		return processCounters{}, &datastoreError{kind: "layout", err: fmt.Errorf("unsupported core count %d", cores)}
	}
	u64 := func(offset int) uint64 { return binary.LittleEndian.Uint64(ds[offset : offset+8]) }
	coreCounter := func(core, counter int) uint64 {
		if core < dsBaseCores {
			return u64(dsCoreCounters + (core*dsCoreCounterCount+counter)*8)
		}
		return u64(dsExtCoreData + ((core-dsBaseCores)*dsExtCoreStride+counter)*8)
	}
	c := processCounters{busyPS: make([]uint64, cores)}
	for core := 0; core < cores; core++ {
		c.busyPS[core] = coreCounter(core, ncTimeInUse)
		for counter := ncMemFirst; counter <= ncMemLast; counter++ {
			c.deviceMem += coreCounter(core, counter)
		}
	}
	return c, nil
}

// processReader reads the datastores of the processes that use Neuron devices. It
// keeps one read-write handle per device open while processes use it, as
// neuron-monitor does: each open takes a process slot of the device and logs a
// kernel message, and the driver clears the datastores when its last handle closes.
type processReader struct {
	devRoots []string // devRoots hold the device nodes, such as /dev, in the order they are searched
	procRoot string   // procRoot is the host procfs, to find the processes using devices
	sysRoot  string   // sysRoot is the host sysfs, to find the device numbers
	selfPID  int      // selfPID is the PID of this process in procRoot, which is skipped

	mu         sync.Mutex
	handles    map[int]*os.File // handles are the open devices, by host device index; nil once closed
	opening    map[int]bool
	failedAt   map[int]time.Time
	lastUsed   map[int]time.Time     // lastUsed is when a process last used each open device
	warnedOpen map[int]bool          // warnedOpen records the devices already logged as not openable
	warnedRead map[readErrorKey]bool // warnedRead records the datastore read failures already logged
	warnedFds  bool                  // warnedFds records that unreadable /proc fds were logged
	interval   time.Duration         // interval is the longest collection interval of the recent requests
	intervalAt time.Time             // intervalAt is when a request last had interval
	onOpenDone func(index int)       // onOpenDone is called when a background open ends, for tests
	onScan     func()                // onScan is called when /proc is scanned, for tests
}

// readErrorKey identifies a kind of datastore read failure on a device.
type readErrorKey struct {
	index int
	kind  string
}

func newProcessReader(devRoots []string, procRoot, sysRoot string) *processReader {
	return &processReader{
		devRoots: devRoots, procRoot: procRoot, sysRoot: sysRoot, selfPID: selfPID(procRoot),
		handles: map[int]*os.File{}, opening: map[int]bool{}, failedAt: map[int]time.Time{},
		lastUsed: map[int]time.Time{}, warnedOpen: map[int]bool{}, warnedRead: map[readErrorKey]bool{},
	}
}

// selfPID returns the PID of this process as procRoot numbers it: procRoot can be the
// procfs of the host PID namespace, mounted in a container that has its own.
func selfPID(procRoot string) int {
	if target, err := os.Readlink(filepath.Join(procRoot, "self")); err == nil {
		if pid, err := strconv.Atoi(target); err == nil && pid > 0 {
			return pid
		}
	}
	return os.Getpid()
}

// deviceNumbers returns the character device number of each Neuron device, by host
// device index, from the sysfs dev files such as "237:3".
func (r *processReader) deviceNumbers() map[uint64]int {
	numbers := map[uint64]int{}
	classDir := filepath.Join(r.sysRoot, "class", "neuron_device")
	entries, err := os.ReadDir(classDir)
	if err != nil {
		return numbers
	}
	for _, entry := range entries {
		index, ok := trainium.DeviceIndex(entry.Name())
		if !ok {
			continue
		}
		raw, err := trainium.ReadString(filepath.Join(classDir, entry.Name(), "dev"))
		if err != nil {
			continue
		}
		majorStr, minorStr, _ := strings.Cut(raw, ":")
		major, err1 := strconv.ParseUint(majorStr, 10, 32)
		minor, err2 := strconv.ParseUint(minorStr, 10, 32)
		if err1 == nil && err2 == nil {
			numbers[unix.Mkdev(uint32(major), uint32(minor))] = index
		}
	}
	return numbers
}

// devicePIDs returns the processes that have a Neuron device open, by host device
// index. Processes are matched by the device number of their open files, not by path,
// as containers see renumbered device nodes. Only files that look like Neuron device
// nodes (a neuron* file in a dev directory: /dev/neuron0, or /host/dev/neuron3 for a
// process chrooted into a mount of the host) are stat'ed, so that a file on a hung
// network mount does not block the check.
func (r *processReader) devicePIDs() map[int][]trainium.ProcID {
	if r.onScan != nil {
		r.onScan()
	}
	numbers := r.deviceNumbers()
	if len(numbers) == 0 {
		return nil
	}
	entries, err := os.ReadDir(r.procRoot)
	if err != nil {
		return nil
	}
	byDevice := map[int][]trainium.ProcID{}
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid == r.selfPID {
			continue
		}
		fdDir := filepath.Join(r.procRoot, entry.Name(), "fd")
		fds, err := os.ReadDir(fdDir)
		if err != nil {
			if errors.Is(err, os.ErrPermission) && !r.warnedFds {
				r.warnedFds = true
				log.Warnf("Cannot list the open files of other processes (%s): per-process metrics of Neuron devices need system-probe to run as root, with the host PID namespace in a container", err)
			}
			continue // exited, or not readable without root
		}
		seen := map[int]bool{}
		for _, fd := range fds {
			fdPath := filepath.Join(fdDir, fd.Name())
			if target, err := os.Readlink(fdPath); err != nil || !looksLikeNeuronNode(target) {
				continue
			}
			var st unix.Stat_t
			if unix.Stat(fdPath, &st) != nil || st.Mode&unix.S_IFMT != unix.S_IFCHR {
				continue
			}
			index, ok := numbers[uint64(st.Rdev)]
			if ok && !seen[index] {
				seen[index] = true
				byDevice[index] = append(byDevice[index], trainium.ProcID{PID: pid, Start: r.startTime(entry.Name())})
			}
		}
	}
	return byDevice
}

// looksLikeNeuronNode reports whether an open file's path can be a Neuron device node.
func looksLikeNeuronNode(path string) bool {
	return strings.HasPrefix(filepath.Base(path), "neuron") && strings.Contains(path, "/dev/")
}

// startTime returns the start time of a process, field 22 of /proc/<pid>/stat, or 0.
func (r *processReader) startTime(pid string) uint64 {
	raw, err := trainium.ReadString(filepath.Join(r.procRoot, pid, "stat"))
	if err != nil {
		return 0
	}
	// The command name, field 2, is in parentheses and can contain spaces.
	if i := strings.LastIndexByte(raw, ')'); i >= 0 {
		raw = raw[i+1:]
	}
	fields := strings.Fields(raw) // fields[0] is field 3
	if len(fields) < 20 {
		return 0
	}
	start, _ := strconv.ParseUint(fields[19], 10, 64)
	return start
}

// readProcesses returns the counters of the processes that have a datastore on a device.
// The device handle is used under the lock, so that close never closes it during a read.
func (r *processReader) readProcesses(index int, procs []trainium.ProcID, cores int) map[trainium.ProcID]processCounters {
	r.mu.Lock()
	defer r.mu.Unlock()
	f := r.handleLocked(index)
	if f == nil {
		return nil
	}
	r.lastUsed[index] = time.Now()
	out := map[trainium.ProcID]processCounters{}
	for _, p := range procs {
		counters, err := readDatastore(f, p.PID, cores)
		if err != nil {
			r.logReadErrorLocked(index, p.PID, err)
			continue
		}
		out[p] = counters
	}
	return out
}

// logReadErrorLocked logs a failure to read the datastore of a process: as a warning
// the first time a device has this kind of failure, at debug level afterwards. An
// unsupported datastore version is logged once for all the devices: the runtime of the
// host writes it. A process without a datastore is not logged: it opened the device
// without running a model, which is common (neuron-ls, a runtime starting). A datastore
// without the runtime's signature is logged once per device, at debug level.
func (r *processReader) logReadErrorLocked(index, pid int, err error) {
	if errors.Is(err, errUnsigned) {
		if key := (readErrorKey{index: index, kind: "unsigned"}); !r.warnedRead[key] {
			r.warnedRead[key] = true
			log.Debugf("The datastore of pid %d on Neuron device %d is not initialized by the Neuron runtime: its per-process metrics are not reported until it is", pid, index)
		}
		return
	}
	if errors.Is(err, errNoDatastore) {
		return
	}
	kind := "other"
	var dsErr *datastoreError
	if errors.As(err, &dsErr) {
		kind = dsErr.kind
	}
	key := readErrorKey{index: index, kind: kind}
	if kind == "version" {
		key.index = -1 // host-wide
	}
	if r.warnedRead[key] {
		log.Debugf("Cannot read the per-process counters of pid %d on Neuron device %d: %s", pid, index, err)
		return
	}
	r.warnedRead[key] = true
	log.Warnf("Cannot read the per-process counters of pid %d on Neuron device %d, its per-process metrics are not reported (further failures of this kind are logged at debug level): %s", pid, index, err)
}

// noteInterval records the collection interval of a request, which keeps the devices
// open longer than idleCloseDelay when it is long.
func (r *processReader) noteInterval(interval time.Duration) {
	if interval <= 0 {
		return
	}
	interval = min(interval, maxCollectionInterval)
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	// A shorter interval only replaces the longest one when that one is no longer
	// recent: then no request with it came for the time it keeps a device open.
	if interval >= r.interval || now.Sub(r.intervalAt) >= idleIntervals*r.interval {
		r.interval, r.intervalAt = interval, now
	}
}

// idleDelayLocked returns how long a device stays open with no read and no process
// using it: idleCloseDelay, or idleIntervals times the longest recent collection
// interval when that is longer.
func (r *processReader) idleDelayLocked(now time.Time) time.Duration {
	if keep := idleIntervals * r.interval; keep > idleCloseDelay && now.Sub(r.intervalAt) < keep {
		return keep
	}
	return idleCloseDelay
}

// handleLocked returns the open handle of a device, or starts opening it in the
// background: an open waits while the device resets, so it never runs on the request
// goroutine. A device that could not be opened is retried after openRetryDelay.
func (r *processReader) handleLocked(index int) *os.File {
	if r.handles == nil {
		return nil
	}
	if f, ok := r.handles[index]; ok {
		return f
	}
	if r.opening[index] || time.Since(r.failedAt[index]) < openRetryDelay {
		return nil
	}
	if _, pending := pendingOpens.LoadOrStore(index, struct{}{}); pending {
		return nil // still opening from a previous reader
	}
	r.opening[index] = true
	go r.open(index)
	return nil
}

func (r *processReader) open(index int) {
	f, err := r.openDevice(index)
	pendingOpens.Delete(index)
	r.mu.Lock()
	defer func() {
		r.mu.Unlock()
		if r.onOpenDone != nil {
			r.onOpenDone(index)
		}
	}()
	delete(r.opening, index)
	if err != nil {
		r.failedAt[index] = time.Now()
		if !r.warnedOpen[index] {
			r.warnedOpen[index] = true
			log.Warnf("Not collecting per-process metrics of Neuron device %d, retrying every %s: %s", index, openRetryDelay, err)
		}
		return
	}
	if r.handles == nil { // the reader was closed meanwhile: release the device at once
		f.Close()
		return
	}
	r.handles[index] = f
	r.lastUsed[index] = time.Now() // not idle before the read that asked for it
}

// openDevice opens the device node of a Neuron device, found by its device number
// under each device root in turn: in a container, device nodes can be renumbered, or
// only be found in a mount of the host root (opening a device node does not need its
// mount to be writable).
func (r *processReader) openDevice(index int) (*os.File, error) {
	var number uint64
	found := false
	for n, i := range r.deviceNumbers() {
		if i == index {
			number, found = n, true
		}
	}
	if !found {
		return nil, fmt.Errorf("no device number for Neuron device %d", index)
	}
	for _, root := range r.devRoots {
		if path := findDeviceNode(root, index, number); path != "" {
			return os.OpenFile(path, os.O_RDWR, 0)
		}
	}
	return nil, fmt.Errorf("no device node under %s for Neuron device %d", strings.Join(r.devRoots, " or "), index)
}

// findDeviceNode returns the path of the character device with a device number under
// devRoot, or "": neuron<index> first, then any neuron* node.
func findDeviceNode(devRoot string, index int, number uint64) string {
	isDevice := func(path string) bool {
		var st unix.Stat_t
		return unix.Stat(path, &st) == nil && st.Mode&unix.S_IFMT == unix.S_IFCHR && uint64(st.Rdev) == number
	}
	if path := filepath.Join(devRoot, "neuron"+strconv.Itoa(index)); isDevice(path) {
		return path
	}
	entries, _ := os.ReadDir(devRoot)
	for _, entry := range entries {
		if candidate := filepath.Join(devRoot, entry.Name()); strings.HasPrefix(entry.Name(), "neuron") && isDevice(candidate) {
			return candidate
		}
	}
	return ""
}

// readDatastore returns the counters of a process on an open device.
func readDatastore(f *os.File, pid int, cores int) (processCounters, error) {
	if pid <= 0 {
		// pid 0 would make the driver create a datastore for the reading process.
		return processCounters{}, errors.New("invalid pid")
	}
	info := datastoreInfo{pid: int32(pid)}
	if _, _, errno := unix.Syscall(unix.SYS_IOCTL, f.Fd(), ioctlAcquireDatastore, uintptr(unsafe.Pointer(&info))); errno != 0 {
		return processCounters{}, acquireError(errno)
	}
	ds, err := unix.Mmap(int(f.Fd()), int64(info.mmapOffset), int(info.size), unix.PROT_READ, unix.MAP_SHARED)
	if err != nil {
		return processCounters{}, &datastoreError{kind: "mmap", err: fmt.Errorf("cannot map the datastore: %w", err)}
	}
	defer func() { _ = unix.Munmap(ds) }()
	counters, err := decodeDatastore(ds, cores)
	if err != nil {
		return counters, err
	}
	// The driver hands an exited process's datastore to the next one: a datastore still
	// signed after the read was not reset meanwhile.
	if string(ds[:4]) != dsSignature {
		return processCounters{}, fmt.Errorf("%w: datastore reset while reading", errNoDatastore)
	}
	return counters, nil
}

// acquireError returns the error of a failed NEURON_IOCTL_ACQUIRE_NEURON_DS. The driver
// returns ENOENT when the process has no datastore on the device (driver 2.32.6,
// neuron_ds_acquire_existing_pid).
func acquireError(errno unix.Errno) error {
	if errno == unix.ENOENT {
		return fmt.Errorf("%w: %w", errNoDatastore, errno)
	}
	return &datastoreError{kind: "ioctl", err: fmt.Errorf("NEURON_IOCTL_ACQUIRE_NEURON_DS failed: %w", errno)}
}

// closeIdle closes the devices that were neither read nor used by a process (active)
// for the idle delay (see idleDelayLocked).
func (r *processReader) closeIdle(active map[int]bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	delay := r.idleDelayLocked(now)
	for index, f := range r.handles {
		if active[index] {
			r.lastUsed[index] = now
			continue
		}
		if now.Sub(r.lastUsed[index]) >= delay {
			f.Close()
			delete(r.handles, index)
			delete(r.lastUsed, index)
		}
	}
}

// close closes the device handles. It waits for a read in progress.
func (r *processReader) close() {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, f := range r.handles {
		f.Close()
	}
	r.handles = nil
}
