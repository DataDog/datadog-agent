// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

// Package otelthreadctx resolves and reads the OpenTelemetry thread context a
// process publishes per thread (OTEP 4947), once its process context (OTEP 4719)
// told how. It is shared by the eBPF probe, which resolves the layout here and
// reads records in eBPF, and by the ptracer, which does both here. It stays free
// of agent dependencies so that the ptracer, which ships in cws-instrumentation,
// can link it.
package otelthreadctx

import (
	"bufio"
	"debug/elf" //nolint:depguard
	"encoding/binary"
	"errors"
	"fmt"
	"iter"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"go.opentelemetry.io/ebpf-profiler/libc"
	"go.opentelemetry.io/ebpf-profiler/libpf"
	"go.opentelemetry.io/ebpf-profiler/libpf/pfelf"
	"go.opentelemetry.io/ebpf-profiler/remotememory"
	"go.opentelemetry.io/ebpf-profiler/tls"

	"github.com/DataDog/datadog-agent/pkg/security/otelprocessctx"
	"github.com/DataDog/datadog-agent/pkg/security/probe/procfs/procmaps"
)

const (
	// otelTLSSymbolName is the TLS symbol name defined by OTel spec PR #4947.
	otelTLSSymbolName = "otel_thread_ctx_v1"
	// otelTLSExportSize is the expected size of otel_thread_ctx_v1: it holds a
	// pointer to the active Thread Local Context Record, not the record itself.
	otelTLSExportSize = 8

	// otelNodeJSTLSSymbolName is the TLS symbol the Node.js writer publishes
	// instead, holding a discovery struct rather than a record pointer.
	otelNodeJSTLSSymbolName = "otel_thread_ctx_nodejs_v1"
	otelNodeJSTLSExportSize = 32

	// otelRuntimeNative is a runtime using ELF thread-local storage (C, C++,
	// Rust, Java/JNI, ...).
	otelRuntimeNative uint32 = 0

	// otelRuntimeGolang is the Go runtime, which carries thread-level context in
	// pprof labels instead. Never registered: a Go process publishes a process
	// context like any other, but exports no thread-local for this to read, so it
	// resolves to nothing and the pprof label reader has it. Kept as the mirror of
	// OTEL_RUNTIME_GOLANG in pkg/security/ebpf/c/include/constants/enums.h.
	//nolint:unused
	otelRuntimeGolang uint32 = 1

	// otelRuntimeNodeJS is the Node.js runtime, which hangs its records off the
	// asynchronous context rather than the thread.
	otelRuntimeNodeJS uint32 = 2
)

// otelSupportedTaggedSize is the only width of a V8 tagged word the reader is
// supported for.
const otelSupportedTaggedSize = 8

// otelV8Layout is what walking from the Node.js discovery struct to a record
// takes.
type otelV8Layout struct {
	taggedSize               uint16
	jsMapTableOffset         uint16
	orderedHashMapHeaderSize uint16
}

// otelNodeJSSchemaVersion is one schema version the Node.js writer may
// announce, and the V8 layout it implies.
type otelNodeJSSchemaVersion struct {
	// prefix is matched against the process context's announced schema
	// version, e.g. "nodejs_v1" matches the development version
	// "nodejs_v1_dev".
	prefix string
	layout otelV8Layout
}

// otelNodeJSSchemaVersions lists every Node.js writer schema this resolver
// understands.
var otelNodeJSSchemaVersions = []otelNodeJSSchemaVersion{
	{
		prefix: "nodejs_v1",
		layout: otelV8Layout{
			taggedSize:               otelSupportedTaggedSize,
			jsMapTableOffset:         0x18,
			orderedHashMapHeaderSize: 0x10,
		},
	},
}

// otelNodeJSSchemaFor returns the entry of otelNodeJSSchemaVersions whose
// prefix matches schema.
func otelNodeJSSchemaFor(schema string) (otelNodeJSSchemaVersion, bool) {
	for _, v := range otelNodeJSSchemaVersions {
		if strings.HasPrefix(schema, v.prefix) {
			return v, true
		}
	}
	return otelNodeJSSchemaVersion{}, false
}

