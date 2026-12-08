// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

// Package dentry holds dentry related files
package dentry

import (
	"encoding/binary"
	"errors"
	"math"
	"slices"
	"sync"
	"testing"
	"unsafe"

	"github.com/DataDog/datadog-go/v5/statsd"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/security/metrics"
	"github.com/DataDog/datadog-agent/pkg/security/probe/config"
	"github.com/DataDog/datadog-agent/pkg/security/probe/erpc"
	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
)

type fakeERPCRequester struct{}

func (fakeERPCRequester) Request(_ *erpc.Request) error {
	return nil
}

type fakePathnamesMap struct {
	entries map[model.PathKey]model.PathLeaf
}

func (m *fakePathnamesMap) Lookup(key, valueOut interface{}) error {
	var pk model.PathKey
	switch k := key.(type) {
	case model.PathKey:
		pk = k
	case []byte:
		if len(k) < model.PathKeySize {
			return errors.New("invalid key buffer")
		}
		pk.Inode = binary.NativeEndian.Uint64(k[0:8])
		pk.MountID = binary.NativeEndian.Uint32(k[8:12])
		pk.PathID = binary.NativeEndian.Uint32(k[12:16])
	default:
		return errors.New("unsupported key type")
	}

	leaf, ok := m.entries[pk]
	if !ok {
		return ErrEntryNotFound
	}
	out, ok := valueOut.(*model.PathLeaf)
	if !ok {
		return errors.New("unsupported valueOut type")
	}
	*out = leaf
	return nil
}

type erpcSegmentEntry struct {
	inode   uint64
	mountID uint32
	name    string
}

func writeERPCSegments(buf []byte, challenge uint32, entries []erpcSegmentEntry) {
	clear(buf)
	offset := 0
	for _, e := range entries {
		binary.NativeEndian.PutUint64(buf[offset:offset+8], e.inode)
		binary.NativeEndian.PutUint32(buf[offset+8:offset+12], e.mountID)
		binary.NativeEndian.PutUint32(buf[offset+12:offset+16], challenge)
		offset += 16
		copy(buf[offset:], e.name)
		offset += len(e.name)
		buf[offset] = 0
		offset++
	}
}

func TestComputeFilenameFromParts(t *testing.T) {
	type testEntry struct {
		name     string
		parts    [][]byte
		expected string
	}

	entries := []testEntry{
		{
			name:     "empty",
			parts:    [][]byte{},
			expected: "/",
		},
		{
			name: "basic",
			parts: [][]byte{
				[]byte("a"),
				[]byte("b"),
				[]byte("c"),
			},
			expected: "/c/b/a",
		},
	}

	for _, entry := range entries {
		t.Run(entry.name, func(t *testing.T) {
			assert.Equal(t, entry.expected, computeFilenameFromParts(entry.parts))
			strParts := make([]string, len(entry.parts))
			for i, p := range entry.parts {
				strParts[i] = string(p)
			}
			assert.Equal(t, entry.expected, computeFilenameFromStringParts(strParts))
		})
	}
}

