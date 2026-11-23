// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2024-present Datadog, Inc.

//go:build linux

// Package symbol provides utilities for working with ELF files and debug information.
package symbol

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"runtime"

	"go.opentelemetry.io/ebpf-profiler/libpf"
	"go.opentelemetry.io/ebpf-profiler/process"

	"github.com/DataDog/datadog-agent/comp/host-profiler/symboluploader/pclntab"
)

type elfWrapperWithSource struct {
	wrapper      *elfWrapper
	symbolSource Source
}

type Elf struct {
	elfWrapperWithSource

	arch       string
	isGolang   bool
	goBuildID  string
	gnuBuildID string
	fileID     libpf.FileID

	separateSymbols *elfWrapperWithSource

	// Cached value set during the first call to getGoPCLnTab
	goPCLnTabInfo    *pclntab.GoPCLnTabInfo
	goPCLnTabInfoErr error

	elfDataDump string
}

func NewElfFromMapping(m *process.RawMapping, gnuBuildID, goBuildID string, fileID libpf.FileID, pr process.Process) (*Elf, error) {
	wrapper, err := newElfWrapperFromMapping(m, pr)
	if err != nil {
		return nil, fmt.Errorf("failed to create elf wrapper from mapping: %w", err)
	}
	return newElf(wrapper, fileID, gnuBuildID, goBuildID)
}

func NewElfForTest(path, arch, gnuBuildID, goBuildID string, fileID libpf.FileID) *Elf {
	return &Elf{
		elfWrapperWithSource: elfWrapperWithSource{
			wrapper: &elfWrapper{filePath: path},
		},
		arch:       arch,
		gnuBuildID: gnuBuildID,
		goBuildID:  goBuildID,
		fileID:     fileID,
	}
}

func NewElfFromDisk(path string) (*Elf, error) {
	fileID, err := libpf.FileIDFromExecutableFile(path)
	if err != nil {
		return nil, fmt.Errorf("failed to get file ID: %w", err)
	}

	wrapper, err := newElfWrapperFromFile(path, &diskHelper{})
	if err != nil {
		return nil, fmt.Errorf("failed to create elf wrapper for file %s from disk: %w", path, err)
	}

	goBuildID := ""
	gnuBuildID, err := wrapper.elfFile.GetBuildID()
	if err != nil {
		slog.Debug("failed to get GNU build ID for file", slog.String("path", path), slog.String("error", err.Error()))
	}

	if wrapper.elfFile.IsGolang() {
		goBuildID, err = wrapper.elfFile.GetGoBuildID()
		if err != nil {
			slog.Debug("failed to get Go build ID for file", slog.String("path", path), slog.String("error", err.Error()))
		}
	}

	return newElf(wrapper, fileID, gnuBuildID, goBuildID)
}

func (e *Elf) FileHash() string {
	return e.fileID.StringNoQuotes()
}

func (e *Elf) FileID() libpf.FileID {
	return e.fileID
}

func (e *Elf) GnuBuildID() string {
	return e.gnuBuildID
}

func (e *Elf) GoBuildID() string {
	return e.goBuildID
}

func (e *Elf) IsGolang() bool {
	return e.isGolang
}

func (e *Elf) Arch() string {
	return e.arch
}

func (e *Elf) Path() string {
	return e.wrapper.filePath
}

func (e *Elf) Close() {
	e.wrapper.Close()

	if e.separateSymbols != nil {
		e.separateSymbols.wrapper.Close()
	}
	if e.elfDataDump != "" {
		os.Remove(e.elfDataDump)
	}
}

// GetSize returns the size of the elf file or data it contains.
// It will return 0 if the size can't be retrieved.
func (e *Elf) GetSize() int64 {
	size, err := e.symbolWrapper().GetSize()
	if err != nil {
		slog.Warn("Failed to get elf size", slog.String("error", err.Error()))
		return 0
	}
	return size
}

func (e *Elf) SymbolSource() Source {
	source := e.symbolSource

	if e.separateSymbols != nil {
		source = max(source, e.separateSymbols.symbolSource)
	}

	return source
}

func (e *Elf) HasGoPCLnTabInfo() bool {
	return e.goPCLnTabInfo != nil
}

func (e *Elf) GoPCLnTab() (*pclntab.GoPCLnTabInfo, error) {
	if e.goPCLnTabInfoErr == nil && e.goPCLnTabInfo == nil {
		e.goPCLnTabInfo, e.goPCLnTabInfoErr = e.goPCLnTab()
	}
	return e.goPCLnTabInfo, e.goPCLnTabInfoErr
}