// otelWriter is the thread context writer a process publishes with: which TLS
// symbol holds its entry point, and what reading through it takes.
type otelWriter struct {
	symbolName  string
	symbolSize  uint64
	runtimeLang uint32
	v8          otelV8Layout
}

var otelNativeWriter = otelWriter{
	symbolName:  otelTLSSymbolName,
	symbolSize:  otelTLSExportSize,
	runtimeLang: otelRuntimeNative,
}

// LayoutValueSize is the serialized size of struct otel_tls_t in
// pkg/security/ebpf/c/include/structs/span_context.h.
const LayoutValueSize = 48

// otelDTVInfo describes how to walk the Dynamic Thread Vector (DTV) for a
// process's libc. The signed fields here and in Layout must stay
// 64-bit to match struct otel_dtv_info_t / otel_tls_t in
// structs/span_context.h, which explains why.
type otelDTVInfo struct {
	// offset is the offset of the DTV pointer from the thread pointer base.
	offset int64
	// multiplier is the size of each DTV entry in bytes (16 glibc / 8 musl).
	multiplier uint32
}

// Layout is everything a reader needs to read otel_thread_ctx_v1 for one
// process at trace time: the eBPF probe gets it serialized as struct
// otel_tls_t, the ptracer reads through it with ReadRecord.
type Layout struct {
	// runtimeLang is the otel_runtime_language enum: Go processes use the
	// pprof-labels reader rather than TLS.
	runtimeLang uint32
	// moduleID is the TLS module ID for dynamic TLS, or 0 for static TLS.
	moduleID uint32
	// tlsOffset is TP-relative (static TLS, moduleID == 0) or the offset
	// within the module's TLS block (dynamic TLS, moduleID != 0).
	tlsOffset int64
	// dtvInfo locates the DTV for dynamic TLS (unused when moduleID == 0).
	dtvInfo otelDTVInfo
	// v8 is what the walk from the discovery struct takes (Node.js only).
	v8 otelV8Layout
}

// Serialize serializes res as struct otel_tls_t.
func (res Layout) Serialize() []byte {
	buf := make([]byte, LayoutValueSize)
	binary.NativeEndian.PutUint32(buf[0:4], res.runtimeLang)
	binary.NativeEndian.PutUint32(buf[4:8], res.moduleID)
	binary.NativeEndian.PutUint64(buf[8:16], uint64(res.tlsOffset))
	binary.NativeEndian.PutUint64(buf[16:24], uint64(res.dtvInfo.offset))
	binary.NativeEndian.PutUint32(buf[24:28], res.dtvInfo.multiplier)
	// buf[28:32] is dtv_info._pad, intentionally left zero.
	binary.NativeEndian.PutUint16(buf[32:34], res.v8.taggedSize)
	binary.NativeEndian.PutUint16(buf[34:36], res.v8.jsMapTableOffset)
	binary.NativeEndian.PutUint16(buf[36:38], res.v8.orderedHashMapHeaderSize)
	// buf[38:48] is otel_v8_layout_t._pad, intentionally left zero.
	return buf
}

// otelTLSModule is the mapped ELF object exporting otel_thread_ctx_v1, with
// the load bias needed to turn its ELF addresses into live ones.
type otelTLSModule struct {
	path     string
	loadBias uint64
	file     *pfelf.File
}

// otelMappedObject is one distinct file-backed object of the target's address
// space that could export otel_thread_ctx_v1. Its first executable mapping is
// both what marks it as loaded code and the anchor elfLoadBias needs.
type otelMappedObject struct {
	path string
	exec procmaps.MapsEntry
}

