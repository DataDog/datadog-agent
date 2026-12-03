// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

package kfilters

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/DataDog/datadog-agent/pkg/security/ebpf"
	"github.com/DataDog/datadog-agent/pkg/security/secl/compiler/eval"
	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
	"github.com/DataDog/datadog-agent/pkg/security/secl/rules"
)

func ancestor(depth uint8, value string) basenameApprover {
	return basenameApprover{kind: ancestorBasename, depth: depth, value: value}
}

func ancestorPrefix(depth uint8, value string) basenameApprover {
	return basenameApprover{kind: ancestorBasenamePrefix, depth: depth, value: value}
}

// ancestorMaxDepth returns the value of the kfilter of the deepest folder of the ancestor
// approvers, false without it.
func ancestorMaxDepth(t *testing.T, approvers rules.Approvers) (ebpf.Uint32MapItem, bool) {
	t.Helper()

	kfilters, err := NewKFilters("open", approvers)
	require.NoError(t, err)
	for _, kfilter := range kfilters {
		if f, ok := kfilter.(*arrayKFilter); ok && f.tableName == ancestorMaxDepthTable {
			return f.value.(ebpf.Uint32MapItem), true
		}
	}
	return 0, false
}

func TestApproverAncestor(t *testing.T) {
	for _, tc := range []struct {
		name string
		path string
		key  basenameApprover
	}{
		{"double-star", "/etc/pam.d/**", ancestor(2, "pam.d")},
		{"star", "/etc/pam.d/*", ancestor(2, "pam.d")},
		{"deepest-folder", "/etc/ssl/certs/**", ancestor(3, "certs")},
		{"folder-prefix", "/etc/cron.*/**", ancestorPrefix(2, "cro")},
		{"wildcard-folder", "/home/*/*rc", ancestor(1, "home")},
		{"before-double-star", "/etc/**/*rc", ancestor(1, "etc")},
		{"short-folder-skipped", "/usr/lib/x/**", ancestor(2, "lib")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			approvers := openApprovers(t, `open.file.path =~ "`+tc.path+`"`)

			keys, flags := basenameKFilters(t, approvers)
			assert.Equal(t, []basenameApprover{tc.key}, keys)
			assert.Empty(t, flags)

			depth, ok := ancestorMaxDepth(t, approvers)
			assert.True(t, ok)
			assert.Equal(t, ebpf.Uint32MapItem(tc.key.depth), depth)
		})
	}

	t.Run("no-ancestor", func(t *testing.T) {
		for _, path := range []string{"*/x/**", "/a/**", "/**/x/*", "/*/**"} {
			approvers := openApprovers(t, `open.file.path =~ "`+path+`"`)
			assert.NotContains(t, approvers, "open.file.path", path)
		}
	})

	t.Run("leaf-preferred", func(t *testing.T) {
		approvers := openApprovers(t, `open.file.path =~ "/etc/pam.d/sshd*"`)

		keys, _ := basenameKFilters(t, approvers)
		assert.Equal(t, []basenameApprover{{kind: leafBasenamePrefix, value: "ssh"}}, keys)
		_, ok := ancestorMaxDepth(t, approvers)
		assert.False(t, ok)
	})

	t.Run("ancestor-over-parent", func(t *testing.T) {
		approvers := openApprovers(t, `open.file.path =~ "/var/run/secrets/*"`)

		keys, _ := basenameKFilters(t, approvers)
		assert.Equal(t, []basenameApprover{ancestor(3, "secrets")}, keys)
	})

	t.Run("with-flags", func(t *testing.T) {
		approvers := openApprovers(t, `open.file.path =~ "/etc/pam.d/**" && open.flags & (O_WRONLY|O_RDWR) > 0`)

		assert.NotContains(t, approvers, "open.flags")
		keys, flags := basenameKFilters(t, approvers)
		assert.Empty(t, keys)
		key := ancestor(2, "pam.d")
		assert.Equal(t, map[basenameApprover]basenameFlagsKFilter{key: {tableKey: key, flags: unix.O_WRONLY | unix.O_RDWR}}, flags)
	})

	t.Run("union", func(t *testing.T) {
		approvers := openApprovers(t,
			`open.file.path =~ "/etc/pam.d/**" && open.flags & O_WRONLY > 0`,
			`open.file.path =~ "/etc/pam.d/*" && open.flags & O_CREAT > 0`,
			`open.file.path =~ "/etc/ssl/certs/**" && open.flags & O_CREAT > 0`,
		)

		pam, certs := ancestor(2, "pam.d"), ancestor(3, "certs")
		assert.Equal(t, map[basenameApprover]basenameFlagsKFilter{
			pam:   {tableKey: pam, flags: unix.O_WRONLY | unix.O_CREAT},
			certs: {tableKey: certs, flags: unix.O_CREAT},
		}, basenameFlagsKFilters(t, approvers))

		depth, ok := ancestorMaxDepth(t, approvers)
		assert.True(t, ok)
		assert.Equal(t, ebpf.Uint32MapItem(3), depth)
	})

	t.Run("same-name-other-depth", func(t *testing.T) {
		approvers := openApprovers(t, `open.file.path =~ "/etc/pam.d/**"`, `open.file.path =~ "/usr/etc/pam.d/**"`)

		keys, _ := basenameKFilters(t, approvers)
		assert.Equal(t, []basenameApprover{ancestor(2, "pam.d"), ancestor(3, "pam.d")}, keys)
	})

	t.Run("open-only", func(t *testing.T) {
		ruleOpts, evalOpts := rules.NewBothOpts(map[eval.EventType]bool{"*": true})
		rs := rules.NewRuleSet(&model.Model{}, newFakeEvent, ruleOpts, evalOpts)
		rules.AddTestRuleExpr(t, rs, `chmod.file.path =~ "/etc/pam.d/**"`)

		approvers, _, _, err := rs.GetEventTypeApprovers("chmod", models["chmod"])
		require.NoError(t, err)
		assert.NotContains(t, approvers, "chmod.file.path")
	})
}

func TestAncestorApproverTypes(t *testing.T) {
	approvers := openApprovers(t, `open.file.path =~ "/etc/pam.d/**"`, `open.file.path =~ "/etc/ssl/**" && open.flags & O_CREAT > 0`)

	kfilters, err := NewKFilters("open", approvers)
	require.NoError(t, err)

	types := make(map[string]int)
	for _, kfilter := range kfilters {
		types[kfilter.GetApproverType()]++
	}
	// the basename filter of pam.d, the basename flags filter of ssl, and the max depth filter,
	// which isn't an approver
	assert.Equal(t, map[string]int{AncestorApproverType: 1, AncestorFlagsApproverType: 1, "": 1}, types)
}

func TestBasenameApproverMarshal(t *testing.T) {
	key := ancestor(2, "pam.d")
	data, err := key.MarshalBinary()
	require.NoError(t, err)

	// struct basename_t: u8 type, u8 depth, char value[BASENAME_FILTER_SIZE]
	want := make([]byte, 2+BasenameFilterSize)
	want[0], want[1] = ancestorBasename, 2
	copy(want[2:], "pam.d")
	assert.Equal(t, want, data)
}
