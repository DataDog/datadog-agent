// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2024-present Datadog, Inc.

//go:build linux

package symboluploader

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"mime"
	"mime/multipart"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/DataDog/jsonapi"
	"github.com/bazelbuild/rules_go/go/runfiles"
	"github.com/jarcoal/httpmock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/ebpf-profiler/libpf"
	"go.opentelemetry.io/ebpf-profiler/libpf/pfelf"
	"go.opentelemetry.io/ebpf-profiler/process"
	"go.opentelemetry.io/ebpf-profiler/remotememory"
	"go.opentelemetry.io/ebpf-profiler/reporter"

	"github.com/DataDog/datadog-agent/comp/host-profiler/symboluploader/symbol"
	"github.com/DataDog/datadog-agent/comp/host-profiler/symboluploader/symbolcopier"
	"github.com/DataDog/datadog-agent/pkg/util/elfstream"
	elf "github.com/DataDog/datadog-agent/pkg/util/safeelf"
	"github.com/DataDog/datadog-agent/pkg/zstd"
)

const (
	envBazelGoBinary = "GO_BINARY_RLOCATION"
	envBazelGoRoot   = "GO_ROOT_RLOCATION"
)

// dummyProcess implements pfelf.Process for testing purposes
type dummyProcess struct {
	pid libpf.PID
}

func (d *dummyProcess) PID() libpf.PID {
	return d.pid
}

func (d *dummyProcess) GetMachineData() process.MachineData {
	return process.MachineData{}
}

func (d *dummyProcess) IterateMappings(_ func(m process.RawMapping) bool) (uint32, error) {
	return 0, errors.New("not implemented")
}

func (d *dummyProcess) GetThreads() ([]process.ThreadInfo, error) {
	return nil, errors.New("not implemented")
}

func (d *dummyProcess) GetRemoteMemory() remotememory.RemoteMemory {
	return remotememory.RemoteMemory{}
}

func (d *dummyProcess) GetMappingFileLastModified(_ *process.RawMapping) int64 {
	return 0
}

func (d *dummyProcess) CalculateMappingFileID(m *process.RawMapping) (libpf.FileID, error) {
	return libpf.FileIDFromExecutableFile(m.Path)
}

func (d *dummyProcess) OpenMappingFile(m *process.RawMapping) (fs.File, error) {
	return os.Open(m.Path)
}

func (d *dummyProcess) Open(name string) (fs.File, error) {
	return os.Open(name)
}

func (d *dummyProcess) Close() error {
	return nil
}

func (d *dummyProcess) GetExe() (libpf.String, error) {
	str, err := os.Readlink(fmt.Sprintf("/proc/%d/exe", d.pid))
	if err != nil {
		return libpf.NullString, err
	}
	return libpf.Intern(str), nil
}

func (d *dummyProcess) GetProcessMeta(_ []process.MetaEnricher) process.Meta {
	return process.Meta{}
}

func newExecutableMetadata(t *testing.T, filePath string) *reporter.ExecutableMetadata {
	ef, err := pfelf.Open(filePath)
	require.NoError(t, err)
	defer ef.Close()

	goBuildID, err := ef.GetGoBuildID()
	require.NoError(t, err)
	fileID, err := libpf.FileIDFromExecutableFile(filePath)
	require.NoError(t, err)
	mf := libpf.NewFrameMappingFile(libpf.FrameMappingFileData{
		FileID:     fileID,
		FileName:   libpf.Intern(path.Base(filePath)),
		GnuBuildID: "",
		GoBuildID:  goBuildID,
	})
	pr := &dummyProcess{pid: libpf.PID(os.Getpid())}
	m := &process.RawMapping{
		Path: filePath,
	}
	return &reporter.ExecutableMetadata{
		MappingFile:       mf,
		Process:           pr,
		Mapping:           m,
		DebuglinkFileName: "",
	}
}

func findSymbol(f *elf.File, name string) *elf.Symbol {
	syms, err := f.Symbols()
	if err != nil {
		return nil
	}
	for _, sym := range syms {
		if sym.Name == name {
			return &sym
		}
	}
	return nil
}

func findDynamicSymbol(f *elf.File, name string) *elf.Symbol {
	syms, err := f.DynamicSymbols()
	if err != nil {
		return nil
	}
	for _, sym := range syms {
		if sym.Name == name {
			return &sym
		}
	}
	return nil
}

