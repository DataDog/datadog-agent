// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package analysis

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// dllCallees name a DLL via their first argument; NewProc names a procedure.
var dllCallees = map[string]bool{"NewLazySystemDLL": true, "NewLazyDLL": true}

// TestInternalDLLProcsArePinned asserts the DLL/procedure name literals passed
// to NewLazySystemDLL/NewLazyDLL/NewProc under builtins/internal match
// internalPerPackageDLLProcs. It parses source text, so it covers the
// Windows-only ntfsmft code on Linux CI too.
func TestInternalDLLProcsArePinned(t *testing.T) {
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	targetDir := filepath.Join(filepath.Dir(wd), "builtins", "internal")
	for _, v := range dllProcViolations(targetDir, firstPathSegment, internalPerPackageDLLProcs, "internalPerPackageDLLProcs") {
		t.Error(v)
	}
}

// TestAllowedPathsDLLProcsArePinned applies the same gate to the allowedpaths
// sandbox package (and its subpackages), whose symbol allowlist admits
// windows.NewLazySystemDLL package-wide; the gate narrows it to the reviewed
// DLL and procedures in allowedpathsDLLProcs.
func TestAllowedPathsDLLProcsArePinned(t *testing.T) {
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	targetDir := filepath.Join(filepath.Dir(wd), "allowedpaths")
	for _, v := range dllProcViolations(targetDir, allowedpathsPackageOf, allowedpathsDLLProcs, "allowedpathsDLLProcs") {
		t.Error(v)
	}
}

// allowedpathsPackageOf keys files by their directory relative to allowedpaths,
// so the top-level package is "allowedpaths" and subpackages keep their path.
func allowedpathsPackageOf(rel string) string {
	dir := filepath.ToSlash(filepath.Dir(rel))
	if dir == "." {
		return "allowedpaths"
	}
	return "allowedpaths/" + dir
}

// TestDLLProcGateRejectsUnreviewedProc is the negative control for the gate:
// a planted extra procedure and an unpinned package must both be reported.
func TestDLLProcGateRejectsUnreviewedProc(t *testing.T) {
	dir := t.TempDir()
	write := func(rel, src string) {
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("a.go", `package allowedpaths
var k = windows.NewLazySystemDLL("kernel32.dll")
var p1 = k.NewProc("ReOpenFile")
var p2 = k.NewProc("CreateProcessW")
`)
	write("sub/b.go", `package sub
var d = windows.NewLazySystemDLL("advapi32.dll")
`)
	pinned := map[string]dllProcSet{"allowedpaths": {DLLs: []string{"kernel32.dll"}, Procs: []string{"ReOpenFile"}}}
	got := dllProcViolations(dir, allowedpathsPackageOf, pinned, "allowedpathsDLLProcs")
	joined := fmt.Sprint(got)
	if len(got) != 2 || !strings.Contains(joined, "CreateProcessW") || !strings.Contains(joined, `"allowedpaths/sub"`) {
		t.Fatalf("violations = %v, want the extra CreateProcessW proc and the unpinned allowedpaths/sub package", got)
	}
	// Positive control: the reviewed set alone passes.
	write("a.go", `package allowedpaths
var k = windows.NewLazySystemDLL("kernel32.dll")
var p1 = k.NewProc("ReOpenFile")
`)
	if err := os.RemoveAll(filepath.Join(dir, "sub")); err != nil {
		t.Fatal(err)
	}
	if got := dllProcViolations(dir, allowedpathsPackageOf, pinned, "allowedpathsDLLProcs"); len(got) != 0 {
		t.Fatalf("reviewed set reported violations: %v", got)
	}
	// Fail closed on a missing directory.
	if got := dllProcViolations(filepath.Join(dir, "missing"), allowedpathsPackageOf, pinned, "allowedpathsDLLProcs"); len(got) == 0 {
		t.Fatal("missing target directory reported no violations")
	}
}

// dllProcViolations scans every Go file under targetDir and reports DLL/proc
// name literals that do not exactly match the pinned set for their package
// (as computed by pkgOf), packages that load DLLs without an entry, indirect
// or computed loader uses, and unreadable inputs.
func dllProcViolations(targetDir string, pkgOf func(rel string) string, pinnedSets map[string]dllProcSet, setName string) []string {
	var violations []string
	files, err := collectGoFilesRecursive(targetDir, map[string]bool{}, nil)
	if err != nil {
		return []string{fmt.Sprintf("scan %s: %v", targetDir, err)}
	}
	if len(files) == 0 {
		return []string{fmt.Sprintf("scan %s: no Go files found", targetDir)}
	}

	foundDLLs := map[string]map[string]bool{}
	foundProcs := map[string]map[string]bool{}
	fset := token.NewFileSet()
	for _, path := range files {
		rel, _ := filepath.Rel(targetDir, path)
		pkg := pkgOf(rel)
		f, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			violations = append(violations, fmt.Sprintf("parse %s: %v", rel, err))
			continue
		}
		for _, violation := range indirectDLLProcUses(fset, f) {
			violations = append(violations, fmt.Sprintf("%s: %s", rel, violation))
		}
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			lit, ok := firstStringLitArg(call)
			if !ok {
				return true
			}
			switch {
			case dllCallees[sel.Sel.Name]:
				addToSet(foundDLLs, pkg, lit)
			case sel.Sel.Name == "NewProc":
				addToSet(foundProcs, pkg, lit)
			}
			return true
		})
	}

	// Every package with a found call must have an entry, and its found DLLs /
	// procs must match the pinned set exactly.
	pkgs := map[string]bool{}
	for p := range foundDLLs {
		pkgs[p] = true
	}
	for p := range foundProcs {
		pkgs[p] = true
	}
	for p := range pinnedSets {
		pkgs[p] = true
	}
	sortedPkgs := setToSortedSlice(pkgs)
	for _, pkg := range sortedPkgs {
		want, pinned := pinnedSets[pkg]
		gotDLLs := setToSortedSlice(foundDLLs[pkg])
		gotProcs := setToSortedSlice(foundProcs[pkg])
		if !pinned {
			violations = append(violations, fmt.Sprintf("package %q dynamically loads DLLs/procs %v / %v but has no %s entry — add one after review", pkg, gotDLLs, gotProcs, setName))
			continue
		}
		wantDLLs := append([]string(nil), want.DLLs...)
		wantProcs := append([]string(nil), want.Procs...)
		sort.Strings(wantDLLs)
		sort.Strings(wantProcs)
		if !equalStringSlices(gotDLLs, wantDLLs) {
			violations = append(violations, fmt.Sprintf("package %q DLLs = %v, want %v (a new/changed DLL must be reviewed in %s)", pkg, gotDLLs, wantDLLs, setName))
		}
		if !equalStringSlices(gotProcs, wantProcs) {
			violations = append(violations, fmt.Sprintf("package %q procedures = %v, want %v (a new/changed proc must be reviewed in %s)", pkg, gotProcs, wantProcs, setName))
		}
	}
	return violations
}