// SymbolReader borrows the selected symbol source, including an in-memory VDSO.
// The caller must finish reading before Close. It does not reopen executable paths.
func (e *Elf) SymbolReader() (io.ReaderAt, int64, error) {
	wrapper := e.symbolWrapper()
	size, err := wrapper.GetSize()
	if err != nil {
		return nil, 0, err
	}
	return wrapper.elfFile.Underlying(), size, nil
}

// ExecutableRange borrows the executable's file bytes at virtual address addr,
// such as the Go tables from GoPCLnTab, which a separate debug file doesn't hold.
// The caller must finish reading before Close.
func (e *Elf) ExecutableRange(addr uint64, size int) (*io.SectionReader, error) {
	ef := e.wrapper.elfFile
	prog := ef.ProgByVirtualAddress(addr)
	if prog == nil || size < 0 || addr-prog.Vaddr > prog.Filesz || uint64(size) > prog.Filesz-(addr-prog.Vaddr) {
		return nil, fmt.Errorf("no file bytes at 0x%x, size %d", addr, size)
	}
	return io.NewSectionReader(ef.Underlying(), int64(prog.Off+addr-prog.Vaddr), int64(size)), nil
}

// symbolWrapper returns the wrapper of the ELF file providing the best symbols.
func (e *Elf) symbolWrapper() *elfWrapper {
	if e.separateSymbols != nil && e.separateSymbols.symbolSource > e.symbolSource {
		return e.separateSymbols.wrapper
	}
	return e.wrapper
}

func (e *Elf) SymbolPathOnDisk() string {
	return e.symbolWrapper().GetPersistentPath()
}

func (e *Elf) String() string {
	hasPCLnTab := e.HasGoPCLnTabInfo()
	symbolSource := e.SymbolSource()
	if hasPCLnTab {
		symbolSource = max(symbolSource, SourceGoPCLnTab)
	}
	return fmt.Sprintf("%s, arch=%s, gnu_build_id=%s, go_build_id=%s, file_hash=%s, symbol_source=%s, has_gopclntab=%t",
		e.wrapper.filePath, e.arch, e.gnuBuildID, e.goBuildID, e.FileHash(), symbolSource, hasPCLnTab,
	)
}

func (e *Elf) DumpElfData() (string, error) {
	if e.elfDataDump != "" {
		return e.elfDataDump, nil
	}

	elfData, err := e.wrapper.ElfData()
	if err != nil {
		return "", fmt.Errorf("failed to get elf data: %w", err)
	}

	tempFile, err := os.CreateTemp("", "elf")
	if err != nil {
		return "", fmt.Errorf("failed to create temp file to dump elf data: %w", err)
	}

	defer tempFile.Close()

	_, err = tempFile.Write(elfData)
	if err != nil {
		os.Remove(tempFile.Name())
		return "", fmt.Errorf("failed to write elf data to temp file: %w", err)
	}

	e.elfDataDump = tempFile.Name()
	return e.elfDataDump, nil
}

func (e *Elf) GetSectionsRequiredForDynamicSymbols() []SectionInfo {
	return e.wrapper.GetSectionsRequiredForDynamicSymbols()
}

func (e *Elf) goPCLnTab() (*pclntab.GoPCLnTabInfo, error) {
	if !e.isGolang {
		return nil, errors.New("not a Go executable")
	}

	goPCLnTab, err := pclntab.FindGoPCLnTab(e.wrapper.elfFile)
	if err != nil {
		return nil, err
	}

	return goPCLnTab, nil
}

func newElf(wrapper *elfWrapper, fileID libpf.FileID, gnuBuildID, goBuildID string) (*Elf, error) {
	elf := &Elf{
		elfWrapperWithSource: elfWrapperWithSource{
			wrapper:      wrapper,
			symbolSource: wrapper.symbolSource(),
		},
		arch:       runtime.GOARCH,
		isGolang:   wrapper.elfFile.IsGolang(),
		fileID:     fileID,
		gnuBuildID: gnuBuildID,
		goBuildID:  goBuildID,
	}

	if elf.symbolSource < SourceDebugInfo {
		separateSymbols := wrapper.findSeparateSymbolsWithDebugInfo()
		if separateSymbols != nil {
			elf.separateSymbols = &elfWrapperWithSource{
				wrapper:      separateSymbols,
				symbolSource: SourceDebugInfo,
			}
		}
	}

	return elf, nil
}

type diskHelper struct{}

func (o *diskHelper) ExtractAsFile(path string) (string, error) {
	return path, nil
}
