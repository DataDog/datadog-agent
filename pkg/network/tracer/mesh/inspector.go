// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && bpf

package mesh

import (
	"errors"
	"fmt"
	"regexp"
	"runtime"
	"strings"

	manager "github.com/DataDog/ebpf-manager"

	"github.com/DataDog/datadog-agent/pkg/ebpf/uprobes"
	"github.com/DataDog/datadog-agent/pkg/network/go/bininspect"
	"github.com/DataDog/datadog-agent/pkg/network/usm/utils"
	"github.com/DataDog/datadog-agent/pkg/util/safeelf"
)

// awsLCVersionedAEADRegex matches aws-lc-rs version-prefixed EVP_AEAD_CTX symbols
// (e.g., aws_lc_0_46_0_EVP_AEAD_CTX_seal) as well as unprefixed BoringSSL symbols
// (EVP_AEAD_CTX_seal).
var awsLCVersionedAEADRegex = regexp.MustCompile(`^(?:aws_lc_[0-9]+_[0-9]+_[0-9]+_)?(EVP_AEAD_CTX_(?:seal|seal_scatter|open))$`)

// BinaryInspector resolves native ELF symbols for both Envoy (BoringSSL SSL_*)
// and ztunnel (version-prefixed aws_lc_<ver>_EVP_AEAD_CTX_* or unprefixed BoringSSL EVP_AEAD_CTX_*).
type BinaryInspector struct{}

var _ uprobes.BinaryInspector = &BinaryInspector{}

// Inspect extracts function entry offsets for requested symbols from the ELF binary at fpath.
func (p *BinaryInspector) Inspect(fpath utils.FilePath, requestSets map[int][]uprobes.SymbolRequest) (map[int]*uprobes.InspectionResult, error) {
	path := fpath.HostPath
	elfFile, err := safeelf.Open(path)
	if err != nil {
		return nil, err
	}
	defer elfFile.Close()

	arch, err := bininspect.GetArchitecture(elfFile)
	if err != nil {
		return nil, fmt.Errorf("cannot get architecture of %s: %w", path, err)
	}
	if string(arch) != runtime.GOARCH {
		return nil, fmt.Errorf("architecture mismatch: %s != %s", arch, runtime.GOARCH)
	}

	exactWanted := make(map[string]struct{})
	wantAEAD := make(map[string]struct{})
	result := make(map[int]*uprobes.InspectionResult, len(requestSets))

	for setID, requests := range requestSets {
		result[setID] = &uprobes.InspectionResult{
			SymbolMap: make(map[string]bininspect.FunctionMetadata),
		}
		for _, req := range requests {
			if req.IncludeReturnLocations {
				return nil, errors.New("manual return locations are not supported by mesh binary inspector")
			}
			exactWanted[req.Name] = struct{}{}
			if strings.HasPrefix(req.Name, "EVP_AEAD_CTX_") {
				wantAEAD[req.Name] = struct{}{}
			}
		}
	}

	resolved, err := resolveSymbols(elfFile, exactWanted, wantAEAD)
	if err != nil {
		return nil, err
	}

	for setID, requests := range requestSets {
		var missing []string
		for _, req := range requests {
			sym, found := resolved[req.Name]
			if !found {
				if !req.BestEffort {
					missing = append(missing, req.Name)
				}
				continue
			}
			meta, err := symbolToFuncMetadata(elfFile, sym)
			if err != nil {
				result[setID].Error = errors.Join(result[setID].Error, fmt.Errorf("symbol %s metadata: %w", req.Name, err))
				continue
			}
			result[setID].SymbolMap[req.Name] = *meta
		}
		if len(missing) > 0 {
			result[setID].Error = errors.Join(result[setID].Error, fmt.Errorf("symbols %s not found", strings.Join(missing, ", ")))
		}
	}

	return result, nil
}

// Cleanup is a no-op because BinaryInspector holds no per-file state.
func (*BinaryInspector) Cleanup(_ utils.FilePath) {}

// matchCanonicalSymbol returns the canonical requested symbol name for an ELF symbol name, if any.
func matchCanonicalSymbol(symName string, exactWanted, wantAEAD map[string]struct{}) (string, bool) {
	if _, ok := exactWanted[symName]; ok {
		return symName, true
	}
	if len(wantAEAD) > 0 {
		if m := awsLCVersionedAEADRegex.FindStringSubmatch(symName); m != nil {
			canonical := m[1]
			if _, ok := wantAEAD[canonical]; ok {
				return canonical, true
			}
		}
	}
	return "", false
}

func resolveSymbols(elfFile *safeelf.File, exactWanted, wantAEAD map[string]struct{}) (map[string]safeelf.Symbol, error) {
	found := make(map[string]safeelf.Symbol, len(exactWanted))
	scan := func(syms []safeelf.Symbol) {
		for _, s := range syms {
			if s.Value == 0 {
				continue
			}
			canonical, ok := matchCanonicalSymbol(s.Name, exactWanted, wantAEAD)
			if !ok {
				continue
			}
			// Prefer exact match over prefixed match if both somehow exist.
			if existing, exists := found[canonical]; exists && existing.Name == canonical {
				continue
			}
			found[canonical] = s
		}
	}

	regularSyms, regErr := elfFile.Symbols()
	if regErr == nil {
		scan(regularSyms)
	}

	var dynErr error
	if len(found) < len(exactWanted) {
		dynSyms, err := elfFile.DynamicSymbols()
		dynErr = err
		if err == nil {
			scan(dynSyms)
		}
	}

	if len(found) == 0 && regErr != nil && dynErr != nil {
		if errors.Is(regErr, safeelf.ErrNoSymbols) && errors.Is(dynErr, safeelf.ErrNoSymbols) {
			return nil, safeelf.ErrNoSymbols
		}
		return nil, fmt.Errorf("failed reading ELF symbols: symtab=%v dynsym=%v", regErr, dynErr)
	}

	return found, nil
}

func symbolToFuncMetadata(elfFile *safeelf.File, sym safeelf.Symbol) (*bininspect.FunctionMetadata, error) {
	syms := []safeelf.Symbol{sym}
	manager.SanitizeUprobeAddresses(elfFile.File, syms)
	offset, err := bininspect.SymbolToOffset(elfFile, syms[0])
	if err != nil {
		return nil, err
	}
	return &bininspect.FunctionMetadata{EntryLocation: uint64(offset)}, nil
}
