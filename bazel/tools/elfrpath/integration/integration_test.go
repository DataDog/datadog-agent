// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux

package integration_test

import (
	"bytes"
	"debug/buildinfo"
	"debug/elf"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func isBazelTest() bool {
	return os.Getenv("TEST_SRCDIR") != "" || os.Getenv("RUNFILES_DIR") != "" || os.Getenv("RUNFILES_MANIFEST_FILE") != ""
}

func runfilePath(t *testing.T, envVar string) string {
	t.Helper()
	rel := os.Getenv(envVar)
	if rel == "" {
		t.Fatalf("missing required env var %s", envVar)
	}
	if filepath.IsAbs(rel) {
		return rel
	}
	return filepath.Join(os.Getenv("TEST_SRCDIR"), os.Getenv("TEST_WORKSPACE"), rel)
}

func minLoadVaddr(t *testing.T, path string) uint64 {
	t.Helper()
	f, err := elf.Open(path)
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	defer f.Close()

	var minVaddr uint64
	found := false
	for _, p := range f.Progs {
		if p.Type == elf.PT_LOAD && (!found || p.Vaddr < minVaddr) {
			minVaddr = p.Vaddr
			found = true
		}
	}
	if !found || minVaddr == 0 {
		t.Fatalf("%s: expected non-zero PT_LOAD vaddr, got found=%v min=0x%x", path, found, minVaddr)
	}
	return minVaddr
}

func verifyPatchedBinary(t *testing.T, origMin uint64, patched, wantRpath string) {
	t.Helper()

	f, err := elf.Open(patched)
	if err != nil {
		t.Fatalf("open %s: %v", patched, err)
	}
	defer f.Close()

	var firstLoad, phdrProg, dynProg *elf.Prog
	for _, p := range f.Progs {
		switch p.Type {
		case elf.PT_LOAD:
			if firstLoad == nil {
				firstLoad = p
			}
			if p.Vaddr < origMin {
				t.Errorf("PT_LOAD vaddr 0x%x < original min 0x%x", p.Vaddr, origMin)
			}
			// Reject patchelf's W+X fallback of marking the R-X text LOAD writable.
			if p.Flags&(elf.PF_W|elf.PF_X) == (elf.PF_W | elf.PF_X) {
				t.Errorf("W+X PT_LOAD at 0x%x (%v)", p.Vaddr, p.Flags)
			}
		case elf.PT_PHDR:
			phdrProg = p
		case elf.PT_DYNAMIC:
			dynProg = p
		}
	}
	if firstLoad == nil {
		t.Fatalf("missing PT_LOAD")
	}
	// Linux kernels < 5.18 require PT_PHDR to stay in the first PT_LOAD.
	if phdrProg == nil || phdrProg.Vaddr < firstLoad.Vaddr || phdrProg.Vaddr+phdrProg.Memsz > firstLoad.Vaddr+firstLoad.Memsz {
		t.Errorf("PT_PHDR (%+v) is not covered by first PT_LOAD [0x%x, 0x%x)", phdrProg, firstLoad.Vaddr, firstLoad.Vaddr+firstLoad.Memsz)
	}
	if dynProg == nil || dynProg.Memsz == 0 {
		t.Fatalf("missing PT_DYNAMIC")
	}

	// ld.so writes DT_DEBUG into .dynamic at startup; PT_DYNAMIC's own flags
	// don't control mmap permissions, so a writable PT_LOAD must cover it (NixOS/patchelf#146).
	dynStart := dynProg.Vaddr
	dynEnd := dynProg.Vaddr + dynProg.Memsz
	writable := false
	for _, p := range f.Progs {
		if p.Type == elf.PT_LOAD && p.Flags&elf.PF_W != 0 && p.Vaddr <= dynStart && p.Vaddr+p.Memsz >= dynEnd {
			writable = true
			break
		}
	}
	if !writable {
		t.Errorf("PT_DYNAMIC [0x%x, 0x%x) is not covered by a writable PT_LOAD", dynStart, dynEnd)
	}

	vals, err := f.DynString(elf.DT_RPATH)
	if err != nil {
		t.Fatalf("DynString(DT_RPATH): %v", err)
	}
	if len(vals) != 1 || vals[0] != wantRpath {
		t.Errorf("DT_RPATH = %q, want %q", vals, wantRpath)
	}

	out, err := exec.Command(patched).Output()
	if err != nil {
		t.Fatalf("execution failed: %v (output: %q)", err, string(out))
	}
	if strings.TrimSpace(string(out)) != "ok" {
		t.Errorf("output = %q, want %q", string(out), "ok")
	}
}

func countLoadSegments(t *testing.T, path string) int {
	t.Helper()
	f, err := elf.Open(path)
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	defer f.Close()

	n := 0
	for _, p := range f.Progs {
		if p.Type == elf.PT_LOAD {
			n++
		}
	}
	return n
}

func copyFile(t *testing.T, src, dst string, mode os.FileMode) {
	t.Helper()
	in, err := os.Open(src)
	if err != nil {
		t.Fatalf("open %s: %v", src, err)
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		t.Fatalf("create %s: %v", dst, err)
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		t.Fatalf("copy %s -> %s: %v", src, dst, err)
	}
	if err := out.Close(); err != nil {
		t.Fatalf("close %s: %v", dst, err)
	}
}

func TestLowVaddrExecPatched(t *testing.T) {
	if !isBazelTest() {
		t.Skip("requires Bazel-built ELF fixtures (run via bazel test //bazel/tools/elfrpath/integration:integration_test)")
	}
	origMin := minLoadVaddr(t, runfilePath(t, "ORIG_BIN"))

	t.Run("first_patch", func(t *testing.T) {
		verifyPatchedBinary(t, origMin, runfilePath(t, "PATCHED_BIN"), os.Getenv("EXPECTED_RPATH"))
	})
	t.Run("repeated_patch", func(t *testing.T) {
		verifyPatchedBinary(t, origMin, runfilePath(t, "REPATCHED_BIN"), os.Getenv("EXPECTED_LONG_RPATH"))
	})
}

func TestPureGoBuildInfoPreserved(t *testing.T) {
	if !isBazelTest() {
		t.Skip("requires Bazel-built ELF fixtures (run via bazel test //bazel/tools/elfrpath/integration:integration_test)")
	}
	orig := runfilePath(t, "PURE_GO_ORIG_BIN")
	patched := runfilePath(t, "PURE_GO_PATCHED_BIN")

	origInfo, err := buildinfo.ReadFile(orig)
	if err != nil {
		t.Fatalf("buildinfo.ReadFile(orig): %v", err)
	}

	origMin := minLoadVaddr(t, orig)
	verifyPatchedBinary(t, origMin, patched, os.Getenv("EXPECTED_RPATH"))

	// debug/buildinfo.ReadFile is what `go version -m` uses (including omnibus's
	// fips_check_binary_build_tags). Sorting zero-address/zero-filesize phdrs
	// (PT_TLS, PT_GNU_STACK) before PT_LOAD triggers an integer underflow in
	// Go's elfExe.DataReader and breaks buildinfo parsing.
	patchedInfo, err := buildinfo.ReadFile(patched)
	if err != nil {
		t.Fatalf("buildinfo.ReadFile(patched) failed (go version -m broken): %v", err)
	}
	if patchedInfo.GoVersion != origInfo.GoVersion {
		t.Errorf("GoVersion = %q, want %q", patchedInfo.GoVersion, origInfo.GoVersion)
	}

	// Verify SHF_COMPRESSED sections (Go's compressed .debug_* sections) retain
	// their on-disk sh_size (FileSize) and that objcopy --only-keep-debug works.
	origELF, err := elf.Open(orig)
	if err != nil {
		t.Fatalf("elf.Open(orig): %v", err)
	}
	defer origELF.Close()
	patchedELF, err := elf.Open(patched)
	if err != nil {
		t.Fatalf("elf.Open(patched): %v", err)
	}
	defer patchedELF.Close()
	compressedCount := 0
	for _, s := range origELF.Sections {
		if s.Flags&elf.SHF_COMPRESSED == 0 {
			continue
		}
		compressedCount++
		ps := patchedELF.Section(s.Name)
		if ps == nil {
			t.Errorf("missing compressed section %q in patched binary", s.Name)
			continue
		}
		if ps.FileSize != s.FileSize {
			t.Errorf("section %q sh_size (FileSize) = 0x%x, want 0x%x", s.Name, ps.FileSize, s.FileSize)
		}
	}
	if compressedCount == 0 {
		t.Errorf("expected at least one SHF_COMPRESSED section in %s", orig)
	}
	if objcopy, err := exec.LookPath("objcopy"); err == nil {
		dbgOut := filepath.Join(t.TempDir(), "pure_go_dyn.debug")
		if out, err := exec.Command(objcopy, "--only-keep-debug", patched, dbgOut).CombinedOutput(); err != nil {
			t.Errorf("objcopy --only-keep-debug failed on patched binary: %v\n%s", err, string(out))
		}
	}
}

// Equivalent of patchelf's upstream tests/repeated-updates.sh: repeated
// updates that grow .dynstr must reuse/expand the trailing RW PT_LOAD segment
// rather than accumulating a new PT_LOAD on every invocation.
func TestRepeatedUpdatesDoNotLeakSegments(t *testing.T) {
	if !isBazelTest() {
		t.Skip("requires Bazel-built ELF fixtures (run via bazel test //bazel/tools/elfrpath/integration:integration_test)")
	}
	patchelf := runfilePath(t, "PATCHELF_BIN")

	t.Run("shared_library_soname", func(t *testing.T) {
		lib := filepath.Join(t.TempDir(), "librepeated_updates.so")
		copyFile(t, runfilePath(t, "SHARED_LIB"), lib, 0o755)
		before := countLoadSegments(t, lib)

		for i := 0; i < 20; i++ {
			soname := fmt.Sprintf("librepeated_%02d_%s.so", i, strings.Repeat("x", i*8))
			if out, err := exec.Command(patchelf, "--set-soname", soname, lib).CombinedOutput(); err != nil {
				t.Fatalf("iteration %d (--set-soname): %v\n%s", i, err, string(out))
			}
		}

		after := countLoadSegments(t, lib)
		if after > before+3 {
			t.Errorf("PT_LOAD count leaked: before=%d, after=%d (want <= %d)", before, after, before+3)
		}
	})

	t.Run("executable_rpath", func(t *testing.T) {
		bin := filepath.Join(t.TempDir(), "pure_go_dyn")
		copyFile(t, runfilePath(t, "PURE_GO_ORIG_BIN"), bin, 0o755)
		before := countLoadSegments(t, bin)

		for i := 0; i < 20; i++ {
			rpath := fmt.Sprintf("/opt/datadog-agent/embedded/lib:/extra/%02d/%s", i, strings.Repeat("a", i*16))
			if out, err := exec.Command(patchelf, "--set-rpath", rpath, "--force-rpath", bin).CombinedOutput(); err != nil {
				t.Fatalf("iteration %d (--set-rpath): %v\n%s", i, err, string(out))
			}
		}

		after := countLoadSegments(t, bin)
		if after > before+3 {
			t.Errorf("PT_LOAD count leaked: before=%d, after=%d (want <= %d)", before, after, before+3)
		}
		if _, err := buildinfo.ReadFile(bin); err != nil {
			t.Errorf("buildinfo.ReadFile after repeated updates: %v", err)
		}
		if out, err := exec.Command(bin).Output(); err != nil || strings.TrimSpace(string(out)) != "ok" {
			t.Errorf("execution after repeated updates failed: err=%v out=%q", err, string(out))
		}
	})
}

// Differential check against independent ELF tooling: llvm-readelf -aW must
// parse every patched and dd_strip_symbols-stripped binary cleanly with zero
// warnings, agree with elfrpath's --print-rpath / --print-needed output, and
// stripped binaries must still execute and preserve Go buildinfo.
func TestDifferentialReadelfAndStrip(t *testing.T) {
	if !isBazelTest() {
		t.Skip("requires Bazel-built ELF fixtures (run via bazel test //bazel/tools/elfrpath/integration:integration_test)")
	}
	readelf := runfilePath(t, "READELF_BIN")
	elfrpath := runfilePath(t, "PATCHELF_BIN")

	bins := []struct {
		name      string
		path      string
		wantRpath string
		runnable  bool
		checkGo   bool
	}{
		{"low_vaddr_patched", runfilePath(t, "PATCHED_BIN"), os.Getenv("EXPECTED_RPATH"), true, false},
		{"low_vaddr_repatched", runfilePath(t, "REPATCHED_BIN"), os.Getenv("EXPECTED_LONG_RPATH"), true, false},
		{"low_vaddr_stripped", runfilePath(t, "PATCHED_STRIPPED_BIN"), os.Getenv("EXPECTED_RPATH"), true, false},
		{"pure_go_patched", runfilePath(t, "PURE_GO_PATCHED_BIN"), os.Getenv("EXPECTED_RPATH"), true, true},
		{"pure_go_stripped", runfilePath(t, "PURE_GO_PATCHED_STRIPPED_BIN"), os.Getenv("EXPECTED_RPATH"), true, true},
		{"shared_lib_patched", runfilePath(t, "SHARED_LIB_PATCHED"), os.Getenv("EXPECTED_RPATH"), false, false},
		{"shared_lib_stripped", runfilePath(t, "SHARED_LIB_STRIPPED"), os.Getenv("EXPECTED_RPATH"), false, false},
		{"relro_lib_patched", runfilePath(t, "RELRO_LIB_PATCHED"), os.Getenv("EXPECTED_RPATH"), false, false},
		{"relro_lib_stripped", runfilePath(t, "RELRO_LIB_STRIPPED"), os.Getenv("EXPECTED_RPATH"), false, false},
	}

	objcopyPath, _ := exec.LookPath("objcopy")
	stripPath, _ := exec.LookPath("strip")

	for _, tc := range bins {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			cmd := exec.Command(readelf, "-aW", tc.path)
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			if err := cmd.Run(); err != nil {
				t.Fatalf("llvm-readelf -aW failed: %v\nstderr:\n%s", err, stderr.String())
			}
			if s := strings.TrimSpace(stderr.String()); s != "" {
				t.Errorf("llvm-readelf -aW emitted warnings:\n%s", s)
			}

			// Strict GNU binutils check: objcopy/strip must emit zero stderr warnings
			// (catches BFD LMA adjustment warnings that exit 0 while corrupting DT_STRTAB).
			if objcopyPath != "" && stripPath != "" && !strings.HasSuffix(tc.name, "_stripped") {
				tmp := t.TempDir()
				dbg := filepath.Join(tmp, "out.dbg")
				strp := filepath.Join(tmp, "out.stripped")
				for _, step := range []struct {
					label string
					bin   string
					args  []string
				}{
					{"objcopy --only-keep-debug", objcopyPath, []string{"--only-keep-debug", tc.path, dbg}},
					{"strip --strip-debug --strip-unneeded", stripPath, []string{"--strip-debug", "--strip-unneeded", "-o", strp, tc.path}},
					{"objcopy --add-gnu-debuglink", objcopyPath, []string{"--add-gnu-debuglink=" + dbg, strp}},
				} {
					var ebuf bytes.Buffer
					c := exec.Command(step.bin, step.args...)
					c.Stderr = &ebuf
					if err := c.Run(); err != nil {
						t.Errorf("%s failed: %v\nstderr:\n%s", step.label, err, ebuf.String())
					} else if s := strings.TrimSpace(ebuf.String()); s != "" {
						t.Errorf("%s emitted warnings:\n%s", step.label, s)
					}
				}
			}

			// Differential check: elfrpath --print-rpath must match llvm-readelf's RPATH entry.
			gotRpath, err := exec.Command(elfrpath, "--print-rpath", tc.path).Output()
			if err != nil {
				t.Fatalf("elfrpath --print-rpath failed: %v", err)
			}
			rpathStr := strings.TrimSpace(string(gotRpath))
			if rpathStr != tc.wantRpath {
				t.Errorf("--print-rpath = %q, want %q", rpathStr, tc.wantRpath)
			}
			if !strings.Contains(stdout.String(), "["+tc.wantRpath+"]") {
				t.Errorf("llvm-readelf -aW output missing expected RPATH [%s]", tc.wantRpath)
			}

			// Differential check: every DT_NEEDED printed by elfrpath must appear in llvm-readelf.
			gotNeeded, err := exec.Command(elfrpath, "--print-needed", tc.path).Output()
			if err != nil {
				t.Fatalf("elfrpath --print-needed failed: %v", err)
			}
			for _, lib := range strings.Fields(string(gotNeeded)) {
				if !strings.Contains(stdout.String(), "["+lib+"]") {
					t.Errorf("llvm-readelf -aW output missing DT_NEEDED [%s]", lib)
				}
			}

			// Execution and (for Go) buildinfo check.
			if tc.runnable {
				out, err := exec.Command(tc.path).Output()
				if err != nil || strings.TrimSpace(string(out)) != "ok" {
					t.Errorf("execution failed: err=%v out=%q", err, string(out))
				}
			}
			if tc.checkGo {
				if _, err := buildinfo.ReadFile(tc.path); err != nil {
					t.Errorf("buildinfo.ReadFile failed: %v", err)
				}
			}
		})
	}
}

