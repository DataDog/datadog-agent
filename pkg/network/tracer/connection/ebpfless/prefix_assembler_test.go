// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build (linux && bpf) || darwin

package ebpfless

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPrefixAssemblerReordersAndMergesOverlap(t *testing.T) {
	var assembler PrefixAssembler
	assembler.Add(105, []byte(" world"))
	assembler.Add(100, []byte("hello"))
	assembler.Add(103, []byte("lo world!"))

	require.Equal(t, "hello world!", string(assembler.Bytes()))
	require.Equal(t, "world!", string(assembler.BytesFrom(106)))
	require.Nil(t, assembler.BytesFrom(99))
	require.Nil(t, assembler.BytesFrom(112))
}

func TestPrefixAssemblerBytesFromWaitsForStart(t *testing.T) {
	var assembler PrefixAssembler
	assembler.Add(105, []byte("world"))
	require.Nil(t, assembler.BytesFrom(100))

	assembler.Add(100, []byte("hello"))
	require.Equal(t, "helloworld", string(assembler.BytesFrom(100)))
}

func TestPrefixAssemblerDropBefore(t *testing.T) {
	var assembler PrefixAssembler
	assembler.Add(105, []byte("world"))
	assembler.Add(115, []byte("again"))
	// 110-114 never arrives: the segment before the gap hides the one after it
	require.Nil(t, assembler.BytesFrom(115))

	assembler.DropBefore(110)
	require.Equal(t, "again", string(assembler.BytesFrom(115)))
	_, ok := assembler.SegmentAt(105)
	require.False(t, ok)

	// a segment that reaches past seq stays
	assembler.Add(120, []byte("!"))
	assembler.DropBefore(118)
	require.Equal(t, "in!", string(assembler.BytesFrom(118)))
	require.Equal(t, "again!", string(assembler.BytesFrom(115)))
}

func TestPrefixAssemblerBytesFromAcrossSeqWrap(t *testing.T) {
	var assembler PrefixAssembler
	assembler.Add(0xfffffffe, []byte("ab"))
	assembler.Add(0, []byte("cd"))
	require.Equal(t, "abcd", string(assembler.BytesFrom(0xfffffffe)))
}

func TestPrefixAssemblerLimit(t *testing.T) {
	assembler := PrefixAssembler{Limit: 4}
	require.True(t, assembler.Add(0, []byte("abcdef")))
	require.True(t, assembler.Truncated())
	require.Equal(t, "abcd", string(assembler.Bytes()))
	require.False(t, assembler.Add(4, []byte("ef")))
}

func TestPrefixAssemblerReplacementRespectsLimit(t *testing.T) {
	const half = DefaultPrefixLimit / 2

	t.Run("clamped", func(t *testing.T) {
		var assembler PrefixAssembler
		require.True(t, assembler.Add(0, make([]byte, half/2)))
		require.True(t, assembler.Add(half, make([]byte, half)))

		require.True(t, assembler.Add(0, make([]byte, half+half/2)))
		require.Equal(t, DefaultPrefixLimit, assembler.Stored())
		require.Len(t, assembler.segments[0].data, half)
		require.True(t, assembler.Truncated())
	})

	t.Run("full", func(t *testing.T) {
		var assembler PrefixAssembler
		require.True(t, assembler.Add(0, make([]byte, half)))
		require.True(t, assembler.Add(half, make([]byte, half)))

		require.False(t, assembler.Add(0, make([]byte, half+half/2)))
		require.Equal(t, DefaultPrefixLimit, assembler.Stored())
		require.Len(t, assembler.segments[0].data, half)
		require.True(t, assembler.Truncated())
	})
}
