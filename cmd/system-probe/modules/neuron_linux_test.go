// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux

package modules

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/containerd/cgroups/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	gpuconfig "github.com/DataDog/datadog-agent/pkg/gpu/config"
	"github.com/DataDog/datadog-agent/pkg/gpu/trainium/datastore"
	secutilscgroup "github.com/DataDog/datadog-agent/pkg/security/utils/cgroup"
)

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
}

// neuronSysRoot returns a sysfs root with one Trainium2 device.
func neuronSysRoot(t *testing.T) string {
	root := t.TempDir()
	writeTestFile(t, filepath.Join(root, "bus/pci/devices/0000:cc:00.0/vendor"), "0x1d0f\n")
	writeTestFile(t, filepath.Join(root, "bus/pci/devices/0000:cc:00.0/device"), "0x7364\n")
	writeTestFile(t, filepath.Join(root, "class/neuron_device/neuron0/dev"), "237:0\n")
	return root
}

func postProcesses(t *testing.T, m *neuronModule, body string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	m.processesHandler(rec, httptest.NewRequest(http.MethodPost, "/processes", strings.NewReader(body)))
	return rec
}

func TestNeuronModuleWithoutDevices(t *testing.T) {
	m := newNeuronModule(&gpuconfig.Config{}, t.TempDir(), t.TempDir())
	defer m.Close()
	rec := postProcesses(t, m, `{"devices":[{"index":0,"cores":8}]}`)
	assert.Equal(t, http.StatusNotImplemented, rec.Code, "the trainium check tells no Neuron device from a missing module")
	assert.Equal(t, false, m.GetStats()["neuron_devices"])
}

func TestNeuronModuleProcesses(t *testing.T) {
	m := newNeuronModule(&gpuconfig.Config{}, neuronSysRoot(t), t.TempDir())
	defer m.Close()
	require.NotNil(t, m.reader)

	rec := postProcesses(t, m, `{"devices":[{"index":0,"cores":8}]}`)
	require.Equal(t, http.StatusOK, rec.Code)
	var resp datastore.ProcessesResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Empty(t, resp.Devices, "no process uses the device")

	assert.Equal(t, http.StatusBadRequest, postProcesses(t, m, `{"devices":`).Code)
}

func TestNeuronDeviceMajor(t *testing.T) {
	path := filepath.Join(t.TempDir(), "devices")
	writeTestFile(t, path, "Character devices:\n  1 mem\n195 nvidia\n237 neuron\n\nBlock devices:\n  7 loop\n238 neuron\n")
	major, err := neuronDeviceMajor(path)
	require.NoError(t, err)
	assert.Equal(t, 237, major)

	writeTestFile(t, path, "Character devices:\n  1 mem\n\nBlock devices:\n238 neuron\n")
	_, err = neuronDeviceMajor(path)
	assert.Error(t, err, "a block device of the same name is not the Neuron character device")
}

func TestAddDeviceAllow(t *testing.T) {
	for name, tc := range map[string]struct {
		content, expected string
		changed           bool
	}{
		"drop-in": {
			content:  "[Scope]\nDeviceAllow=\nDeviceAllow=char-pts rwm\n",
			expected: "[Scope]\nDeviceAllow=\nDeviceAllow=char-pts rwm\nDeviceAllow=char-neuron rwm\n",
			changed:  true,
		},
		"already allowed": {
			content: "[Scope]\nDeviceAllow = char-neuron  rwm\n",
			changed: false,
		},
		"allowed before a reset": {
			content:  "[Scope]\nDeviceAllow=char-neuron rwm\nDeviceAllow=\n",
			expected: "[Scope]\nDeviceAllow=char-neuron rwm\nDeviceAllow=\nDeviceAllow=char-neuron rwm\n",
			changed:  true,
		},
		"unit file with other sections": {
			content:  "[Unit]\nDescription=x\n\n[Scope]\nDelegate=yes\n\n[Install]\nWantedBy=x\n",
			expected: "[Unit]\nDescription=x\n\n[Scope]\nDelegate=yes\nDeviceAllow=char-neuron rwm\n\n[Install]\nWantedBy=x\n",
			changed:  true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			out, changed, err := addDeviceAllow(tc.content, neuronSystemdDeviceAllow)
			require.NoError(t, err)
			assert.Equal(t, tc.changed, changed)
			if changed {
				assert.Equal(t, tc.expected, out)
			}
		})
	}
	_, _, err := addDeviceAllow("[Service]\n", neuronSystemdDeviceAllow)
	assert.Error(t, err)
}

