// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux

package symbolcopier

import (
	"context"
	"fmt"
	"io"

	"github.com/DataDog/datadog-agent/comp/host-profiler/symboluploader/pclntab"
	"github.com/DataDog/datadog-agent/comp/host-profiler/symboluploader/symbol"
	"github.com/DataDog/datadog-agent/pkg/util/elfstream"
)

// keepGoSections adds the Go tables and markers that objcopy's path adds. The
// tables are read from exe, which holds them even when the input is its
// separate debug file.
func keepGoSections(exe *symbol.Elf, goInfo *pclntab.GoPCLnTabInfo, opts *elfstream.StreamOptions) error {
	goPCLnTab, err := exe.ExecutableRange(goInfo.Address, len(goInfo.Data))
	if err != nil {
		return fmt.Errorf("read .gopclntab: %w", err)
	}
	opts.Sections = append(opts.Sections, elfstream.StreamSection{Name: ".gopclntab", Address: goInfo.Address, Data: goPCLnTab})
	if len(goInfo.GoFuncData) != 0 {
		goFunc, err := exe.ExecutableRange(goInfo.GoFuncAddr, len(goInfo.GoFuncData))
		if err != nil {
			return fmt.Errorf("read .gofunc: %w", err)
		}
		opts.Sections = append(opts.Sections, elfstream.StreamSection{Name: ".gofunc", Address: goInfo.GoFuncAddr, Data: goFunc})
		opts.Symbols = append(opts.Symbols, elfstream.StreamSymbol{Name: "go:func.*", Section: ".gofunc", Value: goInfo.GoFuncAddr})
	} else if goInfo.GoFuncAddr != 0 {
		// Some Go versions embed function metadata inside pclntab.
		opts.Symbols = append(opts.Symbols, elfstream.StreamSymbol{Name: "go:func.*", Section: ".gopclntab", Value: goInfo.GoFuncAddr})
	}
	if goInfo.TextStart.Address != 0 && goInfo.TextStart.Origin == pclntab.TextStartOriginModuleData {
		// Restore the text-base marker recovered from runtime metadata.
		opts.Symbols = append(opts.Symbols, elfstream.StreamSymbol{Name: "runtime.text", Section: ".text", Value: goInfo.TextStart.Address})
	}
	return nil
}

// NewSymbolStream plans a symbol ELF from input, keeping the given sections and
// the Go tables in goInfo, read from exe. Keep input and exe open until the
// stream is written.
func NewSymbolStream(ctx context.Context, input io.ReaderAt, size int64, exe *symbol.Elf, goInfo *pclntab.GoPCLnTabInfo, keep []symbol.SectionInfo) (*elfstream.ELFStream, error) {
	var opts elfstream.StreamOptions
	for _, section := range keep {
		opts.KeepSections = append(opts.KeepSections, section.Name)
	}
	if goInfo != nil {
		if err := keepGoSections(exe, goInfo, &opts); err != nil {
			return nil, err
		}
	}
	return elfstream.NewELFStream(ctx, input, size, opts)
}