func checkGoPCLnTab(t *testing.T, f *elf.File, checkGoFunc bool) {
	section := f.Section(".gopclntab")
	require.NotNil(t, section)
	require.Equal(t, elf.SHT_PROGBITS, section.Type)
	data, err := section.Data()
	require.NoError(t, err)
	assert.GreaterOrEqual(t, len(data), 16)

	var quantum byte
	switch runtime.GOARCH {
	case "amd64":
		quantum = 0x1
	case "arm64":
		quantum = 0x4
	}

	expectedHeader := []byte{0xf1, 0xff, 0xff, 0xff, 0x00, 0x00, quantum, 0x08}
	assert.Equal(t, expectedHeader, data[:8])

	if checkGoFunc {
		require.NotNil(t, findSymbol(f, "go:func.*"))
	}
}

func checkRequest(t *testing.T, req *http.Request, expectedSymbolSource symbol.Source, expectedGoPCLnTab, streamed bool) {
	require.Equal(t, "POST", req.Method)
	require.NotContains(t, req.Header, "Content-Encoding")

	_, params, err := mime.ParseMediaType(req.Header.Get("Content-Type"))
	require.NoError(t, err)
	boundary, ok := params["boundary"]
	require.True(t, ok)

	mr := multipart.NewReader(req.Body, boundary)
	form, err := mr.ReadForm(1 << 20) // 1 MiB
	require.NoError(t, err)
	fhs, ok := form.File["elf_symbol_file"]
	require.True(t, ok)
	f, err := fhs[0].Open()
	require.NoError(t, err)
	defer f.Close()

	event, ok := form.File["event"]
	require.True(t, ok)
	e, err := event[0].Open()
	require.NoError(t, err)
	defer e.Close()

	// unmarshal json into map[string]string
	// check that the symbol source is correct
	result := make(map[string]string)
	err = json.NewDecoder(e).Decode(&result)
	require.NoError(t, err)
	require.Equal(t, expectedSymbolSource.String(), result["symbol_source"])

	// Only the ELF part is a zstd frame; multipart framing and JSON stay plain.
	compressed, err := io.ReadAll(f)
	require.NoError(t, err)
	require.True(t, bytes.HasPrefix(compressed, []byte{0x28, 0xb5, 0x2f, 0xfd}))
	require.Empty(t, fhs[0].Header.Get("Content-Encoding"))
	if streamed {
		require.Empty(t, fhs[0].Header.Get("Content-Length"))
	} else {
		require.Equal(t, strconv.Itoa(len(compressed)), fhs[0].Header.Get("Content-Length"))
	}
	decoded, err := zstd.Decompress(nil, compressed)
	require.NoError(t, err)
	elfFile, err := elf.NewFile(bytes.NewReader(decoded))
	require.NoError(t, err)
	defer elfFile.Close()

	if expectedGoPCLnTab || expectedSymbolSource == symbol.SourceGoPCLnTab {
		checkGoPCLnTab(t, elfFile, true)
	}

	switch expectedSymbolSource {
	case symbol.SourceDynamicSymbolTable:
		require.NotNil(t, findDynamicSymbol(elfFile, "_cgo_panic"))
	case symbol.SourceSymbolTable:
		require.NotNil(t, findSymbol(elfFile, "main.main"))
	case symbol.SourceDebugInfo:
		require.True(t, hasDWARFData(elfFile))
	}
}

func hasDWARFData(elfFile *elf.File) bool {
	hasBuildID := false
	hasDebugStr := false
	for _, section := range elfFile.Sections {
		// NOBITS indicates that the section is actually empty, regardless of the size in the
		// section header.
		if section.Type == elf.SHT_NOBITS {
			continue
		}

		if section.Name == ".note.gnu.build-id" {
			hasBuildID = true
		}

		if section.Name == ".debug_str" || section.Name == ".zdebug_str" ||
			section.Name == ".debug_str.dwo" {
			hasDebugStr = section.Size > 0
		}

		// Some files have suspicious near-empty, partially stripped sections; consider them as not
		// having DWARF data.
		// The simplest binary gcc 10 can generate ("return 0") has >= 48 bytes for each section.
		// Let's not worry about executables that may not verify this, as they would not be of
		// interest to us.
		if section.Size < 32 {
			continue
		}

		if section.Name == ".debug_info" || section.Name == ".zdebug_info" {
			return true
		}
	}

	// Some alternate debug files only have a .debug_str section. For these we want to return true.
	// Use the absence of program headers and presence of a Build ID as heuristic to identify
	// alternate debug files.
	return len(elfFile.Progs) == 0 && hasBuildID && hasDebugStr
}

func TestSymbolCompressionWindowLog(t *testing.T) {
	for _, tc := range []struct {
		size int64
		want int
	}{
		{0, 16},
		{1, 16},
		{(64 << 10) - 1, 16},
		{64 << 10, 16},
		{(64 << 10) + 1, 17},
		{1 << 20, 20},
		{(1 << 20) + 1, 21},
		{(4 << 20) - 1, 22},
		{4 << 20, 22},
		{(4 << 20) + 1, 22},
		{1 << 62, 22},
	} {
		assert.Equal(t, tc.want, symbolCompressionWindowLog(tc.size), "size=%d", tc.size)
	}
}