func TestERPCWarmsParentForMapFallback(t *testing.T) {
	dr, err := NewResolver(&config.Config{
		DentryCacheSize:            128,
		MapDentryResolutionEnabled: true,
	}, &statsd.NoOpClient{}, nil)
	require.NoError(t, err)

	dr.erpc = fakeERPCRequester{}
	dr.erpcSegment = make([]byte, 4096)
	dr.erpcSegmentSize = len(dr.erpcSegment)

	const mountID = uint32(7)
	const highPathID = uint32(0x00020000)

	leaf1Key := model.PathKey{Inode: 1001, MountID: mountID, PathID: highPathID | 0x0005}
	parentKey := model.PathKey{Inode: 200, MountID: mountID, PathID: highPathID}
	rootKey := model.PathKey{Inode: 1, MountID: mountID, PathID: highPathID}

	writeERPCSegments(dr.erpcSegment, dr.challenge, []erpcSegmentEntry{
		{inode: leaf1Key.Inode, mountID: mountID, name: "leaf1"},
		{inode: parentKey.Inode, mountID: mountID, name: "dir"},
		{inode: rootKey.Inode, mountID: mountID, name: "/"},
	})

	resolved, err := dr.ResolveFromERPC(leaf1Key, true, CallerFile)
	require.NoError(t, err)
	assert.Equal(t, "/dir/leaf1", resolved)

	// Add a second leaf in the kernel map whose parent carries the leaf's nonzero low PathID, while the parent itself was evicted from the kernel map.
	leaf2Key := model.PathKey{Inode: 1002, MountID: mountID, PathID: highPathID | 0x0001}
	var leaf2 model.PathLeaf
	leaf2.SetKey(leaf2Key)
	leaf2.Parent = model.PathKey{Inode: parentKey.Inode, MountID: mountID, PathID: leaf2Key.PathID}
	leaf2.SetName("leaf2")
	dr.pathnames = &fakePathnamesMap{
		entries: map[model.PathKey]model.PathLeaf{
			leaf2Key: leaf2,
		},
	}

	resolved2, err := dr.ResolveFromMap(leaf2Key, true, CallerFile)
	require.NoError(t, err)
	assert.Equal(t, "/dir/leaf2", resolved2)

	mapHits := dr.hitsCounters[counterEntry{
		resolutionType: metrics.KernelMapsTag,
		resolution:     metrics.PathResolutionTag,
		caller:         CallerFile,
	}].Load()
	cacheHits := dr.hitsCounters[counterEntry{
		resolutionType: metrics.CacheTag,
		resolution:     metrics.PathResolutionTag,
		caller:         CallerFile,
	}].Load()
	assert.Equal(t, int64(1), mapHits)
	assert.Equal(t, int64(1), cacheHits)
}

func TestResolveFromERPCNilRequesterReturnsError(t *testing.T) {
	dr, err := NewResolver(&config.Config{
		DentryCacheSize:             128,
		ERPCDentryResolutionEnabled: true,
	}, &statsd.NoOpClient{}, nil)
	require.NoError(t, err)

	_, err = dr.ResolveFromERPC(model.PathKey{Inode: 10, MountID: 1, PathID: 1}, true, CallerFile)
	require.Error(t, err)
}

