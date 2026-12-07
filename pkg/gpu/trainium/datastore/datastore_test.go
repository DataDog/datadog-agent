// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && test

package datastore

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/DataDog/datadog-agent/pkg/gpu/trainium"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

// loadDatastore rebuilds a datastore from a dump of its non-zero 64-bit words, one per
// line: "raw off=<byte offset> (0x<hex offset>) val=<value>".
// testdata/datastore_trn2_lnc2.txt was captured on a trn2.48xlarge instance (Trainium2,
// Neuron driver 2.32.6.0, Neuron runtime 2.36), from a process running a bf16 matmul on
// one logical core (physical cores 6 and 7, with the default logical core size 2) of
// neuron0. A small C program, built against the driver's installed dkms headers and run
// as root on the host, opened /dev/neuron0 read-write, acquired the process's datastore
// with NEURON_IOCTL_ACQUIRE_NEURON_DS, mapped its 128 KiB read-only, and printed every
// non-zero 64-bit word in that format, as this package reads it.
func loadDatastore(t *testing.T, path string) []byte {
	f, err := os.Open(path)
	require.NoError(t, err)
	defer f.Close()
	ds := make([]byte, 128<<10)
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		require.GreaterOrEqual(t, len(fields), 4, scanner.Text())
		offset, err := strconv.Atoi(strings.TrimPrefix(fields[1], "off="))
		require.NoError(t, err)
		value, err := strconv.ParseUint(strings.TrimPrefix(fields[3], "val="), 10, 64)
		require.NoError(t, err)
		binary.LittleEndian.PutUint64(ds[offset:], value)
	}
	require.NoError(t, scanner.Err())
	return ds
}

// writeDev writes the sysfs dev file of a Neuron device, such as "237:3".
func writeDev(t *testing.T, sysRoot string, index int, dev string) {
	t.Helper()
	dir := filepath.Join(sysRoot, "class", "neuron_device", "neuron"+strconv.Itoa(index))
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "dev"), []byte(dev+"\n"), 0o644))
}

func TestDecodeDatastore(t *testing.T) {
	ds := loadDatastore(t, "testdata/datastore_trn2_lnc2.txt")
	c, err := decodeDatastore(ds, 8)
	require.NoError(t, err)
	// The busy time of cores 6 and 7, from the extended NeuronCore section.
	assert.Equal(t, []uint64{0, 0, 0, 0, 0, 0, 131312983181511, 131260566878024}, c.busyPS)
	// Code, tensors, constants, scratchpad and misc device memory of both cores.
	assert.Equal(t, uint64(2768704+304087040+65536+67108864+877664+2734144+65536+877664), c.deviceMem)

	// Counting only the first 4 cores misses cores 6 and 7.
	c, err = decodeDatastore(ds, 4)
	require.NoError(t, err)
	assert.Equal(t, []uint64{0, 0, 0, 0}, c.busyPS)
}

func TestDecodeDatastoreRejects(t *testing.T) {
	ds := loadDatastore(t, "testdata/datastore_trn2_lnc2.txt")
	_, err := decodeDatastore(ds[:1024], 8)
	assert.Error(t, err, "too small")
	_, err = decodeDatastore(ds, 17)
	assert.Error(t, err, "more cores than the layout has")
	unsigned := append([]byte(nil), ds...)
	copy(unsigned, "\x00\x00\x00\x00")
	_, err = decodeDatastore(unsigned, 8)
	assert.Error(t, err, "not initialized by the runtime")
	unknownVersion := append([]byte(nil), ds...)
	binary.LittleEndian.PutUint32(unknownVersion[4:], 100001)
	_, err = decodeDatastore(unknownVersion, 8)
	assert.ErrorContains(t, err, "unsupported datastore version", "a layout not verified on hardware")
}

