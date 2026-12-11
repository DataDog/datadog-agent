// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build darwin

package darwin

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestPktapJoinReplyMetadataAfterExit(t *testing.T) {
	// The SYN has no PID, and the SYN-ACK identifies nc by its effective PID.
	syn, ok := parsePktapPacket("1797021546.506040 (en0, out) IP 192.0.2.1.49434 > 198.51.100.1.443: Flags [SEW], seq 3205665705, win 65535, length 0")
	require.True(t, ok)
	reply, ok := parsePktapPacket("1797021546.514532 (en0, proc kernel_task:0, eproc nc:4243, in) IP 198.51.100.1.443 > 192.0.2.1.49434: Flags [S.E], seq 1999038967, ack 3205665706, win 65535, length 0")
	require.True(t, ok)

	j := newPktapJoin()
	now := syn.at.Add(time.Second)
	j.addPacket(reply, now)
	j.addPacket(syn, now)
	require.Len(t, j.flows, 1)

	tr := newTestTranslator(t)
	_, err := tr.Translate(execMessage(t, 4242, 1, "/bin/sh", []string{"sh"}))
	require.NoError(t, err)
	fork, err := tr.Translate(forkMessage(t, 4243, 4242, "/bin/sh"))
	require.NoError(t, err)
	j.recordImage(fork.ProcessCacheEntry, syn.at.Add(-2*time.Millisecond), "fork", 1)
	child, err := tr.Translate(execMessage(t, 4243, 4242, "/usr/bin/nc", []string{"nc"}))
	require.NoError(t, err)
	j.recordImage(child.ProcessCacheEntry, syn.at.Add(-time.Millisecond), "exec", 2)
	j.noteProcessGap()
	require.Nil(t, j.imageAt(4243, reply.at), "an open image needs revalidation across a gap")
	_, err = tr.Translate(exitMessage(t, 4243, 0))
	require.NoError(t, err)
	j.finishImage(4243, 1, reply.at.Add(time.Millisecond))
	require.Nil(t, j.imageAt(4243, reply.at), "a different PID version does not close the image")
	j.finishImage(4243, 2, reply.at.Add(time.Millisecond))
	j.noteProcessGap()
	next, err := tr.Translate(execMessage(t, 4243, 1, "/bin/echo", []string{"echo"}))
	require.NoError(t, err)
	j.recordImage(next.ProcessCacheEntry, reply.at.Add(2*time.Millisecond), "exec", 3)

	for key, handshake := range j.flows {
		flow := j.result(key, handshake)
		require.Equal(t, "joined", flow.Status)
		require.Zero(t, flow.SYNPID)
		require.EqualValues(t, 4243, flow.ReplyPID)
		require.NotNil(t, flow.Process)
		require.Equal(t, "/usr/bin/nc", flow.Process.Path)
		require.Contains(t, flow.Process.Ancestors, processNode{PID: 4242, PPID: 1, Path: "/bin/sh"})
	}

	// A later SYN observation with the same tuple and sequence must not
	// substitute a different image for the one that was present at initiation.
	retry := syn
	retry.at, retry.pid = reply.at.Add(3*time.Millisecond), 4243
	j.addPacket(retry, now)
	for key, handshake := range j.flows {
		flow := j.result(key, handshake)
		require.Equal(t, "missing_process_identity", flow.Status)
		require.Nil(t, flow.Process)
		require.True(t, flow.SYNAt.Equal(syn.at))
	}
}

func TestPktapJoinTunnelReportsMissingOrConflictingReplyPID(t *testing.T) {
	syn, ok := parsePktapPacket("1797021546.506040 (utun4, proc nc:4243, out) IP 192.0.2.1.49434 > 198.51.100.1.443: Flags [S], seq 4294967295, win 65535, length 0")
	require.True(t, ok)
	reply, ok := parsePktapPacket("1797021546.514532 (utun4, in) IP 198.51.100.1.443 > 192.0.2.1.49434: Flags [S.], seq 1999038967, ack 0, win 65535, length 0")
	require.True(t, ok)
	j := newPktapJoin()
	tr := newTestTranslator(t)
	child, err := tr.Translate(execMessage(t, 4243, 1, "/usr/bin/nc", []string{"nc"}))
	require.NoError(t, err)
	j.recordImage(child.ProcessCacheEntry, syn.at.Add(-time.Millisecond), "exec", 2)
	j.addPacket(syn, syn.at)
	j.addPacket(reply, syn.at)
	require.Len(t, j.flows, 1)
	for key, handshake := range j.flows {
		flow := j.result(key, handshake)
		require.Equal(t, "joined", flow.Status)
		require.EqualValues(t, 4243, flow.SYNPID)
		require.Zero(t, flow.ReplyPID)
		require.True(t, flow.ReplyAt.Equal(reply.at))
	}

	reply.pid = 4244
	j.addPacket(reply, syn.at)
	for key, handshake := range j.flows {
		flow := j.result(key, handshake)
		require.Equal(t, "conflicting_pid", flow.Status)
		require.Nil(t, flow.Process)
	}
}