func TestResolveFromMapParentCacheFallbackEdgeCases(t *testing.T) {
	const mountID = uint32(7)
	const highPathID = uint32(0x00030000)

	t.Run("hardlink-fallback-does-not-corrupt-cached-parent", func(t *testing.T) {
		dr, err := NewResolver(&config.Config{
			DentryCacheSize:            128,
			MapDentryResolutionEnabled: true,
		}, &statsd.NoOpClient{}, nil)
		require.NoError(t, err)

		keyA := model.PathKey{Inode: 10, MountID: mountID, PathID: highPathID}
		keyB := model.PathKey{Inode: 20, MountID: mountID, PathID: highPathID}
		keyOther := model.PathKey{Inode: 30, MountID: mountID, PathID: highPathID}
		rootKey := model.PathKey{Inode: 1, MountID: mountID, PathID: highPathID}

		// Warm /a/b/other in userspace cache.
		dr.cacheInode(keyOther, PathEntry{Parent: keyB, Name: "other"})
		dr.cacheInode(keyB, PathEntry{Parent: keyA, Name: "b"})
		dr.cacheInode(keyA, PathEntry{Parent: model.PathKey{}, Name: "a"})

		// Resolve /a/b/hardlink via ResolveFromMap(cache=false, CallerFileHardLink) where b is evicted from pathnames (hitting dr.cache) and a is still in pathnames.
		leafKey := model.PathKey{Inode: 40, MountID: mountID, PathID: highPathID | 0x0009}
		var leaf model.PathLeaf
		leaf.SetKey(leafKey)
		leaf.Parent = model.PathKey{Inode: keyB.Inode, MountID: mountID, PathID: leafKey.PathID}
		leaf.SetName("hardlink")

		var leafA model.PathLeaf
		leafA.SetKey(keyA)
		leafA.Parent = rootKey
		leafA.SetName("a")

		var rootLeaf model.PathLeaf
		rootLeaf.SetKey(rootKey)
		rootLeaf.SetName("/")

		dr.pathnames = &fakePathnamesMap{
			entries: map[model.PathKey]model.PathLeaf{
				leafKey: leaf,
				keyA:    leafA,
				rootKey: rootLeaf,
			},
		}

		resolved, err := dr.ResolveFromMap(leafKey, false, CallerFileHardLink)
		require.NoError(t, err)
		assert.Equal(t, "/a/b/hardlink", resolved)

		// Verify dr.cache[b] was not corrupted and /a/b/other still resolves from cache.
		otherResolved, err := dr.ResolveFromCache(keyOther, CallerFile)
		require.NoError(t, err)
		assert.Equal(t, "/a/b/other", otherResolved)
	})

	t.Run("non-hardlink-cache-false-callers-do-not-fallback", func(t *testing.T) {
		dr, err := NewResolver(&config.Config{
			DentryCacheSize:            128,
			MapDentryResolutionEnabled: true,
		}, &statsd.NoOpClient{}, nil)
		require.NoError(t, err)

		parentKey := model.PathKey{Inode: 20, MountID: mountID, PathID: highPathID}
		dr.cacheInode(parentKey, PathEntry{Parent: model.PathKey{}, Name: "dir"})

		leafKey := model.PathKey{Inode: 40, MountID: mountID, PathID: highPathID}
		var leaf model.PathLeaf
		leaf.SetKey(leafKey)
		leaf.Parent = parentKey
		leaf.SetName("leaf")
		dr.pathnames = &fakePathnamesMap{
			entries: map[model.PathKey]model.PathLeaf{
				leafKey: leaf,
			},
		}

		for _, caller := range []Caller{CallerCGroup, CallerDiscarder} {
			_, err := dr.ResolveFromMap(leafKey, false, caller)
			require.Error(t, err)
		}
	})

	t.Run("bumped-high-path-id-misses-stale-parent-cache", func(t *testing.T) {
		dr, err := NewResolver(&config.Config{
			DentryCacheSize:            128,
			MapDentryResolutionEnabled: true,
		}, &statsd.NoOpClient{}, nil)
		require.NoError(t, err)

		staleParentKey := model.PathKey{Inode: 20, MountID: mountID, PathID: highPathID}
		dr.cacheInode(staleParentKey, PathEntry{Parent: model.PathKey{}, Name: "old-dir"})

		bumpedHighPathID := uint32(0x00040000)
		leafKey := model.PathKey{Inode: 40, MountID: mountID, PathID: bumpedHighPathID | 0x0001}
		var leaf model.PathLeaf
		leaf.SetKey(leafKey)
		leaf.Parent = model.PathKey{Inode: 20, MountID: mountID, PathID: leafKey.PathID}
		leaf.SetName("leaf")
		dr.pathnames = &fakePathnamesMap{
			entries: map[model.PathKey]model.PathLeaf{
				leafKey: leaf,
			},
		}

		_, err = dr.ResolveFromMap(leafKey, true, CallerFile)
		var notFound *ErrDentryPathKeyNotFound
		require.ErrorAs(t, err, &notFound)
	})
}