// Target holds per-pid state for OTel TLS resolution. The maps
// fields memoize /proc/<pid>/maps, needed both to find the module exporting
// otel_thread_ctx_v1 and to find the libc the DTV layout comes from.
//
// One instance is reused across resolutions: every field is reset by Reset(),
// while the mapsObjects backing array is kept.
type Target struct {
	// procRoot is the mount point of the procfs pid lives in.
	procRoot string

	pid     uint32
	pidStr  string
	exePath string
	exeErr  error
	exeDone bool

	mapsObjects []otelMappedObject
	mapsErr     error
	mapsDone    bool
	// procCtxAddr is the address of the OTel process context header
	procCtxAddr uint64
}

// NewTarget returns a target resolving processes through the procfs mounted at
// procRoot. Bind it to a process with Reset.
func NewTarget(procRoot string) *Target {
	return &Target{procRoot: procRoot}
}

func (p *Target) resetMapsObjects() {
	clear(p.mapsObjects)
	p.mapsObjects = p.mapsObjects[:0]
}

// Reset rebinds the target to pid, dropping everything memoized for the
// previous one. The backing array of mapsObjects survives, so it still holds
// the previous target's paths past the new length until they are overwritten.
func (p *Target) Reset(pid uint32) {
	p.pid = pid
	p.pidStr = strconv.FormatUint(uint64(pid), 10)
	p.exePath = ""
	p.exeErr = nil
	p.exeDone = false
	p.resetMapsObjects()
	p.mapsErr = nil
	p.mapsDone = false
	p.procCtxAddr = 0
}

// ResolveLayout resolves the otel_thread_ctx_v1's access model from its
// defining ELF object (tls.Resolve), then reads the loader-resolved GOT/TLSDESC
// slot from the live process (locateOTelTLS).
func (p *Target) ResolveLayout(procCtx otelprocessctx.ProcessContext) (Layout, error) {
	// The writer is picked from what the process itself published, not its
	// tracer's reported language: see otelWriterFrom.
	writer, err := otelWriterFrom(procCtx)

	if err != nil {
		return Layout{}, err
	}
	module, sym, err := p.findOTelTLSModule(writer.symbolName)
	if err != nil {
		return Layout{}, err
	}
	defer module.file.Close()

	if sym.Size != writer.symbolSize {
		return Layout{}, fmt.Errorf("%w: TLS export has wrong size %d", ErrMalformed, sym.Size)
	}
	tlsVar, err := tls.Resolve(module.file, sym)
	if err != nil {
		return Layout{}, fmt.Errorf("%w: %w", ErrUnsupported, err)
	}

	res, err := p.locateOTelTLS(module.loadBias, tlsVar)
	if err != nil {
		return Layout{}, err
	}
	res.runtimeLang = writer.runtimeLang
	res.v8 = writer.v8
	return res, nil
}

// AttributeKeys reads the attribute key names out of procCtx. Their absence
// means the process isn't using the TLS reader (e.g. it's a Go process, handled
// instead by the pprof labels reader).
func AttributeKeys(procCtx otelprocessctx.ProcessContext) ([]string, error) {
	attributeKeys, err := otelprocessctx.KeyAttributeKeyMap(procCtx)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrNotApplicable, err)
	}
	return attributeKeys, nil
}

// otelWriterFrom works out which thread context writer a process publishes with.
func otelWriterFrom(procCtx otelprocessctx.ProcessContext) (otelWriter, error) {
	schema, _ := otelprocessctx.KeySchemaVersion(procCtx)
	nodeJSSchema, ok := otelNodeJSSchemaFor(schema)
	if !ok {
		return otelNativeWriter, nil
	}

	return otelWriter{
		symbolName:  otelNodeJSTLSSymbolName,
		symbolSize:  otelNodeJSTLSExportSize,
		runtimeLang: otelRuntimeNodeJS,
		v8:          nodeJSSchema.layout,
	}, nil
}

// ProcessContext reads the OTel process context of the target, which the maps
// parse the module lookup does anyway has already located. It returns (nil,
// nil) when the process publishes no OTEL_CTX mapping.
func (p *Target) ProcessContext() (otelprocessctx.ProcessContext, error) {
	if _, err := p.tlsCandidateObjects(); err != nil {
		return nil, err
	}
	if p.procCtxAddr == 0 {
		return nil, nil
	}

	mem, err := procmaps.OpenMem(p.procRoot, p.pid)
	if err != nil {
		return nil, err
	}
	defer mem.Close()

	procCtx, err := otelprocessctx.Read(mem, p.procCtxAddr)
	if err != nil {
		return nil, err
	}
	return procCtx, nil
}