func TestProcessReaderRetriesFailedOpenLater(t *testing.T) {
	sysRoot := t.TempDir()
	writeDev(t, sysRoot, 0, "237:0")
	r := newProcessReader([]string{t.TempDir(), t.TempDir()}, t.TempDir(), sysRoot) // no device node in the dev roots
	done := make(chan int, 1)
	r.onOpenDone = func(index int) { done <- index }
	assert.Nil(t, r.readProcesses(0, []trainium.ProcID{{PID: 1}}, 8), "the open starts in the background")
	assert.Equal(t, 0, <-done)
	r.mu.Lock()
	assert.False(t, r.failedAt[0].IsZero(), "the failed open is recorded")
	r.mu.Unlock()
	_, pending := pendingOpens.Load(0)
	assert.False(t, pending, "no open left pending")
	assert.Nil(t, r.readProcesses(0, []trainium.ProcID{{PID: 1}}, 8))
	r.mu.Lock()
	assert.False(t, r.opening[0], "no new open before openRetryDelay")
	r.mu.Unlock()
	r.close()
	r.close() // idempotent
	assert.Nil(t, r.readProcesses(0, []trainium.ProcID{{PID: 1}}, 8), "closed")
}

func TestDeviceNumbers(t *testing.T) {
	sysRoot := t.TempDir()
	for i, dev := range map[int]string{0: "237:0", 5: "237:3"} {
		writeDev(t, sysRoot, i, dev)
	}
	// Directories and files next to the devices, which are not devices.
	require.NoError(t, os.MkdirAll(filepath.Join(sysRoot, "class", "neuron_device", "neuron_soc"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(sysRoot, "class", "neuron_device", "neuron_soc", "dev"), []byte("237:99\n"), 0o644))
	numbers := newProcessReader(nil, "", sysRoot).deviceNumbers()
	assert.Equal(t, map[uint64]int{unix.Mkdev(237, 0): 0, unix.Mkdev(237, 3): 5}, numbers, "the minor number is not assumed to be the index")
}

func TestStartTime(t *testing.T) {
	proc := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(proc, "42"), 0o755))
	stat := "42 (python (load) x) S 1 42 42 0 -1 4194560 1 0 0 0 5 1 0 0 20 0 3 0 987654 1 2 3"
	require.NoError(t, os.WriteFile(filepath.Join(proc, "42", "stat"), []byte(stat), 0o644))
	assert.Equal(t, uint64(987654), newProcessReader(nil, proc, "").startTime("42"))
	assert.Zero(t, newProcessReader(nil, proc, "").startTime("43"))
}

func TestLooksLikeNeuronNode(t *testing.T) {
	for path, expected := range map[string]bool{
		"/dev/neuron0":      true,
		"/host/dev/neuron3": true, // a process chrooted into a mount of the host
		"/dev/nvidia0":      false,
		"/mnt/nfs/data.bin": false,
		"socket:[12345]":    false,
		"/sys/devices/virtual/neuron_device/neuron0/info/serial_number": false,
	} {
		assert.Equal(t, expected, looksLikeNeuronNode(path), path)
	}
}

func TestProcessReaderClosesIdleDevices(t *testing.T) {
	r := newProcessReader(nil, "", "")
	open := func() *os.File {
		f, err := os.CreateTemp(t.TempDir(), "neuron")
		require.NoError(t, err)
		return f
	}
	busy, idle := open(), open()
	r.handles[0], r.handles[1] = busy, idle
	r.lastUsed[0], r.lastUsed[1] = time.Now().Add(-time.Hour), time.Now().Add(-time.Hour)
	r.closeIdle(map[int]bool{0: true})
	assert.Contains(t, r.handles, 0, "a device a process uses stays open")
	assert.NotContains(t, r.handles, 1, "a device unused for idleCloseDelay is closed")
	_, err := idle.Stat()
	assert.Error(t, err, "closed")
	r.close()
}

func TestNoSecondOpenWhileOneIsPending(t *testing.T) {
	// An open of device 7 blocked in the driver by a previous reader.
	pendingOpens.Store(7, struct{}{})
	t.Cleanup(func() { pendingOpens.Delete(7) })
	r := newProcessReader([]string{t.TempDir()}, t.TempDir(), t.TempDir())
	r.onOpenDone = func(int) { t.Error("no open should start") }
	assert.Nil(t, r.readProcesses(7, []trainium.ProcID{{PID: 1}}, 8))
	r.mu.Lock()
	assert.False(t, r.opening[7])
	r.mu.Unlock()
}