func TestHardLinkBypassesLeafCache(t *testing.T) {
	dr, err := NewResolver(&config.Config{
		DentryCacheSize:            128,
		MapDentryResolutionEnabled: true,
	}, &statsd.NoOpClient{}, nil)
	require.NoError(t, err)

	const mountID = uint32(9)
	const highPathID = uint32(0x00010000)

	leafKey := model.PathKey{Inode: 500, MountID: mountID, PathID: highPathID | 0x0003}
	parentKey := model.PathKey{Inode: 100, MountID: mountID, PathID: highPathID | 0x0003}
	rootKey := model.PathKey{Inode: 1, MountID: mountID, PathID: highPathID | 0x0003}

	// Preload stale alias A in the userspace cache under the same key.
	dr.cacheInode(leafKey, PathEntry{Parent: parentKey, Name: "alias-a"})

	var leafB model.PathLeaf
	leafB.SetKey(leafKey)
	leafB.Parent = parentKey
	leafB.SetName("alias-b")

	var parentLeaf model.PathLeaf
	parentLeaf.SetKey(parentKey)
	parentLeaf.Parent = rootKey
	parentLeaf.SetName("dir")

	var rootLeaf model.PathLeaf
	rootLeaf.SetKey(rootKey)
	rootLeaf.SetName("/")

	dr.pathnames = &fakePathnamesMap{
		entries: map[model.PathKey]model.PathLeaf{
			leafKey:   leafB,
			parentKey: parentLeaf,
			rootKey:   rootLeaf,
		},
	}

	// Both full-path and basename resolution with cache=false (hardlink path) must return alias B from the kernel map.
	fullPath, err := dr.Resolve(leafKey, false, CallerFileHardLink)
	require.NoError(t, err)
	assert.Equal(t, "/dir/alias-b", fullPath)

	basename := dr.ResolveName(leafKey, false, CallerFileHardLink)
	assert.Equal(t, "alias-b", basename)

	// The leaf cache entry was not overwritten by the cache=false lookups.
	cachedLeaf, err := dr.lookupInodeFromCache(leafKey)
	require.NoError(t, err)
	assert.Equal(t, "alias-a", cachedLeaf.Name)
}

func TestDirectoryAndFilePathIDSeparation(t *testing.T) {
	dr, err := NewResolver(&config.Config{
		DentryCacheSize:            128,
		MapDentryResolutionEnabled: true,
	}, &statsd.NoOpClient{}, nil)
	require.NoError(t, err)

	const (
		mountID    = uint32(7)
		highPathID = uint32(1) << 16
		reusedIno  = uint64(500)
	)

	rootKey := model.PathKey{Inode: 1, MountID: mountID, PathID: highPathID}
	fileKey := model.PathKey{Inode: reusedIno, MountID: mountID, PathID: highPathID | 1}
	dirKey := model.PathKey{Inode: reusedIno, MountID: mountID, PathID: highPathID}

	dr.cacheInode(rootKey, PathEntry{Name: "/"})
	dr.cacheInode(fileKey, PathEntry{Parent: rootKey, Name: "old-file"})

	_, err = dr.ResolveFromCache(dirKey, CallerFile)
	require.ErrorIs(t, err, ErrEntryNotFound)

	var dirLeaf model.PathLeaf
	dirLeaf.SetKey(dirKey)
	dirLeaf.Parent = rootKey
	dirLeaf.SetName("new-dir")

	var rootLeaf model.PathLeaf
	rootLeaf.SetKey(rootKey)
	rootLeaf.SetName("/")

	dr.pathnames = &fakePathnamesMap{
		entries: map[model.PathKey]model.PathLeaf{
			dirKey:  dirLeaf,
			rootKey: rootLeaf,
		},
	}

	resolvedDir, err := dr.Resolve(dirKey, true, CallerFile)
	require.NoError(t, err)
	assert.Equal(t, "/new-dir", resolvedDir)
}

type dynamicERPCRequester struct {
	dr      *Resolver
	entries map[model.PathKey][]erpcSegmentEntry
}

func (r *dynamicERPCRequester) Request(req *erpc.Request) error {
	key := model.PathKey{
		Inode:   binary.NativeEndian.Uint64(req.Data[0:8]),
		MountID: binary.NativeEndian.Uint32(req.Data[8:12]),
		PathID:  binary.NativeEndian.Uint32(req.Data[12:16]),
	}
	challenge := binary.NativeEndian.Uint32(req.Data[28:32])
	segs, ok := r.entries[key]
	if !ok {
		return errors.New("not found")
	}
	writeERPCSegments(r.dr.erpcSegment, challenge, segs)
	return nil
}