var testEndpoints = []string{"a.com", "b.com", "c.com", "d.com", "e.com"}

type uploaderOpts struct {
	uploadDynamicSymbols bool
	uploadGoPCLnTab      bool
	streamSymbols        bool
}

func newTestUploader(ctx context.Context, opts uploaderOpts) (*DatadogSymbolUploader, error) {
	endpoints := make([]SymbolEndpoint, 0, len(testEndpoints))
	for _, e := range testEndpoints {
		endpoints = append(endpoints, SymbolEndpoint{
			Site:   e,
			APIKey: "api_key",
		})
	}

	cfg := &SymbolUploaderConfig{
		SymbolUploaderOptions: SymbolUploaderOptions{
			Enabled:              true,
			UploadDynamicSymbols: opts.uploadDynamicSymbols,
			UploadGoPCLnTab:      opts.uploadGoPCLnTab,
			StreamSymbols:        opts.streamSymbols,
			SymbolQueryInterval:  0,
			SymbolEndpoints:      endpoints,
		},
	}
	return NewDatadogSymbolUploader(ctx, cfg)
}

type buildOptions struct {
	dynsym           bool
	symtab           bool
	debugInfos       bool
	corruptGoPCLnTab bool
}

func resolveRunfile(t *testing.T, loc string) string {
	path, err := runfiles.Rlocation(loc)
	require.NoErrorf(t, err, "resolving runfile %q", loc)
	return path
}

func buildGo(t *testing.T, tmpDir, buildID string, opts buildOptions) string {
	goBinary := "go"
	var goEnv []string

	// Use Bazel-provided Go toolchain if available
	if loc := os.Getenv(envBazelGoBinary); loc != "" {
		goBinary = resolveRunfile(t, loc)

		rootLoc := os.Getenv(envBazelGoRoot)
		require.NotEmpty(t, rootLoc, "%s must be set when %s is set", envBazelGoRoot, envBazelGoBinary)
		goRoot := filepath.Dir(resolveRunfile(t, rootLoc))

		// Keep the Go command's caches inside the test temp directory to minimize side-effects.
		goCacheDir := filepath.Join(tmpDir, "go-cache")
		goPathDir := filepath.Join(tmpDir, "gopath")
		require.NoError(t, os.MkdirAll(goCacheDir, 0o755))
		require.NoError(t, os.MkdirAll(goPathDir, 0o755))

		goEnv = append(goEnv,
			"GOTOOLCHAIN=local", // Prevent toolchain downloading
			"GOROOT="+goRoot,
			"GOCACHE="+goCacheDir,
			"GOPATH="+goPathDir,
			"GOMODCACHE="+filepath.Join(goPathDir, "pkg", "mod"),
		)
	}

	f, err := os.CreateTemp(tmpDir, "helloworld")
	require.NoError(t, err)
	defer f.Close()

	exe := f.Name()
	args := []string{"build", "-o", exe}
	ldflags := "-ldflags=-buildid=" + buildID + " "
	if opts.dynsym {
		ldflags += "-linkmode=external "
	}

	args = append(args, ldflags, "./testdata/helloworld.go")
	cmd := exec.CommandContext(t.Context(), goBinary, args...) // #nosec G204
	cmd.Env = append(cmd.Environ(), goEnv...)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "failed to build test binary with `%v`: %s\n%s", cmd.Args, err, out)

	args = []string{"-R", ".note.gnu.build-id"}
	if opts.debugInfos && !opts.symtab {
		t.Errorf("Cannot have debug infos without symtab")
	}

	if !opts.debugInfos {
		if opts.symtab {
			args = append(args, "-g")
		} else {
			args = append(args, "-S")
		}
	}
	if opts.corruptGoPCLnTab {
		corruptPCLnTab(t, exe)
	}
	args = append(args, exe)
	cmd = exec.CommandContext(t.Context(), "objcopy", args...)
	out, err = cmd.CombinedOutput()
	require.NoError(t, err, "failed to strip test binary with `%v`: %s\n%s", cmd.Args, err, out)

	return exe
}

func corruptPCLnTab(t *testing.T, path string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	require.NoError(t, err)
	defer f.Close()
	ef, err := elf.NewFile(f)
	require.NoError(t, err)
	defer ef.Close()

	// Corrupt the header before stripping symbols. The external linker may
	// put the table in a different section or merge it with other data.
	pcln := findSymbol(ef, "runtime.pclntab")
	require.NotNil(t, pcln, "unstripped fixture must have a pclntab symbol")
	for _, p := range ef.Progs {
		if p.Type == elf.PT_LOAD && pcln.Value >= p.Vaddr && pcln.Value-p.Vaddr < p.Filesz {
			_, err := f.WriteAt([]byte{0}, int64(p.Off+pcln.Value-p.Vaddr))
			require.NoError(t, err)
			return
		}
	}
	t.Fatal("pclntab header is not in a file-backed ELF segment")
}

