// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package spool

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

func windows(s *Spool) ([]Timestamp, []*Window) {
	open, closed, err := s.Windows()
	if err != nil {
		panic(err)
	}
	return open, closed
}

func newTestSpool(t *testing.T, capacity uint64) *Spool {
	return newSpoolAt(t, t.TempDir(), Options{Capacity: capacity})
}

func newSpoolAt(t *testing.T, dir string, opts Options) *Spool {
	s := must(New(dir, opts))
	t.Cleanup(func() { assert.NoError(t, s.Close()) })
	return s
}

// abs returns the path of a spool entry on the file system.
func abs(s *Spool, elem ...string) string {
	return filepath.Join(append([]string{s.root.Name()}, elem...)...)
}

func commit(s *Spool, client string, ts Timestamp, seq uint64, data string) error {
	tmp := must(s.CreateTmp(client))
	must(io.WriteString(tmp, data))
	return tmp.Commit(ts, seq)
}

func readPayload(w *Window, p Payload) string {
	r := must(w.Open(p))
	defer r.Close()
	return string(must(io.ReadAll(r)))
}

// tree lists the paths under dir, relative to it and with slashes, leaving out the areas.
func tree(t *testing.T, dir string) []string {
	var paths []string
	require.NoError(t, filepath.WalkDir(dir, func(path string, _ fs.DirEntry, err error) error {
		rel := filepath.ToSlash(must(filepath.Rel(dir, path)))
		switch rel {
		case ".", areaTmp, areaNew, areaCur, areaOld:
		default:
			paths = append(paths, rel)
		}
		return err
	}))
	return paths
}

// diskBytes returns the size of the payloads in new and cur.
func diskBytes(t *testing.T, s *Spool) uint64 {
	var n uint64
	for _, area := range []string{areaNew, areaCur} {
		require.NoError(t, filepath.WalkDir(abs(s, area), func(_ string, d fs.DirEntry, err error) error {
			if err == nil && d.Type().IsRegular() {
				n += uint64(must(d.Info()).Size())
			}
			return err
		}))
	}
	return n
}

func TestLifecycle(t *testing.T) {
	s := newTestSpool(t, 1000)
	require.NoError(t, s.OpenWindow(100))
	require.NoError(t, s.OpenWindow(100))
	require.NoError(t, commit(s, "c1", 100, 2, "bbb"))
	require.NoError(t, commit(s, "c1", 100, 1, "aa"))
	require.NoError(t, commit(s, "c0", 100, 1, "c"))
	assert.Equal(t, uint64(6), s.Used())
	assert.True(t, must(s.Exists(100, "c1", 2)))
	assert.False(t, must(s.Exists(100, "c1", 3)))
	open, _ := windows(s)
	assert.Equal(t, []Timestamp{100}, open)

	w := must(s.CloseWindow(100))
	assert.Equal(t, Timestamp(100), w.Timestamp())
	assert.Equal(t, 0, w.Attempt())
	assert.Equal(t, []Payload{
		{client: "c0", seq: 1, size: 1},
		{client: "c1", seq: 1, size: 2},
		{client: "c1", seq: 2, size: 3},
	}, must(w.Payloads()))
	assert.Equal(t, "aa", readPayload(w, Payload{client: "c1", seq: 1}))
	assert.Equal(t, "bbb", readPayload(w, Payload{client: "c1", seq: 2}))
	_, err := w.Open(Payload{client: "c0", seq: 2})
	assert.ErrorIs(t, err, ErrIO)
	assert.Equal(t, []string{"cur/100.0", "cur/100.0/c0.1", "cur/100.0/c1.1", "cur/100.0/c1.2"}, tree(t, s.root.Name()))
	open, closed := windows(s)
	assert.Empty(t, open)
	require.Len(t, closed, 1)
	assert.Equal(t, must(w.Payloads()), must(closed[0].Payloads()))

	require.NoError(t, s.Finish(w))
	assert.Equal(t, uint64(0), s.Used())
	assert.Empty(t, tree(t, s.root.Name()))
	require.NoError(t, s.Finish(w))
	_, err = w.Payloads()
	assert.ErrorIs(t, err, os.ErrClosed)
	_, err = w.Open(Payload{client: "c1", seq: 1})
	assert.ErrorIs(t, err, os.ErrClosed)
}