func TestConcurrentResolveDoesNotCorruptOrRace(t *testing.T) {
	dr, err := NewResolver(&config.Config{
		DentryCacheSize:             128,
		ERPCDentryResolutionEnabled: true,
		MapDentryResolutionEnabled:  true,
	}, &statsd.NoOpClient{}, nil)
	require.NoError(t, err)

	const mountID = uint32(76)
	const highPathID = uint32(0x00010000)

	tmpKey := model.PathKey{Inode: 1001, MountID: mountID, PathID: highPathID | 1}
	mapTmpKey := model.PathKey{Inode: 1005, MountID: mountID, PathID: highPathID | 3}
	runKey := model.PathKey{Inode: 1002, MountID: mountID, PathID: highPathID}
	ddKey := model.PathKey{Inode: 1003, MountID: mountID, PathID: highPathID}
	optKey := model.PathKey{Inode: 1004, MountID: mountID, PathID: highPathID}
	rootKey := model.PathKey{Inode: 128, MountID: mountID, PathID: highPathID}

	passwdKey := model.PathKey{Inode: 2001, MountID: mountID, PathID: highPathID | 2}
	etcKey := model.PathKey{Inode: 2002, MountID: mountID, PathID: highPathID}

	dr.erpcSegment = make([]byte, 4096)
	dr.erpcSegmentSize = len(dr.erpcSegment)
	dr.erpc = &dynamicERPCRequester{
		dr: dr,
		entries: map[model.PathKey][]erpcSegmentEntry{
			tmpKey: {
				{inode: tmpKey.Inode, mountID: mountID, name: "registry.json.tmp1436701283"},
				{inode: runKey.Inode, mountID: mountID, name: "run"},
				{inode: ddKey.Inode, mountID: mountID, name: "datadog-agent"},
				{inode: optKey.Inode, mountID: mountID, name: "opt"},
				{inode: rootKey.Inode, mountID: mountID, name: "/"},
			},
			passwdKey: {
				{inode: passwdKey.Inode, mountID: mountID, name: "passwd"},
				{inode: etcKey.Inode, mountID: mountID, name: "etc"},
				{inode: rootKey.Inode, mountID: mountID, name: "/"},
			},
		},
	}
	dr.pathnames = &fakePathnamesMap{
		entries: map[model.PathKey]model.PathLeaf{
			mapTmpKey: makePathLeaf(mapTmpKey, runKey, "registry.json.tmp999"),
			runKey:    makePathLeaf(runKey, ddKey, "run"),
			ddKey:     makePathLeaf(ddKey, optKey, "datadog-agent"),
			optKey:    makePathLeaf(optKey, rootKey, "opt"),
			passwdKey: makePathLeaf(passwdKey, etcKey, "passwd"),
			etcKey:    makePathLeaf(etcKey, rootKey, "etc"),
			rootKey:   makePathLeaf(rootKey, model.PathKey{}, "/"),
		},
	}

	const iterations = 200
	var wg sync.WaitGroup
	wg.Add(3)

	errCh := make(chan error, iterations*3)

	// Event-loop-like caller: exercises Resolve(cache=true) -> ResolveFromCache/ResolveFromERPC
	// and ResolveFromMap(cache=true), writing dr.keys/dr.cacheNameEntries/dr.cache.
	go func() {
		defer wg.Done()
		for range iterations {
			got, err := dr.Resolve(tmpKey, true, CallerFile)
			if err != nil {
				errCh <- err
				return
			}
			if got != "/opt/datadog-agent/run/registry.json.tmp1436701283" {
				errCh <- errors.New("unexpected path for tmpKey: " + got)
				return
			}

			gotMap, err := dr.ResolveFromMap(mapTmpKey, true, CallerFile)
			if err != nil {
				errCh <- err
				return
			}
			if gotMap != "/opt/datadog-agent/run/registry.json.tmp999" {
				errCh <- errors.New("unexpected path for mapTmpKey: " + gotMap)
				return
			}
		}
	}()

	// Concurrent DumpDiscarders-like caller: Resolve(cache=false) and ResolveFromERPC(cache=false).
	go func() {
		defer wg.Done()
		for range iterations {
			got, err := dr.Resolve(passwdKey, false, CallerDiscarder)
			if err != nil {
				errCh <- err
				return
			}
			if got != "/etc/passwd" {
				errCh <- errors.New("unexpected path for passwdKey via Resolve: " + got)
				return
			}

			gotERPC, err := dr.ResolveFromERPC(passwdKey, false, CallerDiscarder)
			if err != nil {
				errCh <- err
				return
			}
			if gotERPC != "/etc/passwd" {
				errCh <- errors.New("unexpected path for passwdKey via ResolveFromERPC: " + gotERPC)
				return
			}
		}
	}()

	// Concurrent map-fallback caller: exercises ResolveFromMap(cache=false) racing with eRPC and cache=true.
	go func() {
		defer wg.Done()
		for range iterations {
			got, err := dr.ResolveFromMap(passwdKey, false, CallerDiscarder)
			if err != nil {
				errCh <- err
				return
			}
			if got != "/etc/passwd" {
				errCh <- errors.New("unexpected path for passwdKey via ResolveFromMap: " + got)
				return
			}
		}
	}()

	wg.Wait()
	close(errCh)
	for err := range errCh {
		require.NoError(t, err)
	}

	// Verify cached entries remained clean after concurrent access.
	cachedTmp, err := dr.ResolveFromCache(tmpKey, CallerFile)
	require.NoError(t, err)
	assert.Equal(t, "/opt/datadog-agent/run/registry.json.tmp1436701283", cachedTmp)

	cachedMapTmp, err := dr.ResolveFromCache(mapTmpKey, CallerFile)
	require.NoError(t, err)
	assert.Equal(t, "/opt/datadog-agent/run/registry.json.tmp999", cachedMapTmp)
}