// End-to-end ld.so resolution check: verifies that rewrite-file's $ORIGIN
// relative rpath actually resolves a dlopen'd shared library at runtime.
func TestOriginRuntimeLoading(t *testing.T) {
	if !isBazelTest() {
		t.Skip("requires Bazel-built ELF fixtures (run via bazel test //bazel/tools/elfrpath/integration:integration_test)")
	}
	elfrpath := runfilePath(t, "PATCHELF_BIN")
	runnerSrc := runfilePath(t, "ORIGIN_RUNNER_BIN")
	depSrc := runfilePath(t, "ORIGIN_DEP_LIB")

	root := t.TempDir()
	binDir := filepath.Join(root, "bin")
	libDir := filepath.Join(root, "embedded", "lib")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(libDir, 0o755); err != nil {
		t.Fatal(err)
	}
	copyFile(t, depSrc, filepath.Join(libDir, "liborigin_dep.so"), 0o755)

	// Negative control: unpatched runner cannot locate liborigin_dep.so.
	unpatched := filepath.Join(binDir, "origin_runner_unpatched")
	copyFile(t, runnerSrc, unpatched, 0o755)
	if out, err := exec.Command(unpatched).CombinedOutput(); err == nil {
		t.Fatalf("expected unpatched runner to fail dlopen, but it succeeded with: %q", string(out))
	}

	// Patch with relative rpath "./../embedded/lib" -> "$ORIGIN/../embedded/lib".
	patched := filepath.Join(binDir, "origin_runner")
	if out, err := exec.Command(elfrpath, "rewrite-file", unpatched, "./../embedded/lib", patched).CombinedOutput(); err != nil {
		t.Fatalf("elfrpath rewrite-file failed: %v\n%s", err, string(out))
	}
	out, err := exec.Command(patched).CombinedOutput()
	if err != nil {
		t.Fatalf("patched runner failed to dlopen via $ORIGIN rpath: %v\n%s", err, string(out))
	}
	if strings.TrimSpace(string(out)) != "42" {
		t.Errorf("runner output = %q, want %q", strings.TrimSpace(string(out)), "42")
	}
}
