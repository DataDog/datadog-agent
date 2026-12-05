// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

package kfilters

import (
	"encoding/binary"
	"fmt"
	"strings"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/DataDog/datadog-agent/pkg/security/secl/compiler/eval"
	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
	"github.com/DataDog/datadog-agent/pkg/security/secl/rules"
)

// maxIntersectionApprovers is the bound of the approvers of an intersection of the rules package
const maxIntersectionApprovers = 256

func leaf(value string) basenameApprover {
	return basenameApprover{kind: leafBasename, value: value}
}

// pathsIn returns `open.file.path in [...]` for n files.
func pathsIn(n int) string {
	paths := make([]string, n)
	for i := range paths {
		paths[i] = fmt.Sprintf(`"/etc/file-%d"`, i)
	}
	return "open.file.path in [" + strings.Join(paths, ", ") + "]"
}

func TestApproverBasenameFlags(t *testing.T) {
	// a basename alone must keep approving the opens alone: the kernel would
	// approve no open on a basename with neither flags nor read-only
	t.Run("basename-alone", func(t *testing.T) {
		approvers := openApprovers(t, `open.file.path == "/etc/passwd"`)

		assert.Equal(t, []basenameApprover{leaf("passwd")}, basenameKeys(t, approvers))
		assert.Empty(t, basenameFlagsKFilters(t, approvers))
	})

	t.Run("basename-and-flags", func(t *testing.T) {
		approvers := openApprovers(t, `open.file.path == "/etc/passwd" && open.flags & (O_WRONLY | O_RDWR) > 0`)

		assert.NotContains(t, approvers, "open.flags")
		assert.Empty(t, basenameKeys(t, approvers))
		key := leaf("passwd")
		assert.Equal(t, map[basenameApprover]basenameFlagsKFilter{key: {tableKey: key, flags: unix.O_WRONLY | unix.O_RDWR}}, basenameFlagsKFilters(t, approvers))
	})

	t.Run("basename-and-rdonly", func(t *testing.T) {
		approvers := openApprovers(t, `open.file.path == "/etc/shadow" && (open.flags & O_ACCMODE) == O_RDONLY`)

		key := leaf("shadow")
		assert.Equal(t, map[basenameApprover]basenameFlagsKFilter{key: {tableKey: key, rdonly: true}}, basenameFlagsKFilters(t, approvers))
	})

	// the flags of the rules approving the opens on a basename are ORed, and a
	// rule approving them on the basename alone keeps its own kfilter
	t.Run("union", func(t *testing.T) {
		approvers := openApprovers(t,
			`open.file.path == "/etc/passwd" && open.flags & O_WRONLY > 0`,
			`open.file.name == "passwd" && open.flags & O_CREAT > 0`,
			`open.file.path == "/etc/passwd" && (open.flags & O_ACCMODE) == O_RDONLY`,
			`open.file.path == "/etc/shadow" && open.flags & O_TRUNC > 0`,
			`open.file.path == "/etc/shadow"`,
		)

		assert.Equal(t, []basenameApprover{leaf("shadow")}, basenameKeys(t, approvers))
		assert.Equal(t, map[basenameApprover]basenameFlagsKFilter{
			leaf("passwd"): {tableKey: leaf("passwd"), flags: unix.O_WRONLY | unix.O_CREAT, rdonly: true},
			leaf("shadow"): {tableKey: leaf("shadow"), flags: unix.O_TRUNC},
		}, basenameFlagsKFilters(t, approvers))
	})

	// more basenames than the former bound of 16 intersections
	t.Run("many-basenames", func(t *testing.T) {
		approvers := openApprovers(t, pathsIn(20)+` && open.flags & O_CREAT > 0`)

		assert.NotContains(t, approvers, "open.flags")
		assert.Empty(t, basenameKeys(t, approvers))
		assert.Len(t, basenameFlagsKFilters(t, approvers), 20)
	})

	// above the bound of the approvers of an intersection, the most selective
	// side is kept
	t.Run("too-many-basenames", func(t *testing.T) {
		approvers := openApprovers(t, pathsIn(maxIntersectionApprovers+1)+` && open.flags & O_CREAT > 0`)

		assert.NotContains(t, approvers, "open.flags")
		assert.Len(t, basenameKeys(t, approvers), maxIntersectionApprovers+1)
		assert.Empty(t, basenameFlagsKFilters(t, approvers))
	})

	// flags tested on top of a basename and flags are left to user space
	t.Run("basename-and-two-flags", func(t *testing.T) {
		approvers := openApprovers(t, `open.file.path == "/etc/passwd" && open.flags & O_WRONLY > 0 && open.flags & O_CREAT > 0`)

		assert.NotContains(t, approvers, "open.flags")
		assert.Len(t, basenameFlagsKFilters(t, approvers), 1)
	})

	t.Run("not-with-auid", func(t *testing.T) {
		approvers := openApprovers(t, `open.file.path == "/etc/passwd" && process.auid == 1000`)

		assert.Equal(t, []basenameApprover{leaf("passwd")}, basenameKeys(t, approvers))
		assert.Empty(t, basenameFlagsKFilters(t, approvers))
	})

	// the kernel tests the flags of the opens only
	t.Run("not-mmap", func(t *testing.T) {
		ruleOpts, evalOpts := rules.NewBothOpts(map[eval.EventType]bool{"*": true})
		rs := rules.NewRuleSet(&model.Model{}, newFakeEvent, ruleOpts, evalOpts)
		rules.AddTestRuleExpr(t, rs, `mmap.file.path == "/etc/passwd" && mmap.flags & MAP_SHARED > 0`)

		approvers, _, _, err := rs.GetEventTypeApprovers("mmap", models["mmap"])
		require.NoError(t, err)
		kfilters, err := NewKFilters("mmap", approvers)
		require.NoError(t, err)
		for _, kfilter := range kfilters {
			assert.IsType(t, &basenameKFilter{}, kfilter)
		}
	})
}

// the value of a basename approver is read and written as the kernel struct
func TestBasenameFilterSize(t *testing.T) {
	var filter basenameFilter
	assert.Equal(t, 16, binary.Size(filter))
	assert.Equal(t, uintptr(16), unsafe.Sizeof(filter))
}