func buildSymbolQueryResponse(t *testing.T, buildID string, symbolSource symbol.Source) string {
	var symbolFiles []SymbolFile
	if symbolSource != symbol.SourceNone {
		symbolFiles = []SymbolFile{
			{
				ID:           "1",
				BuildID:      buildID,
				SymbolSource: symbolSource.String(),
				BuildIDType:  "go_build_id",
			},
		}
	}
	r, err := jsonapi.Marshal(&symbolFiles)
	require.NoError(t, err)
	return string(r)
}

func registerResponders(t *testing.T, buildID string) []chan *http.Request {
	channels := make([]chan *http.Request, 0, len(testEndpoints))
	symbolSources := []symbol.Source{symbol.SourceNone, symbol.SourceDynamicSymbolTable, symbol.SourceSymbolTable, symbol.SourceGoPCLnTab, symbol.SourceDebugInfo}
	for i, e := range testEndpoints {
		c := make(chan *http.Request, 1)
		channels = append(channels, c)
		httpmock.RegisterResponder("POST", buildSymbolQueryURL(e),
			httpmock.NewStringResponder(200, buildSymbolQueryResponse(t, buildID, symbolSources[i])))
		httpmock.RegisterResponder("POST", buildSourcemapIntakeURL(e),
			func(req *http.Request) (*http.Response, error) {
				// Read request body before sending response otherwise client will receive the response before having sent all the data
				b, err := io.ReadAll(req.Body)
				if err != nil {
					return nil, err
				}
				req.Body = io.NopCloser(bytes.NewReader(b))
				select {
				case c <- req:
					return httpmock.NewStringResponse(200, ""), nil
				default:
					return nil, errors.New("unexpected duplicate symbol upload")
				}
			})
	}
	return channels
}

// captureUploadReports routes slog.Default to a JSON buffer, so tests can
// assert on symbol upload reports.
func captureUploadReports(t *testing.T) *bytes.Buffer {
	t.Helper()
	buf := &bytes.Buffer{}
	slog.SetDefault(slog.New(slog.NewJSONHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("logs:\n%s", buf.String())
		}
	})
	return buf
}

func uploadReportCounts(t *testing.T, buf *bytes.Buffer) map[string]int {
	t.Helper()
	counts := make(map[string]int)
	for line := range bytes.Lines(buf.Bytes()) {
		var record map[string]any
		require.NoError(t, json.Unmarshal(line, &record))
		if record["msg"] != "Symbol Upload Report" {
			continue
		}
		for key, value := range record {
			reason, ok := strings.CutPrefix(key, "status_by_reason.")
			if !ok {
				continue
			}
			if reason, ok = strings.CutSuffix(reason, ".count"); ok {
				count, isNumber := value.(float64)
				require.True(t, isNumber, "non-numeric count for %s", key)
				counts[reason] += int(count)
			}
		}
	}
	return counts
}

//nolint:tparallel
func TestSymbolUpload(t *testing.T) {
	t.Parallel()
	t.Run("objcopy", func(t *testing.T) { testSymbolUpload(t, false) })
	t.Run("stream", func(t *testing.T) { testSymbolUpload(t, true) })
}

