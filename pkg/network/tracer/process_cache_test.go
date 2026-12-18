// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux && bpf

package tracer

import (
	"os"
	"os/exec"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go4.org/intern"
	"golang.org/x/time/rate"

	"github.com/DataDog/datadog-agent/pkg/network/events"
)

func TestProcessCacheProcessEvent(t *testing.T) {
	testFunc := func(t *testing.T, _ string, entry *events.Process) {
		pc, err := newProcessCache(10)
		require.NoError(t, err)
		pc.resolveFromProcfs = nil // expected misses must not read the host's procfs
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
		pc.resolveFromProcfs = nil // expected misses must not read the host's procfs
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
		pc.resolveFromProcfs = nil // expected misses must not read the host's procfs
		require.NotNil(t, pc)
		t.Cleanup(pc.Stop)

		for i := 0; i < maxProcessListSize+1; i++ {
			pc.add(&events.Process{
				Pid:       1234,
				StartTime: int64(i),
			})
		}

		p, ok := pc.Get(1234, 0)
		require.False(t, ok)
		require.Nil(t, p)

		// verify all other processes are correct
		for i := 1; i < maxProcessListSize+1; i++ {
			p, ok = pc.Get(1234, int64(i))
			require.True(t, ok)
			assert.Equal(t, uint32(1234), p.Pid)
			assert.Equal(t, int64(i), p.StartTime)
		}
	})

	t.Run("process evicted, same pid", func(t *testing.T) {
		pc, err := newProcessCache(2)
		require.NoError(t, err)
		pc.resolveFromProcfs = nil // expected misses must not read the host's procfs
		require.NotNil(t, pc)
		t.Cleanup(pc.Stop)

		pc.add(&events.Process{
			Pid:       1234,
			StartTime: 1,
		})

		pc.add(&events.Process{
			Pid:       1234,
			StartTime: 2,
		})

		pc.add(&events.Process{
			Pid:       1234,
			StartTime: 3,
		})

		p, ok := pc.Get(1234, 1)
		assert.False(t, ok)
		require.Nil(t, p)

		for _, startTime := range []int64{2, 3} {
			p, ok = pc.Get(1234, startTime)
			assert.True(t, ok)
			require.NotNil(t, p)
			assert.Equal(t, uint32(1234), p.Pid)
			assert.Equal(t, startTime, p.StartTime)
		}

		// replace pid 1234 with 4567
		pc.add(&events.Process{
			Pid:       4567,
			StartTime: 2,
		})

		pc.add(&events.Process{
			Pid:       4567,
			StartTime: 3,
		})

		for _, startTime := range []int64{1, 2, 3} {
			p, ok = pc.Get(1234, startTime)
			assert.False(t, ok)
			assert.Nil(t, p)
		}
	})

	t.Run("process evicted, different pid", func(t *testing.T) {
		pc, err := newProcessCache(1)
		require.NoError(t, err)
		pc.resolveFromProcfs = nil // expected misses must not read the host's procfs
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
		pc.resolveFromProcfs = nil // expected misses must not read the host's procfs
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
	pc.resolveFromProcfs = nil // expected misses must not read the host's procfs
	require.NotNil(t, pc)
	t.Cleanup(pc.Stop)

	pc.add(&events.Process{
		Pid:       1234,
		StartTime: 5,
	})

	pc.add(&events.Process{
		Pid:       1234,
		StartTime: 14,
	})

	pc.add(&events.Process{
		Pid:       1234,
		StartTime: 10,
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
		{ts: 1, ok: false, startTime: 5},
		{ts: 5, ok: true, startTime: 5},
		{ts: 6, ok: true, startTime: 5},
		{ts: 9, ok: true, startTime: 5},
		{ts: 10, ok: true, startTime: 10},
		{ts: 11, ok: true, startTime: 10},
		{ts: 12, ok: true, startTime: 10},
		{ts: 14, ok: true, startTime: 14},
		{ts: 15, ok: true, startTime: 14},
		{ts: 16, ok: true, startTime: 14},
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
		pc.resolveFromProcfs = nil // expected misses must not read the host's procfs
		t.Cleanup(pc.Stop)

		// Add two entries for the same PID with different start times
		pc.add(&events.Process{
			Pid:       100,
			StartTime: 1,
			Tags:      []*intern.Value{intern.GetByString("service:old")},
		})
		pc.add(&events.Process{
			Pid:       100,
			StartTime: 5,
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
		pc.resolveFromProcfs = nil // expected misses must not read the host's procfs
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
		pc.resolveFromProcfs = nil // expected misses must not read the host's procfs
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
		pc.resolveFromProcfs = nil // expected misses must not read the host's procfs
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

// fakeProcfs stands in for procfs in process cache recovery tests: it returns
// the process registered for a PID and counts lookups.
type fakeProcfs struct {
	procs   map[uint32]events.Process
	lookups atomic.Int64
}

func (f *fakeProcfs) resolve(pid uint32) *events.Process {
	f.lookups.Add(1)
	p, ok := f.procs[pid]
	if !ok {
		return nil
	}
	return &p
}

func newRecoveringProcessCache(t *testing.T, maxProcs int, procs map[uint32]events.Process) (*processCache, *fakeProcfs) {
	pc, err := newProcessCache(maxProcs)
	require.NoError(t, err)
	t.Cleanup(pc.Stop)

	f := &fakeProcfs{procs: procs}
	pc.resolveFromProcfs = f.resolve
	return pc, f
}

func TestProcessCacheRecoversLiveProcess(t *testing.T) {
	cid := intern.GetByString("container-a")
	tags := []*intern.Value{intern.GetByString("service:web")}
	live := events.Process{Pid: 1234, StartTime: 10, ContainerID: cid, Tags: tags}

	assertRecovered := func(t *testing.T, pc *processCache, f *fakeProcfs) {
		t.Helper()
		p, ok := pc.Get(1234, 20)
		require.True(t, ok)
		require.NotNil(t, p)
		assert.Equal(t, cid, p.ContainerID)
		assert.Equal(t, tags, p.Tags)
		assert.Equal(t, int64(10), p.StartTime)
		assert.Equal(t, int64(1), f.lookups.Load())

		// the recovered process is cached again: later connections don't read procfs
		p, ok = pc.Get(1234, 30)
		require.True(t, ok)
		assert.Equal(t, cid, p.ContainerID)
		assert.Equal(t, int64(1), f.lookups.Load())
	}

	t.Run("trimmed", func(t *testing.T) {
		pc, f := newRecoveringProcessCache(t, 10, map[uint32]events.Process{1234: live})
		entry := live
		pc.add(&entry)

		// the process opens no connection for longer than the expiry
		pc.mu.Lock()
		entry.Expiry = time.Now().Add(-time.Second).Unix()
		pc.mu.Unlock()
		pc.Trim()
		require.Empty(t, pc.cacheByPid)

		assertRecovered(t, pc, f)
	})

	t.Run("evicted", func(t *testing.T) {
		pc, f := newRecoveringProcessCache(t, 1, map[uint32]events.Process{1234: live})
		entry := live
		pc.add(&entry)
		// a newer process evicts it from the full cache
		pc.add(&events.Process{Pid: 999, StartTime: 1, ContainerID: intern.GetByString("container-b")})
		require.NotContains(t, pc.cacheByPid, uint32(1234))

		assertRecovered(t, pc, f)
	})

	t.Run("never cached", func(t *testing.T) {
		// e.g. the process's snapshot event was dropped at startup
		pc, f := newRecoveringProcessCache(t, 10, map[uint32]events.Process{1234: live})
		assertRecovered(t, pc, f)
	})
}

func TestProcessCacheRecoveryReusedPID(t *testing.T) {
	// pid 1234 belonged to a process in container-old, which was trimmed and
	// exited; a process in container-new now runs as pid 1234, since ts 100
	newProc := events.Process{Pid: 1234, StartTime: 100, ContainerID: intern.GetByString("container-new")}
	pc, f := newRecoveringProcessCache(t, 10, map[uint32]events.Process{1234: newProc})

	old := &events.Process{Pid: 1234, StartTime: 10, ContainerID: intern.GetByString("container-old")}
	pc.add(old)
	pc.mu.Lock()
	old.Expiry = time.Now().Add(-time.Second).Unix()
	pc.mu.Unlock()
	pc.Trim()

	// a connection of the old process, from before the new one started, is not
	// attributed to the new process
	p, ok := pc.Get(1234, 50)
	assert.False(t, ok)
	assert.Nil(t, p)
	assert.Equal(t, int64(1), f.lookups.Load())

	// and later connections of the old process don't read procfs again
	_, ok = pc.Get(1234, 60)
	assert.False(t, ok)
	assert.Equal(t, int64(1), f.lookups.Load())

	// the new process's connections get the new container, from the cache
	p, ok = pc.Get(1234, 150)
	require.True(t, ok)
	assert.Equal(t, intern.GetByString("container-new"), p.ContainerID)
	assert.Equal(t, int64(1), f.lookups.Load())
}

func TestProcessCacheRecoveryBounded(t *testing.T) {
	t.Run("one lookup per pid per retry interval", func(t *testing.T) {
		pc, f := newRecoveringProcessCache(t, 10, nil)

		for range 100 {
			p, ok := pc.Get(1234, 50)
			require.False(t, ok)
			require.Nil(t, p)
		}
		assert.Equal(t, int64(1), f.lookups.Load())

		// once the retry interval has passed, a miss reads procfs again
		pc.mu.Lock()
		pc.procfsAttempts.Add(1234, time.Now().Add(-time.Second).UnixNano())
		pc.mu.Unlock()
		_, ok := pc.Get(1234, 50)
		require.False(t, ok)
		assert.Equal(t, int64(2), f.lookups.Load())
	})

	t.Run("rate limited across pids", func(t *testing.T) {
		pc, f := newRecoveringProcessCache(t, 10, nil)
		// a limiter that never refills, so the test doesn't depend on timing
		pc.procfsLimiter = rate.NewLimiter(0, 5)

		for pid := uint32(1); pid <= 1000; pid++ {
			_, ok := pc.Get(pid, 50)
			require.False(t, ok)
		}
		assert.Equal(t, int64(5), f.lookups.Load())
	})

	t.Run("the attempts cache is bounded", func(t *testing.T) {
		pc, _ := newRecoveringProcessCache(t, 10, nil)
		for pid := uint32(1); pid <= 50; pid++ {
			pc.Get(pid, 50)
		}
		assert.LessOrEqual(t, pc.procfsAttempts.Len(), 10)
	})

	t.Run("pid 0 is not looked up", func(t *testing.T) {
		pc, f := newRecoveringProcessCache(t, 10, map[uint32]events.Process{0: {ContainerID: intern.GetByString("c")}})
		_, ok := pc.Get(0, 50)
		assert.False(t, ok)
		assert.Equal(t, int64(0), f.lookups.Load())
	})

	t.Run("cache hits don't read procfs", func(t *testing.T) {
		pc, f := newRecoveringProcessCache(t, 10, nil)
		pc.add(&events.Process{Pid: 1234, StartTime: 10, ContainerID: intern.GetByString("c")})
		for range 100 {
			_, ok := pc.Get(1234, 50)
			require.True(t, ok)
		}
		assert.Equal(t, int64(0), f.lookups.Load())
	})
}

func TestResolveProcessFromProcfs(t *testing.T) {
	t.Run("tags from environment", func(t *testing.T) {
		// /proc/stat's btime has a resolution of one second, so the derived
		// start time can be up to about a second early
		before := time.Now().Add(-5 * time.Second)
		cmd := exec.Command("sleep", "30")
		cmd.Env = append(os.Environ(), "DD_SERVICE=recovered-svc", "DD_ENV=recovered-env")
		require.NoError(t, cmd.Start())
		t.Cleanup(func() {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		})

		p := resolveProcessFromProcfs(uint32(cmd.Process.Pid))
		require.NotNil(t, p)
		assert.Equal(t, uint32(cmd.Process.Pid), p.Pid)
		assert.Subset(t, p.Tags, []*intern.Value{
			intern.GetByString("service:recovered-svc"),
			intern.GetByString("env:recovered-env"),
		})
		// the start time is in the same epoch as connection timestamps
		assert.GreaterOrEqual(t, p.StartTime, before.UnixNano())
		assert.LessOrEqual(t, p.StartTime, time.Now().Add(time.Second).UnixNano())
	})

	t.Run("exited process", func(t *testing.T) {
		cmd := exec.Command("true")
		cmd.Env = append(os.Environ(), "DD_SERVICE=gone")
		require.NoError(t, cmd.Run())
		assert.Nil(t, resolveProcessFromProcfs(uint32(cmd.Process.Pid)))
	})
}

func TestProcessCacheRecoveryPrefersEventAddedDuringRead(t *testing.T) {
	eventTags := []*intern.Value{intern.GetByString("service:from-tracer-metadata")}
	recovered := events.Process{Pid: 1234, StartTime: 10, ContainerID: intern.GetByString("container-a")}

	t.Run("same start time", func(t *testing.T) {
		pc, f := newRecoveringProcessCache(t, 10, nil)
		event := &events.Process{Pid: 1234, StartTime: 10, ContainerID: intern.GetByString("container-a"), Tags: eventTags}
		pc.resolveFromProcfs = func(uint32) *events.Process {
			f.lookups.Add(1)
			// the process event arrives while procfs is read
			pc.add(event)
			p := recovered
			return &p
		}

		p, ok := pc.Get(1234, 20)
		require.True(t, ok)
		assert.Same(t, event, p)
		assert.Equal(t, eventTags, p.Tags)

		// the event-sourced entry is still the cached one
		p, ok = pc.Get(1234, 30)
		require.True(t, ok)
		assert.Same(t, event, p)
		assert.Equal(t, int64(1), f.lookups.Load())
	})

	t.Run("closer start time", func(t *testing.T) {
		pc, _ := newRecoveringProcessCache(t, 10, nil)
		event := &events.Process{Pid: 1234, StartTime: 15, ContainerID: intern.GetByString("container-b"), Tags: eventTags}
		pc.resolveFromProcfs = func(uint32) *events.Process {
			pc.add(event)
			p := recovered
			return &p
		}

		p, ok := pc.Get(1234, 20)
		require.True(t, ok)
		assert.Same(t, event, p)
		assert.Len(t, pc.cacheByPid[1234], 1)
	})
}

func TestProcfsReaderResolve(t *testing.T) {
	reader := func(startTicks ...uint64) (procfsReader, *int) {
		calls := 0
		return procfsReader{
			startTicks: func(uint32) (uint64, bool) {
				if calls >= len(startTicks) {
					return 0, false
				}
				st := startTicks[calls]
				calls++
				return st, true
			},
			wallTime:    func(ticks uint64) (int64, bool) { return int64(ticks) * 1000, true },
			containerID: func(uint32) string { return "container-new" },
			environ:     func(uint32) []string { return []string{"DD_SERVICE=new"} },
		}, &calls
	}

	t.Run("stable process", func(t *testing.T) {
		r, calls := reader(10, 10)
		p := r.resolve(1234)
		require.NotNil(t, p)
		assert.Equal(t, int64(10_000), p.StartTime)
		assert.Equal(t, intern.GetByString("container-new"), p.ContainerID)
		assert.Equal(t, []*intern.Value{intern.GetByString("service:new")}, p.Tags)
		assert.Equal(t, 2, *calls)
	})

	t.Run("pid reused mid-read", func(t *testing.T) {
		// the old process (start 10) exits after its start time is read, and a
		// new one (start 20) takes the pid before its cgroup and environ are read
		r, _ := reader(10, 20)
		assert.Nil(t, r.resolve(1234))
	})

	t.Run("process exited mid-read", func(t *testing.T) {
		r, _ := reader(10)
		assert.Nil(t, r.resolve(1234))
	})

	t.Run("wall-clock conversion moves between reads", func(t *testing.T) {
		// the conversion to wall-clock time doesn't take part in the reuse check
		r, _ := reader(10, 10)
		shift := int64(0)
		r.wallTime = func(ticks uint64) (int64, bool) {
			shift += int64(time.Second)
			return int64(ticks) + shift, true
		}
		assert.NotNil(t, r.resolve(1234))
	})
}

func TestHostProcfsReaderStartTimeStable(t *testing.T) {
	// the same process read twice gives the same raw start time and the same
	// wall-clock start time
	r := hostProcfsReader()
	pid := uint32(os.Getpid())
	first, ok := r.startTicks(pid)
	require.True(t, ok)
	second, ok := r.startTicks(pid)
	require.True(t, ok)
	assert.Equal(t, first, second)

	w1, ok := r.wallTime(first)
	require.True(t, ok)
	w2, ok := r.wallTime(first)
	require.True(t, ok)
	assert.InDelta(t, w1, w2, float64(time.Millisecond))
}

func TestProcessCacheEventReplacesRecoveredEntry(t *testing.T) {
	// the procfs start time and the event's start time come from different
	// clocks: here the recovered entry's is later, so closest would pick it
	recovered := events.Process{Pid: 1234, StartTime: 11, ContainerID: intern.GetByString("container-from-procfs")}
	pc, _ := newRecoveringProcessCache(t, 10, map[uint32]events.Process{1234: recovered})

	p, ok := pc.Get(1234, 20)
	require.True(t, ok)
	require.Equal(t, intern.GetByString("container-from-procfs"), p.ContainerID)

	event := &events.Process{Pid: 1234, StartTime: 10, ContainerID: intern.GetByString("container-from-event")}
	pc.add(event)

	p, ok = pc.Get(1234, 20)
	require.True(t, ok)
	assert.Same(t, event, p)
	assert.Len(t, pc.cacheByPid[1234], 1)
	assert.Empty(t, pc.recovered)

	// entries from events for other PIDs, and other event entries for this
	// PID, are kept
	other := &events.Process{Pid: 1234, StartTime: 30, ContainerID: intern.GetByString("container-later")}
	pc.add(other)
	assert.Len(t, pc.cacheByPid[1234], 2)
}
