// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux && bpf

package tracer

import (
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go4.org/intern"

	"github.com/DataDog/datadog-agent/pkg/network/events"
)

func TestProcessCacheProcessEvent(t *testing.T) {
	testFunc := func(t *testing.T, _ string, entry *events.Process) {
		pc, err := newProcessCache(10)
		require.NoError(t, err)
		t.Cleanup(pc.Stop)

		p := pc.processEvent(entry)
		if entry.ContainerID == nil && len(entry.Tags) == 0 {
			assert.Nil(t, p)
		} else {
			assert.Equal(t, entry, p)
		}
	}

	t.Run("without container id", func(t *testing.T) {
		entry := events.Process{Pid: 1234}

		testFunc(t, t.Name(), &entry)
	})

	t.Run("with container id", func(t *testing.T) {
		entry := events.Process{
			Pid:         1234,
			ContainerID: intern.GetByString("container"),
		}

		testFunc(t, t.Name(), &entry)
	})

	t.Run("without container id, with tags", func(t *testing.T) {
		entry := events.Process{Pid: 1234, Tags: []*intern.Value{intern.GetByString("foo"), intern.GetByString("bar")}}

		testFunc(t, t.Name(), &entry)
	})

	t.Run("with container id, with tags", func(t *testing.T) {
		entry := events.Process{
			Pid:         1234,
			ContainerID: intern.GetByString("container"),
			Tags:        []*intern.Value{intern.GetByString("foo"), intern.GetByString("bar")},
		}

		testFunc(t, t.Name(), &entry)
	})

	t.Run("empty container id", func(t *testing.T) {
		entry := events.Process{
			Pid:         1234,
			ContainerID: intern.GetByString(""),
		}

		testFunc(t, t.Name(), &entry)
	})
}

func TestProcessCacheAdd(t *testing.T) {
	t.Run("fewer than maxProcessListSize", func(t *testing.T) {
		pc, err := newProcessCache(5)
		require.NoError(t, err)
		require.NotNil(t, pc)
		t.Cleanup(pc.Stop)

		pc.add(&events.Process{
			Pid:       1234,
			StartTime: 1,
		})

		p, ok := pc.Get(1234, 1)
		require.True(t, ok)
		require.NotNil(t, p)
		assert.Equal(t, uint32(1234), p.Pid)
		assert.Equal(t, int64(1), p.StartTime)
	})

	t.Run("greater than maxProcessListSize", func(t *testing.T) {
		pc, err := newProcessCache(10)
		require.NoError(t, err)
		require.NotNil(t, pc)
		t.Cleanup(pc.Stop)
		// distinct processes with one pid start far more than sameProcessTolerance apart
		const sec = int64(time.Second)

		for i := 0; i < maxProcessListSize+1; i++ {
			pc.add(&events.Process{
				Pid:       1234,
				StartTime: int64(i) * sec,
			})
		}

		p, ok := pc.Get(1234, 0)
		require.False(t, ok)
		require.Nil(t, p)

		// verify all other processes are correct
		for i := 1; i < maxProcessListSize+1; i++ {
			p, ok = pc.Get(1234, int64(i)*sec)
			require.True(t, ok)
			assert.Equal(t, uint32(1234), p.Pid)
			assert.Equal(t, int64(i)*sec, p.StartTime)
		}
	})

	t.Run("process evicted, same pid", func(t *testing.T) {
		pc, err := newProcessCache(2)
		require.NoError(t, err)
		require.NotNil(t, pc)
		t.Cleanup(pc.Stop)
		// distinct processes with one pid start far more than sameProcessTolerance apart
		const sec = int64(time.Second)

		pc.add(&events.Process{
			Pid:       1234,
			StartTime: 1 * sec,
		})

		pc.add(&events.Process{
			Pid:       1234,
			StartTime: 2 * sec,
		})

		pc.add(&events.Process{
			Pid:       1234,
			StartTime: 3 * sec,
		})

		p, ok := pc.Get(1234, 1*sec)
		assert.False(t, ok)
		require.Nil(t, p)

		for _, startTime := range []int64{2 * sec, 3 * sec} {
			p, ok = pc.Get(1234, startTime)
			assert.True(t, ok)
			require.NotNil(t, p)
			assert.Equal(t, uint32(1234), p.Pid)
			assert.Equal(t, startTime, p.StartTime)
		}

		// replace pid 1234 with 4567
		pc.add(&events.Process{
			Pid:       4567,
			StartTime: 2 * sec,
		})

		pc.add(&events.Process{
			Pid:       4567,
			StartTime: 3 * sec,
		})

		for _, startTime := range []int64{1 * sec, 2 * sec, 3 * sec} {
			p, ok = pc.Get(1234, startTime)
			assert.False(t, ok)
			assert.Nil(t, p)
		}
	})

	t.Run("process evicted, different pid", func(t *testing.T) {
		pc, err := newProcessCache(1)
		require.NoError(t, err)
		require.NotNil(t, pc)
		t.Cleanup(pc.Stop)

		pc.add(&events.Process{
			Pid:       1234,
			StartTime: 1,
		})

		pc.add(&events.Process{
			Pid:       1235,
			StartTime: 2,
		})

		p, ok := pc.Get(1234, 1)
		assert.False(t, ok)
		assert.Nil(t, p)

		p, ok = pc.Get(1235, 2)
		assert.True(t, ok)
		require.NotNil(t, p)
		assert.Equal(t, uint32(1235), p.Pid)
		assert.Equal(t, int64(2), p.StartTime)
	})

	t.Run("process updated", func(t *testing.T) {
		pc, err := newProcessCache(1)
		require.NoError(t, err)
		require.NotNil(t, pc)
		t.Cleanup(pc.Stop)

		pc.add(&events.Process{
			Pid:       1234,
			StartTime: 1,
			Tags:      []*intern.Value{intern.GetByString("foo:bar")},
		})

		p, ok := pc.Get(1234, 1)
		assert.True(t, ok)
		require.NotNil(t, p)
		assert.Equal(t, uint32(1234), p.Pid)
		assert.Equal(t, int64(1), p.StartTime)
		assert.Contains(t, p.Tags, intern.GetByString("foo:bar"))

		pc.add(&events.Process{
			Pid:       1234,
			StartTime: 1,
			Tags:      []*intern.Value{intern.GetByString("bar:foo")},
		})

		p, ok = pc.Get(1234, 1)
		assert.True(t, ok)
		require.NotNil(t, p)
		assert.Equal(t, uint32(1234), p.Pid)
		assert.Equal(t, int64(1), p.StartTime)
		assert.Contains(t, p.Tags, intern.GetByString("bar:foo"))
		assert.NotContains(t, p.Tags, intern.GetByString("foo:bar"))
	})
}

