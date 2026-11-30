// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package dd_mbuckets_test

import (
	"bytes"
	"debug/elf" //nolint:depguard // test verification of raw ELF sections/headers
	"encoding/binary"
	"errors"
	"flag"
	"os/exec"
	"strings"
	"testing"

	"github.com/bazelbuild/rules_go/go/runfiles"
)

var (
	exeRaw        = flag.String("exe-raw", "", "rlocationpath to unstripped exe binary")
	exeEmbedded   = flag.String("exe-embedded", "", "rlocationpath to embedded exe binary")
	exeReembedded = flag.String("exe-reembedded", "", "rlocationpath to exe binary with a replaced payload")
	exeStripped   = flag.String("exe-stripped", "", "rlocationpath to stripped exe binary")
	pieRaw        = flag.String("pie-raw", "", "rlocationpath to unstripped pie binary")
	pieEmbedded   = flag.String("pie-embedded", "", "rlocationpath to embedded pie binary")
	pieReembedded = flag.String("pie-reembedded", "", "rlocationpath to pie binary with a replaced payload")
	pieStripped   = flag.String("pie-stripped", "", "rlocationpath to stripped pie binary")
	stripPolicy   = flag.String("strip-policy", "", "rlocationpath to binary built with --strip=always")
)

func resolveRunfile(t *testing.T, rloc string) string {
	t.Helper()
	if rloc == "" {
		t.Fatal("missing rlocationpath flag")
	}
	p, err := runfiles.Rlocation(rloc)
	if err != nil {
		t.Fatalf("runfiles.Rlocation(%q): %v", rloc, err)
	}
	return p
}

type elfArtifact struct {
	*elf.File
	path string
}

func openELF(t *testing.T, path string) elfArtifact {
	t.Helper()
	f, err := elf.Open(path)
	if err != nil {
		t.Fatalf("elf.Open(%s): %v", path, err)
	}
	t.Cleanup(func() { _ = f.Close() })
	return elfArtifact{File: f, path: path}
}

func readSymtabMbuckets(t *testing.T, f elfArtifact) uint64 {
	t.Helper()
	syms, err := f.Symbols()
	if err != nil {
		t.Fatalf("%s: Symbols(): %v", f.path, err)
	}
	for _, s := range syms {
		if s.Name == "runtime.mbuckets" && s.Section != elf.SHN_UNDEF {
			if s.Value == 0 {
				t.Fatalf("%s: runtime.mbuckets has zero VMA", f.path)
			}
			return s.Value
		}
	}
	t.Fatalf("%s: runtime.mbuckets not found in .symtab", f.path)
	return 0
}

func readMbucketsSection(t *testing.T, f elfArtifact) uint64 {
	t.Helper()
	var sec *elf.Section
	for _, s := range f.Sections {
		if s.Name == ".dd_mbuckets" {
			if sec != nil {
				t.Fatalf("%s: duplicate .dd_mbuckets section", f.path)
			}
			sec = s
		}
	}
	if sec == nil {
		t.Fatalf("%s: .dd_mbuckets section missing", f.path)
	}
	if sec.Type != elf.SHT_PROGBITS {
		t.Errorf("%s: .dd_mbuckets Type = %v, want SHT_PROGBITS", f.path, sec.Type)
	}
	if sec.Flags&elf.SHF_ALLOC != 0 {
		t.Errorf("%s: .dd_mbuckets Flags = %#x, must not have SHF_ALLOC", f.path, sec.Flags)
	}
	if sec.Size != 8 {
		t.Errorf("%s: .dd_mbuckets Size = %d, want 8", f.path, sec.Size)
	}
	data, err := sec.Data()
	if err != nil {
		t.Fatalf("%s: .dd_mbuckets Data(): %v", f.path, err)
	}
	if len(data) != 8 {
		t.Fatalf("%s: .dd_mbuckets data len = %d, want 8", f.path, len(data))
	}
	return binary.LittleEndian.Uint64(data)
}

