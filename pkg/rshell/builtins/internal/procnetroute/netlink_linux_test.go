// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux

package procnetroute

import (
	"context"
	"encoding/binary"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func appendNLMsg(buf []byte, msgType, flags uint16, seq uint32, payload []byte) []byte {
	nlLen := nlmsgHdrLen + len(payload)
	aligned := (nlLen + 3) &^ 3
	msg := make([]byte, aligned)
	binary.NativeEndian.PutUint32(msg[0:4], uint32(nlLen))
	binary.NativeEndian.PutUint16(msg[4:6], msgType)
	binary.NativeEndian.PutUint16(msg[6:8], flags)
	binary.NativeEndian.PutUint32(msg[8:12], seq)
	copy(msg[nlmsgHdrLen:], payload)
	return append(buf, msg...)
}

func TestConsumeNetlinkDatagram(t *testing.T) {
	statusBytes := func(v int32) []byte {
		var b [4]byte
		binary.NativeEndian.PutUint32(b[:], uint32(v))
		return b[:]
	}

	t.Run("multipart_done_ok", func(t *testing.T) {
		var dg []byte
		dg = appendNLMsg(dg, rtmNewRoute, nlmFMulti, netlinkSeq, []byte{1, 2, 3, 4})
		dg = appendNLMsg(dg, nlmsgDone, nlmFMulti, netlinkSeq, statusBytes(0))

		var replies [][]byte
		done, err := consumeNetlinkDatagram(dg, rtmGetRoute, rtmNewRoute, true, &replies)
		require.NoError(t, err)
		assert.True(t, done)
		require.Len(t, replies, 1)
		assert.Equal(t, []byte{1, 2, 3, 4}, replies[0])
	})

	t.Run("multipart_done_empty_payload_ok", func(t *testing.T) {
		dg := appendNLMsg(nil, nlmsgDone, nlmFMulti, netlinkSeq, nil)
		var replies [][]byte
		done, err := consumeNetlinkDatagram(dg, rtmGetRoute, rtmNewRoute, true, &replies)
		require.NoError(t, err)
		assert.True(t, done)
	})

	t.Run("dump_intr_on_reply", func(t *testing.T) {
		var dg []byte
		dg = appendNLMsg(dg, rtmNewRoute, nlmFMulti|nlmFDumpIntr, netlinkSeq, []byte{1, 2, 3, 4})
		dg = appendNLMsg(dg, nlmsgDone, nlmFMulti, netlinkSeq, statusBytes(0))

		var replies [][]byte
		done, err := consumeNetlinkDatagram(dg, rtmGetRoute, rtmNewRoute, true, &replies)
		assert.False(t, done)
		assert.ErrorIs(t, err, ErrNetlinkDumpInterrupted)
	})

	t.Run("dump_intr_on_done", func(t *testing.T) {
		var dg []byte
		dg = appendNLMsg(dg, rtmNewRoute, nlmFMulti, netlinkSeq, []byte{1, 2, 3, 4})
		dg = appendNLMsg(dg, nlmsgDone, nlmFMulti|nlmFDumpIntr, netlinkSeq, statusBytes(0))

		var replies [][]byte
		done, err := consumeNetlinkDatagram(dg, rtmGetRoute, rtmNewRoute, true, &replies)
		assert.False(t, done)
		assert.ErrorIs(t, err, ErrNetlinkDumpInterrupted)
	})

	t.Run("done_negative_error_status", func(t *testing.T) {
		var dg []byte
		dg = appendNLMsg(dg, rtmNewRoute, nlmFMulti, netlinkSeq, []byte{1, 2, 3, 4})
		dg = appendNLMsg(dg, nlmsgDone, nlmFMulti, netlinkSeq, statusBytes(-int32(syscall.ENOMEM)))

		var replies [][]byte
		done, err := consumeNetlinkDatagram(dg, rtmGetRoute, rtmNewRoute, true, &replies)
		assert.False(t, done)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "12")
	})

	t.Run("done_truncated_payload", func(t *testing.T) {
		dg := appendNLMsg(nil, nlmsgDone, nlmFMulti, netlinkSeq, []byte{0x01, 0x02})
		var replies [][]byte
		done, err := consumeNetlinkDatagram(dg, rtmGetRoute, rtmNewRoute, true, &replies)
		assert.False(t, done)
		require.Error(t, err)
	})

	t.Run("single_lookup_errnos", func(t *testing.T) {
		cases := []struct {
			name    string
			errno   syscall.Errno
			wantErr error
		}{
			{"enetunreach", syscall.ENETUNREACH, ErrRouteUnreachable},
			{"ehostunreach", syscall.EHOSTUNREACH, ErrRouteHostUnreachable},
			{"eacces", syscall.EACCES, ErrRouteProhibited},
			{"einval", syscall.EINVAL, ErrRouteInvalid},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				dg := appendNLMsg(nil, nlmsgError, 0, netlinkSeq, statusBytes(-int32(tc.errno)))
				var replies [][]byte
				done, err := consumeNetlinkDatagram(dg, rtmGetRoute, rtmNewRoute, false, &replies)
				assert.False(t, done)
				assert.ErrorIs(t, err, tc.wantErr)
			})
		}
	})
}

func TestNetlinkRecvTimeval(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)

	t.Run("no_deadline_defaults_to_5s", func(t *testing.T) {
		tv, ok := netlinkRecvTimeval(context.Background(), now)
		require.True(t, ok)
		assert.Equal(t, int64(5), int64(tv.Sec))
		assert.Equal(t, int64(0), int64(tv.Usec))
	})

	t.Run("deadline_beyond_5s_clamped", func(t *testing.T) {
		ctx, cancel := context.WithDeadline(context.Background(), now.Add(30*time.Second))
		defer cancel()
		tv, ok := netlinkRecvTimeval(ctx, now)
		require.True(t, ok)
		assert.Equal(t, int64(5), int64(tv.Sec))
		assert.Equal(t, int64(0), int64(tv.Usec))
	})

	t.Run("deadline_within_5s_preserved", func(t *testing.T) {
		ctx, cancel := context.WithDeadline(context.Background(), now.Add(1250*time.Millisecond))
		defer cancel()
		tv, ok := netlinkRecvTimeval(ctx, now)
		require.True(t, ok)
		assert.Equal(t, int64(1), int64(tv.Sec))
		assert.Equal(t, int64(250_000), int64(tv.Usec))
	})

	t.Run("sub_microsecond_positive_never_zero", func(t *testing.T) {
		ctx, cancel := context.WithDeadline(context.Background(), now.Add(500*time.Nanosecond))
		defer cancel()
		tv, ok := netlinkRecvTimeval(ctx, now)
		require.True(t, ok)
		assert.Equal(t, int64(0), int64(tv.Sec))
		assert.Equal(t, int64(1), int64(tv.Usec))
	})

	t.Run("expired_deadline_rejected", func(t *testing.T) {
		ctx, cancel := context.WithDeadline(context.Background(), now)
		defer cancel()
		_, ok := netlinkRecvTimeval(ctx, now)
		assert.False(t, ok)

		ctxPast, cancelPast := context.WithDeadline(context.Background(), now.Add(-time.Second))
		defer cancelPast()
		_, ok = netlinkRecvTimeval(ctxPast, now)
		assert.False(t, ok)
	})
}