func TestAllowNeuronInSystemdUnit(t *testing.T) {
	root := t.TempDir()
	transient := filepath.Join(root, "run/systemd/transient")
	unit := "cri-containerd-abc.scope"
	assert.ErrorIs(t, allowNeuronInSystemdUnit(root, unit), errNoSystemdUnit)
	assert.ErrorIs(t, allowNeuronInSystemdUnit(root, "../../etc"), errNoSystemdUnit, "stays under the transient units")

	t.Run("drop-in directory", func(t *testing.T) {
		// The runtime's drop-in, which the GPU module edits too, is left alone.
		nvidia := filepath.Join(transient, unit+".d", "50-DeviceAllow.conf")
		writeTestFile(t, nvidia, "[Scope]\nDeviceAllow=\n")
		require.NoError(t, allowNeuronInSystemdUnit(root, unit))
		content, err := os.ReadFile(filepath.Join(transient, unit+".d", neuronDropIn))
		require.NoError(t, err)
		assert.Equal(t, "[Scope]\nDeviceAllow=char-neuron rwm\n", string(content))
		content, err = os.ReadFile(nvidia)
		require.NoError(t, err)
		assert.Equal(t, "[Scope]\nDeviceAllow=\n", string(content))

		// Re-applied: the file is not rewritten.
		info, err := os.Stat(filepath.Join(transient, unit+".d", neuronDropIn))
		require.NoError(t, err)
		require.NoError(t, allowNeuronInSystemdUnit(root, unit))
		again, err := os.Stat(filepath.Join(transient, unit+".d", neuronDropIn))
		require.NoError(t, err)
		assert.True(t, os.SameFile(info, again), "not replaced")
		entries, err := os.ReadDir(filepath.Join(transient, unit+".d"))
		require.NoError(t, err)
		assert.Len(t, entries, 2, "no temporary file left")
	})

	t.Run("unit file only", func(t *testing.T) {
		other := "docker-def.scope"
		path := filepath.Join(transient, other)
		writeTestFile(t, path, "[Unit]\nDescription=x\n\n[Scope]\nDelegate=yes\n")
		require.NoError(t, allowNeuronInSystemdUnit(root, other))
		require.NoError(t, allowNeuronInSystemdUnit(root, other), "re-applied")
		content, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.Equal(t, "[Unit]\nDescription=x\n\n[Scope]\nDelegate=yes\nDeviceAllow=char-neuron rwm\n", string(content), "added once")
	})
}

// fakeCgroupOps returns cgroup operations for a system-probe in cgroup
// /kubepods/pod1/cpu-ctr, and /kubepods/pod1/ctr in the cgroup v1 devices hierarchy, with
// the given mode, and records the cgroups whose device programs are detached.
func fakeCgroupOps(mode cgroups.CGMode, detached *[]string, detachErr error) neuronCgroupOps {
	return neuronCgroupOps{
		mode:          func() cgroups.CGMode { return mode },
		cgroupPath:    func(string) (string, error) { return "/kubepods/pod1/cpu-ctr", nil },
		devicesCgroup: func() (string, error) { return "/kubepods/pod1/ctr", nil },
		detach: func(_, cgroupPath string) error {
			*detached = append(*detached, cgroupPath)
			return detachErr
		},
	}
}

func TestNeuronCgroupV2WithoutSystemdUnit(t *testing.T) {
	var detached []string
	results := fakeCgroupOps(cgroups.Unified, &detached, nil).configure(t.TempDir(), t.TempDir())
	assert.Equal(t, []string{"/kubepods/pod1/cpu-ctr"}, detached, "detached even without a systemd unit (cgroupfs driver)")
	assert.Equal(t, map[string]error{"cgroup": nil, "systemd": nil, "cgroup v2": nil}, results)

	detached = nil
	results = fakeCgroupOps(cgroups.Unified, &detached, errors.New("operation not permitted")).configure(t.TempDir(), t.TempDir())
	assert.ErrorContains(t, results["cgroup v2"], "operation not permitted")
}

