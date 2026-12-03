// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

package tracer

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/cilium/ebpf"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	netebpf "github.com/DataDog/datadog-agent/pkg/network/ebpf"
)

// fakeNATMap is a natMap backed by a Go map
type fakeNATMap struct {
	entries map[netebpf.ConntrackTuple]netebpf.ConntrackTuple
	err     error
}

func newFakeNATMap() *fakeNATMap {
	return &fakeNATMap{entries: map[netebpf.ConntrackTuple]netebpf.ConntrackTuple{}}
}

func (f *fakeNATMap) Lookup(key, valueOut *netebpf.ConntrackTuple) error {
	if f.err != nil {
		return f.err
	}
	v, ok := f.entries[*key]
	if !ok {
		return ebpf.ErrKeyNotExist
	}
	*valueOut = v
	return nil
}

func (f *fakeNATMap) Delete(key *netebpf.ConntrackTuple) error {
	if f.err != nil {
		return f.err
	}
	if _, ok := f.entries[*key]; !ok {
		return ebpf.ErrKeyNotExist
	}
	delete(f.entries, *key)
	return nil
}

// storeTranslation stores both directions, as the BPF programs do
func (f *fakeNATMap) storeTranslation(orig, reply netebpf.ConntrackTuple) {
	f.entries[orig] = reply
	f.entries[reply] = orig
}

// storeStampedTranslation stores both directions with insert stamp stamp, as the per-node BPF programs do: keys keep
// X_pad 0
func (f *fakeNATMap) storeStampedTranslation(orig, reply netebpf.ConntrackTuple, stamp uint32) {
	o, r := orig, reply
	o.X_pad, r.X_pad = stamp, stamp
	f.entries[orig] = r
	f.entries[reply] = o
}

func natTuple(saddr uint64, sport uint16, daddr uint64, dport uint16, netns uint32) netebpf.ConntrackTuple {
	return netebpf.ConntrackTuple{Saddr_l: saddr, Sport: sport, Daddr_l: daddr, Dport: dport, Netns: netns, Metadata: uint32(netebpf.TCP)}
}

func TestNATMapsLookup(t *testing.T) {
	orig0, reply0 := natTuple(1, 1000, 2, 80, 7), natTuple(3, 8080, 1, 1000, 7)
	orig1, reply1 := natTuple(4, 2000, 2, 80, 7), natTuple(3, 8080, 4, 2000, 7)
	node0, node1 := newFakeNATMap(), newFakeNATMap()
	node0.storeTranslation(orig0, reply0)
	node1.storeTranslation(orig1, reply1)
	ms := natMaps{node0, node1}

	var out netebpf.ConntrackTuple
	require.NoError(t, ms.lookup(&orig0, &out))
	assert.Equal(t, reply0, out)
	require.NoError(t, ms.lookup(&orig1, &out), "an entry in the second node's map is found")
	assert.Equal(t, reply1, out)
	require.NoError(t, ms.lookup(&reply1, &out))
	assert.Equal(t, orig1, out)

	missing := natTuple(9, 9, 9, 9, 7)
	assert.ErrorIs(t, ms.lookup(&missing, &out), ebpf.ErrKeyNotExist)
	assert.ErrorIs(t, natMaps{}.lookup(&orig0, &out), ebpf.ErrKeyNotExist)

	t.Run("an error other than not found stops the lookup", func(t *testing.T) {
		broken := &fakeNATMap{err: errors.New("broken")}
		assert.EqualError(t, natMaps{broken, node0}.lookup(&orig0, &out), "broken")
	})

	t.Run("the newest entry wins", func(t *testing.T) {
		// the tuple was reused on another node before the older connection's entries were deleted
		older, newer := newFakeNATMap(), newFakeNATMap()
		staleReply, freshReply := natTuple(5, 8080, 1, 1000, 7), reply0
		older.storeStampedTranslation(orig0, staleReply, 100)
		newer.storeStampedTranslation(orig0, freshReply, 200)
		for _, ms := range []natMaps{{older, newer}, {newer, older}} {
			require.NoError(t, ms.lookup(&orig0, &out))
			assert.Equal(t, uint32(200), out.X_pad)
			out.X_pad = 0
			assert.Equal(t, freshReply, out)
		}

		wrapped := newFakeNATMap()
		wrapped.storeStampedTranslation(orig0, freshReply, 5)
		older.storeStampedTranslation(orig0, staleReply, 0xffff_fff0)
		require.NoError(t, natMaps{older, wrapped}.lookup(&orig0, &out))
		assert.Equal(t, uint32(5), out.X_pad, "a stamp that wrapped is newer")
	})

	t.Run("a single map behaves as before", func(t *testing.T) {
		require.NoError(t, natMaps{node1}.lookup(&orig1, &out))
		assert.Equal(t, reply1, out)
		assert.ErrorIs(t, natMaps{node1}.lookup(&orig0, &out), ebpf.ErrKeyNotExist)
	})
}