func testSymbolUpload(t *testing.T, streamSymbols bool) {
	httpmock.Activate()
	defer httpmock.DeactivateAndReset()

	slog.SetLogLoggerLevel(slog.LevelDebug)
	buildID := "some_go_build_id"
	var channels []chan *http.Request
	resetResponders := func(t *testing.T) {
		// A failed subtest may leave captured requests unread.
		httpmock.Reset()
		channels = registerResponders(t, buildID)
	}

	checkUploads := func(t *testing.T, expectedSymbolSource symbol.Source, expectedGoPCLnTab bool, expectedUploads []bool) {
		callCountInfo := httpmock.GetCallCountInfo()
		for i, e := range testEndpoints {
			assert.Equal(t, 1, callCountInfo["POST "+buildSymbolQueryURL(e)])
			if expectedUploads[i] {
				require.Equal(t, 1, callCountInfo["POST "+buildSourcemapIntakeURL(e)])
				select {
				case req := <-channels[i]:
					checkRequest(t, req, expectedSymbolSource, expectedGoPCLnTab, streamSymbols)
				default:
					t.Fatalf("no captured upload for endpoint %s", buildSourcemapIntakeURL(e))
				}
			} else {
				assert.Equal(t, 0, callCountInfo["POST "+buildSourcemapIntakeURL(e)])
			}
		}
	}

	goExeNoSymbols := buildGo(t, t.TempDir(), buildID, buildOptions{dynsym: false, symtab: false, debugInfos: false})
	goExeyDynsym := buildGo(t, t.TempDir(), buildID, buildOptions{dynsym: true, symtab: false, debugInfos: false})
	goExeSymtab := buildGo(t, t.TempDir(), buildID, buildOptions{dynsym: true, symtab: true, debugInfos: false})
	goExeDebugInfos := buildGo(t, t.TempDir(), buildID, buildOptions{dynsym: true, symtab: true, debugInfos: true})
	goExeyDynsymCorruptGoPCLnTab := buildGo(t, t.TempDir(), buildID, buildOptions{dynsym: true, symtab: false, debugInfos: false, corruptGoPCLnTab: true})
	goExeDebugInfosCorruptGoPCLnTab := buildGo(t, t.TempDir(), buildID, buildOptions{dynsym: true, symtab: true, debugInfos: true, corruptGoPCLnTab: true})

	t.Run("No symbol upload if no symbols", func(t *testing.T) {
		reports := captureUploadReports(t)
		resetResponders(t)
		uploader, err := newTestUploader(t.Context(), uploaderOpts{streamSymbols: streamSymbols})
		require.NoError(t, err)
		uploader.Start(t.Context())

		uploader.UploadSymbols(newExecutableMetadata(t, goExeNoSymbols))
		uploader.Stop()

		assert.Equal(t, 0, httpmock.GetTotalCallCount())
		require.Equal(t, map[string]int{reasonNoDebugSymbols: 1}, uploadReportCounts(t, reports))
	})

	t.Run("Upload if symtab", func(t *testing.T) {
		reports := captureUploadReports(t)
		resetResponders(t)
		uploader, err := newTestUploader(t.Context(), uploaderOpts{streamSymbols: streamSymbols})
		require.NoError(t, err)
		uploader.Start(t.Context())

		execMeta := newExecutableMetadata(t, goExeSymtab)
		uploader.UploadSymbols(execMeta)
		uploader.Stop()

		checkUploads(t, symbol.SourceSymbolTable, false, []bool{true, true, false, false, false})
		require.Equal(t, map[string]int{reasonQueried: len(testEndpoints), reasonUploaded: 1}, uploadReportCounts(t, reports))

		uploader.UploadSymbols(execMeta)
		uploader.reporter.flush()
		require.Equal(t, map[string]int{reasonQueried: len(testEndpoints), reasonUploaded: 1, reasonAlreadyUploaded: 1},
			uploadReportCounts(t, reports))
	})

	t.Run("Upload if debug info", func(t *testing.T) {
		reports := captureUploadReports(t)
		resetResponders(t)
		uploader, err := newTestUploader(t.Context(), uploaderOpts{streamSymbols: streamSymbols})
		require.NoError(t, err)
		uploader.Start(t.Context())

		uploader.UploadSymbols(newExecutableMetadata(t, goExeDebugInfos))
		uploader.Stop()

		checkUploads(t, symbol.SourceDebugInfo, false, []bool{true, true, true, true, false})
		require.Equal(t, map[string]int{reasonQueried: len(testEndpoints), reasonUploaded: 1}, uploadReportCounts(t, reports))
	})

	t.Run("No upload if dynamic symbols", func(t *testing.T) {
		reports := captureUploadReports(t)
		resetResponders(t)
		uploader, err := newTestUploader(t.Context(), uploaderOpts{streamSymbols: streamSymbols})
		require.NoError(t, err)
		uploader.Start(t.Context())

		uploader.UploadSymbols(newExecutableMetadata(t, goExeyDynsym))
		uploader.Stop()

		assert.Equal(t, 0, httpmock.GetTotalCallCount())
		require.Equal(t, map[string]int{reasonNoDebugSymbols: 1}, uploadReportCounts(t, reports))
	})

	t.Run("Upload if dynamic symbols when enabled", func(t *testing.T) {
		reports := captureUploadReports(t)
		resetResponders(t)
		uploader, err := newTestUploader(t.Context(), uploaderOpts{streamSymbols: streamSymbols, uploadDynamicSymbols: true})
		require.NoError(t, err)
		uploader.Start(t.Context())

		uploader.UploadSymbols(newExecutableMetadata(t, goExeyDynsym))
		uploader.Stop()

		checkUploads(t, symbol.SourceDynamicSymbolTable, false, []bool{true, false, false, false, false})
		require.Equal(t, map[string]int{reasonQueried: len(testEndpoints), reasonUploaded: 1}, uploadReportCounts(t, reports))
	})

	t.Run("Upload pclntab when enabled", func(t *testing.T) {
		reports := captureUploadReports(t)
		resetResponders(t)
		uploader, err := newTestUploader(t.Context(), uploaderOpts{streamSymbols: streamSymbols, uploadGoPCLnTab: true})
		require.NoError(t, err)
		uploader.Start(t.Context())

		uploader.UploadSymbols(newExecutableMetadata(t, goExeNoSymbols))
		uploader.Stop()

		checkUploads(t, symbol.SourceGoPCLnTab, true, []bool{true, true, true, false, false})
		require.Equal(t, map[string]int{reasonQueried: len(testEndpoints), reasonUploaded: 1}, uploadReportCounts(t, reports))
	})

	t.Run("Upload debug infos if pclntab is corrupted", func(t *testing.T) {
		reports := captureUploadReports(t)
		resetResponders(t)
		uploader, err := newTestUploader(t.Context(), uploaderOpts{streamSymbols: streamSymbols, uploadGoPCLnTab: true})
		require.NoError(t, err)
		uploader.Start(t.Context())

		uploader.UploadSymbols(newExecutableMetadata(t, goExeDebugInfosCorruptGoPCLnTab))
		uploader.Stop()

		checkUploads(t, symbol.SourceDebugInfo, false, []bool{true, true, true, true, false})
		require.Equal(t, map[string]int{reasonQueried: len(testEndpoints), reasonUploaded: 1}, uploadReportCounts(t, reports))
	})

	t.Run("Upload dynamic symbols if pclntab is corrupted and only dyn sym when enabled", func(t *testing.T) {
		reports := captureUploadReports(t)
		resetResponders(t)
		uploader, err := newTestUploader(t.Context(), uploaderOpts{streamSymbols: streamSymbols, uploadDynamicSymbols: true, uploadGoPCLnTab: true})
		require.NoError(t, err)
		uploader.Start(t.Context())

		uploader.UploadSymbols(newExecutableMetadata(t, goExeyDynsymCorruptGoPCLnTab))
		uploader.Stop()

		checkUploads(t, symbol.SourceDynamicSymbolTable, false, []bool{true, false, false, false, false})
		require.Equal(t, map[string]int{reasonQueried: len(testEndpoints), reasonUploaded: 1}, uploadReportCounts(t, reports))
	})

	t.Run("No symbol upload if pclntab is corrupted and only dynsym", func(t *testing.T) {
		reports := captureUploadReports(t)
		resetResponders(t)
		uploader, err := newTestUploader(t.Context(), uploaderOpts{streamSymbols: streamSymbols, uploadGoPCLnTab: true})
		require.NoError(t, err)
		uploader.Start(t.Context())

		uploader.UploadSymbols(newExecutableMetadata(t, goExeyDynsymCorruptGoPCLnTab))
		uploader.Stop()

		checkUploads(t, symbol.SourceNone, false, []bool{false, false, false, false, false})
		require.Equal(t, map[string]int{reasonQueried: len(testEndpoints), reasonGoPCLnTabError: 1}, uploadReportCounts(t, reports))
	})

	t.Run("Report skipped upload when no endpoint needs symbols", func(t *testing.T) {
		tests := []struct {
			name       string
			backend    SymbolQueryResult
			wantCounts map[string]int
		}{
			{"existing symbols", SymbolQueryResult{SymbolSource: symbol.SourceDebugInfo}, map[string]int{reasonExistingSymbols: 1}},
			{"query error", SymbolQueryResult{Err: errors.New("query failed")}, map[string]int{}},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				reports := captureUploadReports(t)
				uploader, err := newTestUploader(t.Context(), uploaderOpts{streamSymbols: streamSymbols})
				require.NoError(t, err)
				e, err := symbol.NewElfFromDisk(goExeSymtab)
				require.NoError(t, err)

				uploader.uploadWorker(t.Context(), ElfWithBackendSources{Elf: e, BackendSymbolSources: []SymbolQueryResult{tt.backend}})
				uploader.reporter.flush()

				require.Equal(t, tt.wantCounts, uploadReportCounts(t, reports))
			})
		}
	})
}