func TestNeuronCgroupV1(t *testing.T) {
	root, proc := t.TempDir(), t.TempDir()
	writeTestFile(t, filepath.Join(proc, "devices"), "Character devices:\n237 neuron\n")
	allow := filepath.Join(root, "sys/fs/cgroup/devices/kubepods/pod1/ctr", "devices.allow")
	writeTestFile(t, allow, "")
	var detached []string
	results := fakeCgroupOps(cgroups.Legacy, &detached, nil).configure(root, proc)
	assert.Empty(t, detached, "no device program in cgroup v1")
	assert.Equal(t, map[string]error{"cgroup": nil, "systemd": nil, "cgroup v1": nil}, results)
	content, err := os.ReadFile(allow)
	require.NoError(t, err)
	assert.Equal(t, "c 237:* rwm\n", string(content), "the line the GPU module writes for NVIDIA devices")

	results = fakeCgroupOps(cgroups.Legacy, &detached, nil).configure(root, t.TempDir())
	assert.Error(t, results["cgroup v1"], "no Neuron driver in /proc/devices")
}

func TestNeuronCgroupV1RetriedUntilTheDriverIsLoaded(t *testing.T) {
	root, proc := t.TempDir(), t.TempDir()
	allow := filepath.Join(root, "sys/fs/cgroup/devices/kubepods/pod1/ctr", "devices.allow")
	writeTestFile(t, allow, "")
	writeTestFile(t, filepath.Join(proc, "devices"), "Character devices:\n  1 mem\n195 nvidia\n")
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		var detached []string
		// Re-applied once only, but the driver is not loaded when system-probe starts.
		configureNeuronCgroupPermissions(ctx, fakeCgroupOps(cgroups.Legacy, &detached, nil), root, proc, time.Minute, false)
		time.Sleep(3*time.Minute + time.Second)
		synctest.Wait()
		content, err := os.ReadFile(allow)
		require.NoError(t, err)
		assert.Empty(t, string(content), "no driver yet")

		writeTestFile(t, filepath.Join(proc, "devices"), "Character devices:\n237 neuron\n")
		time.Sleep(time.Minute)
		synctest.Wait()
		content, err = os.ReadFile(allow)
		require.NoError(t, err)
		assert.Equal(t, "c 237:* rwm\n", string(content), "applied once the driver is loaded")

		time.Sleep(5 * time.Minute)
		synctest.Wait()
		content, err = os.ReadFile(allow)
		require.NoError(t, err)
		assert.Equal(t, "c 237:* rwm\n", string(content), "not re-applied afterwards")
	})
}

func TestNeuronCgroupV1SystemdUnitOfDevicesHierarchy(t *testing.T) {
	root, proc := t.TempDir(), t.TempDir()
	writeTestFile(t, filepath.Join(proc, "devices"), "Character devices:\n237 neuron\n")
	writeTestFile(t, filepath.Join(root, "sys/fs/cgroup/devices/kubepods/pod1/ctr", "devices.allow"), "")
	transient := filepath.Join(root, "run/systemd/transient")
	require.NoError(t, os.MkdirAll(filepath.Join(transient, "ctr.d"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(transient, "cpu-ctr.d"), 0o755))
	var detached []string
	results := fakeCgroupOps(cgroups.Legacy, &detached, nil).configure(root, proc)
	assert.Equal(t, map[string]error{"cgroup": nil, "systemd": nil, "cgroup v1": nil}, results)
	assert.FileExists(t, filepath.Join(transient, "ctr.d", neuronDropIn), "unit of the devices hierarchy")
	assert.NoFileExists(t, filepath.Join(transient, "cpu-ctr.d", neuronDropIn), "not the unit of the first hierarchy")
}

func TestDevicesControllerPath(t *testing.T) {
	path, err := devicesControllerPath([]secutilscgroup.ControlGroup{
		{ID: 12, Controllers: []string{"cpu", "cpuacct"}, Path: "/system.slice/a.service"},
		{ID: 5, Controllers: []string{"devices"}, Path: "/system.slice/sp.service"},
		{ID: 0, Controllers: []string{""}, Path: "/"},
	})
	require.NoError(t, err)
	assert.Equal(t, "/system.slice/sp.service", path)

	_, err = devicesControllerPath([]secutilscgroup.ControlGroup{{ID: 0, Path: "/"}})
	assert.Error(t, err)
}