func TestNATMapsDeleteTranslation(t *testing.T) {
	orig, reply := natTuple(1, 1000, 2, 80, 7), natTuple(3, 8080, 1, 1000, 7)
	other, otherReply := natTuple(4, 2000, 2, 80, 7), natTuple(3, 8080, 4, 2000, 7)

	t.Run("deletes both directions from the map holding them", func(t *testing.T) {
		node0, node1 := newFakeNATMap(), newFakeNATMap()
		node0.storeTranslation(other, otherReply)
		node1.storeTranslation(orig, reply)
		var scratch netebpf.ConntrackTuple

		key := orig
		res := natMaps{node0, node1}.deleteTranslation(&key, &scratch)
		assert.True(t, res.found)
		assert.Equal(t, 2, res.deleted)
		assert.Empty(t, res.errs)
		assert.Empty(t, node1.entries)
		assert.Len(t, node0.entries, 2, "another connection's entries stay")
		assert.Equal(t, orig, key, "the key isn't modified")
	})

	t.Run("deletes a reused tuple from every node map", func(t *testing.T) {
		// the tuple was reused on another node before the first connection's entries were deleted
		staleReply := natTuple(5, 8080, 1, 1000, 7)
		node0, node1 := newFakeNATMap(), newFakeNATMap()
		node0.storeTranslation(orig, staleReply)
		node1.storeTranslation(orig, reply)
		var scratch netebpf.ConntrackTuple

		res := natMaps{node0, node1}.deleteTranslation(&orig, &scratch)
		assert.True(t, res.found)
		assert.Equal(t, 4, res.deleted)
		assert.Empty(t, node0.entries)
		assert.Empty(t, node1.entries)
	})

	t.Run("deletes a stamped pair", func(t *testing.T) {
		node0 := newFakeNATMap()
		node0.storeStampedTranslation(orig, reply, 42)
		var scratch netebpf.ConntrackTuple

		res := natMaps{node0}.deleteTranslation(&orig, &scratch)
		assert.Equal(t, 2, res.deleted, "the reverse key has no stamp")
		assert.Empty(t, node0.entries)
	})

	t.Run("deleting from the reply direction", func(t *testing.T) {
		node0 := newFakeNATMap()
		node0.storeTranslation(orig, reply)
		var scratch netebpf.ConntrackTuple

		res := natMaps{node0}.deleteTranslation(&reply, &scratch)
		assert.True(t, res.found)
		assert.Equal(t, 2, res.deleted)
		assert.Empty(t, node0.entries)
	})

	t.Run("a missing translation deletes nothing", func(t *testing.T) {
		node0 := newFakeNATMap()
		node0.storeTranslation(other, otherReply)
		var scratch netebpf.ConntrackTuple

		res := natMaps{node0, newFakeNATMap()}.deleteTranslation(&orig, &scratch)
		assert.False(t, res.found)
		assert.Zero(t, res.deleted)
		assert.Empty(t, res.errs)
		assert.Len(t, node0.entries, 2)
	})

	t.Run("an error in one map doesn't stop deletes in the others", func(t *testing.T) {
		broken := &fakeNATMap{err: errors.New("broken")}
		node1 := newFakeNATMap()
		node1.storeTranslation(orig, reply)
		var scratch netebpf.ConntrackTuple

		res := natMaps{broken, node1}.deleteTranslation(&orig, &scratch)
		assert.True(t, res.found)
		assert.Equal(t, 2, res.deleted)
		assert.Len(t, res.errs, 1)
		assert.Empty(t, node1.entries)
	})

	t.Run("a one-sided entry is deleted", func(t *testing.T) {
		// the other direction was evicted from the LRU map
		node0 := newFakeNATMap()
		node0.entries[orig] = reply
		var scratch netebpf.ConntrackTuple

		res := natMaps{node0}.deleteTranslation(&orig, &scratch)
		assert.True(t, res.found)
		assert.Equal(t, 1, res.deleted)
		assert.Empty(t, res.errs)
		assert.Empty(t, node0.entries)
	})
}