// exe returns the resolved target of /proc/<pid>/exe, memoized.
func (p *Target) exe() (string, error) {
	if !p.exeDone {
		p.exeDone = true
		exePath, err := os.Readlink(filepath.Join(p.procRoot, p.pidStr, "exe"))
		if err != nil {
			p.exeErr = fmt.Errorf("resolve /proc/%s/exe: %w", p.pidStr, err)
		} else {
			p.exePath = stripDeletedMapsSuffix(exePath)
		}
	}
	return p.exePath, p.exeErr
}

func (p *Target) fsPath(path string) string {
	return filepath.Join(p.procRoot, p.pidStr, "root", path)
}

func (p *Target) maps() (iter.Seq[procmaps.MapsEntry], func() error) {
	var iterErr error
	seq := func(yield func(v procmaps.MapsEntry) bool) {
		mapsPath := filepath.Join(p.procRoot, p.pidStr, "maps")
		file, err := os.Open(mapsPath)
		if err != nil {
			iterErr = fmt.Errorf("open %s: %w", mapsPath, err)
			return
		}
		defer file.Close()

		scanner := bufio.NewScanner(file)
		scanner.Buffer(make([]byte, 128), bufio.MaxScanTokenSize)
		for scanner.Scan() {
			if entry, ok := procmaps.ParseMapsLine(scanner.Bytes()); ok {
				if !yield(entry) {
					return
				}
			}
		}
		if err := scanner.Err(); err != nil {
			iterErr = fmt.Errorf("scan %s: %w", mapsPath, err)
			return
		}
	}
	return seq, func() error { return iterErr }
}

func (p *Target) tlsCandidateObjects() ([]otelMappedObject, error) {
	if p.mapsDone {
		return p.mapsObjects, p.mapsErr
	}
	p.mapsDone = true
	p.mapsErr = p.loadTLSCandidateObjects()
	return p.mapsObjects, p.mapsErr
}

func (p *Target) loadTLSCandidateObjects() error {
	entries, errf := p.maps()
	for entry := range entries {
		// Since we're already parsing the maps here, set the procCtxAddr.
		if p.procCtxAddr == 0 && otelprocessctx.IsMappingName(entry.Pathname) {
			p.procCtxAddr = entry.StartAddr
		}

		if path, ok := otelTLSCandidatePath(entry); ok {
			p.recordCandidate(path, entry)
		}
	}
	if err := errf(); err != nil {
		p.resetMapsObjects()
		return err
	}
	return nil
}

// recordCandidate records path anchored at exec unless it is already recorded.
func (p *Target) recordCandidate(path string, exec procmaps.MapsEntry) {
	for _, v := range slices.Backward(p.mapsObjects) {
		if v.path == path {
			return
		}
	}
	p.mapsObjects = append(p.mapsObjects, otelMappedObject{path: path, exec: exec})
}

// otelTLSCandidatePath returns the cleaned pathname of a mapping that could
// hold the otel_thread_ctx_v1 export: file-backed, readable and executable.
func otelTLSCandidatePath(e procmaps.MapsEntry) (string, bool) {
	// Cheapest test first: it rejects everything but the loaded objects.
	if !procmaps.FilterReadableOnly(e) || !procmaps.FilterExecutableOnly(e) {
		return "", false
	}
	path := stripDeletedMapsSuffix(e.Pathname)
	if path == "" || path[0] != '/' {
		return "", false
	}
	return path, true
}

func stripDeletedMapsSuffix(path string) string {
	return strings.TrimSuffix(path, " (deleted)")
}

