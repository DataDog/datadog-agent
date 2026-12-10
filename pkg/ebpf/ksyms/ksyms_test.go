// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package ksyms

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var requiredKernelFuncs = []string{
	// Maps (3.18)
	"bpf_map_lookup_elem",
	"bpf_map_update_elem",
	"bpf_map_delete_elem",
	// bpf_probe_read intentionally omitted since it was renamed in kernel 5.5
	// Perf events (4.4)
	"bpf_perf_event_output",
	"bpf_perf_event_read",
}

func TestVerifyKernelFuncs(t *testing.T) {
	fc := newExistCache("./testdata/kallsyms.supported")
	missing, err := fc.verifyKernelFuncs(requiredKernelFuncs)
	assert.Empty(t, missing)
	assert.Empty(t, err)

	fc = newExistCache("./testdata/kallsyms.unsupported")
	missing, err = fc.verifyKernelFuncs(requiredKernelFuncs)
	assert.Len(t, missing, len(requiredKernelFuncs))
	assert.Empty(t, err)

	fc = newExistCache("./testdata/kallsyms.empty")
	missing, err = fc.verifyKernelFuncs(requiredKernelFuncs)
	assert.Len(t, missing, len(requiredKernelFuncs))
	assert.Empty(t, err)

	fc = newExistCache("./testdata/kallsyms.d_o_n_o_t_e_x_i_s_t")
	_, err = fc.verifyKernelFuncs(requiredKernelFuncs)
	assert.NotEmpty(t, err)
}

func TestGetKernelSymbolsAddressesNoCache(t *testing.T) {
	const kallsyms = `ffffffff81000000 T _stext
ffffffff812a3b40 T vfs_open
ffffffff812a3c00 t vfs_open_tmpfile
ffffffff81ab0010 T tcp_sendmsg
ffffffffc0a01230 t nf_conntrack_in	[nf_conntrack]
`

	t.Run("all found", func(t *testing.T) {
		// requested out of order: the lookup sorts its input
		addrs, err := GetKernelSymbolsAddressesNoCache(strings.NewReader(kallsyms), "tcp_sendmsg", "nf_conntrack_in", "vfs_open")
		require.NoError(t, err)
		assert.Equal(t, map[string]uint64{
			"tcp_sendmsg":     0xffffffff81ab0010,
			"nf_conntrack_in": 0xffffffffc0a01230,
			"vfs_open":        0xffffffff812a3b40,
		}, addrs)
	})

	t.Run("missing symbol", func(t *testing.T) {
		addrs, err := GetKernelSymbolsAddressesNoCache(strings.NewReader(kallsyms), "vfs_open", "does_not_exist")
		assert.ErrorContains(t, err, "does_not_exist")
		assert.Equal(t, map[string]uint64{"vfs_open": 0xffffffff812a3b40}, addrs)
	})

	t.Run("no cache", func(t *testing.T) {
		// a second call reads only its own input: nothing from the first call is reused or merged
		_, err := GetKernelSymbolsAddressesNoCache(strings.NewReader(kallsyms), "vfs_open", "tcp_sendmsg")
		require.NoError(t, err)
		addrs, err := GetKernelSymbolsAddressesNoCache(strings.NewReader("ffffffff81900000 T vfs_open\n"), "vfs_open", "tcp_sendmsg")
		assert.ErrorContains(t, err, "tcp_sendmsg")
		assert.Equal(t, map[string]uint64{"vfs_open": 0xffffffff81900000}, addrs)
	})
}

func BenchmarkVerifyKernelFuncs(b *testing.B) {
	for i := 0; i < b.N; i++ {
		fc := newExistCache("./testdata/kallsyms.supported")
		fc.verifyKernelFuncs(requiredKernelFuncs)
	}
}