func TestWindowStates(t *testing.T) {
	s := newTestSpool(t, 1000)
	assert.ErrorIs(t, commit(s, "c", 100, 1, "x"), ErrNotOpen)
	_, err := s.CloseWindow(100)
	assert.ErrorIs(t, err, ErrNotOpen)

	// An empty window never reaches cur.
	require.NoError(t, s.OpenWindow(100))
	empty := must(s.CloseWindow(100))
	assert.Empty(t, must(empty.Payloads()))
	assert.Empty(t, tree(t, s.root.Name()))
	require.NoError(t, s.Finish(empty))

	require.NoError(t, s.OpenWindow(100))
	require.NoError(t, commit(s, "c", 100, 1, "x"))
	w := must(s.CloseWindow(100))
	assert.ErrorIs(t, commit(s, "c", 100, 2, "y"), ErrNotOpen)
	_, err = s.CloseWindow(100)
	assert.ErrorIs(t, err, ErrNotOpen)
	assert.ErrorIs(t, s.OpenWindow(100), ErrAggregating)
	require.NoError(t, s.Finish(w))
	require.NoError(t, s.OpenWindow(100))
	assert.Equal(t, uint64(0), s.Used())
	assert.Empty(t, tree(t, abs(s, areaTmp)))
}

func TestCapacity(t *testing.T) {
	s := newTestSpool(t, 10)
	require.NoError(t, s.OpenWindow(100))
	assert.ErrorIs(t, commit(s, "c", 100, 1, strings.Repeat("x", 11)), ErrTooLarge)
	require.NoError(t, commit(s, "c", 100, 2, strings.Repeat("x", 8)))
	assert.ErrorIs(t, commit(s, "c", 100, 3, "xxx"), ErrFull)
	assert.ErrorIs(t, commit(s, "c", 200, 3, "xxx"), ErrNotOpen)
	require.NoError(t, commit(s, "c", 100, 4, "xx"))
	assert.Equal(t, uint64(10), s.Used())
	assert.Empty(t, tree(t, abs(s, areaTmp)))

	require.NoError(t, s.Finish(must(s.CloseWindow(100))))
	require.NoError(t, s.OpenWindow(200))
	require.NoError(t, commit(s, "c", 200, 3, "xxx"))
}

func TestUnlimited(t *testing.T) {
	s := newTestSpool(t, 0)
	require.NoError(t, s.OpenWindow(100))
	require.NoError(t, commit(s, "c", 100, 1, strings.Repeat("x", 1000)))
	assert.Equal(t, uint64(1000), s.Used())
}

func TestTmp(t *testing.T) {
	s := newTestSpool(t, 1000)
	require.NoError(t, s.OpenWindow(100))

	tmp := must(s.CreateTmp("c"))
	must(tmp.Write([]byte("x")))
	assert.Len(t, tree(t, abs(s, areaTmp)), 1)
	require.NoError(t, tmp.Abort())
	require.NoError(t, tmp.Abort())
	assert.Empty(t, tree(t, abs(s, areaTmp)))
	_, err := tmp.Write([]byte("x"))
	assert.ErrorIs(t, err, os.ErrClosed)
	assert.ErrorIs(t, tmp.Commit(100, 1), os.ErrClosed)
	assert.False(t, must(s.Exists(100, "c", 1)))

	tmp = must(s.CreateTmp("c"))
	require.NoError(t, tmp.Commit(100, 1))
	require.NoError(t, tmp.Abort())
	assert.True(t, must(s.Exists(100, "c", 1)))

	// A failed Write fails the Commit, so a truncated payload is never committed.
	tmp = must(s.CreateTmp("c"))
	require.NoError(t, tmp.f.Close())
	tmp.f = must(os.Open(abs(s, tmp.path)))
	_, err = tmp.Write([]byte("x"))
	assert.ErrorIs(t, err, ErrIO)
	assert.ErrorIs(t, tmp.Commit(100, 2), ErrIO)
	assert.False(t, must(s.Exists(100, "c", 2)))
	assert.Empty(t, tree(t, abs(s, areaTmp)))

	for _, client := range []string{"", "C", "c/d", "..", strings.Repeat("a", maxClientLen+1)} {
		_, err := s.CreateTmp(client)
		assert.ErrorIs(t, err, ErrInvalidName, client)
	}
}

// TestIOErrors breaks the spool so the operations fail, and verifies
// that the internal state remains consistent.
func TestIOErrors(t *testing.T) {
	s := newTestSpool(t, 1000)
	require.NoError(t, s.OpenWindow(100))
	require.NoError(t, commit(s, "c", 100, 1, "x"))
	// A file in place of an area makes every transition into it fail.
	replaceWithFile := func(path string) (restore func()) {
		require.NoError(t, os.Rename(path, path+".saved"))
		require.NoError(t, os.WriteFile(path, nil, filePerm))
		return func() {
			require.NoError(t, os.Remove(path))
			require.NoError(t, os.Rename(path+".saved", path))
		}
	}

	restore := replaceWithFile(abs(s, areaCur))
	_, err := s.CloseWindow(100)
	assert.Error(t, err)
	restore()
	require.NoError(t, commit(s, "c", 100, 2, "y"))
	w := must(s.CloseWindow(100))

	restore = replaceWithFile(abs(s, areaOld))
	assert.ErrorIs(t, s.Finish(w), ErrIO)
	assert.Equal(t, uint64(2), s.Used())
	restore()
	require.NoError(t, s.Finish(w))
	assert.Equal(t, uint64(0), s.Used())

	require.NoError(t, os.WriteFile(abs(s, s.newDir(200)), nil, filePerm))
	assert.Error(t, commit(s, "c", 200, 1, "x"))
	assert.Equal(t, uint64(0), s.Used())
	assert.Empty(t, tree(t, abs(s, areaTmp)))
}