// findOTelTLSModule returns the first mapped, readable ELF object exporting
// symbolName as an STT_TLS symbol. The returned ELF file is left open for
// tls.Resolve, which reads the same object's relocations; callers must Close()
// it.
func (p *Target) findOTelTLSModule(symbolName string) (*otelTLSModule, *libpf.Symbol, error) {
	objects, err := p.tlsCandidateObjects()
	if err != nil {
		return nil, nil, err
	}

	var lastCandidateErr error
	for _, obj := range objects {
		fsPath := p.fsPath(obj.path)
		// An object that cannot be opened is skipped like one without the
		// symbol: most candidates are unrelated libraries.
		elfFile, err := pfelf.Open(fsPath)
		if err != nil {
			continue
		}
		sym := findOTelTLSSymbol(elfFile, symbolName)
		if sym == nil {
			elfFile.Close()
			continue
		}

		loadBias, err := elfLoadBias(elfFile, obj)
		if err != nil {
			elfFile.Close()
			lastCandidateErr = fmt.Errorf("compute load bias of %s: %w", fsPath, err)
			continue
		}

		return &otelTLSModule{path: obj.path, loadBias: loadBias, file: elfFile}, sym, nil
	}

	if lastCandidateErr != nil {
		return nil, nil, fmt.Errorf("%w: %w", ErrMalformed, lastCandidateErr)
	}
	return nil, nil, fmt.Errorf("%w: TLS symbol %q not found in currently mapped readable ELF objects", ErrNotApplicable, symbolName)
}

// findOTelTLSSymbol looks up symbolName in ef: first in the dynamic symbol
// table (shared libraries and PIEs), then in the full one (local symbols,
// fully-static non-PIE executables).
func findOTelTLSSymbol(ef *pfelf.File, symbolName string) *libpf.Symbol {
	var found *libpf.Symbol
	visitor := func(sym libpf.Symbol) bool {
		if string(sym.Name) == symbolName && sym.Shndx != uint16(elf.SHN_UNDEF) &&
			elf.ST_TYPE(sym.Info) == elf.STT_TLS {
			found = &sym
			return false
		}
		return true
	}

	if err := ef.VisitDynamicSymbols(visitor); err == nil && found != nil {
		return found
	}
	if err := ef.VisitSymbols(visitor); err == nil && found != nil {
		return found
	}
	return nil
}

// locateOTelTLS reads the loader-resolved GOT/TLSDESC slot out of the live
// process and produces the final tls_offset, module_id and dtv_info handed to
// the reader.
func (p *Target) locateOTelTLS(bias uint64, tlsVar tls.Var) (Layout, error) {
	mem, err := procmaps.OpenMem(p.procRoot, p.pid)
	if err != nil {
		return Layout{}, err
	}
	defer mem.Close()

	info, pending, err := tlsVar.Locate(remotememory.RemoteMemory{ReaderAt: mem}, libpf.Address(bias))
	if err != nil {
		// A failed read keeps its errno, which tells a vanished or forbidden
		// target apart. A slot the loader has not relocated yet is not a
		// contract violation. Anything else is a slot holding no plausible
		// location.
		if errno := syscall.Errno(0); errors.As(err, &errno) {
			return Layout{}, err
		}
		if errors.Is(err, tls.ErrUnresolved) {
			return Layout{}, fmt.Errorf("%w: locate %v: %w", ErrUnpublished, tlsVar, err)
		}
		return Layout{}, fmt.Errorf("%w: locate %v: %w", ErrMalformed, tlsVar, err)
	}

	// Static TLS comes back as a ready descriptor. Dynamic TLS comes back as a
	// pending location, completed below with this process's DTV layout.
	if pending == nil {
		return Layout{tlsOffset: int64(info.Tls_offset)}, nil
	}
	loc := *pending
	dtv, err := p.dtvInfo()
	if err != nil {
		return Layout{}, err
	}
	return Layout{
		tlsOffset: int64(loc.Offset),
		moduleID:  uint32(loc.ModuleID),
		dtvInfo:   dtv,
	}, nil
}