func loadSegments(f *elf.File) []elf.ProgHeader {
	var loads []elf.ProgHeader
	for _, p := range f.Progs {
		if p.Type == elf.PT_LOAD {
			loads = append(loads, p.ProgHeader)
		}
	}
	return loads
}

func readTextSection(t *testing.T, f elfArtifact) (elf.SectionHeader, []byte) {
	t.Helper()
	sec := f.Section(".text")
	if sec == nil {
		t.Fatalf("%s: .text section missing", f.path)
	}
	data, err := sec.Data()
	if err != nil {
		t.Fatalf("%s: .text Data(): %v", f.path, err)
	}
	return sec.SectionHeader, data
}

func readBuildIDs(t *testing.T, f elfArtifact) map[string][]byte {
	t.Helper()
	out := make(map[string][]byte)
	for _, name := range []string{".note.gnu.build-id", ".note.go.buildid"} {
		if sec := f.Section(name); sec != nil {
			data, err := sec.Data()
			if err != nil {
				t.Fatalf("%s: %s Data(): %v", f.path, name, err)
			}
			out[name] = data
		}
	}
	return out
}

func allocSectionLayouts(f *elf.File) map[string][2]uint64 {
	out := make(map[string][2]uint64)
	for _, s := range f.Sections {
		if s.Flags&elf.SHF_ALLOC != 0 {
			out[s.Name] = [2]uint64{s.Addr, s.Size}
		}
	}
	return out
}

func assertLoadsMatch(t *testing.T, label string, raw, got []elf.ProgHeader, exactFilesz bool) {
	t.Helper()
	if len(raw) != len(got) {
		t.Fatalf("%s: PT_LOAD count changed: %d -> %d", label, len(raw), len(got))
	}
	for i := range raw {
		r, e := raw[i], got[i]
		if r.Off != e.Off || r.Vaddr != e.Vaddr || r.Paddr != e.Paddr ||
			r.Memsz != e.Memsz || r.Flags != e.Flags || r.Align != e.Align {
			t.Errorf("%s: PT_LOAD[%d] changed: %+v -> %+v", label, i, r, e)
		}
		if exactFilesz {
			if r.Filesz != e.Filesz {
				t.Errorf("%s: PT_LOAD[%d] Filesz changed: %d -> %d", label, i, r.Filesz, e.Filesz)
			}
		} else if e.Filesz > r.Filesz || r.Filesz-e.Filesz >= 32 {
			// Go's internal linker pads PT_LOAD[RW].Filesz to .bss alignment; GNU objcopy trims that trailing NOBITS padding.
			t.Errorf("%s: PT_LOAD[%d] Filesz changed unexpectedly: %d -> %d", label, i, r.Filesz, e.Filesz)
		}
	}
}

func assertAllocSectionsEqual(t *testing.T, label string, want, got map[string][2]uint64) {
	t.Helper()
	for name, wantLayout := range want {
		gotLayout, ok := got[name]
		if !ok {
			t.Errorf("%s: SHF_ALLOC section %s missing", label, name)
			continue
		}
		if wantLayout != gotLayout {
			t.Errorf("%s: SHF_ALLOC section %s layout changed: addr=%#x size=%d -> addr=%#x size=%d",
				label, name, wantLayout[0], wantLayout[1], gotLayout[0], gotLayout[1])
		}
	}
}

func assertTextEqual(t *testing.T, label string, wantHdr elf.SectionHeader, wantData []byte, f elfArtifact) {
	t.Helper()
	gotHdr, gotData := readTextSection(t, f)
	if wantHdr.Addr != gotHdr.Addr || wantHdr.Offset != gotHdr.Offset ||
		wantHdr.Size != gotHdr.Size || wantHdr.Flags != gotHdr.Flags {
		t.Errorf("%s: .text header changed: %+v -> %+v", label, wantHdr, gotHdr)
	}
	if !bytes.Equal(wantData, gotData) {
		t.Errorf("%s: .text contents changed", label)
	}
}