func TestSymlinkEscape(t *testing.T) {
	s := newTestSpool(t, 1000)
	outside := t.TempDir()
	if err := os.Symlink(outside, abs(s, s.newDir(100))); err != nil {
		t.Skip("symbolic links not supported:", err)
	}
	assert.ErrorIs(t, commit(s, "c", 100, 1, "x"), ErrIO)
	// Closing removes the link itself, as for an empty window.
	assert.Empty(t, must(must(s.CloseWindow(100)).Payloads()))
	assert.Empty(t, tree(t, s.root.Name()))
	assert.Empty(t, tree(t, outside))
}

func TestConcurrentCapacity(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newTestSpool(t, 100)
		require.NoError(t, s.OpenWindow(100))
		errs := make([]error, 32)
		var wg sync.WaitGroup
		for i := range errs {
			wg.Go(func() { errs[i] = commit(s, fmt.Sprintf("%02x", i), 100, 1, "0123456789") })
		}
		wg.Wait()
		accepted := 0
		for _, err := range errs {
			if err == nil {
				accepted++
			} else {
				assert.ErrorIs(t, err, ErrFull)
			}
		}
		assert.Equal(t, 10, accepted)
		assert.Equal(t, uint64(100), s.Used())
		assert.Equal(t, uint64(100), diskBytes(t, s))
	})
}

// contents maps the payload names of a window to their content.
func contents(w *Window) map[string]string {
	m := make(map[string]string)
	for _, p := range must(w.Payloads()) {
		m[payloadName(p.client, p.seq)] = readPayload(w, p)
	}
	return m
}

// TestCommitRacesCloseWindow closes windows while uploaders keep committing to them until they
// are rejected.
func TestCommitRacesCloseWindow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newTestSpool(t, 1<<20)
		const uploaders = 8
		for round := range 50 {
			ts := Timestamp(round)
			require.NoError(t, s.OpenWindow(ts))
			accepted := make([]map[string]string, uploaders)
			errs := make([]error, uploaders)
			progress := make(chan struct{}, uploaders)
			var wg sync.WaitGroup
			for i := range uploaders {
				accepted[i] = make(map[string]string)
				wg.Go(func() {
					client := fmt.Sprintf("%02x", i)
					for seq := uint64(1); ; seq++ {
						data := fmt.Sprintf("%d/%s/%d", ts, client, seq)
						err := commit(s, client, ts, seq, data)
						if err != nil {
							if !errors.Is(err, ErrNotOpen) {
								errs[i] = err
							}
							return
						}
						accepted[i][payloadName(client, seq)] = data
						select {
						case progress <- struct{}{}:
						default:
						}
					}
				})
			}
			for range (round % 3) * 4 {
				<-progress
			}
			w := must(s.CloseWindow(ts))
			handed := contents(w)
			wg.Wait()

			want := make(map[string]string)
			var bytes uint64
			for i := range uploaders {
				require.NoError(t, errs[i], "round %d", round)
				for name, data := range accepted[i] {
					want[name] = data
					bytes += uint64(len(data))
				}
			}
			assert.Equal(t, want, handed, "round %d", round)
			assert.Equal(t, handed, contents(w), "round %d", round)
			assert.Empty(t, tree(t, abs(s, areaNew)), "round %d", round)
			assert.Empty(t, tree(t, abs(s, areaTmp)), "round %d", round)
			assert.Equal(t, bytes, s.Used(), "round %d", round)
			assert.Equal(t, bytes, diskBytes(t, s), "round %d", round)
			require.NoError(t, s.Finish(w))
			require.Equal(t, uint64(0), s.Used(), "round %d", round)
			require.Empty(t, tree(t, s.root.Name()), "round %d", round)
		}
	})
}

