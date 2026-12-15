// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package tracker

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

func newTracker(t *testing.T, maxClients, maxPerClient int) *Tracker {
	t.Helper()
	tr, err := New(maxClients, maxPerClient)
	require.NoError(t, err)
	return tr
}

func TestNew(t *testing.T) {
	for _, limits := range [][2]int{{0, 1}, {1, 0}, {-1, 1}} {
		_, err := New(limits[0], limits[1])
		require.ErrorContains(t, err, "must be positive")
	}
}

func TestTrack(t *testing.T) {
	t.Run("duplicate in flight", func(t *testing.T) {
		tr := newTracker(t, 10, 10)
		require.NoError(t, tr.Track("a", 10, 1))
		require.ErrorIs(t, tr.Track("a", 10, 1), ErrInProgress)
		// differs in one part of the id
		require.NoError(t, tr.Track("b", 10, 1))
		require.NoError(t, tr.Track("a", 20, 1))
		require.NoError(t, tr.Track("a", 10, 2))
	})

	t.Run("pending is tracked again", func(t *testing.T) {
		tr := newTracker(t, 10, 10)
		require.NoError(t, tr.Track("a", 10, 1))
		tr.Clear("a", 10, 1, true)
		require.NoError(t, tr.Track("a", 10, 1))
		require.ErrorIs(t, tr.Track("a", 10, 1), ErrInProgress)
	})

	t.Run("cleared is tracked again", func(t *testing.T) {
		tr := newTracker(t, 10, 10)
		require.NoError(t, tr.Track("a", 10, 1))
		tr.Clear("a", 10, 1, false)
		require.NoError(t, tr.Track("a", 10, 1))
	})
}

func TestLimits(t *testing.T) {
	t.Run("clients", func(t *testing.T) {
		tr := newTracker(t, 2, 10)
		require.NoError(t, tr.Track("a", 10, 1))
		require.NoError(t, tr.Track("b", 10, 1))
		require.ErrorIs(t, tr.Track("c", 10, 1), ErrFull)
		// a tracked client is not a new one
		require.NoError(t, tr.Track("a", 10, 2))
	})

	t.Run("payloads per client", func(t *testing.T) {
		tr := newTracker(t, 10, 2)
		require.NoError(t, tr.Track("a", 10, 1))
		require.NoError(t, tr.Track("a", 20, 1))
		require.ErrorIs(t, tr.Track("a", 10, 2), ErrFull)
		require.NoError(t, tr.Track("b", 10, 2))
	})

	t.Run("pending payloads count", func(t *testing.T) {
		tr := newTracker(t, 1, 1)
		require.NoError(t, tr.Track("a", 10, 1))
		tr.Clear("a", 10, 1, true)
		require.ErrorIs(t, tr.Track("a", 10, 2), ErrFull)
		require.ErrorIs(t, tr.Track("b", 10, 1), ErrFull)
		// claiming it again does not need room
		require.NoError(t, tr.Track("a", 10, 1))
	})

	t.Run("cleared payloads free room", func(t *testing.T) {
		tr := newTracker(t, 1, 1)
		require.NoError(t, tr.Track("a", 10, 1))
		tr.Clear("a", 10, 1, false)
		require.NoError(t, tr.Track("b", 10, 1))
	})
}

func TestClear(t *testing.T) {
	t.Run("untracked", func(t *testing.T) {
		tr := newTracker(t, 1, 1)
		tr.Clear("a", 10, 1, true)
		tr.Clear("a", 10, 1, false)
		require.NoError(t, tr.Track("b", 10, 1))
	})

	t.Run("pending", func(t *testing.T) {
		tr := newTracker(t, 1, 1)
		require.NoError(t, tr.Track("a", 10, 1))
		tr.Clear("a", 10, 1, true)
		// only an in-flight payload is cleared
		tr.Clear("a", 10, 1, false)
		require.ErrorIs(t, tr.Track("b", 10, 1), ErrFull)
	})
}