// indirectDLLProcUses rejects taking a DLL loader or NewProc method as a
// function value, and rejects computed names. Either form would evade the
// literal pin set while retaining the native-code-loading capability.
func indirectDLLProcUses(fset *token.FileSet, file *ast.File) []string {
	var violations []string
	var ancestors []ast.Node
	ast.Inspect(file, func(node ast.Node) bool {
		if node == nil {
			ancestors = ancestors[:len(ancestors)-1]
			return false
		}
		sel, watched := node.(*ast.SelectorExpr)
		if watched && (dllCallees[sel.Sel.Name] || sel.Sel.Name == "NewProc") {
			parent, directCall := lastNode(ancestors).(*ast.CallExpr)
			if !directCall || parent.Fun != sel {
				violations = append(violations, fmt.Sprintf("%s at line %d must be called directly, not used as a function value", sel.Sel.Name, fset.Position(sel.Pos()).Line))
			} else if _, literal := firstStringLitArg(parent); !literal {
				violations = append(violations, fmt.Sprintf("%s at line %d must use a string literal name", sel.Sel.Name, fset.Position(sel.Pos()).Line))
			}
		}
		ancestors = append(ancestors, node)
		return true
	})
	return violations
}

func TestInternalDLLProcPolicyRejectsIndirectionAndComputedNames(t *testing.T) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "fixture.go", `package ntfsmft
func f() {
	loader := windows.NewLazySystemDLL
	proc := kernel32.NewProc
	name := "kernel32.dll"
	_ = windows.NewLazySystemDLL(name)
	_, _ = loader, proc
}`, 0)
	if err != nil {
		t.Fatal(err)
	}
	if got := indirectDLLProcUses(fset, file); len(got) != 3 {
		t.Fatalf("indirect or computed DLL/proc uses = %v, want three violations", got)
	}
}

// firstPathSegment returns the first path component of a relative path, i.e. the
// builtins/internal subpackage directory name.
func firstPathSegment(rel string) string {
	rel = filepath.ToSlash(rel)
	if i := indexByte(rel, '/'); i >= 0 {
		return rel[:i]
	}
	return rel
}

func indexByte(s string, b byte) int {
	for i := 0; i < len(s); i++ {
		if s[i] == b {
			return i
		}
	}
	return -1
}

// firstStringLitArg returns the unquoted value of a call's first argument when
// it is a string literal.
func firstStringLitArg(call *ast.CallExpr) (string, bool) {
	if len(call.Args) == 0 {
		return "", false
	}
	lit, ok := call.Args[0].(*ast.BasicLit)
	if !ok || lit.Kind != token.STRING {
		return "", false
	}
	s, err := strconv.Unquote(lit.Value)
	if err != nil {
		return "", false
	}
	return s, true
}

func addToSet(m map[string]map[string]bool, key, val string) {
	if m[key] == nil {
		m[key] = map[string]bool{}
	}
	m[key][val] = true
}

func setToSortedSlice(set map[string]bool) []string {
	out := make([]string, 0, len(set))
	for v := range set {
		out = append(out, v)
	}
	sort.Strings(out)
	return out
}

func equalStringSlices(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