func TestOpenDeviceSearchesEachRoot(t *testing.T) {
	// /dev/null stands for a Neuron device node: a character device on every Linux host.
	var st unix.Stat_t
	require.NoError(t, unix.Stat("/dev/null", &st))
	sysRoot := t.TempDir()
	writeDev(t, sysRoot, 0, fmt.Sprintf("%d:%d", unix.Major(uint64(st.Rdev)), unix.Minor(uint64(st.Rdev))))
	first, second := t.TempDir(), t.TempDir()
	r := newProcessReader([]string{first, second}, t.TempDir(), sysRoot)
	_, err := r.openDevice(0)
	assert.ErrorContains(t, err, first+" or "+second, "both roots are searched")

	// Only in the second root, such as /host/root/dev, and renumbered.
	require.NoError(t, os.Symlink("/dev/null", filepath.Join(second, "neuron3")))
	f, err := r.openDevice(0)
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(second, "neuron3"), f.Name())
	f.Close()

	// A node with another device number is not the device.
	require.NoError(t, os.Symlink("/dev/zero", filepath.Join(first, "neuron0")))
	assert.Equal(t, filepath.Join(second, "neuron3"), findDeviceNode(second, 0, uint64(st.Rdev)))
	assert.Empty(t, findDeviceNode(first, 0, uint64(st.Rdev)))
}

func TestSelfPID(t *testing.T) {
	proc := t.TempDir()
	require.NoError(t, os.Symlink("4321", filepath.Join(proc, "self")))
	assert.Equal(t, 4321, selfPID(proc), "the PID in the host procfs")
	assert.Equal(t, os.Getpid(), selfPID(t.TempDir()))
}

func TestReaderProcessesSkipsDevicesWithoutProcesses(t *testing.T) {
	sysRoot := t.TempDir()
	writeDev(t, sysRoot, 0, "237:0")
	r := NewReader([]string{t.TempDir()}, t.TempDir(), sysRoot)
	defer r.Close()
	resp := r.Processes(ProcessesRequest{Devices: []Device{{Index: 0, Cores: 8}}})
	assert.NotNil(t, resp.Devices)
	assert.Empty(t, resp.Devices)
}

func TestReaderClosesIdleDevicesWithoutReads(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "neuron")
	require.NoError(t, err)
	synctest.Test(t, func(t *testing.T) {
		r := NewReader(nil, "", "")
		defer r.Close()
		r.r.mu.Lock()
		r.r.handles[0], r.r.lastUsed[0] = f, time.Now()
		r.r.mu.Unlock()
		isOpen := func() bool {
			r.r.mu.Lock()
			defer r.r.mu.Unlock()
			_, ok := r.r.handles[0]
			return ok
		}

		time.Sleep(idleCloseDelay - time.Second)
		synctest.Wait()
		assert.True(t, isOpen(), "used less than idleCloseDelay ago")

		time.Sleep(idleCheckInterval + time.Second)
		synctest.Wait()
		assert.False(t, isOpen(), "closed with no read for idleCloseDelay")
		_, err := f.Stat()
		assert.Error(t, err, "closed")
	})
}

func TestReaderCloseStopsTheIdleLoop(t *testing.T) {
	synctest.Test(t, func(*testing.T) {
		r := NewReader(nil, "", "")
		r.Close()
		r.Close() // idempotent
		synctest.Wait()
	})
}

func TestDevRoots(t *testing.T) {
	assert.Equal(t, []string{"/dev"}, DevRoots("/"))
	assert.Equal(t, []string{"/dev", "/host/dev"}, DevRoots("/host"))
}