func TestRequestResolveChallengeSkipsZero(t *testing.T) {
	dr, err := NewResolver(&config.Config{
		DentryCacheSize:             128,
		ERPCDentryResolutionEnabled: true,
	}, &statsd.NoOpClient{}, nil)
	require.NoError(t, err)
	dr.erpc = fakeERPCRequester{}

	key := model.PathKey{Inode: 42, MountID: 7, PathID: 1}

	// Direct zero value must be normalized to 1.
	dr.challenge = 0
	ch, err := dr.requestResolve(erpc.ResolvePathOp, key)
	require.NoError(t, err)
	assert.Equal(t, uint32(1), ch)
	assert.Equal(t, uint32(1), binary.NativeEndian.Uint32(dr.erpcRequest.Data[28:32]))

	// Wrapping past math.MaxUint32 must skip 0 and advance to 1.
	dr.challenge = math.MaxUint32
	ch, err = dr.requestResolve(erpc.ResolvePathOp, key)
	require.NoError(t, err)
	assert.Equal(t, uint32(math.MaxUint32), ch)
	assert.Equal(t, uint32(1), dr.challenge)

	chNext, err := dr.requestResolve(erpc.ResolvePathOp, key)
	require.NoError(t, err)
	assert.Equal(t, uint32(1), chNext)
	assert.Equal(t, uint32(1), binary.NativeEndian.Uint32(dr.erpcRequest.Data[28:32]))
}

func makePathLeaf(key, parent model.PathKey, name string) model.PathLeaf {
	var leaf model.PathLeaf
	leaf.SetKey(key)
	leaf.Parent = parent
	leaf.SetName(name)
	return leaf
}