// memProcess serves its mappings from memory rather than from files, as
// systemProcess does for the vdso.
type memProcess struct {
	dummyProcess
	mappings fstest.MapFS
}

func (p *memProcess) OpenMappingFile(m *process.RawMapping) (fs.File, error) {
	return p.mappings.Open(m.Path)
}

func TestElfFromMemoryMapping(t *testing.T) {
	data, err := os.ReadFile(buildGo(t, t.TempDir(), "test", buildOptions{}))
	require.NoError(t, err)

	t.Run("vdso", func(t *testing.T) {
		pr := &memProcess{mappings: fstest.MapFS{process.VdsoPathName: {Data: data}}}
		m := &process.RawMapping{Path: process.VdsoPathName}
		e, err := symbol.NewElfFromMapping(m, "", "", libpf.FileID{}, pr)
		require.NoError(t, err)

		// The vdso has no backing file, so its content is dumped to a temporary file.
		assert.Empty(t, e.SymbolPathOnDisk())
		assert.Equal(t, int64(len(data)), e.GetSize())
		dump, err := e.DumpElfData()
		require.NoError(t, err)
		got, err := os.ReadFile(dump)
		require.NoError(t, err)
		assert.Equal(t, data, got)
		// Streaming reads it from memory instead.
		reader, size, err := e.SymbolReader()
		require.NoError(t, err)
		got, err = io.ReadAll(io.NewSectionReader(reader, 0, size))
		require.NoError(t, err)
		assert.Equal(t, data, got)

		e.Close()
		_, err = os.Stat(dump)
		assert.ErrorIs(t, err, fs.ErrNotExist)
	})

	t.Run("other mappings need a backing file", func(t *testing.T) {
		pr := &memProcess{mappings: fstest.MapFS{"helloworld": {Data: data}}}
		m := &process.RawMapping{Path: "helloworld"}
		_, err := symbol.NewElfFromMapping(m, "", "", libpf.FileID{}, pr)
		require.Error(t, err)
	})
}

