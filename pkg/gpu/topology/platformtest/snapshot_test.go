// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && nvml && test

package platformtest

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var testManifest = Manifest{
	CapturedAt: time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC),
	Tool:       ToolInfo{Name: "platformtest", Version: "test"},
	Host:       HostInfo{Arch: "amd64"},
}

// TestSnapshotRoundTrip exports every platform in the capture layout and imports
// it back, so the importer is exercised without a committed capture.
func TestSnapshotRoundTrip(t *testing.T) {
	for name, p := range All() {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			require.NoError(t, Export(p, dir, testManifest))
			b, err := Load(dir)
			require.NoError(t, err)
			got, err := b.Platform()
			require.NoError(t, err)
			assert.Equal(t, p, got)

			dst, err := Import(dir, t.TempDir())
			require.NoError(t, err)
			assert.Equal(t, filepath.Join(name, "20261201T120000Z"), filepath.Join(filepath.Base(filepath.Dir(dst)), filepath.Base(dst)))
			imported, err := Load(dst)
			require.NoError(t, err)
			again, err := imported.Platform()
			require.NoError(t, err)
			assert.Equal(t, p, again)

			_, err = Import(dir, filepath.Dir(filepath.Dir(dst)))
			assert.ErrorContains(t, err, "already exists")
		})
	}
}

func TestImportFailureLeavesNothing(t *testing.T) {
	p, ok := Get("hgx-h100")
	require.True(t, ok)
	src := t.TempDir()
	require.NoError(t, Export(p, src, testManifest))
	// Load never reads raw/cmd, so only the copy trips on this.
	require.NoError(t, os.MkdirAll(filepath.Join(src, filepath.FromSlash(CommandsDir)), 0o755))
	require.NoError(t, syscall.Mkfifo(filepath.Join(src, filepath.FromSlash(CommandsDir), "fifo"), 0o644))

	captures := t.TempDir()
	_, err := Import(src, captures)
	require.ErrorContains(t, err, "not a regular file")
	entries, err := os.ReadDir(filepath.Join(captures, p.Name))
	require.NoError(t, err)
	assert.Empty(t, entries, "a failed import must not block a retry")
}

func TestLoadRejects(t *testing.T) {
	p, ok := Get("hgx-h100")
	require.True(t, ok)

	editJSON := func(file string, edit func(map[string]any)) func(t *testing.T, dir string) {
		return func(t *testing.T, dir string) {
			name := filepath.Join(dir, filepath.FromSlash(file))
			data, err := os.ReadFile(name)
			require.NoError(t, err)
			var doc map[string]any
			require.NoError(t, json.Unmarshal(data, &doc))
			edit(doc)
			data, err = json.Marshal(doc)
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(name, data, 0o644))
		}
	}
	device := func(doc map[string]any, i int) map[string]any {
		return doc["devices"].([]any)[i].(map[string]any)["calls"].(map[string]any)
	}
	for name, tc := range map[string]struct {
		corrupt func(t *testing.T, dir string)
		want    string
	}{
		"wrong format": {editJSON(ManifestFile, func(m map[string]any) { m["format"] = "other" }), "format"},
		"bad platform": {editJSON(ManifestFile, func(m map[string]any) { m["platform"] = "Bad Name" }), "platform"},
		"count mismatch": {editJSON(NVMLDumpFile, func(m map[string]any) {
			m["devices"] = m["devices"].([]any)[:3]
		}), "DeviceGetCount is 8 but 3 devices"},
		"unknown return": {editJSON(NVMLDumpFile, func(m map[string]any) {
			device(m, 0)["GetName"] = map[string]any{"ret": "ERROR_MADE_UP"}
		}), "ERROR_MADE_UP"},
		"missing uuid": {editJSON(NVMLDumpFile, func(m map[string]any) {
			delete(device(m, 1), "GetUUID")
		}), "device 1: GetUUID is not recorded"},
		"undecodable value": {editJSON(NVMLDumpFile, func(m map[string]any) {
			device(m, 2)["GetPciInfo"] = map[string]any{"ret": "SUCCESS", "value": "not a struct"}
		}), "GetPciInfo"},
		"pair out of range": {editJSON(NVMLPairsFile, func(m map[string]any) {
			m["pairs"].([]any)[0].(map[string]any)["to"] = 42
		}), "does not name two distinct recorded devices"},
		"success without a value": {editJSON(NVMLDumpFile, func(m map[string]any) {
			device(m, 3)["GetNvLinkState(0)"] = map[string]any{"ret": "SUCCESS"}
		}), "SUCCESS without a value"},
		"link leaves the tree": {func(t *testing.T, dir string) {
			require.NoError(t, os.Symlink("../../../../etc", filepath.Join(dir, filepath.FromSlash(SysDir), "escape")))
		}, "escape"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			require.NoError(t, Export(p, dir, testManifest))
			tc.corrupt(t, dir)
			_, err := Load(dir)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
		})
	}
}