// captureLogs sends the logs to a buffer until the end of the test, and returns it.
func captureLogs(t *testing.T) func() string {
	var logs bytes.Buffer
	writer := bufio.NewWriter(&logs)
	logger, err := log.LoggerFromWriterWithMinLevelAndLvlMsgFormat(writer, log.DebugLvl)
	require.NoError(t, err)
	t.Cleanup(func() { log.SetupLogger(log.Default(), "info") })
	log.SetupLogger(logger, "debug")
	return func() string {
		require.NoError(t, writer.Flush())
		return logs.String()
	}
}

func TestDatastoreErrorKinds(t *testing.T) {
	ds := loadDatastore(t, "testdata/datastore_trn2_lnc2.txt")
	var dsErr *datastoreError

	unknownVersion := append([]byte(nil), ds...)
	binary.LittleEndian.PutUint32(unknownVersion[4:], 100001)
	_, err := decodeDatastore(unknownVersion, 8)
	require.ErrorAs(t, err, &dsErr)
	assert.Equal(t, "version", dsErr.kind)
	assert.ErrorContains(t, err, "version 100001", "the version found is named")
	assert.ErrorContains(t, err, "100000", "and the one decoded")

	unsigned := append([]byte(nil), ds...)
	copy(unsigned, "\x00\x00\x00\x00")
	_, err = decodeDatastore(unsigned, 8)
	assert.ErrorIs(t, err, errNoDatastore, "the runtime did not fill the datastore yet")

	_, err = decodeDatastore(ds[:1024], 8)
	require.ErrorAs(t, err, &dsErr)
	assert.Equal(t, "layout", dsErr.kind)

	assert.ErrorIs(t, acquireError(unix.ENOENT), errNoDatastore, "the driver has no datastore for the pid")
	err = acquireError(unix.EPERM)
	assert.NotErrorIs(t, err, errNoDatastore)
	require.ErrorAs(t, err, &dsErr)
	assert.Equal(t, "ioctl", dsErr.kind)
	assert.ErrorIs(t, err, unix.EPERM)
}

func TestReadErrorsLoggedOncePerDeviceAndKind(t *testing.T) {
	logs := captureLogs(t)
	r := newProcessReader(nil, "", "")
	versionErr := &datastoreError{kind: "version", err: errors.New("unsupported datastore version 100001")}
	r.mu.Lock()
	r.logReadErrorLocked(0, 10, acquireError(unix.ENOENT))
	r.logReadErrorLocked(0, 10, fmt.Errorf("%w: datastore reset while reading", errNoDatastore))
	r.logReadErrorLocked(0, 10, errUnsigned)
	r.logReadErrorLocked(0, 11, errUnsigned)
	r.logReadErrorLocked(1, 12, errUnsigned)
	r.logReadErrorLocked(0, 10, versionErr)
	r.logReadErrorLocked(0, 11, versionErr)
	r.logReadErrorLocked(1, 12, versionErr)
	r.logReadErrorLocked(0, 10, acquireError(unix.EPERM))
	r.logReadErrorLocked(1, 12, acquireError(unix.EPERM))
	r.logReadErrorLocked(1, 12, acquireError(unix.EPERM))
	r.mu.Unlock()
	out := logs()
	assert.NotContains(t, out, "no datastore", "a process without a datastore is not logged")
	assert.Equal(t, 2, strings.Count(out, "is not initialized by the Neuron runtime"), "once per device: "+out)
	assert.Contains(t, out, "[DEBUG] The datastore of pid 10 on Neuron device 0 is not initialized")
	assert.Equal(t, 1, strings.Count(out, "[WARN] Cannot read the per-process counters of pid 10 on Neuron device 0, its per-process metrics are not reported (further failures of this kind are logged at debug level): unsupported datastore version 100001"), "the version is host-wide: "+out)
	assert.Equal(t, 3, strings.Count(out, "[DEBUG] Cannot read the per-process counters of pid 1"), "the later version failures, then the second EPERM of device 1: "+out)
	assert.Contains(t, out, "[DEBUG] Cannot read the per-process counters of pid 12 on Neuron device 1: unsupported datastore version 100001")
	assert.Contains(t, out, "[WARN] Cannot read the per-process counters of pid 10 on Neuron device 0, its per-process metrics are not reported (further failures of this kind are logged at debug level): NEURON_IOCTL_ACQUIRE_NEURON_DS failed: operation not permitted")
	assert.Contains(t, out, "[WARN] Cannot read the per-process counters of pid 12 on Neuron device 1, its per-process metrics are not reported (further failures of this kind are logged at debug level): NEURON_IOCTL_ACQUIRE_NEURON_DS failed: operation not permitted", "ioctl failures are per device")
	assert.Equal(t, 3, strings.Count(out, "[WARN]"), out)
}

