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
		"chained link leaves the tree": {func(t *testing.T, dir string) {
			sys := filepath.Join(dir, filepath.FromSlash(SysDir))
			require.NoError(t, os.Symlink(".", filepath.Join(sys, "alias")))
			require.NoError(t, os.Symlink("alias/../secret", filepath.Join(sys, "escape")))
		}, "escape"},
		"regular file at sys root": {func(t *testing.T, dir string) {
			sys := filepath.Join(dir, filepath.FromSlash(SysDir))
			require.NoError(t, os.RemoveAll(sys))
			require.NoError(t, os.WriteFile(sys, []byte("not a dir"), 0o644))
		}, "not a directory"},
		"symlink at sys root": {func(t *testing.T, dir string) {
			sys := filepath.Join(dir, filepath.FromSlash(SysDir))
			require.NoError(t, os.RemoveAll(sys))
			require.NoError(t, os.Symlink(t.TempDir(), sys))
		}, "not a directory"},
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

func TestTreeSymlinkValidation(t *testing.T) {
	t.Run("ReadTree rejects chained symlink escape", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, os.Symlink(".", filepath.Join(dir, "alias")))
		require.NoError(t, os.Symlink("alias/../secret", filepath.Join(dir, "escape")))

		_, err := ReadTree(dir)
		require.ErrorContains(t, err, "leaves the tree")
	})

	t.Run("WriteTo rejects chained symlink escape", func(t *testing.T) {
		var tree Tree
		tree.Symlink("alias", ".")
		tree.Symlink("escape", "alias/../secret")

		err := tree.WriteTo(t.TempDir())
		require.ErrorContains(t, err, "leaves the tree")
	})

	t.Run("ReadTree rejects symlink cycle", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, os.Symlink("b", filepath.Join(dir, "a")))
		require.NoError(t, os.Symlink("a", filepath.Join(dir, "b")))

		_, err := ReadTree(dir)
		require.ErrorContains(t, err, "maximum symlink depth")
	})

	t.Run("ReadTree allows valid chained symlink inside tree", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, os.Mkdir(filepath.Join(dir, "sub"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "sub", "attr"), []byte("1\n"), 0o644))
		require.NoError(t, os.Symlink("sub", filepath.Join(dir, "alias")))
		require.NoError(t, os.Symlink("alias/../sub/attr", filepath.Join(dir, "ok")))

		tree, err := ReadTree(dir)
		require.NoError(t, err)
		e, ok := tree.Get("ok")
		require.True(t, ok)
		assert.Equal(t, "alias/../sub/attr", e.Link)
	})
}

func TestReturnCodeFormatting(t *testing.T) {
	assert.Equal(t, "SUCCESS", ReturnName(nvml.SUCCESS))
	assert.Equal(t, "ERROR_GPU_IS_LOST", ReturnName(nvml.ERROR_GPU_IS_LOST))
	assert.Equal(t, "ERROR_1234", ReturnName(nvml.Return(1234)))

	ret, err := ParseReturn("ERROR_GPU_IS_LOST")
	require.NoError(t, err)
	assert.Equal(t, nvml.ERROR_GPU_IS_LOST, ret)

	ret, err = ParseReturn("ERROR_1234")
	require.NoError(t, err)
	assert.Equal(t, nvml.Return(1234), ret)

	for _, bad := range []string{"ERROR_MADE_UP", "ERROR_1234extra", "RETURN_1234"} {
		_, err := ParseReturn(bad)
		require.Error(t, err, bad)
	}
}

func TestSnapshotRoundTripPreservesFailedAnswerValues(t *testing.T) {
	b := NewBuilder("failed-values")
	rc := b.RootComplex("0000:10", 0)
	g0 := b.GPU(rc, "0000:11:00.0", WithUUID("GPU-0"), WithPorts(1))
	g1 := b.GPU(rc, "0000:12:00.0", WithUUID("GPU-1"), WithPorts(1))
	b.NVLink(g0, 0, g1, 0)
	p := b.Build()

	p.DriverVersion = Answer[string]{Value: "580.95.05", Ret: nvml.ERROR_NOT_READY}
	p.GPUs[0].Links[0].State = Answer[nvml.EnableState]{Value: nvml.FEATURE_ENABLED, Ret: nvml.ERROR_GPU_IS_LOST}
	p.GPUs[0].NVLinkCount = Answer[int]{Value: 1, Ret: nvml.ERROR_GPU_IS_LOST}
	p.Pairs[PairKey{From: g0, To: g1}].P2P[nvml.P2P_CAPS_INDEX_NVLINK] = Answer[nvml.GpuP2PStatus]{
		Value: nvml.P2P_STATUS_OK,
		Ret:   nvml.ERROR_UNKNOWN,
	}

	dir := t.TempDir()
	require.NoError(t, Export(p, dir, testManifest))
	snap, err := Load(dir)
	require.NoError(t, err)
	got, err := snap.Platform()
	require.NoError(t, err)
	assert.Equal(t, p, got)

	r := Replay(t, got)
	dev0, ret := r.NVML.DeviceGetHandleByIndex(0)
	require.Equal(t, nvml.SUCCESS, ret)
	state, ret := dev0.GetNvLinkState(0)
	assert.Equal(t, nvml.FEATURE_ENABLED, state)
	assert.Equal(t, nvml.ERROR_GPU_IS_LOST, ret)
}