// TestDecodeDump checks the importer against answers as mokka-capture dump
// writes them, including the forms Export never produces.
func TestDecodeDump(t *testing.T) {
	gpu, err := decodeGPU(map[string]DumpCall{
		"GetUUID":                               {Ret: "SUCCESS", Value: json.RawMessage(`"GPU-0"`)},
		"GetPciInfo":                            {Ret: "SUCCESS", Value: json.RawMessage(`{"Domain":0,"Bus":26,"Device":0}`)},
		"GetCudaComputeCapability":              {Ret: "SUCCESS", Value: json.RawMessage(`[9,0]`)},
		fieldKey(nvml.FI_DEV_NVLINK_LINK_COUNT): {Ret: "SUCCESS", Value: json.RawMessage(`{"valueType":2,"value":"1200000000000000"}`)},
		"GetNvLinkState(0)":                     {Ret: "SUCCESS", Value: json.RawMessage(`1`)},
		"GetNvLinkRemoteDeviceType(0)":          {Ret: "SUCCESS", Value: json.RawMessage(`2`)},
		"GetNvLinkState(1)":                     {Ret: "ERROR_NOT_SUPPORTED"},
		"GetNvLinkState(2)":                     {Ret: "ERROR_INVALID_ARGUMENT"},
		"GetNvLinkVersion(2)":                   {Ret: "ERROR_INVALID_ARGUMENT"},
		"GetVirtualizationMode":                 {Ret: "PANIC: boom"},
	})
	require.NoError(t, err)
	assert.Equal(t, OK(18), gpu.NVLinkCount)
	assert.Equal(t, OK([2]int{9, 0}), gpu.ComputeCapability)
	assert.Equal(t, uint32(26), gpu.PCI.Value.Bus)
	require.Len(t, gpu.Links, 2, "ports stop at the first one answering INVALID_ARGUMENT to everything")
	assert.Equal(t, OK(nvml.FEATURE_ENABLED), gpu.Links[0].State)
	assert.Equal(t, OK(nvml.NVLINK_DEVICE_TYPE_SWITCH), gpu.Links[0].RemoteType)
	assert.Equal(t, nvml.ERROR_FUNCTION_NOT_FOUND, gpu.Links[0].Version.Ret, "a getter dump did not record")
	assert.Equal(t, nvml.ERROR_NOT_SUPPORTED, gpu.Links[1].State.Ret)
	assert.Equal(t, nvml.ERROR_FUNCTION_NOT_FOUND, gpu.Name.Ret)
	assert.Equal(t, nvml.ERROR_FUNCTION_NOT_FOUND, gpu.VirtualizationMode.Ret, "a getter that panicked")
}

func TestIsCaptureShaped(t *testing.T) {
	for name, tc := range map[string]struct {
		file string
		data string
		want bool
	}{
		"manifest":        {"x/manifest.json", `{}`, true},
		"dump name":       {"nvml.json", `{}`, true},
		"archive":         {"host.tar.gz", ``, true},
		"capture name":    {"p5-capture.txt", ``, true},
		"dump content":    {"answers.json", `{"system":{},"devices":[{"index":0,"calls":{}}]}`, true},
		"snapshot format": {"m.json", `{"format":"` + SnapshotFormat + `"}`, true},
		"golden":          {"expected_shape.json", `{"GPUs":[]}`, false},
		"text":            {"README.md", `devices`, false},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, IsCaptureShaped(tc.file, []byte(tc.data)))
		})
	}
}

// TestNoCapturesInTestdata fails if anything capture-shaped is committed under
// a testdata directory of this package. Captures hold host identity, and the
// repository is public: they stay local, gitignored, and are never scrubbed
// for committing. Under Bazel the test sees testdata through its data
// attribute, which globs every testdata file of the package.
func TestNoCapturesInTestdata(t *testing.T) {
	found, err := capturesInTestdata(".")
	require.NoError(t, err)
	for _, name := range found {
		t.Errorf("%s looks like a capture; captures must never be committed (see %s)", name, CapturesEnv)
	}
}

// TestCaptureGuardFindsPlantedCapture checks the guard itself, which would
// otherwise pass on an empty testdata/ whatever it does.
func TestCaptureGuardFindsPlantedCapture(t *testing.T) {
	p, ok := Get("hgx-h100")
	require.True(t, ok)
	root := t.TempDir()
	require.NoError(t, Export(p, filepath.Join(root, "testdata", "p5"), testManifest))
	require.NoError(t, os.WriteFile(filepath.Join(root, "outside.json"), []byte(`{"devices":[{}]}`), 0o644))

	found, err := capturesInTestdata(root)
	require.NoError(t, err)
	assert.Contains(t, found, filepath.Join(root, "testdata", "p5", ManifestFile))
	assert.NotContains(t, found, filepath.Join(root, "outside.json"), "only testdata/ is guarded")
}

// capturesInTestdata lists the capture-shaped files under a testdata directory
// below root.
func capturesInTestdata(root string) ([]string, error) {
	var found []string
	err := filepath.WalkDir(root, func(name string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !slices.Contains(strings.Split(filepath.ToSlash(name), "/"), "testdata") {
			return nil
		}
		var data []byte
		if d.Type().IsRegular() {
			// A symbolic link is judged by its name only: a capture's sysfs
			// links point at directories.
			if data, err = os.ReadFile(name); err != nil {
				return err
			}
		}
		if IsCaptureShaped(name, data) {
			found = append(found, name)
		}
		return nil
	})
	return found, err
}