func TestResolveFromMapRejectsRecycledLRUSlot(t *testing.T) {
	const (
		mountID    = uint32(76)
		highPathID = uint32(0x00010000)
		rootIno    = uint64(128)
	)

	tmpKey := model.PathKey{Inode: 1001, MountID: mountID, PathID: highPathID | 0x0001}
	runKey := model.PathKey{Inode: 1002, MountID: mountID, PathID: highPathID}
	ddKey := model.PathKey{Inode: 1003, MountID: mountID, PathID: highPathID}
	optKey := model.PathKey{Inode: 1004, MountID: mountID, PathID: highPathID}
	rootKey := model.PathKey{Inode: rootIno, MountID: mountID, PathID: highPathID}

	passwdKey := model.PathKey{Inode: 2001, MountID: mountID, PathID: highPathID | 0x0002}
	etcKey := model.PathKey{Inode: 2002, MountID: mountID, PathID: highPathID}
	rootKey2 := model.PathKey{Inode: rootIno, MountID: mountID, PathID: highPathID | 0x0002}

	t.Run("recycled-root-slot-does-not-splice-unrelated-path", func(t *testing.T) {
		dr, err := NewResolver(&config.Config{
			DentryCacheSize:            128,
			MapDentryResolutionEnabled: true,
		}, &statsd.NoOpClient{}, nil)
		require.NoError(t, err)

		// Simulate BPF_MAP_TYPE_LRU_HASH slot reuse: looking up rootKey returns a slot
		// that another CPU already recycled for /etc/passwd.
		dr.pathnames = &fakePathnamesMap{
			entries: map[model.PathKey]model.PathLeaf{
				tmpKey:   makePathLeaf(tmpKey, runKey, "registry.json.tmp1436701283"),
				runKey:   makePathLeaf(runKey, ddKey, "run"),
				ddKey:    makePathLeaf(ddKey, optKey, "datadog-agent"),
				optKey:   makePathLeaf(optKey, rootKey, "opt"),
				rootKey:  makePathLeaf(passwdKey, etcKey, "passwd"),
				etcKey:   makePathLeaf(etcKey, rootKey2, "etc"),
				rootKey2: makePathLeaf(rootKey2, model.PathKey{}, "/"),
			},
		}

		resolved, err := dr.ResolveFromMap(tmpKey, true, CallerFile)
		var notFound *ErrDentryPathKeyNotFound
		require.ErrorAs(t, err, &notFound, "recycled LRU slot must be rejected instead of returning %q", resolved)
		assert.Equal(t, rootKey, notFound.PathKey)
		assert.Equal(t, int64(1), dr.mapKeyMismatch.Load())

		// Must not poison userspace cache so a follow-up event on the same inode (e.g. fchmod)
		// cannot inherit a spliced path.
		_, cacheErr := dr.ResolveFromCache(tmpKey, CallerFile)
		require.ErrorIs(t, cacheErr, ErrEntryNotFound)
	})

	t.Run("recycled-root-slot-falls-back-to-cached-parent", func(t *testing.T) {
		dr, err := NewResolver(&config.Config{
			DentryCacheSize:            128,
			MapDentryResolutionEnabled: true,
		}, &statsd.NoOpClient{}, nil)
		require.NoError(t, err)

		// Warm clean root entry in userspace cache.
		dr.cacheInode(rootKey, PathEntry{Name: "/"})

		dr.pathnames = &fakePathnamesMap{
			entries: map[model.PathKey]model.PathLeaf{
				tmpKey:   makePathLeaf(tmpKey, runKey, "registry.json.tmp1436701283"),
				runKey:   makePathLeaf(runKey, ddKey, "run"),
				ddKey:    makePathLeaf(ddKey, optKey, "datadog-agent"),
				optKey:   makePathLeaf(optKey, rootKey, "opt"),
				rootKey:  makePathLeaf(passwdKey, etcKey, "passwd"),
				etcKey:   makePathLeaf(etcKey, rootKey2, "etc"),
				rootKey2: makePathLeaf(rootKey2, model.PathKey{}, "/"),
			},
		}

		resolved, err := dr.ResolveFromMap(tmpKey, true, CallerFile)
		require.NoError(t, err)
		assert.Equal(t, "/opt/datadog-agent/run/registry.json.tmp1436701283", resolved)
		assert.Equal(t, int64(1), dr.mapKeyMismatch.Load())
	})

	t.Run("torn-backward-copy-tail-tag-mismatch-rejected", func(t *testing.T) {
		dr, err := NewResolver(&config.Config{
			DentryCacheSize:            128,
			MapDentryResolutionEnabled: true,
		}, &statsd.NoOpClient{}, nil)
		require.NoError(t, err)

		// Simulate backward memcpy mid-flight: head Key still equals rootKey,
		// while tail KeyTag and payload already belong to passwdKey.
		tornLeaf := makePathLeaf(passwdKey, etcKey, "passwd")
		tornLeaf.Key = rootKey

		dr.pathnames = &fakePathnamesMap{
			entries: map[model.PathKey]model.PathLeaf{
				tmpKey:   makePathLeaf(tmpKey, runKey, "registry.json.tmp1436701283"),
				runKey:   makePathLeaf(runKey, ddKey, "run"),
				ddKey:    makePathLeaf(ddKey, optKey, "datadog-agent"),
				optKey:   makePathLeaf(optKey, rootKey, "opt"),
				rootKey:  tornLeaf,
				etcKey:   makePathLeaf(etcKey, rootKey2, "etc"),
				rootKey2: makePathLeaf(rootKey2, model.PathKey{}, "/"),
			},
		}

		resolved, err := dr.ResolveFromMap(tmpKey, true, CallerFile)
		var notFound *ErrDentryPathKeyNotFound
		require.ErrorAs(t, err, &notFound, "torn LRU slot must be rejected instead of returning %q", resolved)
	})

	t.Run("resolve-name-and-parent-from-map-reject-recycled-slot", func(t *testing.T) {
		dr, err := NewResolver(&config.Config{
			DentryCacheSize:            128,
			MapDentryResolutionEnabled: true,
		}, &statsd.NoOpClient{}, nil)
		require.NoError(t, err)

		dr.pathnames = &fakePathnamesMap{
			entries: map[model.PathKey]model.PathLeaf{
				rootKey: makePathLeaf(passwdKey, etcKey, "passwd"),
			},
		}

		name, err := dr.ResolveNameFromMap(rootKey, true, CallerFile)
		require.Error(t, err)
		assert.Empty(t, name)

		parent, err := dr.ResolveParentFromMap(rootKey)
		require.Error(t, err)
		assert.Equal(t, model.PathKey{}, parent)
		assert.Equal(t, int64(2), dr.mapKeyMismatch.Load())
	})

	t.Run("erpc-key-mismatch-ret-code", func(t *testing.T) {
		assert.Equal(t, "key_mismatch", eRPCKeyMismatch.String())
		assert.True(t, slices.Contains(allERPCRet(), eRPCKeyMismatch))
	})
}