func TestRestart(t *testing.T) {
	root := t.TempDir()
	opts := Options{Capacity: 1000}
	s := newSpoolAt(t, root, opts)
	require.NoError(t, s.OpenWindow(5))
	require.NoError(t, commit(s, "a", 5, 1, "xx"))
	require.NoError(t, s.OpenWindow(6))
	require.NoError(t, commit(s, "b", 6, 1, "yyy"))
	must(s.CloseWindow(6))
	tmp := must(s.CreateTmp("c"))
	must(tmp.Write([]byte("in progress")))
	require.NoError(t, tmp.f.Close())
	for _, dir := range []string{"old/6.X", "new/6", "new/junk", "cur/junk.0", "cur/6", "cur/7.x"} {
		require.NoError(t, os.MkdirAll(filepath.Join(root, dir), dirPerm))
	}
	for _, file := range []string{"old/6.X/b.1", "new/6/b.2", "new/7", "new/5/junk.1", "new/5/a.01", "cur/8.0"} {
		require.NoError(t, os.WriteFile(filepath.Join(root, file), []byte("junk"), filePerm))
	}

	s = newSpoolAt(t, root, opts)
	assert.Equal(t, []string{"cur/6.0", "cur/6.0/b.1", "new/5", "new/5/a.1"}, tree(t, root))
	open, closed := windows(s)
	assert.Equal(t, []Timestamp{5}, open)
	require.Len(t, closed, 1)
	assert.Equal(t, Timestamp(6), closed[0].Timestamp())
	assert.Equal(t, 0, closed[0].Attempt())
	assert.Equal(t, []Payload{{client: "b", seq: 1, size: 3}}, must(closed[0].Payloads()))
	assert.Equal(t, uint64(5), s.Used())

	require.NoError(t, commit(s, "a", 5, 2, "z"))
	assert.Equal(t, uint64(6), s.Used())
	require.NoError(t, s.Finish(closed[0]))
	assert.Equal(t, uint64(3), s.Used())
}

func TestRetry(t *testing.T) {
	root := t.TempDir()
	s := newSpoolAt(t, root, Options{Capacity: 1000})
	require.NoError(t, s.OpenWindow(6))
	require.NoError(t, commit(s, "b", 6, 1, "yyy"))
	w := must(s.CloseWindow(6))
	require.NoError(t, s.Retry(w))
	require.NoError(t, s.Retry(w))
	assert.Equal(t, 2, w.Attempt())
	assert.Equal(t, "yyy", readPayload(w, Payload{client: "b", seq: 1}))
	assert.Equal(t, []string{"cur/6.2", "cur/6.2/b.1"}, tree(t, root))

	s = newSpoolAt(t, root, Options{Capacity: 1000})
	_, closed := windows(s)
	require.Len(t, closed, 1)
	assert.Equal(t, 2, closed[0].Attempt())
	assert.Equal(t, uint64(3), s.Used())
	require.NoError(t, s.Finish(closed[0]))
	assert.ErrorIs(t, s.Retry(closed[0]), os.ErrClosed)
	assert.Empty(t, tree(t, root))
}

// TestCrashAtEveryTransition restarts on a copy of the spool after each transition, which is
// what a crash right after it leaves behind.
func TestCrashAtEveryTransition(t *testing.T) {
	root := t.TempDir()
	s := newSpoolAt(t, root, Options{Capacity: 1000})
	var w *Window
	var tmp *Tmp
	steps := []struct {
		name string
		run  func()
		want []string
	}{
		{"start", func() {}, nil},
		{"open", func() { require.NoError(t, s.OpenWindow(5)) }, []string{"new/5"}},
		{"upload", func() {
			tmp = must(s.CreateTmp("a"))
			must(tmp.Write([]byte("xx")))
		}, []string{"new/5"}},
		{"commit", func() { require.NoError(t, tmp.Commit(5, 1)) }, []string{"new/5", "new/5/a.1"}},
		{"commit again", func() { require.NoError(t, commit(s, "b", 5, 1, "y")) },
			[]string{"new/5", "new/5/a.1", "new/5/b.1"}},
		{"close", func() { w = must(s.CloseWindow(5)) }, []string{"cur/5.0", "cur/5.0/a.1", "cur/5.0/b.1"}},
		{"finish before removal", func() {
			require.NoError(t, s.root.Rename(w.dir, filepath.Join(areaOld, "5.X")))
		}, nil},
	}
	for _, step := range steps {
		step.run()
		crashed := t.TempDir()
		require.NoError(t, os.CopyFS(crashed, os.DirFS(root)), step.name)
		recovered := newSpoolAt(t, crashed, Options{Capacity: 1000})
		assert.Equal(t, step.want, tree(t, crashed), step.name)
		assert.Equal(t, diskBytes(t, recovered), recovered.Used(), step.name)
	}
}

func TestNewErrors(t *testing.T) {
	// A file in place of the root or of an area.
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, areaCur), nil, filePerm))
	for _, root := range []string{root, filepath.Join(root, areaCur, "spool")} {
		_, err := New(root, Options{Capacity: 1})
		assert.ErrorIs(t, err, ErrIO)
	}
}