func TestImportRejectsDestinationInsideSource(t *testing.T) {
	p, ok := Get("hgx-h100")
	require.True(t, ok)

	t.Run("same directory", func(t *testing.T) {
		src := t.TempDir()
		require.NoError(t, Export(p, src, testManifest))
		_, err := Import(src, src)
		require.ErrorContains(t, err, "cannot be inside source")
	})

	t.Run("subdirectory of source", func(t *testing.T) {
		src := t.TempDir()
		require.NoError(t, Export(p, src, testManifest))
		out := filepath.Join(src, "out")
		_, err := Import(src, out)
		require.ErrorContains(t, err, "cannot be inside source")
		_, statErr := os.Lstat(out)
		assert.ErrorIs(t, statErr, os.ErrNotExist)
	})

	t.Run("symlink resolving inside source", func(t *testing.T) {
		src := t.TempDir()
		require.NoError(t, Export(p, src, testManifest))
		link := filepath.Join(t.TempDir(), "captures-link")
		require.NoError(t, os.Symlink(filepath.Join(src, "out"), link))
		_, err := Import(src, link)
		require.ErrorContains(t, err, "cannot be inside source")
	})

	t.Run("source named after platform inside capturesDir", func(t *testing.T) {
		parent := t.TempDir()
		src := filepath.Join(parent, p.Name)
		require.NoError(t, Export(p, src, testManifest))
		_, err := Import(src, parent)
		require.ErrorContains(t, err, "cannot be inside source")
	})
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
// a testdata directory of pkg/gpu/topology/. Captures hold host identity, and
// the repository is public: they stay local, gitignored, and are never scrubbed
// for committing. Under Bazel the test sees testdata through its data
// attribute, and in the source tree it scans .. when accessible so sibling
// packages under pkg/gpu/topology/ are checked too.
func TestNoCapturesInTestdata(t *testing.T) {
	root := "."
	if wd, err := os.Getwd(); err == nil && filepath.Base(filepath.Dir(wd)) == "topology" {
		if _, err := os.ReadDir(".."); err == nil {
			root = ".."
		}
	}
	found, err := capturesInTestdata(root)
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
	require.NoError(t, os.WriteFile(filepath.Join(root, "outside-answers.json"), []byte(`{"devices":[{}]}`), 0o644))
	require.NoError(t, os.Symlink(filepath.Join(root, "outside-answers.json"), filepath.Join(root, "testdata", "linked.json")))
	require.NoError(t, os.Symlink(root, filepath.Join(root, "testdata", "dirlink")))
	require.NoError(t, os.Symlink("nonexistent", filepath.Join(root, "testdata", "dangling")))
	require.NoError(t, os.Symlink("nonexistent", filepath.Join(root, "testdata", "dangling-capture.txt")))

	found, err := capturesInTestdata(root)
	require.NoError(t, err)
	assert.Contains(t, found, filepath.Join(root, "testdata", "p5", ManifestFile))
	assert.Contains(t, found, filepath.Join(root, "testdata", "linked.json"))
	assert.Contains(t, found, filepath.Join(root, "testdata", "dangling-capture.txt"))
	assert.NotContains(t, found, filepath.Join(root, "testdata", "dirlink"))
	assert.NotContains(t, found, filepath.Join(root, "testdata", "dangling"))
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
		switch {
		case d.Type().IsRegular():
			if data, err = os.ReadFile(name); err != nil {
				return err
			}
		case d.Type()&os.ModeSymlink != 0:
			// Under Bazel, runfiles are symlinks to source files. Follow
			// symlinks only to regular files; directories and dangling
			// symlinks are judged by name without traversing.
			if info, statErr := os.Stat(name); statErr == nil && info.Mode().IsRegular() {
				if data, err = os.ReadFile(name); err != nil {
					return err
				}
			}
		}
		if IsCaptureShaped(name, data) {
			found = append(found, name)
		}
		return nil
	})
	return found, err
}