func TestPathLeafLayoutAndMarshal(t *testing.T) {
	assert.Equal(t, uintptr(model.PathLeafSize), unsafe.Sizeof(model.PathLeaf{}))

	key := model.PathKey{Inode: 0x0102030405060708, MountID: 76, PathID: 0x00010002}
	parent := model.PathKey{Inode: 128, MountID: 76, PathID: 0x00010000}

	leaf := makePathLeaf(key, parent, "passwd")
	assert.True(t, leaf.MatchesKey(key))
	assert.False(t, leaf.MatchesKey(parent))

	raw, err := leaf.MarshalBinary()
	require.NoError(t, err)
	require.Len(t, raw, model.PathLeafSize)

	assert.Equal(t, key.Inode, binary.NativeEndian.Uint64(raw[0:8]))
	assert.Equal(t, key.MountID, binary.NativeEndian.Uint32(raw[8:12]))
	assert.Equal(t, key.PathID, binary.NativeEndian.Uint32(raw[12:16]))
	assert.Equal(t, parent.Inode, binary.NativeEndian.Uint64(raw[16:24]))
	assert.Equal(t, parent.MountID, binary.NativeEndian.Uint32(raw[24:28]))
	assert.Equal(t, parent.PathID, binary.NativeEndian.Uint32(raw[28:32]))
	assert.Equal(t, "passwd", model.NullTerminatedString(raw[32:32+model.MaxSegmentLength+1]))
	assert.Equal(t, uint16(len("passwd")+1), binary.NativeEndian.Uint16(raw[288:290]))
	assert.Equal(t, model.PathKeyTag(key), binary.NativeEndian.Uint32(raw[292:296]))

	// Cross-language golden values shared with test_resolve_dentry_populates_key_and_tag in C
	// so Go PathKeyTag and eBPF path_key_tag cannot silently drift.
	assert.Equal(t, uint32(0x6b913a9b), model.PathKeyTag(key))
	assert.Equal(t, uint32(0x75c00635), model.PathKeyTag(model.PathKey{Inode: 1001, MountID: 76, PathID: 0x00020005}))

	// Consecutive inodes with consecutive low path_ids must not collide on the tail tag.
	k1 := model.PathKey{Inode: 128, MountID: 76, PathID: 0x00010001}
	k2 := model.PathKey{Inode: 129, MountID: 76, PathID: 0x00010000}
	assert.NotEqual(t, model.PathKeyTag(k1), model.PathKeyTag(k2))
}
