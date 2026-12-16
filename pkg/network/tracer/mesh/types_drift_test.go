// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package mesh

import (
	"go/ast"
	"go/constant"
	"go/parser"
	"go/token"
	"os"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	cTypesHeader = "../../ebpf/c/mesh/types.h"
	goTypesFile  = "types.go"
)

func readCEnum(t *testing.T, re *regexp.Regexp) map[string]uint64 {
	t.Helper()
	src, err := os.ReadFile(cTypesHeader)
	if os.IsNotExist(err) && os.Getenv("TEST_SRCDIR") == "" {
		// Kernel test VMs get the test binary without sources; Bazel always provides it.
		t.Skipf("%s not available outside Bazel", cTypesHeader)
	}
	require.NoError(t, err)
	out := map[string]uint64{}
	for _, m := range re.FindAllStringSubmatch(string(src), -1) {
		v, err := strconv.ParseUint(m[2], 10, 64)
		require.NoError(t, err)
		if m[3] != "" {
			shift, err := strconv.ParseUint(m[3], 10, 64)
			require.NoError(t, err)
			v <<= shift
		}
		out[m[1]] = v
	}
	require.NotEmpty(t, out)
	return out
}

// readGoEventFlags returns the EventFlags constants declared in types.go, so flags added
// by other changes are checked without editing this test.
func readGoEventFlags(t *testing.T) map[string]uint64 {
	t.Helper()
	if _, err := os.Stat(goTypesFile); os.IsNotExist(err) && os.Getenv("TEST_SRCDIR") == "" {
		t.Skipf("%s not available outside Bazel", goTypesFile)
	}
	f, err := parser.ParseFile(token.NewFileSet(), goTypesFile, nil, 0)
	require.NoError(t, err)
	out := map[string]uint64{}
	for _, decl := range f.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok || gd.Tok != token.CONST {
			continue
		}
		for _, spec := range gd.Specs {
			vs := spec.(*ast.ValueSpec)
			if id, ok := vs.Type.(*ast.Ident); !ok || id.Name != "EventFlags" {
				continue
			}
			require.Len(t, vs.Values, len(vs.Names))
			for i, name := range vs.Names {
				v, ok := constant.Uint64Val(evalConstExpr(t, vs.Values[i]))
				require.True(t, ok, name.Name)
				out[name.Name] = v
			}
		}
	}
	require.NotEmpty(t, out)
	return out
}

// evalConstExpr evaluates the integer literal and shift expressions used for flags.
func evalConstExpr(t *testing.T, e ast.Expr) constant.Value {
	t.Helper()
	switch e := e.(type) {
	case *ast.BasicLit:
		require.Equal(t, token.INT, e.Kind)
		return constant.MakeFromLiteral(e.Value, e.Kind, 0)
	case *ast.ParenExpr:
		return evalConstExpr(t, e.X)
	case *ast.BinaryExpr:
		require.Equal(t, token.SHL, e.Op, "unsupported flag expression")
		shift, ok := constant.Uint64Val(evalConstExpr(t, e.Y))
		require.True(t, ok)
		return constant.Shift(evalConstExpr(t, e.X), token.SHL, uint(shift))
	}
	require.FailNow(t, "unsupported flag expression")
	return nil
}

// goFlagName maps MESH_FLAG_TUPLE_BOUND to FlagTupleBound.
func goFlagName(cName string) string {
	var b strings.Builder
	b.WriteString("Flag")
	for _, part := range strings.Split(strings.TrimPrefix(cName, "MESH_FLAG_"), "_") {
		b.WriteString(part[:1] + strings.ToLower(part[1:]))
	}
	return b.String()
}

func TestEventFlagsMatchC(t *testing.T) {
	c := readCEnum(t, regexp.MustCompile(`(?m)^\s*(MESH_FLAG_\w+)\s*=\s*(\d+)(?:\s*<<\s*(\d+))?`))
	goFlags := readGoEventFlags(t)

	// Ties the parsed source to the compiled constants.
	for name, v := range map[string]EventFlags{
		"FlagTupleBound":  FlagTupleBound,
		"FlagTruncated":   FlagTruncated,
		"FlagCloseNotify": FlagCloseNotify,
		"FlagPlaintext":   FlagPlaintext,
		"FlagSockClose":   FlagSockClose,
	} {
		assert.Equal(t, uint64(v), goFlags[name], name)
	}

	want := map[string]uint64{}
	for cName, cVal := range c {
		want[goFlagName(cName)] = cVal
	}
	assert.Equal(t, want, goFlags, "Go EventFlags must match the C MESH_FLAG_* values by name")
}

func TestBPFStatCountMatchesC(t *testing.T) {
	c := readCEnum(t, regexp.MustCompile(`(?m)^\s*(MESH_STAT_\w+)\s*=\s*(\d+)()`))
	assert.Equal(t, uint64(bpfStatCount), c["MESH_STAT_MAX"])
	assert.Equal(t, bpfStatCount, reflect.TypeOf(BPFStats{}).NumField(), "BPFStats must have one field per stat")
}