func TestSymlinkedImportAndFindSnapshots(t *testing.T) {
	p, ok := Get("hgx-h100")
	require.True(t, ok)

	root := t.TempDir()
	realSrc := filepath.Join(root, "real-src")
	require.NoError(t, Export(p, realSrc, testManifest))

	// Replace manifest.json with a symlink pointing outside realSrc, and import
	// through a symlinked source directory into a symlinked captures root.
	outsideManifest := filepath.Join(root, "manifest.json")
	manifestBytes, err := os.ReadFile(filepath.Join(realSrc, ManifestFile))
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(outsideManifest, manifestBytes, 0o644))
	require.NoError(t, os.Remove(filepath.Join(realSrc, ManifestFile)))
	require.NoError(t, os.Symlink("../manifest.json", filepath.Join(realSrc, ManifestFile)))

	srcLink := filepath.Join(root, "src-link")
	require.NoError(t, os.Symlink(realSrc, srcLink))
	realCaptures := filepath.Join(root, "real-captures")
	require.NoError(t, os.MkdirAll(realCaptures, 0o755))
	capturesLink := filepath.Join(root, "captures-link")
	require.NoError(t, os.Symlink(realCaptures, capturesLink))

	dst, err := Import(srcLink, capturesLink)
	require.NoError(t, err)

	// Imported snapshot must load even though the source manifest was a relative symlink.
	snap, err := Load(dst)
	require.NoError(t, err)
	got, err := snap.Platform()
	require.NoError(t, err)
	assert.Equal(t, p, got)

	// FindSnapshots must follow a symlinked root.
	found, err := FindSnapshots(capturesLink)
	require.NoError(t, err)
	assert.Len(t, found, 1)
}

func TestLoadAcceptsNoneReturnAndDumpP2PStatus(t *testing.T) {
	p, ok := Get("hgx-h100")
	require.True(t, ok)

	dir := t.TempDir()
	require.NoError(t, Export(p, dir, testManifest))

	// Remove raw/nvml-pairs.json and move P2P answers into raw/nvml.json under
	// mokka-capture dump's GetP2PStatus(peer=<to>,cap=<cap>) keys, alongside a
	// Handler[T] method with "ret": "NONE".
	require.NoError(t, os.Remove(filepath.Join(dir, NVMLPairsFile)))
	rawDump, err := os.ReadFile(filepath.Join(dir, NVMLDumpFile))
	require.NoError(t, err)
	var dump NVMLDump
	require.NoError(t, json.Unmarshal(rawDump, &dump))

	dump.Devices[0].Calls["GetTemperatureV"] = DumpCall{Ret: "NONE", Value: json.RawMessage(`{"temperature":42}`)}
	dump.Devices[0].Calls["GetP2PStatus(peer=1,cap=0)"] = DumpCall{Ret: "SUCCESS", Value: json.RawMessage(`0`)}
	dump.Devices[0].Calls["GetP2PStatus(peer=1,cap=4)"] = DumpCall{Ret: "SUCCESS", Value: json.RawMessage(`1`)}
	require.NoError(t, writeJSON(filepath.Join(dir, NVMLDumpFile), dump))

	snap, err := Load(dir)
	require.NoError(t, err)
	got, err := snap.Platform()
	require.NoError(t, err)
	assert.Equal(t, OK(nvml.P2P_STATUS_OK), got.Pairs[PairKey{From: 0, To: 1}].P2P[nvml.P2P_CAPS_INDEX_READ])
	assert.Equal(t, OK(nvml.P2P_STATUS_CHIPSET_NOT_SUPPORTED), got.Pairs[PairKey{From: 0, To: 1}].P2P[nvml.P2P_CAPS_INDEX_PCI])

	t.Run("rejects self peer in dump P2P", func(t *testing.T) {
		badDir := t.TempDir()
		require.NoError(t, copyDir(dir, badDir))
		dump.Devices[0].Calls["GetP2PStatus(peer=0,cap=0)"] = DumpCall{Ret: "SUCCESS", Value: json.RawMessage(`0`)}
		require.NoError(t, writeJSON(filepath.Join(badDir, NVMLDumpFile), dump))
		_, err := Load(badDir)
		require.ErrorContains(t, err, "distinct recorded device")
	})

	t.Run("rejects out-of-range peer in dump P2P", func(t *testing.T) {
		badDir := t.TempDir()
		require.NoError(t, copyDir(dir, badDir))
		delete(dump.Devices[0].Calls, "GetP2PStatus(peer=0,cap=0)")
		dump.Devices[0].Calls["GetP2PStatus(peer=99,cap=0)"] = DumpCall{Ret: "SUCCESS", Value: json.RawMessage(`0`)}
		require.NoError(t, writeJSON(filepath.Join(badDir, NVMLDumpFile), dump))
		_, err := Load(badDir)
		require.ErrorContains(t, err, "distinct recorded device")
	})
}