func TestProcessCacheGet(t *testing.T) {
	pc, err := newProcessCache(10)
	require.NoError(t, err)
	require.NotNil(t, pc)
	t.Cleanup(pc.Stop)
	// distinct processes with one pid start far more than sameProcessTolerance apart
	const sec = int64(time.Second)

	pc.add(&events.Process{
		Pid:       1234,
		StartTime: 5 * sec,
	})

	pc.add(&events.Process{
		Pid:       1234,
		StartTime: 14 * sec,
	})

	pc.add(&events.Process{
		Pid:       1234,
		StartTime: 10 * sec,
	})

	t.Run("pid not found", func(t *testing.T) {
		p, ok := pc.Get(1235, 0)
		assert.False(t, ok)
		assert.Nil(t, p)
	})

	tests := []struct {
		ts int64

		ok        bool
		startTime int64
	}{
		{ts: 1 * sec, ok: false, startTime: 5 * sec},
		{ts: 5 * sec, ok: true, startTime: 5 * sec},
		{ts: 6 * sec, ok: true, startTime: 5 * sec},
		{ts: 9 * sec, ok: true, startTime: 5 * sec},
		{ts: 10 * sec, ok: true, startTime: 10 * sec},
		{ts: 11 * sec, ok: true, startTime: 10 * sec},
		{ts: 12 * sec, ok: true, startTime: 10 * sec},
		{ts: 14 * sec, ok: true, startTime: 14 * sec},
		{ts: 15 * sec, ok: true, startTime: 14 * sec},
		{ts: 16 * sec, ok: true, startTime: 14 * sec},
	}

	for i, te := range tests {
		t.Run(strconv.Itoa(i), func(t *testing.T) {
			p, ok := pc.Get(1234, te.ts)
			assert.Equal(t, te.ok, ok)
			if !te.ok {
				assert.Nil(t, p)
				return
			}
			require.NotNil(t, p)
			assert.Equal(t, te.startTime, p.StartTime)
		})
	}

}