func TestReadProcessesLogsIoctlErrors(t *testing.T) {
	logs := captureLogs(t)
	// A regular file stands for an open device: the driver's ioctl fails on it (ENOTTY).
	f, err := os.CreateTemp(t.TempDir(), "neuron")
	require.NoError(t, err)
	r := newProcessReader(nil, "", "")
	r.handles[0] = f
	assert.Empty(t, r.readProcesses(0, []trainium.ProcID{{PID: 1}}, 8))
	assert.Empty(t, r.readProcesses(0, []trainium.ProcID{{PID: 1}}, 8))
	r.close()
	out := logs()
	assert.Equal(t, 1, strings.Count(out, "[WARN] Cannot read the per-process counters of pid 1 on Neuron device 0"), out)
	assert.Equal(t, 1, strings.Count(out, "[DEBUG] Cannot read the per-process counters of pid 1 on Neuron device 0"), out)
}

func TestIdleDelayFollowsTheCollectionInterval(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newProcessReader(nil, "", "")
		r.mu.Lock()
		assert.Equal(t, idleCloseDelay, r.idleDelayLocked(time.Now()), "no interval known: an older caller")
		r.mu.Unlock()

		r.noteInterval(30 * time.Second)
		r.mu.Lock()
		assert.Equal(t, idleCloseDelay, r.idleDelayLocked(time.Now()), "3 short intervals are less than the minimum")
		r.mu.Unlock()

		r.noteInterval(10 * time.Minute)
		r.noteInterval(30 * time.Second) // a shorter interval does not replace a recent longer one
		r.mu.Lock()
		assert.Equal(t, 30*time.Minute, r.idleDelayLocked(time.Now()))
		r.mu.Unlock()

		// No request with the long interval for 3 of them: back to the minimum, and a
		// shorter interval replaces it.
		time.Sleep(30 * time.Minute)
		r.mu.Lock()
		assert.Equal(t, idleCloseDelay, r.idleDelayLocked(time.Now()))
		r.mu.Unlock()
		r.noteInterval(4 * time.Minute)
		r.mu.Lock()
		assert.Equal(t, 12*time.Minute, r.idleDelayLocked(time.Now()))
		r.mu.Unlock()
	})
}

func TestLongIntervalKeepsDevicesOpenBetweenReads(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "neuron")
	require.NoError(t, err)
	synctest.Test(t, func(t *testing.T) {
		r := NewReader(nil, "", t.TempDir())
		defer r.Close()
		// A caller running every 10 minutes, whose first read opened device 0.
		r.Processes(ProcessesRequest{IntervalSeconds: 600})
		r.r.mu.Lock()
		r.r.handles[0], r.r.lastUsed[0] = f, time.Now()
		r.r.mu.Unlock()
		isOpen := func() bool {
			r.r.mu.Lock()
			defer r.r.mu.Unlock()
			_, ok := r.r.handles[0]
			return ok
		}

		time.Sleep(10*time.Minute - time.Second)
		synctest.Wait()
		r.Processes(ProcessesRequest{IntervalSeconds: 600})
		assert.True(t, isOpen(), "still open at the next read, 10 minutes later")

		time.Sleep(20*time.Minute + 2*idleCheckInterval)
		synctest.Wait()
		assert.False(t, isOpen(), "closed after 3 intervals with no read")
	})
}