func TestForget(t *testing.T) {
	tr := newTracker(t, 10, 10)
	require.NoError(t, tr.Track("a", 10, 1))
	require.NoError(t, tr.Track("a", 20, 1))
	require.NoError(t, tr.Track("b", 10, 1))
	require.NoError(t, tr.Track("c", 10, 1))
	tr.Clear("a", 10, 1, true)
	tr.Clear("a", 20, 1, true)
	tr.Clear("b", 10, 1, true)

	tr.Forget(20)
	require.Equal(t, map[uint64]*window{
		10: {payloads: map[payload]state{{"c", 1}: inFlight}},
		20: {payloads: map[payload]state{{"a", 1}: pending}},
	}, tr.windows)
	require.Equal(t, map[string]int{"a": 1, "c": 1}, tr.clients)

	// an in-flight payload kept by Forget is still cleared
	tr.Clear("c", 10, 1, false)
	require.Equal(t, map[uint64]*window{
		20: {payloads: map[payload]state{{"a", 1}: pending}},
	}, tr.windows)
	require.Equal(t, map[string]int{"a": 1}, tr.clients)
}

// waitFor runs Wait for window ts with a deadline of d, and returns its result
// and how long it blocked.
func waitFor(tr *Tracker, ts uint64, d time.Duration) (bool, time.Duration) {
	start := time.Now()
	ok := tr.Wait(ts, start.Add(d))
	return ok, time.Since(start)
}

func TestWait(t *testing.T) {
	t.Run("no payloads", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			tr := newTracker(t, 10, 10)
			require.NoError(t, tr.Track("a", 20, 1))
			ok, waited := waitFor(tr, 10, time.Minute)
			require.True(t, ok)
			require.Zero(t, waited)
		})
	})

	t.Run("in flight until cleared", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			tr := newTracker(t, 10, 10)
			require.NoError(t, tr.Track("a", 10, 1))
			require.NoError(t, tr.Track("b", 10, 1))
			go func() {
				time.Sleep(time.Second)
				tr.Clear("a", 10, 1, false)
				time.Sleep(time.Second)
				tr.Clear("b", 10, 1, false)
			}()
			ok, waited := waitFor(tr, 10, time.Minute)
			require.True(t, ok)
			require.Equal(t, 2*time.Second, waited)
		})
	})

	t.Run("pending until deadline", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			tr := newTracker(t, 10, 10)
			require.NoError(t, tr.Track("a", 10, 1))
			tr.Clear("a", 10, 1, true)
			ok, waited := waitFor(tr, 10, time.Minute)
			require.False(t, ok)
			require.Equal(t, time.Minute, waited)
		})
	})

	t.Run("pending until retried", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			tr := newTracker(t, 10, 10)
			require.NoError(t, tr.Track("a", 10, 1))
			tr.Clear("a", 10, 1, true)
			retried := make(chan error, 1)
			go func() {
				time.Sleep(time.Second)
				retried <- tr.Track("a", 10, 1)
				time.Sleep(time.Second)
				tr.Clear("a", 10, 1, false)
			}()
			ok, waited := waitFor(tr, 10, time.Minute)
			require.True(t, ok)
			require.Equal(t, 2*time.Second, waited)
			require.NoError(t, <-retried)
		})
	})

	t.Run("pending until forgotten", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			tr := newTracker(t, 10, 10)
			require.NoError(t, tr.Track("a", 10, 1))
			tr.Clear("a", 10, 1, true)
			go func() {
				time.Sleep(time.Second)
				tr.Forget(11)
			}()
			ok, waited := waitFor(tr, 10, time.Minute)
			require.True(t, ok)
			require.Equal(t, time.Second, waited)
		})
	})

	t.Run("deadline passed", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			tr := newTracker(t, 10, 10)
			require.NoError(t, tr.Track("a", 10, 1))
			ok, waited := waitFor(tr, 10, -time.Second)
			require.False(t, ok)
			require.Zero(t, waited)
		})
	})

	t.Run("several waiters", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			tr := newTracker(t, 10, 10)
			require.NoError(t, tr.Track("a", 10, 1))
			results := make(chan bool, 2)
			for range 2 {
				go func() { results <- tr.Wait(10, time.Now().Add(time.Minute)) }()
			}
			synctest.Wait()
			tr.Clear("a", 10, 1, false)
			require.True(t, <-results)
			require.True(t, <-results)
		})
	})

	t.Run("window tracked again after draining", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			tr := newTracker(t, 10, 10)
			require.NoError(t, tr.Track("a", 10, 1))
			tr.Clear("a", 10, 1, false)
			require.NoError(t, tr.Track("a", 10, 2))
			ok, waited := waitFor(tr, 10, time.Second)
			require.False(t, ok)
			require.Equal(t, time.Second, waited)
		})
	})
}