// A separate debug file holds the Go tables as NOBITS, so the stream reads them
// from the executable.
func TestSymbolStreamReadsGoTablesFromExecutable(t *testing.T) {
	exe := buildGo(t, t.TempDir(), "stream_build_id", buildOptions{dynsym: true, symtab: true, debugInfos: true})
	debugFile := exe + ".debug"
	out, err := exec.CommandContext(t.Context(), "objcopy", "--only-keep-debug", exe, debugFile).CombinedOutput()
	require.NoError(t, err, "%s", out)
	e, err := symbol.NewElfFromDisk(exe)
	require.NoError(t, err)
	defer e.Close()
	goInfo, err := e.GoPCLnTab()
	require.NoError(t, err)
	input, err := os.Open(debugFile)
	require.NoError(t, err)
	defer input.Close()
	stat, err := input.Stat()
	require.NoError(t, err)

	stream, err := symbolcopier.NewSymbolStream(t.Context(), input, stat.Size(), e, goInfo, nil)
	require.NoError(t, err)
	var exported bytes.Buffer
	require.NoError(t, stream.Write(t.Context(), &exported))
	f, err := elf.NewFile(bytes.NewReader(exported.Bytes()))
	require.NoError(t, err)
	checkGoPCLnTab(t, f, true)
	data, err := f.Section(".gopclntab").Data()
	require.NoError(t, err)
	require.Equal(t, goInfo.Data, data)
}

// Verify that the symbol uploader transport has the same exported fields as http.DefaultTransport
// when HTTP/2 is disabled
func TestTransport(t *testing.T) {
	cfg := &SymbolUploaderConfig{
		SymbolUploaderOptions: SymbolUploaderOptions{
			Enabled:         true,
			UseHTTP2:        false, // This forces creation of custom transport
			SymbolEndpoints: []SymbolEndpoint{{Site: "test.com", APIKey: "key"}},
		},
		Version: "test",
	}

	uploader, err := NewDatadogSymbolUploader(t.Context(), cfg)
	require.NoError(t, err)

	customTransport, ok := uploader.client.Transport.(*http.Transport)
	require.True(t, ok, "Expected custom transport to be *http.Transport")

	defaultTransport, ok := http.DefaultTransport.(*http.Transport)
	require.True(t, ok, "Expected http.DefaultTransport to be *http.Transport")

	// Use reflection to compare all exported fields
	customValue := reflect.ValueOf(customTransport).Elem()
	defaultValue := reflect.ValueOf(defaultTransport).Elem()
	customType := customValue.Type()

	for i := range customType.NumField() {
		field := customType.Field(i)
		if !field.IsExported() {
			continue
		}

		customFieldValue := customValue.Field(i)
		defaultFieldValue := defaultValue.Field(i)

		// Special handling for intentionally different fields
		switch field.Name {
		case "TLSNextProto":
			// TLSNextProto should be an empty map in custom transport to disable HTTP/2
			assert.NotNil(t, customFieldValue.Interface(), "TLSNextProto should not be nil")
			assert.Equal(t, 0, customFieldValue.Len(), "TLSNextProto should be empty map")
		case "ForceAttemptHTTP2":
			// ForceAttemptHTTP2 should be false in custom transport to disable HTTP/2
			assert.False(t, customFieldValue.Bool(), "ForceAttemptHTTP2 should be false to disable HTTP/2")
		case "TLSClientConfig":
			// TLSClientConfig should be nil in custom transport
			// The default transport might have a non-nil value if the default transport
			// was used in another test (for example through the default http client)
			assert.Nil(t, customFieldValue.Interface(), "TLSClientConfig should be nil")
		default:
			if customFieldValue.Kind() == reflect.Func {
				assert.Equal(t, defaultFieldValue.Pointer(), customFieldValue.Pointer(), "Function field %s should match", field.Name)
				continue
			}
			if !customFieldValue.CanInterface() || !defaultFieldValue.CanInterface() {
				assert.Failf(t, "Cannot compare field %s", field.Name)
				continue
			}
			assert.Equal(t, defaultFieldValue.Interface(), customFieldValue.Interface(),
				"Field %s should match default transport", field.Name)
		}
	}
}