func assertBuildIDsEqual(t *testing.T, label string, want map[string][]byte, f elfArtifact) {
	t.Helper()
	got := readBuildIDs(t, f)
	if len(want) != len(got) {
		t.Errorf("%s: build-id sections changed: %d -> %d", label, len(want), len(got))
	}
	for name, wantBytes := range want {
		if gotBytes, ok := got[name]; !ok || !bytes.Equal(wantBytes, gotBytes) {
			t.Errorf("%s: %s changed (present=%v)", label, name, ok)
		}
	}
}

func assertElfType(t *testing.T, f elfArtifact, want elf.Type) {
	t.Helper()
	if f.Type != want {
		t.Errorf("%s: ELF Type = %v, want %v", f.path, f.Type, want)
	}
}

func assertNoSymtab(t *testing.T, f elfArtifact) {
	t.Helper()
	if _, err := f.Symbols(); !errors.Is(err, elf.ErrNoSymbols) {
		t.Errorf("%s: expected ErrNoSymbols after stripping, got %v", f.path, err)
	}
}

func verifyBinaryVariant(t *testing.T, name string, wantType elf.Type, rawRloc, embeddedRloc, reembeddedRloc, strippedRloc string) {
	t.Helper()
	t.Run(name, func(t *testing.T) {
		raw := openELF(t, resolveRunfile(t, rawRloc))
		embedded := openELF(t, resolveRunfile(t, embeddedRloc))
		reembedded := openELF(t, resolveRunfile(t, reembeddedRloc))
		stripped := openELF(t, resolveRunfile(t, strippedRloc))

		assertElfType(t, raw, wantType)
		wantVMA := readSymtabMbuckets(t, raw)
		rawLoads := loadSegments(raw.File)
		rawAlloc := allocSectionLayouts(raw.File)
		rawTextHdr, rawTextData := readTextSection(t, raw)
		rawBuildIDs := readBuildIDs(t, raw)
		if len(rawBuildIDs) == 0 {
			t.Fatalf("%s: expected at least one build-id note section", raw.path)
		}

		assertStage := func(stage string, f elfArtifact, baselineLoads []elf.ProgHeader, exactFilesz bool) []elf.ProgHeader {
			t.Helper()
			assertElfType(t, f, wantType)
			if got := readMbucketsSection(t, f); got != wantVMA {
				t.Errorf("%s: .dd_mbuckets VMA = %#x, want %#x", f.path, got, wantVMA)
			}
			loads := loadSegments(f.File)
			assertLoadsMatch(t, stage, baselineLoads, loads, exactFilesz)
			assertAllocSectionsEqual(t, stage, rawAlloc, allocSectionLayouts(f.File))
			assertTextEqual(t, stage, rawTextHdr, rawTextData, f)
			assertBuildIDsEqual(t, stage, rawBuildIDs, f)
			return loads
		}

		embLoads := assertStage("embed", embedded, rawLoads, wantType == elf.ET_DYN)
		assertStage("reembed", reembedded, embLoads, true)
		assertNoSymtab(t, stripped)
		assertStage("strip", stripped, embLoads, true)

		for _, f := range []elfArtifact{embedded, reembedded, stripped} {
			out, err := exec.Command(f.path).CombinedOutput()
			if err != nil {
				t.Fatalf("exec %s failed: %v\n%s", f.path, err, string(out))
			}
			if !strings.Contains(string(out), "dd_mbuckets_ok") {
				t.Errorf("exec %s unexpected output: %q", f.path, string(out))
			}
		}
	})
}

func TestDdMbucketsEmbeddingAndStripSurvival(t *testing.T) {
	verifyBinaryVariant(t, "exe", elf.ET_EXEC, *exeRaw, *exeEmbedded, *exeReembedded, *exeStripped)
	verifyBinaryVariant(t, "pie", elf.ET_DYN, *pieRaw, *pieEmbedded, *pieReembedded, *pieStripped)
}

func TestDdMbucketsStripPolicy(t *testing.T) {
	f := openELF(t, resolveRunfile(t, *stripPolicy))
	assertNoSymtab(t, f)
	if readMbucketsSection(t, f) == 0 {
		t.Errorf("%s: .dd_mbuckets has a zero VMA", f.path)
	}
}