func TestEmptyRequestDoesNotScanProc(t *testing.T) {
	sysRoot := t.TempDir()
	writeDev(t, sysRoot, 0, "237:0")
	r := NewReader([]string{t.TempDir()}, t.TempDir(), sysRoot)
	defer r.Close()
	scans := 0
	r.r.onScan = func() { scans++ }
	f, err := os.CreateTemp(t.TempDir(), "neuron")
	require.NoError(t, err)
	r.r.mu.Lock()
	r.r.handles[0], r.r.lastUsed[0] = f, time.Now().Add(-time.Hour)
	r.r.mu.Unlock()

	resp := r.Processes(ProcessesRequest{Devices: []Device{}})
	assert.NotNil(t, resp.Devices)
	assert.Empty(t, resp.Devices)
	assert.Zero(t, scans, "no device asked for: /proc is not scanned")
	r.r.mu.Lock()
	assert.NotContains(t, r.r.handles, 0, "the idle device is still closed")
	r.r.mu.Unlock()

	r.Processes(ProcessesRequest{Devices: []Device{{Index: 0, Cores: 8}}})
	assert.Equal(t, 1, scans)
}

func TestReadsKeepDevicesOpenUnderALongInterval(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "neuron")
	require.NoError(t, err)
	synctest.Test(t, func(t *testing.T) {
		r := newProcessReader(nil, "", "")
		r.handles[0], r.lastUsed[0] = f, time.Now()
		isOpen := func() bool {
			r.mu.Lock()
			defer r.mu.Unlock()
			_, ok := r.handles[0]
			return ok
		}
		// A caller reading every 10 minutes: each read refreshes the device, which stays
		// open across the idle checks in between.
		for range 4 {
			r.noteInterval(10 * time.Minute)
			r.readProcesses(0, nil, 8)
			for range 10 {
				time.Sleep(time.Minute)
				r.closeIdle(nil)
			}
			assert.True(t, isOpen())
		}
		r.mu.Lock()
		assert.Equal(t, 10*time.Minute, time.Since(r.lastUsed[0]), "refreshed by the last read")
		r.mu.Unlock()

		// The reads stop: closed 3 intervals after the last one.
		time.Sleep(20*time.Minute - time.Second)
		r.closeIdle(nil)
		assert.True(t, isOpen())
		time.Sleep(time.Second)
		r.closeIdle(nil)
		assert.False(t, isOpen())
	})
}

func TestLongIntervalExpiresOnceRequestsStop(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "neuron")
	require.NoError(t, err)
	synctest.Test(t, func(t *testing.T) {
		r := NewReader(nil, "", t.TempDir())
		defer r.Close()
		r.Processes(ProcessesRequest{IntervalSeconds: 600})
		// No request for 3 intervals: the interval is forgotten.
		time.Sleep(30 * time.Minute)
		// A device opened by a caller that sends no interval (an older Agent).
		r.Processes(ProcessesRequest{})
		r.r.mu.Lock()
		r.r.handles[0], r.r.lastUsed[0] = f, time.Now()
		r.r.mu.Unlock()
		isOpen := func() bool {
			r.r.mu.Lock()
			defer r.r.mu.Unlock()
			_, ok := r.r.handles[0]
			return ok
		}
		time.Sleep(idleCloseDelay - time.Second)
		synctest.Wait()
		assert.True(t, isOpen())
		time.Sleep(idleCheckInterval + time.Second)
		synctest.Wait()
		assert.False(t, isOpen(), "closed at the 5-minute default")
	})
}

func TestHugeIntervalIsClamped(t *testing.T) {
	r := NewReader(nil, "", t.TempDir())
	defer r.Close()
	interval := func() time.Duration {
		r.r.mu.Lock()
		defer r.r.mu.Unlock()
		return r.r.interval
	}
	r.Processes(ProcessesRequest{IntervalSeconds: -5})
	assert.Zero(t, interval(), "a negative interval is ignored")
	r.Processes(ProcessesRequest{IntervalSeconds: math.MaxInt})
	assert.Equal(t, maxCollectionInterval, interval(), "no overflow into a negative duration")
}
