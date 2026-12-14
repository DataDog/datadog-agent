// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package mesh

import (
	"os"
	"reflect"
	"regexp"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const cTypesHeader = "../../ebpf/c/mesh/types.h"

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

func TestEventFlagsMatchC(t *testing.T) {
	c := readCEnum(t, regexp.MustCompile(`(?m)^\s*(MESH_FLAG_\w+)\s*=\s*(\d+)(?:\s*<<\s*(\d+))?`))
	want := map[string]EventFlags{
		"MESH_FLAG_TUPLE_BOUND":  FlagTupleBound,
		"MESH_FLAG_TRUNCATED":    FlagTruncated,
		"MESH_FLAG_CLOSE_NOTIFY": FlagCloseNotify,
		"MESH_FLAG_PLAINTEXT":    FlagPlaintext,
		"MESH_FLAG_SOCK_CLOSE":   FlagSockClose,
	}
	require.Len(t, c, len(want), "a C flag has no Go counterpart")
	for name, goVal := range want {
		assert.Equal(t, uint64(goVal), c[name], name)
	}
}

func TestBPFStatCountMatchesC(t *testing.T) {
	c := readCEnum(t, regexp.MustCompile(`(?m)^\s*(MESH_STAT_\w+)\s*=\s*(\d+)()`))
	assert.Equal(t, uint64(bpfStatCount), c["MESH_STAT_MAX"])
	assert.Equal(t, bpfStatCount, reflect.TypeOf(BPFStats{}).NumField(), "BPFStats must have one field per stat")
}