func TestParseNodeList(t *testing.T) {
	for in, want := range map[string][]int{
		"0":       {0},
		"0-1":     {0, 1},
		"0,2-3":   {0, 2, 3},
		"3,0-1,1": {0, 1, 3},
	} {
		got, err := parseNodeList(in)
		require.NoError(t, err, in)
		assert.Equal(t, want, got, in)
	}
	for _, in := range []string{"", "a", "1-0", "-1", "0-", "0,,1"} {
		_, err := parseNodeList(in)
		assert.Error(t, err, in)
	}
}

func TestNUMANodesWithCPUs(t *testing.T) {
	// writeSysfs makes a sysfs root, with has_cpu set to hasCPU unless it is empty
	writeSysfs := func(t *testing.T, hasCPU string) string {
		root := t.TempDir()
		require.NoError(t, os.MkdirAll(filepath.Join(root, "fs", "cgroup"), 0o755))
		if hasCPU != "" {
			dir := filepath.Join(root, "devices", "system", "node")
			require.NoError(t, os.MkdirAll(dir, 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(dir, "has_cpu"), []byte(hasCPU), 0o644))
		}
		return root
	}

	t.Run("host sysfs", func(t *testing.T) {
		nodes, err := numaNodesWithCPUs(writeSysfs(t, "0-1\n"), writeSysfs(t, "0\n"))
		require.NoError(t, err)
		assert.Equal(t, []int{0, 1}, nodes, "the first root that lists nodes wins")
	})

	t.Run("HOST_SYS holds only the cgroup mount", func(t *testing.T) {
		// the Helm chart mounts the host's /sys/fs/cgroup at /host/sys/fs/cgroup; the container's own /sys has the
		// host's device tree
		nodes, err := numaNodesWithCPUs(writeSysfs(t, ""), writeSysfs(t, "0-1\n"))
		require.NoError(t, err)
		assert.Equal(t, []int{0, 1}, nodes)
	})

	t.Run("an invalid list falls through", func(t *testing.T) {
		nodes, err := numaNodesWithCPUs(writeSysfs(t, "garbage\n"), writeSysfs(t, "0,2\n"))
		require.NoError(t, err)
		assert.Equal(t, []int{0, 2}, nodes)
	})

	t.Run("no root lists nodes", func(t *testing.T) {
		hostSys := writeSysfs(t, "")
		_, err := numaNodesWithCPUs(hostSys, hostSys, writeSysfs(t, ""))
		assert.ErrorIs(t, err, errNUMADetection)
		assert.ErrorIs(t, err, os.ErrNotExist)
		_, err = numaNodesWithCPUs()
		assert.ErrorIs(t, err, errNUMADetection)
	})
}

func TestPlanNUMAMaps(t *testing.T) {
	l, err := planNUMAMaps([]int{0, 1}, 65536)
	require.NoError(t, err)
	assert.Equal(t, uint32(32768), l.perNode)
	assert.Equal(t, uint32(2), l.outerSize())

	l, err = planNUMAMaps([]int{0, 1, 2}, 100)
	require.NoError(t, err)
	assert.Equal(t, uint32(34), l.perNode, "rounded up, so the total is at least the configured size")

	l, err = planNUMAMaps([]int{0, 2}, 10)
	require.NoError(t, err)
	assert.Equal(t, uint32(3), l.outerSize(), "the outer map is indexed by node ID")
	assert.Equal(t, uint32(5), l.perNode)

	_, err = planNUMAMaps([]int{0, conntrackNUMAMaxNodes - 1}, 10)
	require.NoError(t, err)

	t.Run("one node when tests allow it", func(t *testing.T) {
		allowSingleNodeNUMAMaps(t)
		l, err := planNUMAMaps([]int{0}, 10)
		require.NoError(t, err)
		assert.Equal(t, uint32(10), l.perNode)
		_, err = planNUMAMaps(nil, 10)
		assert.Error(t, err)
	})

	for name, tc := range map[string]struct {
		nodes []int
		size  int
	}{
		"single node":       {nodes: []int{0}, size: 10},
		"no node":           {size: 10},
		"node ID too large": {nodes: []int{0, conntrackNUMAMaxNodes}, size: 10},
		"no entries":        {nodes: []int{0, 1}, size: 0},
	} {
		_, err := planNUMAMaps(tc.nodes, tc.size)
		assert.Error(t, err, name)
	}
}

// allowSingleNodeNUMAMaps lets the per-node maps load with one NUMA node, as on test VMs
func allowSingleNodeNUMAMaps(t *testing.T) {
	prev := conntrackNUMAMinNodes
	conntrackNUMAMinNodes = 1
	t.Cleanup(func() { conntrackNUMAMinNodes = prev })
}
