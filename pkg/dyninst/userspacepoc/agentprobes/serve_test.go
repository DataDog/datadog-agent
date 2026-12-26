// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux && bpf

package agentprobes

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRefusal(t *testing.T) {
	live := []session{{id: "a", pid: 10, uid: 1000}}
	// The process reconnects, with its runtime ID: it replaces its session.
	require.Empty(t, refusal(live, session{id: "a", pid: 10, uid: 1000}))
	// The same process with another runtime ID.
	require.Contains(t, refusal(live, session{id: "b", pid: 10, uid: 1000}),
		"has a session already")
	// Another process of the same user.
	require.Empty(t, refusal(live, session{id: "b", pid: 11, uid: 1000}))

	live = nil
	for i := 0; i < maxSessionsPerUID; i++ {
		live = append(live, session{id: fmt.Sprint(i), pid: 100 + i, uid: 1000})
	}
	require.Contains(t, refusal(live, session{id: "x", pid: 1, uid: 1000}),
		"sessions already")
	require.Empty(t, refusal(live, session{id: "x", pid: 1, uid: 1001}))
	// Replacing one of the user's sessions adds none.
	require.Empty(t, refusal(live, session{id: "0", pid: 100, uid: 1000}))

	live = nil
	for i := 0; i < maxSessions; i++ {
		live = append(live, session{id: fmt.Sprint(i), pid: 100 + i, uid: i})
	}
	require.Contains(t, refusal(live, session{id: "x", pid: 1, uid: 1}),
		"the agent has")
}
