// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build kubeapiserver

package gputopologygate

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

type fakeStore struct {
	synced bool
}

func (s *fakeStore) HasSynced() bool {
	return s.synced
}

func TestGate(t *testing.T) {
	var nilGate *Gate
	assert.False(t, nilGate.Synced())

	gate := New()
	assert.False(t, gate.Synced(), "no pod store")

	nodes := &fakeStore{}
	gate.AddStores(nodes)
	pods := &fakeStore{}
	gate.SetPodStore(pods)
	assert.False(t, gate.Synced(), "nothing synced")

	pods.synced = true
	assert.False(t, gate.Synced(), "nodes not synced")

	nodes.synced = true
	assert.True(t, gate.Synced())

	gate.SetPodStore(nil)
	assert.False(t, gate.Synced(), "no pod store")
}
