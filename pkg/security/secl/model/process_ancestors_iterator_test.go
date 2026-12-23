// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

package model

import (
	"testing"

	"github.com/DataDog/datadog-agent/pkg/security/secl/compiler/eval"
)

func TestProcessAncestorsIteratorAt(t *testing.T) {
	chain := make([]*ProcessCacheEntry, 5)
	for i := range chain {
		chain[i] = &ProcessCacheEntry{}
		chain[i].Pid = uint32(i + 1)
		if i > 0 {
			chain[i-1].Ancestor = chain[i]
		}
	}

	event := NewFakeEvent()
	event.ProcessContext = &ProcessContext{Ancestor: chain[0]}
	ctx := eval.NewContext(event)
	it := &ProcessAncestorsIterator{}

	for _, pos := range []int{0, 1, 3, 3, 4, 2, 0, 4} {
		if got := it.At(ctx, "A", pos); got != chain[pos] {
			t.Fatalf("At(%d): got pid %v, expected %d", pos, got, chain[pos].Pid)
		}
	}

	if got := it.At(ctx, "A", 5); got != nil {
		t.Errorf("At(5): expected nil, got pid %d", got.Pid)
	}
	if got := it.At(ctx, "A", 1); got != chain[1] {
		t.Errorf("At(1) after out of range: unexpected entry")
	}

	ctx.RegisterCache["A"] = &eval.RegisterCacheEntry{Pos: 1, Value: &Flow{}}
	if got := it.At(ctx, "A", 2); got != chain[2] {
		t.Errorf("At(2) with a cache entry of another type: unexpected entry")
	}
}