func TestNewDatadogSymbolUploaderPropagatesReportConfig(t *testing.T) {
	tests := []struct {
		name         string
		report       ReportConfig
		wantInterval time.Duration
		wantMax      int
	}{
		{"explicit positive", ReportConfig{Interval: 30, MaxPathsPerReport: 7}, 30 * time.Second, 7},
		{"zero value", ReportConfig{}, DefaultReportInterval, DefaultReportMaxPathsPerReport},
		{"negative", ReportConfig{Interval: -1, MaxPathsPerReport: -1}, DefaultReportInterval, DefaultReportMaxPathsPerReport},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := &SymbolUploaderConfig{
				SymbolUploaderOptions: SymbolUploaderOptions{
					Enabled:         true,
					SymbolEndpoints: []SymbolEndpoint{{Site: "test.com", APIKey: "key"}},
					Report:          tt.report,
				},
				Version: "test",
			}

			uploader, err := NewDatadogSymbolUploader(t.Context(), cfg)
			require.NoError(t, err)

			require.Equal(t, tt.wantInterval, uploader.reporter.interval)
			require.Equal(t, tt.wantMax, uploader.reporter.infoRep.maxPaths)
			require.Equal(t, tt.wantMax, uploader.reporter.errRep.maxPaths)
		})
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// With one endpoint, streaming needs neither objcopy nor a temporary directory.
// With more, a slow or failing endpoint doesn't hold back the others. Either
// way, it reads the file that was inspected rather than its path, and reports
// what it can't export.
func TestStreamSymbols(t *testing.T) {
	exe := buildGo(t, t.TempDir(), "stream_build_id", buildOptions{dynsym: true, symtab: true, debugInfos: true})
	e, err := symbol.NewElfFromDisk(exe)
	require.NoError(t, err)
	defer e.Close()
	require.NoError(t, os.Remove(exe))

	reports := captureUploadReports(t)
	t.Setenv("PATH", "")
	t.Setenv("TMPDIR", filepath.Join(t.TempDir(), "missing"))
	uploader, err := newTestUploader(t.Context(), uploaderOpts{streamSymbols: true})
	require.NoError(t, err)
	requests := make(chan *http.Request, 1)
	var received chan struct{} // Closed once the healthy endpoint has the whole body.
	uploader.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if strings.Contains(req.URL.Host, testEndpoints[0]) {
			<-received // Without reading the body.
			return nil, errors.New("endpoint unavailable")
		}
		body, err := io.ReadAll(req.Body)
		if err != nil {
			return nil, err
		}
		req.Body = io.NopCloser(bytes.NewReader(body))
		requests <- req
		close(received)
		return httpmock.NewStringResponse(http.StatusOK, ""), nil
	})

	received = make(chan struct{})
	require.True(t, uploader.upload(t.Context(), e, []int{1}))
	checkRequest(t, <-requests, symbol.SourceDebugInfo, false, true)
	// Two endpoints need a temporary file.
	require.False(t, uploader.upload(t.Context(), e, []int{0, 1}))

	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	received = make(chan struct{})
	require.False(t, uploader.upload(t.Context(), e, []int{0, 1}))
	checkRequest(t, <-requests, symbol.SourceDebugInfo, false, true)
	left, err := os.ReadDir(tmp)
	require.NoError(t, err)
	require.Empty(t, left)

	// A test ELF without an open file makes planning panic.
	missing := symbol.NewElfForTest("/missing", runtime.GOARCH, "build-id", "", libpf.FileID{})
	require.False(t, uploader.upload(t.Context(), missing, []int{0}))
	uploader.reportExtractError(missing, fmt.Errorf("unsupported input: %w", elfstream.ErrUnsupported))
	uploader.reporter.flush()
	require.Equal(t, map[string]int{reasonUploaded: 1, reasonExtractError: 2, reasonIntakeError: 1, reasonUnsupportedELF: 1}, uploadReportCounts(t, reports))
}