func TestGetAllPIDTags(t *testing.T) {
	t.Run("nil cache", func(t *testing.T) {
		var pc *processCache
		assert.Nil(t, pc.GetAllPIDTags())
	})

	t.Run("returns tags for latest entry per PID", func(t *testing.T) {
		pc, err := newProcessCache(10)
		require.NoError(t, err)
		t.Cleanup(pc.Stop)

		// Add two entries for the same PID with different start times
		pc.add(&events.Process{
			Pid:       100,
			StartTime: 1,
			Tags:      []*intern.Value{intern.GetByString("service:old")},
		})
		pc.add(&events.Process{
			Pid:       100,
			StartTime: int64(5 * time.Second),
			Tags:      []*intern.Value{intern.GetByString("service:new")},
		})

		// Add entry for a different PID
		pc.add(&events.Process{
			Pid:       200,
			StartTime: 3,
			Tags:      []*intern.Value{intern.GetByString("env:prod"), intern.GetByString("service:web")},
		})

		result := pc.GetAllPIDTags()
		require.NotNil(t, result)

		// PID 100 should have the latest entry's tags
		assert.Equal(t, []string{"service:new"}, result[100])

		// PID 200 should have both tags
		assert.ElementsMatch(t, []string{"env:prod", "service:web"}, result[200])
	})

	t.Run("skips expired entries", func(t *testing.T) {
		pc, err := newProcessCache(10)
		require.NoError(t, err)
		t.Cleanup(pc.Stop)

		// Add a process and then manually expire it
		pc.add(&events.Process{
			Pid:       300,
			StartTime: 1,
			Tags:      []*intern.Value{intern.GetByString("service:expired")},
		})

		// Manually set expiry to the past
		pc.mu.Lock()
		for _, pl := range pc.cacheByPid {
			for _, p := range pl {
				p.Expiry = time.Now().Add(-1 * time.Minute).Unix()
			}
		}
		pc.mu.Unlock()

		result := pc.GetAllPIDTags()
		assert.Empty(t, result)
	})

	t.Run("skips entries with no tags", func(t *testing.T) {
		pc, err := newProcessCache(10)
		require.NoError(t, err)
		t.Cleanup(pc.Stop)

		pc.add(&events.Process{
			Pid:         400,
			StartTime:   1,
			ContainerID: intern.GetByString("ctr"), // needed to be added to cache
		})

		result := pc.GetAllPIDTags()
		_, exists := result[400]
		assert.False(t, exists)
	})

	t.Run("handles nil tag values", func(t *testing.T) {
		pc, err := newProcessCache(10)
		require.NoError(t, err)
		t.Cleanup(pc.Stop)

		pc.add(&events.Process{
			Pid:       500,
			StartTime: 1,
			Tags:      []*intern.Value{intern.GetByString("service:ok"), nil, intern.GetByString("env:test")},
		})

		result := pc.GetAllPIDTags()
		assert.ElementsMatch(t, []string{"service:ok", "env:test"}, result[500])
	})
}

func TestProcessCacheExecReplacesFork(t *testing.T) {
	pc, err := newProcessCache(10)
	require.NoError(t, err)
	t.Cleanup(pc.Stop)

	const forkTime = int64(1000 * time.Second)
	cid := intern.GetByString("ctr")
	pc.add(&events.Process{Pid: 1234, StartTime: forkTime, ContainerID: cid})
	// the exec carries the same fork time, converted to wall-clock time a little differently
	pc.add(&events.Process{Pid: 1234, StartTime: forkTime + 500, ContainerID: cid, Tags: []*intern.Value{intern.GetByString("service:app")}})

	assert.Equal(t, 1, pc.cache.Len())
	require.Len(t, pc.cacheByPid[1234], 1)
	p, ok := pc.Get(1234, forkTime+int64(time.Second))
	require.True(t, ok)
	assert.Equal(t, []*intern.Value{intern.GetByString("service:app")}, p.Tags)

	// a later process with the same pid is a separate entry
	pc.add(&events.Process{Pid: 1234, StartTime: forkTime + int64(time.Minute), ContainerID: cid})
	assert.Equal(t, 2, pc.cache.Len())
	assert.Len(t, pc.cacheByPid[1234], 2)
}

func TestProcessCacheEarlyEvicts(t *testing.T) {
	pc, err := newProcessCache(1)
	require.NoError(t, err)
	t.Cleanup(pc.Stop)
	now := time.Unix(1_000_000, 0)
	pc.now = func() time.Time { return now }
	early := func() float64 { return processCacheTelemetry.earlyEvicts.WithValues().Get() }

	before := early()
	pc.add(&events.Process{Pid: 1, StartTime: 1})
	now = now.Add(earlyEvictionAge - time.Second)
	// evicts pid 1, added less than a check interval before
	pc.add(&events.Process{Pid: 2, StartTime: 1})
	assert.Equal(t, before+1, early())

	now = now.Add(earlyEvictionAge)
	// evicts pid 2, added a check interval before
	pc.add(&events.Process{Pid: 3, StartTime: 1})
	assert.Equal(t, before+1, early())

	// a removal by Trim is not an eviction
	now = now.Add(defaultExpiry + time.Second)
	pc.Trim()
	assert.Equal(t, 0, pc.cache.Len())
	assert.Equal(t, before+1, early())
}