// legacyGlibcLoader matches the loader name glibc used before 2.34, which
// libc.IsPotentialLibcDSO does not: its pattern only knows ld-linux* and
// ld-musl*, while glibc up to 2.33 installs the loader as ld-<version>.so and
// /proc/pid/maps reports that real name rather than the ld-linux-*.so.1
// symlink. __tls_get_addr lives in the loader, so without this every
// pre-2.34 distro -- RHEL/CentOS 7 and 8, Ubuntu 18.04 and 20.04, Amazon
// Linux 2, Debian 10 and 11 -- resolves no DTV at all, and any span published
// through general-dynamic or local-dynamic TLS is silently dropped there.
var legacyGlibcLoader = regexp.MustCompile(`/ld-\d+\.\d+\.so$`)

func isPotentialLibcDSO(path string) bool {
	return libc.IsPotentialLibcDSO(path) || legacyGlibcLoader.MatchString(path)
}

// dtvInfo derives the DTV layout of this process's libc, by disassembling its
// __tls_get_addr through the OTel eBPF profiler's libc package -- the same
// extraction the profiler relies on, rather than a hardcoded table of per-libc,
// per-architecture constants.
func (p *Target) dtvInfo() (otelDTVInfo, error) {
	objects, err := p.tlsCandidateObjects()
	if err != nil {
		return otelDTVInfo{}, err
	}

	for _, obj := range objects {
		if !isPotentialLibcDSO(obj.path) {
			continue
		}
		if info, ok := extractDTVInfo(p.fsPath(obj.path)); ok {
			return info, nil
		}
	}

	// No libc DSO is mapped: a fully-static binary carries libc's code itself.
	exePath, err := p.exe()
	if err != nil {
		return otelDTVInfo{}, err
	}
	if info, ok := extractDTVInfo(p.fsPath(exePath)); ok {
		return info, nil
	}

	return otelDTVInfo{}, fmt.Errorf("%w: no mapped object exposes a recognizable __tls_get_addr", ErrUnsupported)
}

// extractDTVInfo reads the DTV layout out of one ELF object, reporting false
// when it holds no __tls_get_addr the profiler's decoders recognize.
func extractDTVInfo(path string) (otelDTVInfo, bool) {
	elfFile, err := pfelf.Open(path)
	if err != nil {
		return otelDTVInfo{}, false
	}
	defer elfFile.Close()

	// ExtractLibcInfo also extracts TSD info, which this resolver has no use
	// for, and only fails when both extractions do -- so the DTV half has to be
	// checked on its own.
	info, err := libc.ExtractLibcInfo(elfFile)
	if err != nil || !info.HasDTVInfo() {
		return otelDTVInfo{}, false
	}
	// Widened to the field types struct otel_dtv_info_t needs; see otelDTVInfo.
	return otelDTVInfo{
		offset:     int64(info.DTVInfo.Offset),
		multiplier: uint32(info.DTVInfo.Multiplier),
	}, true
}

// elfLoadBias returns the difference between an ELF object's link-time and
// runtime addresses: one of its executable mappings is turned back into the
// virtual address the object was linked at, and the bias is that mapping's
// start address minus it. The conversion, including the page-alignment
// subtleties of how the kernel and the dynamic loader place a segment, comes
// from the profiler's pfelf.AddressMapper; it indexes executable PT_LOAD
// segments only, hence the executable anchor.
func elfLoadBias(elfFile *pfelf.File, obj otelMappedObject) (uint64, error) {
	if elfFile.Type == elf.ET_EXEC {
		return 0, nil
	}

	anchor := obj.exec

	mapper := elfFile.GetAddressMapper()
	vaddr, ok := mapper.FileOffsetToVirtualAddress(anchor.Offset)
	if !ok {
		return 0, fmt.Errorf("no executable segment covers file offset %#x", anchor.Offset)
	}

	if anchor.StartAddr < vaddr {
		return 0, fmt.Errorf("mapped at %#x, below the link-time address %#x", anchor.StartAddr, vaddr)
	}
	return anchor.StartAddr - vaddr, nil
}
